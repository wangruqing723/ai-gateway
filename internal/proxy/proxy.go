// Package proxy 对齐 Node 版 lib/proxy.js：转发请求到上游，处理流式/非流式响应。
//
// 相比 Node 版手搓 setTimeout + proxyRes.destroy + streamCtx 标志，Go 版用 context 统一管理
// 请求超时与活跃超时，流式转发用单独 goroutine，取消/超时通过 ctx 一处收口，不会有 slot 泄漏。
package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"ai-gateway/internal/config"
	"ai-gateway/internal/converter"
	"ai-gateway/internal/httputil"
	"ai-gateway/internal/redaction"
)

// LogFunc 日志函数，绑定了 reqId
type LogFunc func(format string, args ...any)

const (
	maxResponseBodyBytes = 32 << 20
	maxErrorBodyBytes    = 1 << 20
	// maxObservedErrorBodyBytes 限制写入请求日志的上游错误正文。实际回传仍沿用
	// maxErrorBodyBytes 的既有保护上限，观测能力不能扩大内存或泄露风险。
	maxObservedErrorBodyBytes = 8 << 10
	maxSSEEventBytes          = 8 << 20
	// maxDrainBytes 放弃尝试时最多 drain 的响应体字节数，用于保住连接复用。
	maxDrainBytes = 64 << 10
)

// observedErrorBodyTimeout 限制即将放弃的候选采集错误正文和 drain 的时间。
// 跨国链路或分包传输的错误正文常晚于毫秒级到达，100ms 会把真实报错误判成
// 「上游未提供正文」；放宽到 1 秒仍在故障转移的时间预算内。声明成变量便于
// 单测用短超时快速覆盖超时分支。
var observedErrorBodyTimeout = 1000 * time.Millisecond

var (
	errResponseBodyTooLarge  = errors.New("上游响应体超过大小限制")
	errSSEEventTooLarge      = errors.New("上游 SSE 事件超过大小限制")
	errStreamActivityTimeout = errors.New("流式传输活跃超时")
	// ErrConversion 表示上游已响应，但无法安全转换为客户端协议。
	ErrConversion = errors.New("上游响应协议转换失败")

	// ErrAttemptAbandoned 表示 ShouldRetry 判定放弃本次尝试，未向客户端写入任何字节。
	// 调用方应据此换下一个候选重试，或在候选耗尽后自行写终态响应。
	ErrAttemptAbandoned = errors.New("本次尝试已放弃，交由调用方重试")
	// ErrStreamHeaderTimeout 流式阶段等待上游响应头超时，此时客户端尚未收到任何字节。
	ErrStreamHeaderTimeout = errors.New("上游响应头超时")
	// ErrRequestTimeout 非流式整体超时。
	ErrRequestTimeout = errors.New("上游请求超时")
)

// ShouldRetryFunc 判定一次失败的尝试能否放弃并交给调用方重试。
//
// 只在「尚未向客户端写入任何字节」时调用：
//   - 返回 true：Forward 立即放弃本次尝试并返回 ErrAttemptAbandoned，不写客户端响应
//   - 返回 false 或钩子为 nil：按既有逻辑把错误 / 上游响应写回客户端
//
// upstreamCode 为上游状态码（传输层失败时为 0），retryAfter 为解析后的
// Retry-After（缺失或无法解析时为 0），err 为传输层错误（有响应时为 nil）。
type ShouldRetryFunc func(upstreamCode int, retryAfter time.Duration, err error) bool

// UpstreamStatusFunc 上报本次尝试真实拿到的上游状态码。
//
// 只在确实收到上游响应头时调用；传输错误、超时等没有响应的情况不调用，
// 让调用方能用「未上报」区分「上游没给状态码」和「上游给了 5xx」。
type UpstreamStatusFunc func(upstreamCode int)

// UpstreamHeadersFunc 在收到上游响应头后报告可观测性字段。request ID 与
// Retry-After 都来自响应头，传输失败时不会调用。
type UpstreamHeadersFunc func(upstreamCode int, requestID string, retryAfter time.Duration)

// ErrorBodyFunc 报告已限量且脱敏的上游错误正文。正文只在状态码 >= 400 时采集。
type ErrorBodyFunc func(body string, truncated bool)

// ResponseStartedFunc 表示网关已经开始向客户端写入响应；此后不能再安全 failover。
type ResponseStartedFunc func()

// FirstByteFunc 表示网关已向客户端写出第一个「内容事件」。
//
// 与 ResponseStartedFunc 的区别是本回调晚得多，也正是这个差值有意义：
// 后者在写响应头、甚至写错误正文之前就会触发，语义是「不能再转移了」；
// 本回调只在真正有内容落到客户端时触发，才对得上使用者理解的「首字」。
// 只有流式路径会调用它，非流式整体一次写完、没有首字概念。
type FirstByteFunc func()

// StreamConversionErrorFunc 报告跨格式流式转换失败时已收到的上游原始 SSE。
// raw 是原始字节（含 SSE 换行），truncated 表示超出缓冲上限后被截断。
type StreamConversionErrorFunc func(raw []byte, truncated bool, convErr error)

// BeforeRequestFunc 在最终请求头构造完成后、HTTPClient.Do 前同步调用。
type BeforeRequestFunc func(method, requestURL string, headers http.Header, body []byte)

// ResponseRedaction 是挂载在代理响应出口上的脱敏还原配置。
//
// 代理在把最终客户端格式的响应写回前，用 Table / Vault 还原占位符，并对
// 工具调用参数执行残余扫描（孤儿占位符 / 不可逆掩码）。Options.ResponseRedaction
// 为 nil 时完全不启用，走原有零额外开销路径。
type ResponseRedaction struct {
	// Table 是本次请求的还原表（占位符 -> 原值），可为 nil（仅靠 Vault 兜底）。
	Table *redaction.RequestTable
	// Vault 是进程内兜底还原表，可为 nil。
	Vault *redaction.Vault
	// OrphanToolAction 是工具参数出现孤儿占位符或不可逆掩码时的动作：
	// "block"（默认/空值）阻断并返回错误，"warn" 放行并计数。
	OrphanToolAction string
	// StructuredOutput 是客户端或上游显式要求 JSON 文本输出，与工具参数策略无关。
	StructuredOutput bool
	// OnStats 在非流式还原结束或流式还原器退出时上报一次累计统计，可为 nil。
	OnStats func(redaction.RestoreStats)
}

func (rr *ResponseRedaction) restorePolicy() redaction.ResponseRestorePolicy {
	return redaction.ResponseRestorePolicy{OrphanToolAction: rr.OrphanToolAction, StructuredOutput: rr.StructuredOutput}
}

func reportResponseRedactionStats(rr *ResponseRedaction, stats redaction.RestoreStats) {
	if rr != nil && rr.OnStats != nil {
		rr.OnStats(stats)
	}
}

// Options 转发选项
type Options struct {
	ClientReq    *http.Request
	ClientRes    http.ResponseWriter
	UpstreamBody []byte // 已转换好的上游请求体
	Provider     *config.Provider
	// OAuthAccessToken 与 ChatGPTAccountID 只在一次转发调用中存在，不写入配置或日志。
	OAuthAccessToken      string
	ChatGPTAccountID      string
	ClientFormat          string // anthropic | openai-chat | openai-responses
	OriginalModel         string
	TargetModel           string // 上游目标模型名；Gemini 用于拼装模型端点
	IsStreaming           bool   // 客户端期望的响应形态
	ForceNonStream        bool   // 候选强制上游非流式，客户端流式时由网关合成 SSE
	Log                   LogFunc
	StartTime             time.Time
	TimeoutMs             int
	HeaderTimeoutMs       int // 流式：等上游响应头的超时（毫秒）。为 0 时回退用 TimeoutMs，保证非直通调用方行为不变
	StreamActivityTimeout int
	// DisableGenerationTimeout 明确关闭生成阶段时限；必须独立于 0 值，0 在旧调用中仍表示回退全局默认。
	DisableGenerationTimeout bool
	// RetryReadErrorBeforeCommit 允许持续模式在非流式正文或流式预读读错且尚未提交时重试。
	RetryReadErrorBeforeCommit bool
	HTTPClient                 *http.Client
	// GlobalHeaders 是已按实际目标 Provider.Format 选出的全局默认头。它必须在
	// Provider.ExtraHeaders 之前写入，确保 Provider 的既有覆盖位置保持不变。
	GlobalHeaders map[string]string
	// GlobalUserAgent 是 Provider.userAgent 为空时的第二级 UA 兜底；再之后才转发
	// 客户端 UA，三者都没有时不显式设头，保留 Go 默认行为。
	GlobalUserAgent string
	// OnBeforeRequest 可选地采集即将发送的最终上游请求。
	OnBeforeRequest BeforeRequestFunc
	// ShouldRetry 为 nil 时行为与不支持转移的旧版本完全一致。
	// 流式响应一旦向客户端提交（预读阶段结束、写出 200 头）就不再询问：已发出的
	// SSE 字节不可回收。预读阶段发现上游流内失败事件时仍会询问一次，此时
	// upstreamCode 是按错误类型换算出的等效状态码（如 limit → 429）。
	ShouldRetry ShouldRetryFunc
	// OnUpstreamStatus 收到上游响应头后上报状态码，可为 nil。
	// 与 ShouldRetry 分开：后者只在「可放弃」的时机询问，拿不到最后一个候选
	// （不允许转移）的状态码，而熔断判据恰恰需要它。
	OnUpstreamStatus UpstreamStatusFunc
	// OnUpstreamHeaders 提供状态码以外的上游诊断元数据，可与旧回调并存。
	OnUpstreamHeaders UpstreamHeadersFunc
	// OnErrorBody 提供脱敏、最多 8 KiB 的上游错误正文。
	OnErrorBody ErrorBodyFunc
	// OnDiagnostic 只传播脱敏后的错误证据，不参与转移裁决。
	OnDiagnostic func(ErrorDiagnostic)
	// OnResponseStarted 在向客户端写出响应头前调用。
	// 流式路径上它推迟到预读提交时（见 handleStream）：预读阶段发现上游流内失败
	// 并放弃本次尝试时，客户端一个字节都没收到，不应算作「响应已开始」。
	OnResponseStarted ResponseStartedFunc
	// OnFirstByte 在向客户端写出第一个内容事件后调用，仅流式路径。
	// 可能被调用多次（每个内容事件都会调），调用方只记录第一次即可。
	OnFirstByte FirstByteFunc
	// OnStreamConversionError 在跨格式流式转换失败时提供已收到的上游原始 SSE 字节。
	//
	// 为 nil 时（默认）完全不缓冲原始流，不产生额外内存开销——排查开关关闭是常态，
	// 不能让每条流都多付一份拷贝。缓冲上限与 maxSSEEventBytes 一致，超限后停止追加
	// 并置 truncated，而不是中断转发：抓包是旁路，不该影响客户端。
	//
	// 只在 ErrConversion 那条路径回调。上游提前 EOF、活跃超时走 finishTransformedStream，
	// 那类失败原始流本身就是完整的，落盘没有增量信息。
	OnStreamConversionError StreamConversionErrorFunc
	// ToolNamespaces 是请求侧展平 Codex namespace 工具时得到的「扁平名 → 原始身份」
	// 映射，为空表示无需还原。响应侧据它把上游返回的扁平 function_call 名改回
	// {name, namespace}，否则 Codex 报 unsupported call。透传路径同样需要。
	ToolNamespaces map[string]converter.NamespacedName
	// CustomTools 是 Responses 请求中声明的 type=custom 工具名集合。
	// 跨格式转发到 Anthropic/Chat/Gemini 后，响应侧据它把对应 function_call
	// 还原回 custom_tool_call，确保 Codex 等客户端能正确分派自定义工具。
	CustomTools map[string]bool
	// ResponseRedaction 非 nil 时在响应出口执行占位符还原与工具参数残余拦截。
	// 为 nil 时完全走原路径，不增加缓冲与分配。
	ResponseRedaction *ResponseRedaction
	// 所有 Responses 候选都可产生下一轮的历史密文，与当前请求的过滤策略无关。
	ReasoningOrigins *ReasoningOrigins
	reasoningItems   reasoningBatch

	// responseCompleted 只在本次 Forward 副本中记录已完整写出的 Responses 成功终态。
	// 它不等同于收到 200 或读到终态；终态必须成功写出并刷新后才能设置。
	responseCompleted bool
}

// recordUpstreamStatus 上报上游状态码，供调用方做熔断判据与请求日志。
func recordUpstreamStatus(opts *Options, code int) {
	if opts.OnUpstreamStatus != nil {
		opts.OnUpstreamStatus(code)
	}
}

func recordUpstreamHeaders(opts *Options, resp *http.Response) {
	if resp == nil {
		return
	}
	recordUpstreamStatus(opts, resp.StatusCode)
	if opts.OnUpstreamHeaders != nil {
		opts.OnUpstreamHeaders(resp.StatusCode, upstreamRequestID(resp.Header), parseRetryAfter(resp.Header, time.Now()))
	}
}

func recordErrorBody(opts *Options, body string, truncated bool) {
	recordErrorBodyWithState(opts, body, truncated, false)
}

// recordErrorBodyWithState 记录上游错误正文，并区分「上游确实没给正文」与
// 「读取超时/读错导致没采集到」。此前两者都落成 not_provided，掩盖了真实失败原因。
func recordErrorBodyWithState(opts *Options, body string, truncated, captureFailed bool) {
	body = SanitizeDiagnostic(body, diagnosticSecrets(opts)...)
	if opts.OnErrorBody != nil {
		opts.OnErrorBody(body, truncated)
	}
	d := ErrorDiagnostic{Source: "upstream", Category: "upstream_http_error", Body: body, Truncated: truncated}
	if body == "" {
		if captureFailed {
			d.BodyState = "not_captured"
		} else {
			d.BodyState = "not_provided"
		}
	}
	var data map[string]any
	if json.Unmarshal([]byte(body), &data) == nil {
		if e := converter.ParseUpstreamError(data, opts.Provider.Format); e != nil {
			d.Code = e.Code
			d.Type = e.Type
			d.Message = e.Message
		}
	}
	reportDiagnostic(opts, d)
}

func markResponseStarted(opts *Options) {
	if opts.OnResponseStarted != nil {
		opts.OnResponseStarted()
	}
}

// markFirstByte 上报「已向客户端写出第一个内容事件」。
//
// 与 markResponseStarted 同一约定：可能被调用多次，由调用方只记录第一次。
// 不在 Options 里塞一个 bool 自己去重——Options 的字段注释明确说「循环内不被修改」，
// 往里加可变状态会破坏那个约定，也会让同一个 Options 不能被重复使用。
func markFirstByte(opts *Options) {
	if opts.OnFirstByte != nil {
		opts.OnFirstByte()
	}
}

// containsStreamContent 判断一段将要写给客户端的 SSE 字节里是否含「内容事件」。
//
// 首字耗时要的是客户端真正看到内容的时刻，不是连接建立的时刻。SSE 里有两类字节
// 不携带内容：以 ':' 开头的注释行（keep-alive 常用 ": ping"）和作为事件分隔符的空行。
// 把它们算进去，首字耗时会退化成「上游响应头耗时」这个近似常数，失去意义。
//
// 判据取「存在一个 data: 行，且载荷非空、且不是 [DONE] 终止符」。这条规则对
// Anthropic、OpenAI Chat、OpenAI Responses 三种 SSE 都成立——它们的事件一律带 data 行，
// 而 event: 行总是伴随 data: 行出现，不会漏判。
//
// 透传路径按 16 KiB 读块调用，块可能把一行从中间切断（如 `data: {"ty`）。
// 这种半行同样判为有内容：内容确实已经开始到达客户端了。
func containsStreamContent(payload []byte) bool {
	for _, line := range bytes.Split(payload, []byte("\n")) {
		line = bytes.TrimRight(line, "\r")
		if len(line) == 0 || line[0] == ':' {
			continue
		}
		rest, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		rest = bytes.TrimSpace(rest)
		if len(rest) == 0 || bytes.Equal(rest, []byte("[DONE]")) {
			continue
		}
		return true
	}
	return false
}

func upstreamRequestID(h http.Header) string {
	for _, key := range []string{"x-request-id", "request-id", "x-openai-request-id"} {
		if value := strings.TrimSpace(h.Get(key)); value != "" {
			return value
		}
	}
	return ""
}

// abandonAttempt 在尚未写入客户端时询问是否放弃本次尝试。
func abandonAttempt(opts *Options, upstreamCode int, retryAfter time.Duration, err error) bool {
	if upstreamCode == 0 && err != nil {
		classifyDiagnosticError(opts, err)
	}
	if opts.ShouldRetry == nil {
		return false
	}
	return opts.ShouldRetry(upstreamCode, retryAfter, err)
}

// drainBody 限量 drain 响应体以保住连接复用；Close 由调用方的 defer 负责。
func drainBody(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
}

var sensitiveErrorField = regexp.MustCompile(`(?i)(["']?(?:api[_-]?key|token|authorization|cookie|secret|password)["']?\s*[:=]\s*["']?)([^\s,"'}]+)`)

// readErrorBody 一次性消费最多 limit 字节的上游错误正文，同时产出用于日志的
// 8 KiB 脱敏片段。回传分支用 maxErrorBodyBytes，放弃分支只用观测上限。
func readErrorBody(r io.Reader, limit int, secrets ...string) (raw []byte, observed string, truncated bool, err error) {
	if limit <= 0 {
		return nil, "", false, fmt.Errorf("错误正文读取上限必须大于零")
	}
	raw, readErr := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	// 超出观测预算且不是完整 JSON 时不扫描大段自由文本；宁可不展示，
	// 也不能让诊断脱敏耗尽转发超时，或在任意截断点暴露凭据。
	if len(raw) > maxObservedErrorBodyBytes && !json.Valid(raw) {
		if readErr != nil {
			return raw, "", true, readErr
		}
		if len(raw) > limit {
			return raw, "", true, fmt.Errorf("%w (%d bytes)", errResponseBodyTooLarge, limit)
		}
		return raw, "", true, nil
	}
	if len(raw) > maxObservedErrorBodyBytes {
		truncated = true
	}
	observedRaw := string(raw)
	// 只有读取被截断时才遮蔽尾部凭据前缀，完整错误码不能因末字巧合被修改。
	if len(raw) > limit || readErr != nil {
		for _, secret := range secrets {
			for n := len(secret) - 1; n > 0; n-- {
				if strings.HasSuffix(observedRaw, secret[:n]) {
					observedRaw = strings.TrimSuffix(observedRaw, secret[:n]) + "[REDACTED]"
					break
				}
			}
		}
	}
	observed = SanitizeDiagnostic(sanitizeErrorBody([]byte(observedRaw)), secrets...)
	if len(observed) > maxObservedErrorBodyBytes {
		// 对无效 JSON 做正则脱敏时，替换后的字节数理论上可能略有变化；日志契约
		// 仍必须严格保持 8 KiB 上限。
		observed = truncateUTF8(observed, maxObservedErrorBodyBytes)
		truncated = true
	}
	if readErr != nil {
		return raw, observed, truncated, readErr
	}
	if len(raw) > limit {
		return raw, observed, true, fmt.Errorf("%w (%d bytes)", errResponseBodyTooLarge, limit)
	}
	return raw, observed, truncated, nil
}

// truncateUTF8 按字节上限截断字符串，并移除截断处不完整的 UTF-8 序列。
func truncateUTF8(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return strings.ToValidUTF8(value[:limit], "")
}

// readObservedErrorBody 读取即将放弃的候选的短错误正文，并在同一短计时器内 drain。
// 计时器取消请求上下文以打断卡住的读取；只有正常读完才 drain 以保持连接复用，
// 超时或读错时连接已不可信，跳过 drain 交给调用方的 defer resp.Body.Close()。
//
// captureFailed 表示读取超时或读错，用于把空正文标成 not_captured 而不是
// not_provided；正文只读到一部分时同时把 truncated 置为 true。
func readObservedErrorBody(cancel context.CancelFunc, resp *http.Response, secrets ...string) (observed string, truncated bool, captureFailed bool) {
	var timedOut atomic.Bool
	timerDone := make(chan struct{})
	timer := time.AfterFunc(observedErrorBodyTimeout, func() {
		timedOut.Store(true)
		cancel()
		close(timerDone)
	})
	_, observed, truncated, readErr := readErrorBody(resp.Body, maxObservedErrorBodyBytes, secrets...)
	if readErr == nil && !timedOut.Load() {
		drainBody(resp)
	}
	if !timer.Stop() {
		<-timerDone
	}
	if timedOut.Load() || (readErr != nil && !errors.Is(readErr, errResponseBodyTooLarge)) {
		captureFailed = true
	}
	if captureFailed && observed != "" {
		truncated = true
	}
	return observed, truncated, captureFailed
}

// readStreamErrorBody 为“已拿到流响应头、且必须回传错误正文”的阶段保留活跃超时。
// 流式请求已在拿到响应头后取消 header timer，错误正文本身仍可能卡住。
func readStreamErrorBody(ctx context.Context, cancel context.CancelFunc, r io.Reader, opts *Options, limit int) ([]byte, string, bool, error) {
	if opts.DisableGenerationTimeout {
		raw, observed, truncated, err := readErrorBody(r, limit, diagnosticSecrets(opts)...)
		if err != nil && errors.Is(ctx.Err(), context.Canceled) {
			return raw, observed, truncated, ctx.Err()
		}
		return raw, observed, truncated, err
	}
	timeoutMs := opts.StreamActivityTimeout
	if timeoutMs <= 0 {
		timeoutMs = opts.TimeoutMs
	}
	var timedOut atomic.Bool
	timerDone := make(chan struct{})
	timer := time.AfterFunc(time.Duration(timeoutMs)*time.Millisecond, func() {
		timedOut.Store(true)
		cancel()
		close(timerDone)
	})
	raw, observed, truncated, err := readErrorBody(r, limit, diagnosticSecrets(opts)...)
	if !timer.Stop() {
		<-timerDone
	}
	if timedOut.Load() {
		return raw, observed, truncated, fmt.Errorf("%w: 上游错误响应体超时", context.DeadlineExceeded)
	}
	if err != nil && errors.Is(ctx.Err(), context.Canceled) {
		return raw, observed, truncated, ctx.Err()
	}
	return raw, observed, truncated, err
}

func sanitizeErrorBody(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	// JSON 错误体按字段名递归脱敏，避免正则跨引号导致结构损坏。
	var value any
	if json.Unmarshal(raw, &value) == nil {
		redactSensitiveJSON(value)
		if encoded, err := json.Marshal(value); err == nil {
			return SanitizeDiagnostic(string(encoded))
		}
	}
	return SanitizeDiagnostic(sensitiveErrorField.ReplaceAllString(string(raw), "${1}[REDACTED]"))
}

func redactSensitiveJSON(value any) {
	switch current := value.(type) {
	case map[string]any:
		for key, child := range current {
			if isSensitiveErrorField(key) {
				current[key] = "[REDACTED]"
				continue
			}
			redactSensitiveJSON(child)
		}
	case []any:
		for _, child := range current {
			redactSensitiveJSON(child)
		}
	}
}

func isSensitiveErrorField(key string) bool {
	normalized := strings.ToLower(strings.NewReplacer("-", "", "_", "", " ", "").Replace(key))
	return normalized == "apikey" || normalized == "authorization" || normalized == "cookie" ||
		strings.Contains(normalized, "token") || strings.Contains(normalized, "secret") || strings.Contains(normalized, "password")
}

// parseRetryAfter 解析 Retry-After：整数秒或 HTTP-date。缺失或无法解析返回 0。
func parseRetryAfter(h http.Header, now time.Time) time.Duration {
	value := strings.TrimSpace(h.Get("Retry-After"))
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	if deadline, err := http.ParseTime(value); err == nil {
		if delay := deadline.Sub(now); delay > 0 {
			return delay
		}
	}
	return 0
}

// Forward 执行转发。返回时表示响应已完成（或已失败），调用方可释放队列 slot。
func Forward(opts *Options) (resultErr error) {
	// 使用副本，避免包装日志函数改变调用方复用的配置。
	copyOptions := *opts
	opts = &copyOptions
	opts.responseCompleted = false
	callback := opts.OnDiagnostic
	observed := false
	opts.OnDiagnostic = func(d ErrorDiagnostic) {
		if observed && d.Source != "upstream" && d.Source != "client" {
			return
		}
		observed = true
		if callback != nil {
			callback(d)
		}
	}
	opts.Log = diagnosticLog(opts.Log, opts)
	defer func() { classifyDiagnosticError(opts, resultErr) }()
	targetModel := opts.TargetModel
	if targetModel == "" {
		targetModel = opts.OriginalModel
	}
	upstreamStreaming := opts.IsStreaming && !opts.ForceNonStream
	if opts.Provider.Format != "openai-responses" || opts.ClientFormat != "openai-responses" || opts.Provider.Name == "" {
		opts.ReasoningOrigins = nil
	}
	if opts.ReasoningOrigins != nil {
		defer func() {
			// 即使上游为非流式，合成 SSE 也必须成功交付终态；客户端断开时可能返回 nil。
			if resultErr == nil && len(opts.reasoningItems) > 0 && (!opts.IsStreaming || opts.responseCompleted) {
				opts.ReasoningOrigins.remember(reasoningSource(opts.Provider), opts.reasoningItems, time.Now())
			}
		}()
	}
	upstreamURL, upstreamPath := buildUpstreamURLForTarget(opts.Provider, targetModel, upstreamStreaming)

	// 请求超时用 context 控制；流式响应的活跃超时单独处理（见 handleStream）
	ctx, cancel := context.WithCancel(opts.ClientReq.Context())
	defer cancel()

	timeout := time.Duration(opts.TimeoutMs) * time.Millisecond
	if opts.DisableGenerationTimeout {
		timeout = 0
	}

	if upstreamStreaming {
		// 流式路径：对 Do 阶段加 header 响应超时，避免上游接受连接但不发字节时永久阻塞
		// 拿到响应头后切换到活跃超时控制（见 handleStream）
		// header 超时优先用 HeaderTimeoutMs（直通模式），为 0 时回退到整体 TimeoutMs
		headerTimeoutMs := opts.TimeoutMs
		if opts.HeaderTimeoutMs > 0 {
			headerTimeoutMs = opts.HeaderTimeoutMs
		}
		if opts.DisableGenerationTimeout {
			headerTimeoutMs = 0
		}
		headerTimeout := time.Duration(headerTimeoutMs) * time.Millisecond
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, upstreamURL+upstreamPath, bytes.NewReader(opts.UpstreamBody))
		if err != nil {
			markResponseStarted(opts)
			writeJSONError(opts.ClientRes, http.StatusBadGateway, "proxy_error", err.Error())
			return err
		}
		clientUserAgent := ""
		if opts.ClientReq != nil {
			clientUserAgent = opts.ClientReq.Header.Get("User-Agent")
		}
		setRequestHeaders(req, opts, clientUserAgent)
		if opts.OnBeforeRequest != nil {
			opts.OnBeforeRequest(req.Method, req.URL.String(), req.Header.Clone(), append([]byte(nil), opts.UpstreamBody...))
		}

		var (
			headerTimedOut atomic.Bool
			resp           *http.Response
		)
		if opts.DisableGenerationTimeout {
			resp, err = opts.HTTPClient.Do(req)
		} else {
			headerTimerDone := make(chan struct{})
			headerTimer := time.AfterFunc(headerTimeout, func() {
				headerTimedOut.Store(true)
				cancel()
				close(headerTimerDone)
			})
			resp, err = opts.HTTPClient.Do(req)
			if !headerTimer.Stop() {
				<-headerTimerDone
			}
			if headerTimedOut.Load() {
				if resp != nil {
					_ = resp.Body.Close()
				}
				err = context.DeadlineExceeded
			}
		}
		if err != nil {
			if clientRequestCanceled(opts) {
				opts.Log("客户端断开连接")
				return nil
			}
			opts.Log("转发失败: %s", err.Error())
			isHeaderTimeout := headerTimedOut.Load() || errors.Is(err, context.DeadlineExceeded)
			// 此处尚未向客户端写入任何字节，可安全放弃本次尝试交给调用方换候选。
			retryErr := err
			if isHeaderTimeout {
				// 双 %w：既满足 errors.Is(ErrStreamHeaderTimeout) 供转移与终态分类，
				// 又保留 errors.Is(context.DeadlineExceeded) 的既有语义。
				retryErr = fmt.Errorf("%w: %w", ErrStreamHeaderTimeout, err)
			}
			if abandonAttempt(opts, 0, 0, retryErr) {
				return ErrAttemptAbandoned
			}
			if isHeaderTimeout {
				markResponseStarted(opts)
				writeJSONError(opts.ClientRes, http.StatusGatewayTimeout, "timeout_error", fmt.Sprintf("上游响应头超时 (%d秒)", headerTimeoutMs/1000))
				return retryErr
			}
			markResponseStarted(opts)
			writeJSONError(opts.ClientRes, http.StatusBadGateway, "proxy_error", err.Error())
			return retryErr
		}
		defer resp.Body.Close()

		elapsed := time.Since(opts.StartTime).Milliseconds()
		recordUpstreamHeaders(opts, resp)
		if resp.StatusCode >= 400 {
			opts.Log("← HTTP %d [%dms]", resp.StatusCode, elapsed)
			if abandonAttempt(opts, resp.StatusCode, parseRetryAfter(resp.Header, time.Now()), nil) {
				observed, truncated, captureFailed := readObservedErrorBody(cancel, resp, diagnosticSecrets(opts)...)
				recordErrorBodyWithState(opts, observed, truncated, captureFailed)
				return ErrAttemptAbandoned
			}
			raw, observed, truncated, readErr := readStreamErrorBody(ctx, cancel, resp.Body, opts, maxErrorBodyBytes)
			recordErrorBodyWithState(opts, observed, truncated, readErr != nil && !errors.Is(readErr, errResponseBodyTooLarge))
			drainBody(resp)
			return handleStreamErrorPayload(ctx, resp.StatusCode, raw, readErr, opts)
		}
		opts.Log("← %d [%dms]", resp.StatusCode, elapsed)
		return handleStream(ctx, cancel, resp, opts)
	}

	// 非流式：整体超时
	var cancel2 context.CancelFunc
	if opts.DisableGenerationTimeout {
		ctx, cancel2 = context.WithCancel(ctx)
	} else {
		ctx, cancel2 = context.WithTimeout(ctx, timeout)
	}
	defer cancel2()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, upstreamURL+upstreamPath, bytes.NewReader(opts.UpstreamBody))
	if err != nil {
		markResponseStarted(opts)
		writeJSONError(opts.ClientRes, http.StatusBadGateway, "proxy_error", err.Error())
		return err
	}
	clientUserAgent := ""
	if opts.ClientReq != nil {
		clientUserAgent = opts.ClientReq.Header.Get("User-Agent")
	}
	setRequestHeaders(req, opts, clientUserAgent)
	if opts.OnBeforeRequest != nil {
		opts.OnBeforeRequest(req.Method, req.URL.String(), req.Header.Clone(), append([]byte(nil), opts.UpstreamBody...))
	}

	resp, err := opts.HTTPClient.Do(req)
	if err != nil {
		if clientRequestCanceled(opts) {
			opts.Log("客户端断开连接")
			return nil
		}
		opts.Log("转发失败: %s", err.Error())
		isTimeout := errors.Is(err, context.DeadlineExceeded)
		retryErr := err
		if isTimeout {
			// 双 %w：同时保留 ErrRequestTimeout 与 context.DeadlineExceeded。
			retryErr = fmt.Errorf("%w: %w", ErrRequestTimeout, err)
		}
		if abandonAttempt(opts, 0, 0, retryErr) {
			return ErrAttemptAbandoned
		}
		if isTimeout {
			markResponseStarted(opts)
			writeJSONError(opts.ClientRes, http.StatusGatewayTimeout, "timeout_error", fmt.Sprintf("上游请求超时 (%d秒)", opts.TimeoutMs/1000))
			return retryErr
		}
		markResponseStarted(opts)
		writeJSONError(opts.ClientRes, http.StatusBadGateway, "proxy_error", err.Error())
		return retryErr
	}
	defer resp.Body.Close()

	elapsed := time.Since(opts.StartTime).Milliseconds()
	recordUpstreamHeaders(opts, resp)
	if resp.StatusCode >= 400 {
		opts.Log("← HTTP %d [%dms]", resp.StatusCode, elapsed)
		if abandonAttempt(opts, resp.StatusCode, parseRetryAfter(resp.Header, time.Now()), nil) {
			observed, truncated, captureFailed := readObservedErrorBody(cancel2, resp, diagnosticSecrets(opts)...)
			recordErrorBodyWithState(opts, observed, truncated, captureFailed)
			return ErrAttemptAbandoned
		}
		raw, observed, truncated, readErr := readErrorBody(resp.Body, maxErrorBodyBytes, diagnosticSecrets(opts)...)
		recordErrorBodyWithState(opts, observed, truncated, readErr != nil && !errors.Is(readErr, errResponseBodyTooLarge))
		drainBody(resp)
		return handleErrorPayload(ctx, resp.StatusCode, raw, readErr, opts)
	}
	opts.Log("← %d [%dms]", resp.StatusCode, elapsed)
	return handleResponse(ctx, resp, opts)
}

// handleResponse 非流式响应：读取整体，按格式转换后回写。
func handleResponse(ctx context.Context, resp *http.Response, opts *Options) error {
	raw, err := readAllLimited(resp.Body, maxResponseBodyBytes)
	if err != nil {
		// 大小上限是网关的本地保护终态，不是可恢复的上游连接读错；
		// 持续模式重试只会再次下载并拒绝同一份超限响应。
		if opts.RetryReadErrorBeforeCommit && !errors.Is(err, errResponseBodyTooLarge) && !clientRequestCanceled(opts) && abandonAttempt(opts, 0, 0, err) {
			return ErrAttemptAbandoned
		}
		opts.Log("上游响应流错误: %s", err.Error())
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			msg := fmt.Sprintf("上游响应体超时 (%d秒)", opts.TimeoutMs/1000)
			markResponseStarted(opts)
			writeJSONError(opts.ClientRes, http.StatusGatewayTimeout, "timeout_error", msg)
			return fmt.Errorf("%w: %s", context.DeadlineExceeded, msg)
		}
		markResponseStarted(opts)
		writeJSONError(opts.ClientRes, http.StatusBadGateway, "upstream_error", err.Error())
		return err
	}

	var data map[string]any
	if opts.Provider.AuthType == "chatgptOAuth" {
		parsed := chatGPTOAuthStreamResponse(raw)
		if parsed.streamErr != nil {
			reportRawStreamCapture(opts.OnStreamConversionError, raw, parsed.streamErr)
			recordErrorBody(opts, sanitizeErrorBody(parsed.streamErr.Raw), false)
			reportUpstreamEvent(opts, parsed.upstreamErr)
			if abandonAttempt(opts, parsed.streamErr.Status, 0, parsed.streamErr) {
				opts.Log("← 流内错误（等效 HTTP %d），放弃本候选", parsed.streamErr.Status)
				return ErrAttemptAbandoned
			}
			markResponseStarted(opts)
			opts.Log("← 流内错误（等效 HTTP %d）: %s", parsed.streamErr.Status, parsed.streamErr.Message)
			if writeErr := writeStreamErrorAsHTTP(opts, parsed.streamErr); writeErr != nil {
				return writeErr
			}
			return parsed.streamErr
		}
		if parsed.err != nil {
			reportRawStreamCapture(opts.OnStreamConversionError, raw, parsed.err)
			diag := ErrorDiagnostic{
				Source:    "upstream",
				Category:  "upstream_invalid_response",
				Message:   parsed.err.Error(),
				BodyState: "not_captured",
			}
			if len(bytes.TrimSpace(raw)) == 0 {
				diag.BodyState = "not_provided"
			} else if !parsed.hasSSEData {
				// 仅在未收到 SSE 数据帧（如 HTML/纯文本/异常 JSON）时采集脱敏正文，
				// 避免不完整 SSE 流中的部分模型输出或工具参数落入错误诊断。
				_, observed, truncated, _ := readErrorBody(bytes.NewReader(raw), maxErrorBodyBytes, diagnosticSecrets(opts)...)
				diag.Body = observed
				diag.Truncated = truncated
				if observed != "" {
					diag.BodyState = "available"
				}
			}
			reportDiagnostic(opts, diag)
			if !clientRequestCanceled(opts) && abandonAttempt(opts, http.StatusBadGateway, 0, parsed.err) {
				opts.Log("← ChatGPT Responses 流不完整（%s），放弃本候选", parsed.err.Error())
				return ErrAttemptAbandoned
			}
			markResponseStarted(opts)
			writeJSONError(opts.ClientRes, http.StatusBadGateway, "upstream_error", "ChatGPT Responses 流解析失败: "+parsed.err.Error())
			return parsed.err
		}
		data = parsed.completed
	} else if err := json.Unmarshal(raw, &data); err != nil {
		reportDiagnostic(opts, ErrorDiagnostic{Source: "upstream", Category: "upstream_invalid_response", BodyState: "not_captured"})
		markResponseStarted(opts)
		writeJSONError(opts.ClientRes, http.StatusBadGateway, "parse_error", "上游响应解析失败: "+err.Error())
		return err
	}

	upstreamErr := converter.ParseUpstreamError(data, opts.Provider.Format)
	reportUpstreamEvent(opts, upstreamErr)
	var result map[string]any
	var conversionErr error
	if opts.Provider.Format == "anthropic" {
		result, conversionErr = converter.ConvertAnthropicResponseChecked(data, opts.ClientFormat, opts.OriginalModel)
	} else if opts.Provider.Format == "openai" {
		result, conversionErr = converter.ConvertOpenAIChatResponseChecked(data, opts.ClientFormat, opts.OriginalModel)
	} else if opts.Provider.Format == "gemini" {
		result, conversionErr = converter.ConvertGeminiResponseChecked(data, opts.ClientFormat, opts.OriginalModel)
	} else {
		result, conversionErr = converter.ConvertOpenAIResponsesResponseChecked(data, opts.ClientFormat, opts.OriginalModel)
	}
	if conversionErr != nil {
		var blocked *converter.PromptBlockedError
		if errors.As(conversionErr, &blocked) {
			markResponseStarted(opts)
			writeJSONError(opts.ClientRes, http.StatusBadGateway, "content_blocked", blocked.Error())
			return blocked
		}
		opts.Log("上游响应转换失败: %s", conversionErr.Error())
		markResponseStarted(opts)
		writeJSONError(opts.ClientRes, http.StatusBadGateway, "conversion_error", "上游响应转换失败: "+conversionErr.Error())
		return fmt.Errorf("%w: %v", ErrConversion, conversionErr)
	}

	// custom 工具还原：跨格式上游（Anthropic/Chat/Gemini）把 custom 工具当普通
	// function 处理，返回的 function_call 需按声明集合改回 custom_tool_call。
	// 必须在 namespace 还原之前执行，此时 name 仍是扁平名。
	if !converter.IsPassthrough(opts.Provider.Format, opts.ClientFormat) &&
		opts.ClientFormat == "openai-responses" &&
		len(opts.CustomTools) > 0 {
		if converter.RestoreCustomToolCalls(result, opts.CustomTools) {
			opts.Log("已还原 custom 工具调用")
		}
	}

	// namespace 还原：上游按展平名返回 function_call，Codex 只认
	// {name, namespace} 那一对。透传（Provider.Format == ClientFormat）时也要做，
	// 那条路径不经过任何转换器。
	if converter.RestoreNamespacedCalls(result, opts.ToolNamespaces) {
		opts.Log("已还原 %d 个 namespace 工具名", len(opts.ToolNamespaces))
	}

	if opts.ReasoningOrigins != nil && upstreamErr == nil && data["error"] == nil && (data["status"] == nil || data["status"] == "completed") {
		opts.reasoningItems.collect(data)
	}
	if opts.IsStreaming && opts.ForceNonStream {
		return writeSynthesizedStream(ctx, opts, converter.SynthesizeSSE(result, opts.ClientFormat))
	}
	out, _ := json.Marshal(result)
	if rr := opts.ResponseRedaction; rr != nil {
		restored, stats, restoreErr := redaction.RestoreResponseJSON(opts.ClientFormat, out, rr.Table, rr.Vault, rr.restorePolicy())
		reportResponseRedactionStats(rr, stats)
		if restoreErr != nil {
			var orphan *redaction.OrphanPlaceholderError
			if errors.As(restoreErr, &orphan) {
				opts.Log("响应脱敏校验已阻断: %s", orphan.Error())
				markResponseStarted(opts)
				writeJSONError(opts.ClientRes, http.StatusBadGateway, orphan.Code(), orphan.Error())
				return orphan
			}
			opts.Log("响应脱敏还原失败: %s", restoreErr.Error())
			markResponseStarted(opts)
			writeJSONError(opts.ClientRes, http.StatusBadGateway, "redaction_failed", restoreErr.Error())
			return restoreErr
		}
		// warn 放行场景：仍有残余孤儿占位符但未阻断，写出前通过头部标记数量。
		if stats.OrphanCount > 0 && !stats.OrphanBlocked {
			opts.ClientRes.Header().Set("x-ai-gateway-redaction-orphan", strconv.Itoa(stats.OrphanCount))
		}
		out = restored
	}
	markResponseStarted(opts)
	return writeResponseWithDeadline(ctx, opts.ClientRes, http.StatusOK, out)
}

// streamRedaction 封装流式响应还原器与孤儿阻断时的 SSE 错误写出逻辑。
// 仅在 opts.ResponseRedaction != nil 时创建；为 nil 时调用方走零额外开销路径。
type streamRedaction struct {
	rr            *ResponseRedaction
	sr            *redaction.StreamRestorer
	statsReported bool
}

func newStreamRedaction(opts *Options) *streamRedaction {
	rr := opts.ResponseRedaction
	return &streamRedaction{
		rr: rr,
		sr: redaction.NewStreamRestorer(opts.ClientFormat, rr.Table, rr.Vault, rr.restorePolicy()),
	}
}

// reportStats 保证统计只上报一次；调用方在流退出时通过 defer 调用有且仅有此一次。
func (r *streamRedaction) reportStats() {
	if r == nil || r.statsReported {
		return
	}
	r.statsReported = true
	reportResponseRedactionStats(r.rr, r.sr.Stats())
}

func (r *streamRedaction) write(payload []byte, opts *Options, flusher http.Flusher, timeout time.Duration) error {
	out, err := r.sr.Feed(payload)
	return r.emit(out, err, opts, flusher, timeout)
}

func (r *streamRedaction) flush(opts *Options, flusher http.Flusher, timeout time.Duration) error {
	out, err := r.sr.Flush()
	return r.emit(out, err, opts, flusher, timeout)
}

// emit 写出还原器产出的安全字节，再处理错误。命中孤儿阻断时污染的工具调用事件
// 或结构化文本已被还原器丢弃，这里只补写协议合规的失败事件并返回类型化错误。
func (r *streamRedaction) emit(out []byte, err error, opts *Options, flusher http.Flusher, timeout time.Duration) error {
	if len(out) > 0 {
		if werr := writeAndFlushStream(opts.ClientRes, flusher, out, timeout); werr != nil {
			return werr
		}
		if containsStreamContent(out) {
			markFirstByte(opts)
		}
	}
	if err == nil {
		return nil
	}
	var orphan *redaction.OrphanPlaceholderError
	if errors.As(err, &orphan) {
		if werr := writeStreamFailure(opts.ClientRes, flusher, timeout, opts.ClientFormat, orphan.Code(), orphan.Error()); werr != nil {
			return werr
		}
	}
	return err
}

// writeSynthesizedStream 将非流式响应合成的 SSE 事件序列回写给流式客户端。
func writeSynthesizedStream(ctx context.Context, opts *Options, events []string) error {
	var ra *streamRedaction
	if opts.ResponseRedaction != nil {
		ra = newStreamRedaction(opts)
		defer ra.reportStats()
	}
	h := opts.ClientRes.Header()
	h.Set("content-type", "text/event-stream")
	h.Set("cache-control", "no-cache")
	h.Set("connection", "keep-alive")
	if opts.ClientFormat == "anthropic" {
		h.Set("anthropic-version", "2023-06-01")
	}

	controller := http.NewResponseController(opts.ClientRes)
	deadlineSet := false
	if deadline, ok := ctx.Deadline(); ok && !deadline.IsZero() {
		err := controller.SetWriteDeadline(deadline)
		switch {
		case err == nil:
			deadlineSet = true
		case !errors.Is(err, http.ErrNotSupported):
			return err
		}
	}
	if deadlineSet {
		defer func() { _ = controller.SetWriteDeadline(time.Time{}) }()
	}

	markResponseStarted(opts)
	opts.ClientRes.WriteHeader(http.StatusOK)
	flusher, _ := opts.ClientRes.(http.Flusher)

	firstByteMarked := false
	if ra != nil {
		for _, chunk := range events {
			if chunk == "" {
				continue
			}
			if err := ra.write([]byte(chunk), opts, flusher, 0); err != nil {
				if clientRequestCanceled(opts) {
					opts.Log("客户端断开连接")
					return nil
				}
				return err
			}
		}
		if err := ra.flush(opts, flusher, 0); err != nil {
			if clientRequestCanceled(opts) {
				opts.Log("客户端断开连接")
				return nil
			}
			return err
		}
		opts.responseCompleted = true
		return nil
	}
	for _, chunk := range events {
		if _, err := opts.ClientRes.Write([]byte(chunk)); err != nil {
			if clientRequestCanceled(opts) {
				opts.Log("客户端断开连接")
				return nil
			}
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		if !firstByteMarked {
			markFirstByte(opts)
			firstByteMarked = true
		}
	}
	opts.responseCompleted = true
	return nil
}

// setRequestHeaders 构造最终请求头，保留同协议客户端元数据后写入 OAuth 凭据。
func setRequestHeaders(req *http.Request, opts *Options, clientUserAgent string) {
	setUpstreamHeadersWithGlobal(req, opts.Provider, clientUserAgent, opts.GlobalUserAgent, opts.GlobalHeaders)
	// 只保留 Responses 同协议请求中实际携带的元数据，不为跨协议请求补造身份。
	// 在静态扩展头之后写入，避免真实会话信息被配置中的固定值覆盖。
	if opts.ClientFormat == "openai-responses" && opts.Provider.Format == "openai-responses" && opts.ClientReq != nil {
		for _, name := range []string{
			"session-id", "thread-id", "x-client-request-id",
			"x-codex-window-id", "x-codex-turn-metadata",
			"x-codex-exclude", "x-codex-exclude-stream-fields",
		} {
			if values := opts.ClientReq.Header.Values(name); len(values) > 0 {
				req.Header.Del(name)
				for _, value := range values {
					req.Header.Add(name, value)
				}
			}
		}
	}
	if opts.Provider.AuthType != "chatgptOAuth" {
		return
	}
	req.Header.Set("Authorization", "Bearer "+opts.OAuthAccessToken)
	req.Header.Set("ChatGPT-Account-Id", opts.ChatGPTAccountID)
	req.Header.Set("originator", "codex_cli_rs")
}

type chatGPTOAuthStreamResult struct {
	completed   map[string]any
	streamErr   *UpstreamStreamError
	upstreamErr *converter.UpstreamError
	seenEvents  []string
	hasSSEData  bool
	err         error
}

// ChatGPT OAuth 的 Codex Responses 端点要求流式请求。此函数从上游 SSE 中取最终
// response 对象，再交给现有 Responses 转换器生成非流式客户端响应；同时识别流内
// error / response.failed 事件与非 SSE 错误 JSON，供诊断记录与故障转移使用。
func chatGPTOAuthStreamResponse(raw []byte) chatGPTOAuthStreamResult {
	var res chatGPTOAuthStreamResult
	seenSet := make(map[string]struct{})
	recordEventType := func(name string) {
		if name == "" || len(res.seenEvents) >= 8 {
			return
		}
		if _, exists := seenSet[name]; exists {
			return
		}
		seenSet[name] = struct{}{}
		res.seenEvents = append(res.seenEvents, name)
	}

	var (
		eventName string
		dataLines [][]byte
	)
	dispatch := func() bool {
		defer func() {
			eventName = ""
			dataLines = dataLines[:0]
		}()
		if len(dataLines) == 0 {
			return false
		}
		payload := bytes.TrimSpace(bytes.Join(dataLines, []byte("\n")))
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			return false
		}
		res.hasSSEData = true
		var event map[string]any
		if err := json.Unmarshal(payload, &event); err != nil {
			return false
		}
		if _, exists := event["type"]; !exists && eventName != "" {
			event["type"] = eventName
		}
		typeName, _ := event["type"].(string)
		recordEventType(typeName)
		if typeName == "error" || typeName == "response.failed" {
			res.streamErr = responsesStreamError(event, payload)
			res.upstreamErr = converter.ParseUpstreamError(event, "openai-responses")
			return true
		}
		if typeName != "response.completed" && typeName != "response.incomplete" {
			return false
		}
		response, ok := event["response"].(map[string]any)
		if !ok {
			res.err = errors.New("最终事件缺少 response 对象")
			return true
		}
		res.completed = response
		return false
	}

	for _, rawLine := range bytes.Split(raw, []byte("\n")) {
		line := bytes.TrimSuffix(rawLine, []byte("\r"))
		if len(bytes.TrimSpace(line)) == 0 {
			if dispatch() {
				return res
			}
			continue
		}
		if bytes.HasPrefix(line, []byte("event:")) {
			eventName = string(bytes.TrimSpace(bytes.TrimPrefix(line, []byte("event:"))))
			continue
		}
		if bytes.HasPrefix(line, []byte("data:")) {
			dataLines = append(dataLines, bytes.TrimPrefix(bytes.TrimPrefix(line, []byte("data:")), []byte(" ")))
		}
	}
	if dispatch() {
		return res
	}
	if res.completed != nil {
		return res
	}

	trimmed := bytes.TrimSpace(raw)
	if !res.hasSSEData && len(trimmed) > 0 {
		var obj map[string]any
		if json.Unmarshal(trimmed, &obj) == nil {
			if upstreamErr := converter.ParseUpstreamError(obj, "openai-responses"); upstreamErr != nil {
				res.streamErr = responsesStreamError(obj, trimmed)
				res.upstreamErr = upstreamErr
				return res
			}
		}
	}

	switch {
	case len(trimmed) == 0:
		res.err = errors.New("未收到 response.completed 事件（上游响应体为空）")
	case len(res.seenEvents) > 0:
		res.err = fmt.Errorf("未收到 response.completed 事件（已收到事件: %s）", strings.Join(res.seenEvents, ", "))
	default:
		res.err = errors.New("未收到 response.completed 事件")
	}
	return res
}

// handleStream 流式响应：核心改善点。
//
// 先预读开场事件（见 prereadStream）：上游 200 之后紧接着的流内错误（限流、过载）
// 在这一阶段就能识别并放弃，交给故障转移；确认有内容后才向客户端提交 200 头。
// 提交之后用活跃超时计时器：每收到一块数据就重置；超时则 cancel ctx 断开上游，
// 并向客户端补发合规 SSE 收尾事件。
func handleStream(ctx context.Context, cancel context.CancelFunc, resp *http.Response, opts *Options) (resultErr error) {
	flusher, ok := opts.ClientRes.(http.Flusher)
	if !ok {
		return fmt.Errorf("ResponseWriter 不支持 Flush，无法流式转发")
	}
	activityTimeout := time.Duration(opts.StreamActivityTimeout) * time.Millisecond
	if opts.DisableGenerationTimeout {
		activityTimeout = 0
	}

	// 响应脱敏还原仅在配置了 ResponseRedaction 时启用；为 nil 时下面所有写入
	// 都继续走原路径，不引入任何缓冲、分配或行为变化。defer 保证无论正常结束
	// 还是中途出错退出（含预读阶段放弃候选）OnStats 都恰好上报一次。
	var ra *streamRedaction
	if opts.ResponseRedaction != nil {
		ra = newStreamRedaction(opts)
		defer func() {
			// 正常结束或成功终态提前返回时冲刷残留文本窗口与工具缓冲；中途出错
			// （含孤儿阻断、转换失败、上游超时）不冲刷，避免放出半截未校验的工具调用。
			if resultErr == nil && !clientRequestCanceled(opts) {
				if err := ra.flush(opts, flusher, activityTimeout); err != nil {
					resultErr = err
				}
			}
			ra.reportStats()
		}()
	}

	h := opts.ClientRes.Header()
	h.Set("content-type", "text/event-stream")
	h.Set("cache-control", "no-cache")
	h.Set("connection", "keep-alive")
	if opts.ClientFormat == "anthropic" {
		h.Set("anthropic-version", "2023-06-01")
	}
	// 后台读取：预读与正文共用同一路数据，避免两个 goroutine 同时读 resp.Body。
	chunks := make(chan streamChunk, 1)
	go readStreamChunks(ctx, resp.Body, chunks)

	// ── 预读阶段：暂存开场事件，命中上游流内失败时不写客户端 ──
	// 上游先回 200、紧接着在流里报错（限流、过载）是常见形态。此时客户端还没收到
	// 任何字节，仍可放弃本次尝试交给故障转移；一旦提交就不能再换候选。
	pre := prereadStream(ctx, chunks, opts)
	if pre.aborted {
		if clientRequestCanceled(opts) {
			opts.Log("客户端断开连接")
			return nil
		}
		return ctx.Err()
	}
	if pre.readErr != nil && pre.readErr != io.EOF && opts.RetryReadErrorBeforeCommit && !clientRequestCanceled(opts) {
		if abandonAttempt(opts, 0, 0, pre.readErr) {
			return ErrAttemptAbandoned
		}
	}
	if pre.failure != nil {
		cancel() // 停止后台读取，放弃这条流
		recordErrorBody(opts, sanitizeErrorBody(pre.failure.Raw), false)
		var event map[string]any
		if json.Unmarshal(pre.failure.Raw, &event) == nil {
			reportUpstreamEvent(opts, converter.ParseUpstreamError(event, opts.Provider.Format))
		}
		if abandonAttempt(opts, pre.failure.Status, 0, pre.failure) {
			opts.Log("← 流内错误（等效 HTTP %d），放弃本候选", pre.failure.Status)
			return ErrAttemptAbandoned
		}
		markResponseStarted(opts)
		opts.Log("← 流内错误（等效 HTTP %d）: %s", pre.failure.Status, pre.failure.Message)
		if err := writeStreamErrorAsHTTP(opts, pre.failure); err != nil {
			return err
		}
		return pre.failure
	}

	markResponseStarted(opts)
	opts.ClientRes.WriteHeader(http.StatusOK)

	if err := writeAndFlushStream(opts.ClientRes, flusher, nil, activityTimeout); err != nil {
		return finishStreamWrite(err, cancel, opts)
	}

	// watcher 独占 timer，读取循环仅发送活跃信号，避免跨 goroutine Reset timer。
	activity := make(chan struct{}, 1)
	watcherStop := make(chan struct{})
	watcherDone := make(chan struct{})
	var timedOut atomic.Bool
	watcherStarted := !opts.DisableGenerationTimeout
	if watcherStarted {
		go func() {
			defer close(watcherDone)
			timer := time.NewTimer(activityTimeout)
			defer timer.Stop()
			for {
				select {
				case <-timer.C:
					timedOut.Store(true)
					cancel() // 中断上游读取
					return
				case <-activity:
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					timer.Reset(activityTimeout)
				case <-ctx.Done():
					return
				case <-watcherStop:
					return
				}
			}
		}()
	} else {
		close(watcherDone)
	}
	defer func() {
		if watcherStarted {
			close(watcherStop)
		}
		<-watcherDone
	}()
	markActivity := func() {
		select {
		case activity <- struct{}{}:
		default:
		}
	}

	// 相同格式直接透传字节流，保留完整 SSE 格式与打字机效果；不同格式逐行解析转换。
	// 但带 namespace 映射时不能走字节透传：上游返回的是展平名，必须逐行改回
	// {name, namespace}，否则 Codex 认不出自己的工具（实测 unsupported call）。
	//
	// 预读阶段消费掉的字节仍属于开场部分：提交后先原样补写（pending），客户端
	// 收到的内容与改动前完全一致，只是开场部分晚到最多 streamPrereadHold。
	observer := &streamErrorObserver{opts: opts}
	defer observer.finish()
	var forwardedBytes int64
	markStreamWritten := func(n int) {
		forwardedBytes += int64(n)
		if opts.Provider.Format == "openai-responses" && opts.ClientFormat == "openai-responses" {
			opts.responseCompleted = observer.completedThrough(forwardedBytes)
		}
	}
	capture := newRawCapture(opts.OnStreamConversionError)
	pending := pre.buffered
	pendingErr := pre.readErr

	isPassthrough := converter.IsPassthrough(opts.Provider.Format, opts.ClientFormat) &&
		len(opts.ToolNamespaces) == 0

	// handleChunk 处理一块上游字节；返回 true 表示本次流转发已经结束，调用方直接返回 err。
	var handleChunk func([]byte) (bool, error)
	// finish 用上游的结束原因收尾（EOF、读错误、活跃超时等）。
	var finish func(error) error

	if isPassthrough {
		handleChunk = func(chunk []byte) (bool, error) {
			if ra != nil {
				if err := ra.write(chunk, opts, flusher, activityTimeout); err != nil {
					return true, finishStreamWrite(err, cancel, opts)
				}
				markStreamWritten(len(chunk))
				return false, nil
			}
			if werr := writeAndFlushStream(opts.ClientRes, flusher, chunk, activityTimeout); werr != nil {
				return true, finishStreamWrite(werr, cancel, opts)
			}
			markStreamWritten(len(chunk))
			// 写成功之后才算首字：失败的那次客户端什么也没看到。
			// 透传块可能同时含 ping 与内容，containsStreamContent 只要有内容行就为真。
			if containsStreamContent(chunk) {
				markFirstByte(opts)
			}
			return false, nil
		}
		finish = func(readErr error) error {
			return finishStream(readErr, timedOut.Load(), opts, flusher)
		}
	} else {
		// 不同格式：逐行解析并经 transformer 转换（对齐 Node 的按 \n 切分逻辑）。
		// 手动按 \n 分行读取，并将跨格式单事件限制在 8 MiB。
		transform := converter.NewStreamTransformer(opts.Provider.Format, opts.ClientFormat)
		// 套一层 custom 工具还原（位于 namespace 还原内层）：跨格式上游返回的
		// function_call 流需按声明集合改写为 custom_tool_call 事件。同格式透传
		// 上游原生发 custom_tool_call，无需介入。
		if !converter.IsPassthrough(opts.Provider.Format, opts.ClientFormat) &&
			opts.ClientFormat == "openai-responses" &&
			len(opts.CustomTools) > 0 {
			transform = converter.WithCustomToolRestore(transform, opts.CustomTools)
		}
		// 套一层 namespace 还原。放在最外层，使转换器与透传器（同格式时 IsPassthrough
		// 已被上面的条件排除，这里拿到的是 passthrough{}）都被覆盖。
		transform = converter.WithNamespaceRestore(transform, opts.ToolNamespaces)
		passthroughLines := converter.IsPassthroughTransformer(transform)
		var lineBuf []byte
		handleChunk = func(chunk []byte) (bool, error) {
			for {
				idx := bytes.IndexByte(chunk, '\n')
				if idx < 0 {
					// 无完整行，剩余数据暂存到 lineBuf
					if len(lineBuf)+len(chunk) > maxSSEEventBytes {
						cancel()
						return true, finishStream(newSSEEventTooLargeError(), false, opts, flusher)
					}
					lineBuf = append(lineBuf, chunk...)
					return false, nil
				}
				if len(lineBuf)+idx > maxSSEEventBytes {
					cancel()
					return true, finishStream(newSSEEventTooLargeError(), false, opts, flusher)
				}
				// 用原始行长对齐 observer 的字节边界，不能拿 namespace 改写后的长度比较。
				sourceBytes := len(lineBuf) + idx + 1
				line := string(append(lineBuf, chunk[:idx]...))
				lineBuf = lineBuf[:0]
				chunk = chunk[idx+1:]
				line = strings.TrimRight(line, "\r")
				if line == "" {
					if ra != nil {
						if err := ra.write([]byte("\n"), opts, flusher, activityTimeout); err != nil {
							return true, finishStreamWrite(err, cancel, opts)
						}
					} else if werr := writeAndFlushStream(opts.ClientRes, flusher, []byte("\n"), activityTimeout); werr != nil {
						return true, finishStreamWrite(werr, cancel, opts)
					}
					markStreamWritten(sourceBytes)
					continue
				}
				if passthroughLines {
					// 同格式 transformer 只还原工具名，不生成 SSE 帧；恢复本次
					// 已消费的换行，避免 event/data 粘连或丢失事件间空行。
					line += "\n"
				}
				if stop, err := writeTransformedLine(transform, line, cancel, opts, flusher, activityTimeout, ra); stop {
					capture.reportIfConversionError(transform)
					return true, err
				}
				markStreamWritten(sourceBytes)
				if converter.StreamCompleted(transform) {
					return true, nil
				}
			}
		}
		finish = func(readErr error) error {
			// 流结束：lineBuf 中可能有不以 \n 结尾的最后一行
			if len(lineBuf) > 0 {
				line := strings.TrimRight(string(lineBuf), "\r")
				lineBuf = lineBuf[:0]
				if line != "" {
					if stop, err := writeTransformedLine(transform, line, cancel, opts, flusher, activityTimeout, ra); stop {
						capture.reportIfConversionError(transform)
						return err
					}
					if converter.StreamCompleted(transform) {
						return nil
					}
				}
			}
			return finishTransformedStream(transform, readErr, timedOut.Load(), opts, flusher)
		}
	}

	for {
		if len(pending) > 0 {
			chunk := pending
			pending = nil
			markActivity()
			capture.append(chunk)
			observer.feed(chunk)
			if done, err := handleChunk(chunk); done {
				return err
			}
			if opts.responseCompleted {
				return nil
			}
		}
		if pendingErr != nil {
			readErr := pendingErr
			pendingErr = nil
			return finish(readErr)
		}
		select {
		case <-ctx.Done():
			// 客户端断开或活跃超时：后台读取可能已退出，不能只等它送 err。
			if clientRequestCanceled(opts) {
				opts.Log("客户端断开连接")
				return nil
			}
			return finish(ctx.Err())
		case part, ok := <-chunks:
			if !ok {
				return finish(io.EOF)
			}
			if len(part.data) > 0 {
				markActivity()
				capture.append(part.data)
				observer.feed(part.data)
				if done, err := handleChunk(part.data); done {
					return err
				}
				if opts.responseCompleted {
					return nil
				}
			}
			if part.err != nil {
				return finish(part.err)
			}
		}
	}
}

// rawCapture 是流式转换失败时的原始上游 SSE 旁路缓冲。
//
// hook 为 nil 时所有方法都是空操作且不分配，让排查开关关闭（常态）零成本。
type rawCapture struct {
	hook      StreamConversionErrorFunc
	buf       []byte
	truncated bool
}

func newRawCapture(hook StreamConversionErrorFunc) *rawCapture {
	return &rawCapture{hook: hook}
}

func reportRawStreamCapture(hook StreamConversionErrorFunc, raw []byte, err error) {
	if hook == nil || err == nil {
		return
	}
	capture := newRawCapture(hook)
	capture.append(raw)
	hook(capture.buf, capture.truncated, err)
}

func (c *rawCapture) append(chunk []byte) {
	if c.hook == nil || c.truncated {
		return
	}
	if len(c.buf)+len(chunk) > maxSSEEventBytes {
		// 只取填得下的部分，剩下的丢弃并标记；抓包是旁路，不能反过来打断转发。
		if room := maxSSEEventBytes - len(c.buf); room > 0 {
			c.buf = append(c.buf, chunk[:room]...)
		}
		c.truncated = true
		return
	}
	c.buf = append(c.buf, chunk...)
}

// reportIfConversionError 仅在 transformer 自身报了协议转换错误时回调。
func (c *rawCapture) reportIfConversionError(transform converter.StreamTransformer) {
	if c.hook == nil {
		return
	}
	convErr := converter.StreamError(transform)
	if convErr == nil {
		return
	}
	c.hook(c.buf, c.truncated, convErr)
}

func finishTransformedStream(transform converter.StreamTransformer, err error, timedOut bool, opts *Options, flusher http.Flusher) error {
	if converter.StreamCompleted(transform) {
		return nil
	}
	if clientRequestCanceled(opts) {
		opts.Log("客户端断开连接")
		return nil
	}

	// passthrough（含被 namespaceRestorer 包装的 passthrough）不解析协议事件、
	// 不追踪源协议终态，其正常结束只能靠上游 EOF 判定。此时 EOF 是上游关流的
	// 正常终态而非截断，不应报 unexpected EOF、也不写失败终态给客户端；但真正
	// 的活跃超时仍须按超时处理（timedOut 优先级高于 EOF）。这条路径覆盖 ChatGPT
	// Codex 的 openai-responses 同格式透传：上游 SSE 未带 response.completed 直接
	// 断流会让 transformer.StreamCompleted 恒为 false，误报为提前截断。
	if !timedOut && converter.IsPassthroughTransformer(transform) {
		if err != nil && err != io.EOF && !errors.Is(err, context.Canceled) {
			msg := "上游响应流错误: " + err.Error()
			opts.Log("%s", msg)
			if writeErr := writeStreamFailure(opts.ClientRes, flusher, time.Duration(opts.StreamActivityTimeout)*time.Millisecond, opts.ClientFormat, "upstream_error", msg); writeErr != nil {
				return writeErr
			}
			return err
		}
		opts.Log("上游流式响应结束")
		return nil
	}

	errType := "upstream_error"
	message := "上游流式响应在协议终态前结束"
	resultErr := err
	if timedOut {
		errType = "timeout_error"
		message = fmt.Sprintf("上游流式响应超时 (%d秒无数据)", opts.StreamActivityTimeout/1000)
		resultErr = fmt.Errorf("%w: %s", errStreamActivityTimeout, message)
	} else if err != nil && err != io.EOF {
		message = "上游响应流错误: " + err.Error()
	} else {
		resultErr = fmt.Errorf("%w: %s", io.ErrUnexpectedEOF, message)
	}
	opts.Log("%s", message)
	failure := converter.AbortStream(transform, errType, message)
	if len(failure) == 0 {
		if writeErr := writeStreamFailure(opts.ClientRes, flusher, time.Duration(opts.StreamActivityTimeout)*time.Millisecond, opts.ClientFormat, errType, message); writeErr != nil {
			return writeErr
		}
		return resultErr
	}
	if writeErr := writeAndFlushStream(opts.ClientRes, flusher, []byte(strings.Join(failure, "")), time.Duration(opts.StreamActivityTimeout)*time.Millisecond); writeErr != nil {
		return writeErr
	}
	return resultErr
}

func writeTransformedLine(transform converter.StreamTransformer, line string, cancel context.CancelFunc, opts *Options, flusher http.Flusher, writeTimeout time.Duration, ra *streamRedaction) (bool, error) {
	out := transform.Transform(line)
	if err := converter.StreamError(transform); err != nil {
		cancel()
		var blocked *converter.PromptBlockedError
		if errors.As(err, &blocked) {
			if writeErr := writeStreamFailure(opts.ClientRes, flusher, writeTimeout, opts.ClientFormat, "content_blocked", blocked.Error()); writeErr != nil {
				return true, finishStreamWrite(writeErr, cancel, opts)
			}
			return true, blocked
		}
		opts.Log("上游流式响应转换失败: %s", err.Error())
		failure := converter.StreamFailure(transform)
		if len(failure) == 0 {
			if writeErr := writeStreamFailure(opts.ClientRes, flusher, writeTimeout, opts.ClientFormat, "conversion_error", "上游流式响应转换失败: "+err.Error()); writeErr != nil {
				return true, finishStreamWrite(writeErr, cancel, opts)
			}
			return true, fmt.Errorf("%w: %v", ErrConversion, err)
		}
		if writeErr := writeAndFlushStream(opts.ClientRes, flusher, []byte(strings.Join(failure, "")), writeTimeout); writeErr != nil {
			return true, finishStreamWrite(writeErr, cancel, opts)
		}
		return true, fmt.Errorf("%w: %v", ErrConversion, err)
	}
	for _, event := range out {
		if event == "" {
			continue
		}
		if ra != nil {
			if err := ra.write([]byte(event), opts, flusher, writeTimeout); err != nil {
				return true, finishStreamWrite(err, cancel, opts)
			}
			continue
		}
		if err := writeAndFlushStream(opts.ClientRes, flusher, []byte(event), writeTimeout); err != nil {
			return true, finishStreamWrite(err, cancel, opts)
		}
		// 跨格式路径同样只认内容事件：转换器也会产出不带内容的事件，
		// 判据与透传路径共用，两条路径的首字口径因此一致。
		if containsStreamContent([]byte(event)) {
			markFirstByte(opts)
		}
	}
	return false, nil
}

// finishStream 统一处理流结束：正常 EOF / 活跃超时 / 客户端断开。
func finishStream(err error, timedOut bool, opts *Options, flusher http.Flusher) error {
	if err == nil || err == io.EOF {
		return nil // 正常结束
	}
	if timedOut {
		msg := fmt.Sprintf("上游流式响应超时 (%d秒无数据)", opts.StreamActivityTimeout/1000)
		opts.Log("%s，已主动断开", msg)
		if writeErr := writeStreamFailure(opts.ClientRes, flusher, time.Duration(opts.StreamActivityTimeout)*time.Millisecond, opts.ClientFormat, "timeout_error", msg); writeErr != nil {
			return writeErr
		}
		return fmt.Errorf("%w: %s", errStreamActivityTimeout, msg)
	}
	// context.Canceled：客户端主动断开连接，属正常结束而非异常
	if errors.Is(err, context.Canceled) {
		opts.Log("客户端断开连接")
		return nil
	}
	msg := "上游响应流错误: " + err.Error()
	opts.Log("%s", msg)
	if writeErr := writeStreamFailure(opts.ClientRes, flusher, time.Duration(opts.StreamActivityTimeout)*time.Millisecond, opts.ClientFormat, "upstream_error", msg); writeErr != nil {
		return writeErr
	}
	return err
}

// writeStreamFailure 向已进入 200 的客户端流写入对应协议的失败终态。
func writeStreamFailure(w http.ResponseWriter, f http.Flusher, timeout time.Duration, clientFormat, errType, message string) error {
	var event []byte
	switch clientFormat {
	case "anthropic":
		payload, _ := json.Marshal(map[string]any{
			"type":  "error",
			"error": map[string]any{"type": errType, "message": message},
		})
		event = []byte(fmt.Sprintf("event: error\ndata: %s\n\n", payload))
	case "openai-responses":
		event = responsesStreamFailure(errType, message)
	default:
		payload, _ := json.Marshal(map[string]any{
			"error": map[string]any{"type": errType, "message": message},
		})
		event = []byte(fmt.Sprintf("data: %s\n\n", payload))
	}
	return writeAndFlushStream(w, f, event, timeout)
}

func writeAndFlushStream(w http.ResponseWriter, flusher http.Flusher, payload []byte, timeout time.Duration) error {
	controller := http.NewResponseController(w)
	deadlineSet := false
	if timeout > 0 {
		err := controller.SetWriteDeadline(time.Now().Add(timeout))
		switch {
		case err == nil:
			deadlineSet = true
		case !errors.Is(err, http.ErrNotSupported):
			return err
		}
	}
	if deadlineSet {
		defer func() { _ = controller.SetWriteDeadline(time.Time{}) }()
	}
	if len(payload) > 0 {
		if _, err := w.Write(payload); err != nil {
			return err
		}
	}
	if err := controller.Flush(); err != nil {
		if !errors.Is(err, http.ErrNotSupported) {
			return err
		}
		// 部分自定义 ResponseWriter 未实现 Flusher 时容忍跳过，不再假设 flusher 非 nil。
		if flusher != nil {
			flusher.Flush()
		}
	}
	return nil
}

func finishStreamWrite(err error, cancel context.CancelFunc, opts *Options) error {
	cancel()
	if clientRequestCanceled(opts) {
		opts.Log("客户端断开连接")
		return nil
	}
	return err
}

func clientRequestCanceled(opts *Options) bool {
	return opts.ClientReq != nil && opts.ClientReq.Context().Err() != nil
}

func newSSEEventTooLargeError() error {
	return fmt.Errorf("%w (%d bytes)", errSSEEventTooLarge, maxSSEEventBytes)
}

// responsesStreamFailure 生成 OpenAI Responses 协议的失败终止事件。
func responsesStreamFailure(errType, message string) []byte {
	payload, _ := json.Marshal(map[string]any{
		"type": "response.failed",
		"response": map[string]any{
			"status": "failed",
			"error":  map[string]any{"code": errType, "message": message},
		},
	})
	return []byte(fmt.Sprintf("event: response.failed\ndata: %s\n\n", payload))
}

// handleStreamErrorPayload 将已经读取过一次的上游错误正文回写给客户端。
func handleStreamErrorPayload(ctx context.Context, statusCode int, raw []byte, readErr error, opts *Options) error {
	timeoutMs := opts.StreamActivityTimeout
	if opts.DisableGenerationTimeout {
		timeoutMs = 0
	} else if timeoutMs <= 0 {
		timeoutMs = opts.TimeoutMs
	}
	if clientRequestCanceled(opts) {
		opts.Log("客户端断开连接")
		return nil
	}
	if readErr != nil {
		if errors.Is(readErr, errResponseBodyTooLarge) {
			msg := readErr.Error()
			opts.Log("   错误响应读取失败: %s", msg)
			markResponseStarted(opts)
			if writeErr := writeStreamJSONError(opts, http.StatusBadGateway, "upstream_error", msg, time.Duration(timeoutMs)*time.Millisecond); writeErr != nil {
				return writeErr
			}
			return readErr
		}
		if errors.Is(readErr, context.DeadlineExceeded) {
			msg := fmt.Sprintf("上游错误响应体超时 (%d秒)", timeoutMs/1000)
			opts.Log("%s", msg)
			markResponseStarted(opts)
			if writeErr := writeStreamJSONError(opts, http.StatusGatewayTimeout, "timeout_error", msg, time.Duration(timeoutMs)*time.Millisecond); writeErr != nil {
				return writeErr
			}
			return readErr
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return ctx.Err()
		}
		opts.Log("   错误响应读取失败: %s", readErr.Error())
		markResponseStarted(opts)
		if writeErr := writeStreamJSONError(opts, http.StatusBadGateway, "upstream_error", readErr.Error(), time.Duration(timeoutMs)*time.Millisecond); writeErr != nil {
			return writeErr
		}
		return readErr
	}
	markResponseStarted(opts)
	if opts.DisableGenerationTimeout {
		return writeErrorResponseWithoutTimeout(statusCode, raw, opts.ClientRes, opts.Log)
	}
	return writeErrorResponseWithTimeout(statusCode, raw, opts.ClientRes, opts.Log, time.Duration(timeoutMs)*time.Millisecond)
}

func writeStreamJSONError(opts *Options, status int, errType, message string, timeout time.Duration) error {
	if opts.DisableGenerationTimeout {
		return writeJSONErrorWithoutTimeout(opts.ClientRes, status, errType, message)
	}
	return writeJSONErrorWithTimeout(opts.ClientRes, status, errType, message, timeout)
}

// handleErrorPayload 回写已经读取过的错误正文，确保最终失败时能原样回传。
func handleErrorPayload(ctx context.Context, statusCode int, raw []byte, readErr error, opts *Options) error {
	if readErr != nil {
		opts.Log("   错误响应读取失败: %s", readErr.Error())
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			msg := "上游错误响应体超时"
			markResponseStarted(opts)
			writeJSONError(opts.ClientRes, http.StatusGatewayTimeout, "timeout_error", msg)
			return fmt.Errorf("%w: %s", context.DeadlineExceeded, msg)
		}
		markResponseStarted(opts)
		writeJSONError(opts.ClientRes, http.StatusBadGateway, "upstream_error", readErr.Error())
		return readErr
	}
	markResponseStarted(opts)
	return writeErrorResponse(ctx, statusCode, raw, opts.ClientRes, opts.Log)
}

func writeErrorResponse(ctx context.Context, statusCode int, raw []byte, w http.ResponseWriter, log LogFunc) error {
	if len(raw) > 300 {
		log("   错误响应: %s", raw[:300])
	} else {
		log("   错误响应: %s", raw)
	}
	return writeResponseWithDeadline(ctx, w, statusCode, raw)
}

func writeErrorResponseWithTimeout(statusCode int, raw []byte, w http.ResponseWriter, log LogFunc, timeout time.Duration) error {
	if len(raw) > 300 {
		log("   错误响应: %s", raw[:300])
	} else {
		log("   错误响应: %s", raw)
	}
	return writeResponseAtDeadline(w, statusCode, raw, time.Now().Add(timeout))
}

func writeErrorResponseWithoutTimeout(statusCode int, raw []byte, w http.ResponseWriter, log LogFunc) error {
	if len(raw) > 300 {
		log("   错误响应: %s", raw[:300])
	} else {
		log("   错误响应: %s", raw)
	}
	return writeResponseAtDeadline(w, statusCode, raw, time.Time{})
}

func writeResponseWithDeadline(ctx context.Context, w http.ResponseWriter, statusCode int, payload []byte) error {
	if deadline, ok := ctx.Deadline(); ok {
		return writeResponseAtDeadline(w, statusCode, payload, deadline)
	}
	return writeResponseAtDeadline(w, statusCode, payload, time.Time{})
}

func writeJSONErrorWithTimeout(w http.ResponseWriter, status int, errType, message string, timeout time.Duration) error {
	payload, _ := json.Marshal(map[string]any{
		"error": map[string]any{"type": errType, "message": message},
	})
	return writeResponseAtDeadline(w, status, payload, time.Now().Add(timeout))
}

func writeJSONErrorWithoutTimeout(w http.ResponseWriter, status int, errType, message string) error {
	payload, _ := json.Marshal(map[string]any{
		"error": map[string]any{"type": errType, "message": message},
	})
	return writeResponseAtDeadline(w, status, payload, time.Time{})
}

func writeResponseAtDeadline(w http.ResponseWriter, statusCode int, payload []byte, deadline time.Time) error {
	controller := http.NewResponseController(w)
	deadlineSet := false
	if !deadline.IsZero() {
		err := controller.SetWriteDeadline(deadline)
		switch {
		case err == nil:
			deadlineSet = true
		case !errors.Is(err, http.ErrNotSupported):
			return err
		}
	}
	if deadlineSet {
		defer func() { _ = controller.SetWriteDeadline(time.Time{}) }()
	}
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(statusCode)
	_, err := w.Write(payload)
	return err
}

// readAllLimited 最多读取 limit+1 字节，用额外一字节区分刚好达到上限和超限。
func readAllLimited(r io.Reader, limit int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("%w (%d bytes)", errResponseBodyTooLarge, limit)
	}
	return raw, nil
}

// writeJSONError 代理内部使用 httputil 共享实现。
func writeJSONError(w http.ResponseWriter, status int, errType, msg string) {
	httputil.WriteJSONError(w, status, errType, msg)
}

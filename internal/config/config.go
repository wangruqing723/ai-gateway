// Package config 负责加载、默认化、严格校验和安全保存 Go 网关的 YAML 配置。
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"ai-gateway/internal/balancer"
)

const (
	TimeoutModeGlobal             = "global"
	TimeoutModeClient             = "client"
	LocalRetryModeLimited         = "limited"
	LocalRetryModeUntilDisconnect = "untilDisconnect"

	// APIKeyKeepSentinel 是管理 API 用于表示“保留已有密钥”的精确占位符。
	APIKeyKeepSentinel = "__AI_GATEWAY_KEEP_API_KEY__"
	// BalanceTokenKeepSentinel 表示普通保存时保留已有的独立余额查询令牌。
	BalanceTokenKeepSentinel = "__AI_GATEWAY_KEEP_BALANCE_TOKEN__"
	// ProxyPasswordKeepSentinel 是管理 API 用于表示“保留已有代理密码”的精确占位符。
	ProxyPasswordKeepSentinel = "__AI_GATEWAY_KEEP_PROXY_PASSWORD__"

	maxCacheAgeDays = 3650
	maxCacheRecords = 1_000_000
	maxQueueWaitMs  = 600_000

	// ContextWindowCeiling 是 contextWindow 配置项的上限，用于拦住手误多打几个 0。
	ContextWindowCeiling = 10_000_000
	// DefaultContextSafetyMargin 是 contextSafetyMargin 未配置时的估算误差补偿。
	DefaultContextSafetyMargin = 4096
	TokenEstimatorHeuristic    = "heuristic"
	TokenEstimatorO200K        = "o200k_base"

	EncryptedContentPreserve = "preserve"
	EncryptedContentSmart    = "smart"
	EncryptedContentStrip    = "strip"
	// MaxOutputTokensCeiling 是 maxTokens 配置项的上限。取值只为拦住手误多打几个 0：
	// 真实上限由上游模型决定，网关无从得知，写超了由上游报错更准确。
	MaxOutputTokensCeiling = 1_000_000
	// maxRetryAfterCapMs Retry-After 阈值上限，借 Portkey 的 60 秒。
	maxRetryAfterCapMs = 60_000

	// maxBreakerFailures breaker.consecutiveFailures 上限。
	maxBreakerFailures = 100
	// maxBreakerOpenMs 熔断打开时长上限（10 分钟），超过这个量级不如直接改配置。
	maxBreakerOpenMs = 600_000
	// maxBreakerHalfOpenProbes 半开探测放行数上限。
	maxBreakerHalfOpenProbes = 10

	// 指标统计窗口的默认值与上限（分钟）。
	// 默认 15：低流量下 1 分钟窗口只有个位数样本，P95 会被单次超时主导。
	// 上限 60：桶按秒分配且每桶带 per-provider 直方图，再大对本地网关不划算。
	defaultMetricsWindowMinutes = 15
	maxMetricsWindowMinutes     = 60

	// maxProviderNameRunes provider 名称长度上限，按字符（rune）而非字节计：
	// 名称多为中文，按字节算一个汉字占 3 字节，100 字节只剩 33 个汉字可用。
	// 名称会进日志、响应头 x-ai-gateway-provider 和前端表格，需要有个上限。
	maxProviderNameRunes = 100
	maxProviderKeys      = 100
	maxProviderAccounts  = 100
	maxProviderKeyID     = 32
	maxProviderKeyName   = 64
	maxKeyCooldownMs     = 86_400_000

	defaultKeyAuthCooldownMs      = 300_000
	defaultKeyQuotaCooldownMs     = 60_000
	defaultKeyRateLimitCooldownMs = 30_000

	// maxProviderUserAgentRunes User-Agent 长度上限，按字符（rune）而非字节计：
	// 配置允许使用非 ASCII 的客户端标识，按字节计会不必要地缩短其可用长度。
	maxProviderUserAgentRunes = 256
	// maxProviderProxyRunes 代理 URL 长度上限，按字符（rune）而非字节计。
	maxProviderProxyRunes = 256

	// OneMContextStrip 剥掉客户端模型名尾部的 [1m] 标记后再转发（历史行为）。
	// 空字符串与本值等价，applyDefaults 不物化它，避免写回配置文件。
	OneMContextStrip = "strip"
	// OneMContextPreserve 把客户端原样书写的 [1m] 标记拼回上游 model 名。
	OneMContextPreserve = "preserve"

	// maxExtraHeaderEntries 单个 provider 的 extraHeaders 条目上限。
	maxExtraHeaderEntries = 20
	// maxExtraHeaderValueRunes extraHeaders 单个值的长度上限，按字符（rune）计，
	// 理由同 userAgent：允许非 ASCII 值时按字节计会不必要地缩短可用长度。
	maxExtraHeaderValueRunes = 1024
	// maxExtraHeaderNameRunes extraHeaders 单个头名称的长度上限。
	maxExtraHeaderNameRunes = 128

	// maxExtraBodyEntries 单个 provider 的 extraBody 条目上限。
	maxExtraBodyEntries = 20
	// maxExtraBodyKeyRunes extraBody 单个字段名的长度上限。
	maxExtraBodyKeyRunes = 128
	// maxExtraBodyValueBytes extraBody 单个值序列化后的字节上限，防止把巨大对象
	// 塞进请求体。按 JSON 编码后的字节计，覆盖字符串、数组、嵌套对象。
	maxExtraBodyValueBytes = 8192

	// 默认值集中在此，供 applyDefaults、解析函数与各 accessor 共用一处来源。
	defaultFailoverAttempts      = 2
	defaultMaxRetryAfterMs       = 5000
	defaultLocalRetryIntervalMs  = 1000
	maxLocalRetryIntervalMs      = 60000
	defaultBreakerFailures       = 3
	defaultBreakerOpenMs         = 30_000
	defaultBreakerHalfOpenProbes = 1
)

// DefaultLocalRetryIntervalMs 是 router 合成未配置间隔时使用的默认值。
const DefaultLocalRetryIntervalMs = defaultLocalRetryIntervalMs

var (
	saveMu           sync.Mutex
	createConfigTemp = os.CreateTemp
	renameConfigFile = os.Rename
)

// extraHeaderBlocklist 是 extraHeaders 禁止设置的头（键为小写形式）。
//
// 鉴权（x-api-key / authorization / x-goog-api-key）与正文类型（content-type）由网关按 provider
// format 决定，配置覆盖它们只会把请求改坏；User-Agent 已有专门的 userAgent 字段，
// 两处都能写会让优先级无从判断，故一并挡在这里。
var extraHeaderBlocklist = map[string]struct{}{
	"x-api-key":      {},
	"authorization":  {},
	"content-type":   {},
	"user-agent":     {},
	"x-goog-api-key": {},
}

// ExtraHeaderBlocked 判断该头名是否禁止由 extraHeaders 设置（大小写不敏感）。
// 导出给 proxy 侧在真正写头前做二次拦截：配置校验只在加载时跑，运行时再挡一遍，
// 热重载或未来新增的配置入口漏了校验也不会把鉴权头送出去。
func ExtraHeaderBlocked(name string) bool {
	_, blocked := extraHeaderBlocklist[strings.ToLower(strings.TrimSpace(name))]
	return blocked
}

// extraBodyBlocklist 是 extraBody 禁止覆盖的请求体字段（键为小写形式）。
//
// 这些字段由网关按客户端请求与 provider format 维护：model / messages / input
// 是路由与转换的产物，stream 决定网关走透传还是逐行转换（改了会与 SSE 处理错位），
// max_tokens 系列由 maxTokens / contextWindow 逻辑统一裁决。Gemini 的
// contents 与 generationConfig.maxOutputTokens 同样由网关维护，不能由扩展覆盖。放开任一项都会让
// extraBody 把网关自己的决策改坏，且错误现场跑到上游侧才暴露。
var extraBodyBlocklist = map[string]struct{}{
	"model":                 {},
	"messages":              {},
	"input":                 {},
	"contents":              {},
	"stream":                {},
	"max_tokens":            {},
	"max_output_tokens":     {},
	"max_completion_tokens": {},
}

// ExtraBodyBlocked 判断该请求体字段是否禁止由 extraBody 设置（大小写不敏感）。
// 导出给转发侧在真正合并前做二次拦截，理由同 ExtraHeaderBlocked。
func ExtraBodyBlocked(key string) bool {
	_, blocked := extraBodyBlocklist[strings.ToLower(strings.TrimSpace(key))]
	return blocked
}

// ExtraBodyGenerationConfigBlocked 判断 Gemini generationConfig 子字段是否由网关维护。
func ExtraBodyGenerationConfigBlocked(subKey string) bool {
	return strings.EqualFold(strings.TrimSpace(subKey), "maxOutputTokens")
}

// LocalRetry 是单个候选的本地重试配置。数值项使用指针区分「继承」与「显式关闭」。
type LocalRetry struct {
	// Mode 仅 route/target 可设置；provider 只提供 maxRetries 与 intervalMs 两个继承字段。
	Mode string `yaml:"mode,omitempty" json:"mode,omitempty"`
	// MaxRetries 是同一候选的额外重试次数；nil 表示继承，0 表示本层关闭。
	MaxRetries *int `yaml:"maxRetries,omitempty" json:"maxRetries,omitempty"`
	// IntervalMs 是本地重试前的固定等待时长；nil 时由 router 使用默认值。
	IntervalMs *int `yaml:"intervalMs,omitempty" json:"intervalMs,omitempty"`
}

// ProviderKey 是 Provider 列表模式中的一份 API 密钥。
type ProviderKey struct {
	ID      string `yaml:"id" json:"id"`
	Name    string `yaml:"name,omitempty" json:"name,omitempty"`
	Value   string `yaml:"value" json:"value"`
	Enabled *bool  `yaml:"enabled,omitempty" json:"enabled,omitempty"`
}

// IsEnabled 返回密钥是否启用；未配置时默认启用。
func (k ProviderKey) IsEnabled() bool { return BoolOr(k.Enabled, true) }

// KeyCooldown 保存各类密钥失败的冷却时长，单位为毫秒。
type KeyCooldown struct {
	AuthMs      *int `yaml:"authMs,omitempty" json:"authMs,omitempty"`
	QuotaMs     *int `yaml:"quotaMs,omitempty" json:"quotaMs,omitempty"`
	RateLimitMs *int `yaml:"rateLimitMs,omitempty" json:"rateLimitMs,omitempty"`
}

// Provider 上游 provider 定义
type Provider struct {
	// RuntimeSource 保留请求级协议视图对应的已保存配置，仅用于共享运行资源身份。
	RuntimeSource *Provider        `yaml:"-" json:"-"`
	Balance       *ProviderBalance `yaml:"balance,omitempty" json:"balance,omitempty"`
	ModelCatalog  *ModelCatalog    `yaml:"modelCatalog,omitempty" json:"modelCatalog,omitempty"`
	Name          string           `yaml:"-" json:"name,omitempty"` // 运行时填充（map 的 key）
	BaseURL       string           `yaml:"baseUrl" json:"baseUrl"`  // 上游地址
	APIKey        string           `yaml:"apiKey" json:"apiKey"`    // 密钥，留空则从客户端请求头提取
	APIKeys       []ProviderKey    `yaml:"apiKeys,omitempty" json:"apiKeys,omitempty"`
	KeyCooldown   *KeyCooldown     `yaml:"keyCooldown,omitempty" json:"keyCooldown,omitempty"`
	Format        string           `yaml:"format" json:"format"`                           // anthropic | openai | openai-responses | gemini
	AuthType      string           `yaml:"authType,omitempty" json:"authType,omitempty"`   // 空值使用 API Key；chatgptOAuth 使用 ChatGPT OAuth 账户
	AccountID     string           `yaml:"accountId,omitempty" json:"accountId,omitempty"` // chatgptOAuth 账户管理器中的单个 ID
	AccountIDs    []string         `yaml:"accountIds,omitempty" json:"accountIds,omitempty"`
	UserAgent     string           `yaml:"userAgent,omitempty" json:"userAgent,omitempty"` // 上游请求 UA，留空则转发客户端值；两处 omitempty 见 validate 注释
	Proxy         string           `yaml:"proxy,omitempty" json:"proxy,omitempty"`         // 上游代理，留空继承全局代理；两处 omitempty 理由同 userAgent
	MaxConcurrent int              `yaml:"maxConcurrent" json:"maxConcurrent"`             // 最大并发
	MaxPerSecond  int              `yaml:"maxPerSecond" json:"maxPerSecond"`               // 每秒最多请求数，0 表示不限
	MaxQueueWait  int              `yaml:"maxQueueWait" json:"maxQueueWait,omitempty"`     // 队列最大等待（毫秒）
	// MaxTokens 覆盖转发给该 provider 的输出上限（Anthropic / Chat 的 max_tokens、
	// Responses 的 max_output_tokens），nil 表示不覆盖。
	//
	// 用 *int 而非 int：值类型分不清「写了 0」和「没写」，而 0 必须由 validate 报错，
	// 不能被静默当成未配置。优先级 target > route > provider，见 router.Candidate。
	MaxTokens *int `yaml:"maxTokens,omitempty" json:"maxTokens,omitempty"`
	// ContextWindow 是该 provider 的上下文窗口，nil 表示不启用窗口预算裁决。
	ContextWindow *int `yaml:"contextWindow,omitempty" json:"contextWindow,omitempty"`
	// TokenEstimator 仅在窗口生效时使用；空值继承，最终默认 heuristic。
	TokenEstimator string `yaml:"tokenEstimator,omitempty" json:"tokenEstimator,omitempty"`
	// MaxReasoningEffort 限制发往该 provider 的最高思考强度（minimal / low / medium / high / xhigh），
	// 空值表示不限制。只向下裁剪，不向上提升；优先级 target > provider。
	MaxReasoningEffort string `yaml:"maxReasoningEffort,omitempty" json:"maxReasoningEffort,omitempty"`
	// EncryptedContentPolicy 只对最终 Responses 协议生效；省略时兼容旧布尔开关，默认保留。
	EncryptedContentPolicy string `yaml:"encryptedContentPolicy,omitempty" json:"encryptedContentPolicy,omitempty"`
	StripEncryptedContent  bool   `yaml:"stripEncryptedContent,omitempty" json:"stripEncryptedContent,omitempty"`
	// LocalRetry 按字段级 target > route > provider 合成单候选本地重试策略。
	LocalRetry *LocalRetry `yaml:"localRetry,omitempty" json:"localRetry,omitempty"`
	// Redaction 是发往该 provider 时的脱敏策略绑定，nil 表示继承上层。
	Redaction *RedactionBinding `yaml:"redaction,omitempty" json:"redaction,omitempty"`
	// OneMContext 决定客户端模型名尾部的 [1m] 标记是否随请求转发给该上游。
	//
	// 空值与 OneMContextStrip 等价（剥掉后缀，保持历史行为）；OneMContextPreserve
	// 会把客户端原样书写的标记拼回上游 model 名。两档不能合成一档：Anthropic 官方
	// API 不认字面 [1m] 后缀（带上会 404），而部分第三方中转恰恰靠这个后缀识别
	// 1M 上下文，收不到就报错。故只能按 provider 声明，不存在全局正确的默认值。
	OneMContext string `yaml:"oneMContext,omitempty" json:"oneMContext,omitempty"`
	// ExtraHeaders 是转发给该上游时附加的自定义请求头，nil 表示不附加。
	//
	// 在网关自己设置的头之后写入，可覆盖 anthropic-version / accept 这类协议头，
	// 但鉴权与正文类型头由 extraHeaderBlocklist 挡住，避免配置把鉴权改坏。
	// 三条出网路径（转发、模型列表查询、健康检测）共用，理由同 userAgent：
	// 上游的准入判断不区分请求是谁发起的。
	ExtraHeaders map[string]string `yaml:"extraHeaders,omitempty" json:"extraHeaders,omitempty"`
	// ExtraBody 是转发给该上游时合并进请求体的自定义字段，nil 表示不附加。
	//
	// 用于上游要求的、四种标准格式（anthropic / openai / openai-responses / gemini）都不产出
	// 的私有字段，典型如 Qwen / DashScope 系中转要求的 enable_thinking: true。
	// 在网关构建完请求体（含 maxTokens 覆盖）之后浅合并，配置值最终生效；但
	// model / messages / input / stream / max_tokens 系列由 extraBodyBlocklist 挡住，
	// 避免配置把网关的路由、转换与输出上限决策改坏。值保留 JSON 原始类型
	// （bool / number / string / 对象 / 数组），只对转发路径生效——模型列表查询与
	// 健康检测是无体 GET，不涉及。
	ExtraBody map[string]any `yaml:"extraBody,omitempty" json:"extraBody,omitempty"`
	// Enabled 控制该 provider 是否参与请求转发，nil 表示未配置（等同 true）。
	//
	// false 时该 provider 在候选循环里被剔除，不参与请求转发与 vision 翻译，
	// 但健康检测、模型列表查询等配置期探测不受影响。
	//
	// 用 *bool 而非 bool：值类型的零值 false 会让所有未写该字段的存量配置
	// 在加载后变成「已禁用」，网关一升级就全线停摆。nil 与 false 必须走不同
	// 分支（一个启用、一个禁用），故指针在这里不是为了让 validate 报错，
	// 而是为了让 nil 承载「默认启用」。
	//
	// applyDefaults 有意不物化它（理由同 OneMContext）：物化后每次 PUT 保存
	// 都会给每个 provider 落一行 enabled: true，纯噪音。读取统一走 IsEnabled()。
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
}

// UsesAccountList 报告 Provider 是否使用有序 ChatGPT OAuth 账户列表。
func (p *Provider) UsesAccountList() bool { return p != nil && len(p.AccountIDs) > 0 }

// BoundAccountIDs 返回 OAuth Provider 绑定的账户 ID 副本；非 OAuth Provider 返回 nil。
func (p *Provider) BoundAccountIDs() []string {
	if p == nil || p.AuthType != "chatgptOAuth" {
		return nil
	}
	if len(p.AccountIDs) > 0 {
		return append([]string(nil), p.AccountIDs...)
	}
	if p.AccountID != "" {
		return []string{p.AccountID}
	}
	return nil
}

// HasBoundAccount 判断指定账户是否绑定到该 OAuth Provider。
func (p *Provider) HasBoundAccount(id string) bool {
	for _, bound := range p.BoundAccountIDs() {
		if bound == id {
			return true
		}
	}
	return false
}

// PrimaryAccountID 返回 OAuth Provider 的首个绑定账户 ID，供单账户兼容路径使用。
func (p *Provider) PrimaryAccountID() string {
	if p == nil || p.AuthType != "chatgptOAuth" {
		return ""
	}
	if len(p.AccountIDs) > 0 {
		return p.AccountIDs[0]
	}
	return p.AccountID
}

// UpstreamExtras 是按上游格式追加的请求扩展。headers 和 body 均为可选的浅合并项；
// 具体的受保护字段、长度与编码限制由与 Provider.extraHeaders / extraBody 相同的校验
// 和运行时兜底统一维护。
type UpstreamExtras struct {
	Headers         map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	DisabledHeaders []string          `yaml:"disabledHeaders,omitempty" json:"disabledHeaders,omitempty"`
	Body            map[string]any    `yaml:"body,omitempty" json:"body,omitempty"`
	DisabledBody    []string          `yaml:"disabledBody,omitempty" json:"disabledBody,omitempty"`
}

// ActiveHeaders 返回启用的全局请求头；存量配置没有 disabledHeaders 时原样返回。
func (e *UpstreamExtras) ActiveHeaders() map[string]string {
	if e == nil || len(e.Headers) == 0 {
		return nil
	}
	if len(e.DisabledHeaders) == 0 {
		return e.Headers
	}
	disabled := make(map[string]struct{}, len(e.DisabledHeaders))
	for _, key := range e.DisabledHeaders {
		disabled[strings.ToLower(strings.TrimSpace(key))] = struct{}{}
	}
	active := make(map[string]string, len(e.Headers))
	for key, value := range e.Headers {
		if _, off := disabled[strings.ToLower(strings.TrimSpace(key))]; !off {
			active[key] = value
		}
	}
	return active
}

// ActiveBody 返回启用的全局请求体字段；请求体键区分大小写。
func (e *UpstreamExtras) ActiveBody() map[string]any {
	if e == nil || len(e.Body) == 0 {
		return nil
	}
	if len(e.DisabledBody) == 0 {
		return e.Body
	}
	disabled := make(map[string]struct{}, len(e.DisabledBody))
	for _, key := range e.DisabledBody {
		disabled[strings.TrimSpace(key)] = struct{}{}
	}
	active := make(map[string]any, len(e.Body))
	for key, value := range e.Body {
		if _, off := disabled[strings.TrimSpace(key)]; !off {
			active[key] = value
		}
	}
	return active
}

// GlobalUserAgents 是按实际发往上游的协议格式配置的专用 User-Agent 兜底。
// 通用 headers 仍禁止设置 User-Agent；每种格式都独立遵循 Provider > 全局 > 客户端 > Go 默认值。
type GlobalUserAgents struct {
	Anthropic       string `yaml:"anthropic,omitempty" json:"anthropic,omitempty"`
	OpenAI          string `yaml:"openai,omitempty" json:"openai,omitempty"`
	OpenAIResponses string `yaml:"openai-responses,omitempty" json:"openai-responses,omitempty"`
	Gemini          string `yaml:"gemini,omitempty" json:"gemini,omitempty"`
}

// UnmarshalYAML 同时接收先前开发版本写入的单字符串，并按旧语义迁移到四种格式。
// 新配置使用格式映射；这里显式检查键，保留顶层 KnownFields 的严格校验效果。
func (g *GlobalUserAgents) UnmarshalYAML(node *yaml.Node) error {
	if node == nil || node.Tag == "!!null" {
		return nil
	}
	if node.Kind == yaml.ScalarNode {
		var legacy string
		if err := node.Decode(&legacy); err != nil {
			return fmt.Errorf("globalUserAgent 应为格式映射或字符串: %w", err)
		}
		g.Anthropic, g.OpenAI, g.OpenAIResponses, g.Gemini = legacy, legacy, legacy, legacy
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("globalUserAgent 应为包含 anthropic、openai、openai-responses、gemini 的映射")
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.Kind != yaml.ScalarNode {
			return fmt.Errorf("globalUserAgent 格式名称必须是字符串")
		}
		var target *string
		switch key.Value {
		case "anthropic":
			target = &g.Anthropic
		case "openai":
			target = &g.OpenAI
		case "openai-responses":
			target = &g.OpenAIResponses
		case "gemini":
			target = &g.Gemini
		default:
			return fmt.Errorf("globalUserAgent 包含未知上游格式 %q", key.Value)
		}
		if err := value.Decode(target); err != nil {
			return fmt.Errorf("globalUserAgent.%s 应为字符串: %w", key.Value, err)
		}
	}
	return nil
}

// ForFormat 返回指定上游格式的全局 User-Agent；未知格式返回空值。
func (g *GlobalUserAgents) ForFormat(format string) string {
	if g == nil {
		return ""
	}
	switch format {
	case "anthropic":
		return g.Anthropic
	case "openai":
		return g.OpenAI
	case "openai-responses":
		return g.OpenAIResponses
	case "gemini":
		return g.Gemini
	default:
		return ""
	}
}

func (g *GlobalUserAgents) empty() bool {
	return g == nil || (g.Anthropic == "" && g.OpenAI == "" && g.OpenAIResponses == "" && g.Gemini == "")
}

// GlobalUserAgentEnablement 记录按格式的全局 User-Agent 开关。
// 未配置（nil）等同启用，以保持既有配置加载后的行为。
type GlobalUserAgentEnablement struct {
	Anthropic       *bool `yaml:"anthropic,omitempty" json:"anthropic,omitempty"`
	OpenAI          *bool `yaml:"openai,omitempty" json:"openai,omitempty"`
	OpenAIResponses *bool `yaml:"openai-responses,omitempty" json:"openai-responses,omitempty"`
	Gemini          *bool `yaml:"gemini,omitempty" json:"gemini,omitempty"`
}

// IsEnabled 返回对应格式是否启用；未知格式默认禁用，避免跨格式误用。
func (e *GlobalUserAgentEnablement) IsEnabled(format string) bool {
	if e == nil {
		return true
	}
	var enabled *bool
	switch format {
	case "anthropic":
		enabled = e.Anthropic
	case "openai":
		enabled = e.OpenAI
	case "openai-responses":
		enabled = e.OpenAIResponses
	case "gemini":
		enabled = e.Gemini
	default:
		return false
	}
	return enabled == nil || *enabled
}

func (e *GlobalUserAgentEnablement) normalize() {
	if e == nil {
		return
	}
	if e.Anthropic != nil && *e.Anthropic {
		e.Anthropic = nil
	}
	if e.OpenAI != nil && *e.OpenAI {
		e.OpenAI = nil
	}
	if e.OpenAIResponses != nil && *e.OpenAIResponses {
		e.OpenAIResponses = nil
	}
	if e.Gemini != nil && *e.Gemini {
		e.Gemini = nil
	}
}

func (e *GlobalUserAgentEnablement) empty() bool {
	return e == nil || (e.Anthropic == nil && e.OpenAI == nil && e.OpenAIResponses == nil && e.Gemini == nil)
}

// GlobalUpstreamExtras 是顶层、按实际发往上游的协议格式选择的默认请求扩展。
//
// 它只提供最低优先级的默认值：真正转发时先写这里的 body / headers，再保留既有的
// Provider、Route、Target 顺序与覆盖语义。使用具名字段而非 map，可以让严格 YAML
// 解码拒绝拼错的格式名。
type GlobalUpstreamExtras struct {
	Anthropic       *UpstreamExtras `yaml:"anthropic,omitempty" json:"anthropic,omitempty"`
	OpenAI          *UpstreamExtras `yaml:"openai,omitempty" json:"openai,omitempty"`
	OpenAIResponses *UpstreamExtras `yaml:"openai-responses,omitempty" json:"openai-responses,omitempty"`
	Gemini          *UpstreamExtras `yaml:"gemini,omitempty" json:"gemini,omitempty"`
}

// ForFormat 返回指定上游格式的默认扩展。格式值已由 Provider 校验；未知格式返回 nil，
// 让调用方保持空操作而不是把某个格式的私有字段串到另一个协议。
func (g *GlobalUpstreamExtras) ForFormat(format string) *UpstreamExtras {
	if g == nil {
		return nil
	}
	switch format {
	case "anthropic":
		return g.Anthropic
	case "openai":
		return g.OpenAI
	case "openai-responses":
		return g.OpenAIResponses
	case "gemini":
		return g.Gemini
	default:
		return nil
	}
}

// normalize 删除语义为空的项，使配置 API 的全量保存不会把空对象物化回 YAML。
func (g *GlobalUpstreamExtras) normalize() {
	if g == nil {
		return
	}
	for _, extra := range []*UpstreamExtras{g.Anthropic, g.OpenAI, g.OpenAIResponses, g.Gemini} {
		if extra == nil {
			continue
		}
		if len(extra.Headers) == 0 {
			extra.Headers = nil
		}
		if len(extra.Body) == 0 {
			extra.Body = nil
		}
		if len(extra.DisabledHeaders) == 0 {
			extra.DisabledHeaders = nil
		}
		if len(extra.DisabledBody) == 0 {
			extra.DisabledBody = nil
		}
	}
	if g.Anthropic != nil && g.Anthropic.empty() {
		g.Anthropic = nil
	}
	if g.OpenAI != nil && g.OpenAI.empty() {
		g.OpenAI = nil
	}
	if g.OpenAIResponses != nil && g.OpenAIResponses.empty() {
		g.OpenAIResponses = nil
	}
	if g.Gemini != nil && g.Gemini.empty() {
		g.Gemini = nil
	}
}

func (e *UpstreamExtras) empty() bool {
	return e == nil || (len(e.Headers) == 0 && len(e.DisabledHeaders) == 0 && len(e.Body) == 0 && len(e.DisabledBody) == 0)
}

func (g *GlobalUpstreamExtras) empty() bool {
	return g == nil || (g.Anthropic == nil && g.OpenAI == nil && g.OpenAIResponses == nil && g.Gemini == nil)
}

// GlobalUserAgentForFormat 返回启用状态下对应格式的全局 UA；禁用时返回空值。
func (c *Config) GlobalUserAgentForFormat(format string) string {
	if c == nil || !c.GlobalUserAgentEnabled.IsEnabled(format) {
		return ""
	}
	return c.GlobalUserAgent.ForFormat(format)
}

// Vision 路由上的视觉子配置
type Vision struct {
	Provider string `yaml:"provider" json:"provider"`
	Model    string `yaml:"model" json:"model"`
}

// Target 是路由的一个候选上游目标（provider + 该 provider 上的模型名）。
// 候选必须整对出现：不同上游的模型名不通用（如 mimo-v2.5-pro 与 deepseek-chat）。
type Target struct {
	Provider string `yaml:"provider" json:"provider"`
	Model    string `yaml:"model" json:"model"`
	// Enabled 仅控制当前路由中的候选，省略时默认启用。
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// Format 覆盖提供商默认上游协议；空值继承，且不参与候选身份去重。
	Format string `yaml:"format,omitempty" json:"format,omitempty"`
	// 跨协议时分别保留提供商的请求头（含 UA）与请求体扩展；同协议始终继承。
	InheritProviderHeaders bool `yaml:"inheritProviderHeaders,omitempty" json:"inheritProviderHeaders,omitempty"`
	InheritProviderBody    bool `yaml:"inheritProviderBody,omitempty" json:"inheritProviderBody,omitempty"`
	// DisableStream 为 true 时该候选强制向上游发起非流式请求；客户端请求流式时由网关合成 SSE 回写。
	DisableStream bool `yaml:"disableStream,omitempty" json:"disableStream,omitempty"`
	// MergeToolAdditions 为 true 时，在 Anthropic 同格式透传前把消息中的 tool_addition 块
	// 合并激活到顶层 tools（清除被引用工具的 defer_loading，若为内联定义则去重追加）并移除对应块；
	// 仅允许有效上游协议为 anthropic 的候选启用。
	MergeToolAdditions bool `yaml:"mergeToolAdditions,omitempty" json:"mergeToolAdditions,omitempty"`
	// TimeoutMode 覆盖 route.timeoutMode；省略时继承。
	TimeoutMode string `yaml:"timeoutMode,omitempty" json:"timeoutMode,omitempty"`
	// MaxTokens 覆盖该目标的输出上限，nil 表示不覆盖。优先级 target > route > provider。
	MaxTokens *int `yaml:"maxTokens,omitempty" json:"maxTokens,omitempty"`
	// ContextWindow 覆盖该目标的上下文窗口，nil 表示不覆盖。优先级 target > route > provider。
	ContextWindow *int `yaml:"contextWindow,omitempty" json:"contextWindow,omitempty"`
	// TokenEstimator 仅在窗口生效时使用；空值继承，最终默认 heuristic。
	TokenEstimator string `yaml:"tokenEstimator,omitempty" json:"tokenEstimator,omitempty"`
	// MaxReasoningEffort 覆盖该目标允许发往上游的最高思考强度（minimal / low / medium / high / xhigh），
	// 空值继承 provider；只向下裁剪，优先级 target > provider。
	MaxReasoningEffort string `yaml:"maxReasoningEffort,omitempty" json:"maxReasoningEffort,omitempty"`
	// 省略策略与旧开关时继承 Provider；旧开关的显式 false 仍表示保留。
	EncryptedContentPolicy string `yaml:"encryptedContentPolicy,omitempty" json:"encryptedContentPolicy,omitempty"`
	StripEncryptedContent  *bool  `yaml:"stripEncryptedContent,omitempty" json:"stripEncryptedContent,omitempty"`
	// LocalRetry 按字段级 target > route > provider 覆盖本地重试策略。
	LocalRetry *LocalRetry `yaml:"localRetry,omitempty" json:"localRetry,omitempty"`
	// Redaction 覆盖该目标的脱敏策略绑定，nil 表示继承 route / provider。
	Redaction *RedactionBinding `yaml:"redaction,omitempty" json:"redaction,omitempty"`
	// ExtraBody 覆盖该目标转发时合并进请求体的自定义字段，nil 表示不覆盖。
	//
	// 与 maxTokens 的「整值覆盖」不同，extraBody 是按键叠加：最终请求体先合 provider
	// 的 extraBody、再合 route、最后合 target，同名键后者胜出（target > route > provider）。
	// 选按键叠加而非整值替换：extraBody 是一袋互相独立的私有字段，整值替换会逼用户
	// 在 target 层把 provider 已声明的字段全部重抄一遍。黑名单同 provider 级。
	ExtraBody map[string]any `yaml:"extraBody,omitempty" json:"extraBody,omitempty"`
}

// IsEnabled 返回候选是否参与转发。停用时仍保留配置和候选下标。
func (t Target) IsEnabled() bool { return BoolOr(t.Enabled, true) }

// Route 路由规则，按顺序匹配，首条启用且命中的规则生效；停用规则会跳过。
//
// 目标有两种写法，互斥：
//   - 单目标（存量写法）：provider + model
//   - 多目标：targets 列表，按所选策略参与分配；按序策略使用配置顺序
type Route struct {
	// Enabled 控制该规则是否参与匹配。nil 表示启用，便于兼容既有配置。
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// yaml tag 一律带 omitempty：落盘走 yaml.Marshal，缺了它每次保存都会给单目标路由
	// 塞进 targets: []，给多目标路由塞进 provider: ""，把两种互斥写法混在同一条路由上。
	Match    string   `yaml:"match" json:"match"`
	Provider string   `yaml:"provider,omitempty" json:"provider,omitempty"`
	Model    string   `yaml:"model,omitempty" json:"model,omitempty"`
	Targets  []Target `yaml:"targets,omitempty" json:"targets,omitempty"`
	Vision   *Vision  `yaml:"vision,omitempty" json:"vision,omitempty"`
	// TimeoutMode 控制生成超时；省略时继承全局 global 模式。
	TimeoutMode string `yaml:"timeoutMode,omitempty" json:"timeoutMode,omitempty"`
	// Strategy 候选选择策略：failover | round-robin | least-queue，空等同 failover。
	//
	// 只做路由级，不设全局默认：全局默认会让「这条路由到底用哪个策略」需要看两处，
	// 而路由数量本来不多。
	//
	// 与 failover.enabled 正交：策略决定「先试谁」，failover 决定「失败了还能试谁」。
	// failover 关闭 + round-robin 是合法组合，表示纯分流、不转移。
	Strategy string `yaml:"strategy,omitempty" json:"strategy,omitempty"`
	// MaxTokens 覆盖该路由转发的输出上限，nil 表示不覆盖。优先级 target > route > provider。
	MaxTokens *int `yaml:"maxTokens,omitempty" json:"maxTokens,omitempty"`
	// ContextWindow 覆盖该路由的上下文窗口，nil 表示不覆盖。优先级 target > route > provider。
	ContextWindow *int `yaml:"contextWindow,omitempty" json:"contextWindow,omitempty"`
	// TokenEstimator 仅在窗口生效时使用；空值继承，最终默认 heuristic。
	TokenEstimator string `yaml:"tokenEstimator,omitempty" json:"tokenEstimator,omitempty"`
	// LocalRetry 按字段级 target > route > provider 覆盖本地重试策略。
	LocalRetry *LocalRetry `yaml:"localRetry,omitempty" json:"localRetry,omitempty"`
	// Redaction 覆盖该路由的脱敏策略绑定，nil 表示继承 provider。
	Redaction *RedactionBinding `yaml:"redaction,omitempty" json:"redaction,omitempty"`
	// ExtraBody 覆盖该路由转发时合并进请求体的自定义字段，nil 表示不覆盖。
	// 按键叠加，优先级 target > route > provider，语义见 Target.ExtraBody。
	ExtraBody map[string]any `yaml:"extraBody,omitempty" json:"extraBody,omitempty"`
	// QuotaAware 在既有策略之后按 ChatGPT OAuth 账户的内存用量快照稳定分层：
	// 正常与未知在前，偏低其次，已耗尽最后；层内保持原策略顺序，不丢候选、不发网络请求。
	// 只对多候选路由有效，默认 false。
	QuotaAware bool `yaml:"quotaAware,omitempty" json:"quotaAware,omitempty"`
}

// IsEnabled 返回路由是否参与匹配。未配置时默认启用，false 时跳过该规则继续向下匹配。
func (r *Route) IsEnabled() bool {
	return r != nil && BoolOr(r.Enabled, true)
}

// TargetList 返回统一形态的候选列表。
// 不做 applyDefaults 归一化：/api/config 的 PUT 会把结构写回磁盘，
// 归一化会把用户的单目标写法擅自重写成 targets 形态。
func (r *Route) TargetList() []Target {
	if len(r.Targets) > 0 {
		out := make([]Target, len(r.Targets))
		copy(out, r.Targets)
		return out
	}
	return []Target{{Provider: r.Provider, Model: r.Model}}
}

// Failover 故障转移配置。默认关闭，保持「不重试」的既有语义。
//
// OnXxx 一律用 *bool、数值项一律用 *int：nil 表示用户未设置，由 applyDefaults 填默认值。
// 若用值类型，零值与「用户显式写 0 / false」不可区分，applyDefaults 里的
// `if x == 0 { x = 默认值 }` 会静默改掉用户写的 0 —— 对 maxRetryAfterMs 这种
// 「0 是合法且有含义的取值」尤其致命，而对不接受 0 的项则会让 validate 里
// 对应的下界检查变成永不触发的死代码，用户手误写 0 得不到任何提示。
type Failover struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// MaxAttempts 含首次尝试的总次数上限，须 >= 1，不设上限，默认 2。
	MaxAttempts *int `yaml:"maxAttempts,omitempty" json:"maxAttempts,omitempty"`
	// OnTransportError 连接失败 / DNS / TLS 错误时转移。默认 true。
	OnTransportError *bool `yaml:"onTransportError" json:"onTransportError,omitempty"`
	// OnServerError 上游 5xx 时转移。默认 true。
	OnServerError *bool `yaml:"onServerError" json:"onServerError,omitempty"`
	// OnClientError 上游 4xx（不含单独配置的 429、401、403）时转移。默认 true。
	OnClientError *bool `yaml:"onClientError" json:"onClientError,omitempty"`
	// LocalRetryOnClientError 允许普通 4xx 在同一候选内有限次重试，默认 false；不影响换密钥。
	LocalRetryOnClientError *bool `yaml:"localRetryOnClientError" json:"localRetryOnClientError,omitempty"`
	// OnRateLimit 上游 429 时转移。候选为不同厂商/账号时有效。默认 true。
	OnRateLimit *bool `yaml:"onRateLimit" json:"onRateLimit,omitempty"`
	// OnQueueTimeout 本地队列等待超时时转移。默认 true。
	OnQueueTimeout *bool `yaml:"onQueueTimeout" json:"onQueueTimeout,omitempty"`
	// OnStreamHeaderTimeout 流式等响应头超时时转移。默认 true。
	// 该阶段客户端尚未收到任何字节，转移边界干净。
	OnStreamHeaderTimeout *bool `yaml:"onStreamHeaderTimeout" json:"onStreamHeaderTimeout,omitempty"`
	// OnRequestTimeout 非流式整体超时时转移。默认 false。
	//
	// 单独一个开关而不是并入 OnTransportError：整体超时意味着已经等满了一整个
	// timeout 预算，转移会让总耗时接近翻倍（timeout × 候选数）。但把它和真正的
	// 连接失败绑在一起也不对 —— 那类错误几乎不耗时，是 failover 最该覆盖的场景，
	// 用户不该为了关掉超时转移而连带关掉它。
	//
	// 流式活跃超时仍不可配置转移：那时字节已经写给客户端，重发会污染流。
	OnRequestTimeout *bool `yaml:"onRequestTimeout" json:"onRequestTimeout,omitempty"`
	// OnAuthError 401 / 403 时转移。默认 true，可单独关闭。
	OnAuthError *bool `yaml:"onAuthError" json:"onAuthError,omitempty"`
	// MaxRetryAfterMs 上游 429 携带 Retry-After 且超过该值时，该候选不消耗尝试额度。
	//
	// 语义与熔断跳过一致：上游明确告知「我这段时间不可用」，那这次失败就不该
	// 占掉 maxAttempts 里的一格，否则一个自曝限流的上游会挤掉本来还能试的健康候选。
	// 默认 5000。显式写 0 表示不设上限（所有 429 照常消耗额度），
	// 因此这里必须用 *int：值类型分不清「写了 0」和「没写」。
	MaxRetryAfterMs *int `yaml:"maxRetryAfterMs,omitempty" json:"maxRetryAfterMs,omitempty"`
}

// BoolOr 读取 *bool，nil 时返回 def。
func BoolOr(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

// IsEnabled 该 provider 是否参与请求转发。nil 表示未配置，默认启用。
//
// 读取一律走本 accessor，不要直接解 Enabled 指针：applyDefaults 有意不物化该字段
// （理由同 OneMContext），nil 是长期存在的合法终态，默认值只留这一处来源。
func (p *Provider) IsEnabled() bool {
	if p == nil {
		return false
	}
	return BoolOr(p.Enabled, true)
}

// UsesKeyList 表示 Provider 使用非空 apiKeys 列表模式。
func (p *Provider) UsesKeyList() bool { return p != nil && len(p.APIKeys) > 0 }

// KeyCooldownFor 返回指定类别的冷却时长（毫秒），未配置时使用默认值。
func (p *Provider) KeyCooldownFor(class string) int {
	var configured *int
	defaultMs := 0
	if p != nil && p.KeyCooldown != nil {
		switch class {
		case "auth":
			configured = p.KeyCooldown.AuthMs
		case "quota":
			configured = p.KeyCooldown.QuotaMs
		case "rateLimit":
			configured = p.KeyCooldown.RateLimitMs
		}
	}
	switch class {
	case "auth":
		defaultMs = defaultKeyAuthCooldownMs
	case "quota":
		defaultMs = defaultKeyQuotaCooldownMs
	case "rateLimit":
		defaultMs = defaultKeyRateLimitCooldownMs
	default:
		return 0
	}
	return IntOr(configured, defaultMs)
}

func boolPtr(v bool) *bool { return &v }

// IntOr 读取 *int，nil 时返回 def。
func IntOr(p *int, def int) int {
	if p == nil {
		return def
	}
	return *p
}

func intPtr(v int) *int { return &v }

// TransferOnTransportError 传输错误是否转移。
func (f *Failover) TransferOnTransportError() bool { return BoolOr(f.OnTransportError, true) }

// TransferOnServerError 上游 5xx 是否转移。
func (f *Failover) TransferOnServerError() bool { return BoolOr(f.OnServerError, true) }

// TransferOnRateLimit 上游 429 是否转移。
func (f *Failover) TransferOnRateLimit() bool { return BoolOr(f.OnRateLimit, true) }

// TransferOnQueueTimeout 队列等待超时是否转移。
func (f *Failover) TransferOnQueueTimeout() bool { return BoolOr(f.OnQueueTimeout, true) }

// TransferOnStreamHeaderTimeout 流式响应头超时是否转移。
func (f *Failover) TransferOnStreamHeaderTimeout() bool {
	return BoolOr(f.OnStreamHeaderTimeout, true)
}

// TransferOnRequestTimeout 非流式整体超时是否转移。默认 false：会让总耗时接近翻倍。
func (f *Failover) TransferOnRequestTimeout() bool { return BoolOr(f.OnRequestTimeout, false) }

// TransferOnClientError 普通上游 4xx 是否转移。
func (f *Failover) TransferOnClientError() bool { return BoolOr(f.OnClientError, true) }

// RetryLocallyOnClientError 普通 4xx 是否允许有限次本地重试；默认关闭，408 / 429 另行判定。
func (f *Failover) RetryLocallyOnClientError() bool {
	return BoolOr(f.LocalRetryOnClientError, false)
}

// TransferOnAuthError 401 / 403 是否转移。
func (f *Failover) TransferOnAuthError() bool { return BoolOr(f.OnAuthError, true) }

// AttemptLimit 含首次尝试的总次数上限。
func (f *Failover) AttemptLimit() int { return IntOr(f.MaxAttempts, defaultFailoverAttempts) }

// RetryAfterCapMs 429 的 Retry-After 上限（毫秒），0 表示不设上限。
func (f *Failover) RetryAfterCapMs() int {
	return IntOr(f.MaxRetryAfterMs, defaultMaxRetryAfterMs)
}

// Breaker 熔断配置。全局一份，不做 per-provider 覆盖。
//
// 计入失败：传输错误、5xx、超时。
// 不计入：所有 4xx（是否尝试其他候选由 failover 单独控制）、本地队列超时。
// 数值项与 Failover 同理用 *int：这三项都不接受 0，值类型会让 validate 的下界检查
// 变成死代码 —— 用户手误写 0 被 applyDefaults 静默改成默认值，永远看不到报错。
type Breaker struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// ConsecutiveFailures 连续失败达该值即打开熔断，默认 3。
	// 用连续失败而非错误率：错误率需要最小样本数，否则首次失败就触发（LiteLLM #17418）。
	ConsecutiveFailures *int `yaml:"consecutiveFailures,omitempty" json:"consecutiveFailures,omitempty"`
	// OpenMs 熔断打开后的冷却时长（毫秒），默认 30000。冷却结束转半开。
	OpenMs *int `yaml:"openMs,omitempty" json:"openMs,omitempty"`
	// HalfOpenProbes 半开状态放行的探测请求数，默认 1。
	// 探针用下一个真实入站请求，不用 /v1/models：那个端点通不代表聊天端点可用。
	HalfOpenProbes *int `yaml:"halfOpenProbes,omitempty" json:"halfOpenProbes,omitempty"`
}

// FailureThreshold 连续失败开路阈值。
func (b *Breaker) FailureThreshold() int {
	return IntOr(b.ConsecutiveFailures, defaultBreakerFailures)
}

// CooldownMs 开路后的冷却时长（毫秒）。
func (b *Breaker) CooldownMs() int { return IntOr(b.OpenMs, defaultBreakerOpenMs) }

// ProbeLimit 半开状态放行的探测请求数。
func (b *Breaker) ProbeLimit() int {
	return IntOr(b.HalfOpenProbes, defaultBreakerHalfOpenProbes)
}

// Cache 缓存配置
type Cache struct {
	MaxAgeDays int `yaml:"maxAgeDays" json:"maxAgeDays"`
	MaxRecords int `yaml:"maxRecords" json:"maxRecords"`
}

// Metrics 观测指标配置。
type Metrics struct {
	// WindowMinutes 顶部指标（请求数、成功率、P95）的统计窗口分钟数。
	// 低流量下窗口太短会让分位数变成噪声，默认 15 分钟。
	WindowMinutes int `yaml:"windowMinutes" json:"windowMinutes"`
}

// ChatGPTAccountLimits 是 ChatGPT OAuth 账户级共享约束。每个账户各建一个共享桶，
// 同一账户绑定的全部 Provider 共用；未配置时完全不启用，请求路径与旧版本一致。
// 直通模式跳过本地排队，因此并发与速率不生效；共享冷却仍然生效。
type ChatGPTAccountLimits struct {
	// MaxConcurrent 账户级最大并发。nil 表示不限制；显式值 1-100，写 0 报错。
	MaxConcurrent *int `yaml:"maxConcurrent,omitempty" json:"maxConcurrent,omitempty"`
	// MaxPerSecond 账户级每秒最多准入请求数，0 表示不限制，与 Provider 同名字段口径一致。
	MaxPerSecond int `yaml:"maxPerSecond,omitempty" json:"maxPerSecond,omitempty"`
	// SharedCooldown 保留用于兼容旧配置解析；运行时所有 ChatGPT OAuth 账户均常开共享冷却，
	// 此字段不再关闭冷却。
	SharedCooldown bool `yaml:"sharedCooldown,omitempty" json:"sharedCooldown,omitempty"`
}

// ConcurrencyLimit 返回账户级并发上限，0 表示不限制。
func (l ChatGPTAccountLimits) ConcurrencyLimit() int { return IntOr(l.MaxConcurrent, 0) }

// Enabled 判断是否需要账户级联合准入。
func (l ChatGPTAccountLimits) Enabled() bool { return l.ConcurrencyLimit() > 0 || l.MaxPerSecond > 0 }

// ChatGPTBackground 后台令牌预刷新与用量刷新，默认全部关闭。
// 只对活跃账户生效：本进程在 ActiveWindow 分钟内为它发起过真实上游调用（不含诊断），
// 且未暂停、不需重新授权、有 refresh token。
type ChatGPTBackground struct {
	// TokenRefresh 对活跃账户在访问令牌到期前预刷新。
	TokenRefresh bool `yaml:"tokenRefresh,omitempty" json:"tokenRefresh,omitempty"`
	// UsageRefresh 对活跃账户按 UsageInterval 周期刷新用量。
	UsageRefresh bool `yaml:"usageRefresh,omitempty" json:"usageRefresh,omitempty"`
	// UsageIntervalMinutes 用量刷新周期（分钟）。nil 表示默认 30；显式值 30-1440，写 0 报错。
	UsageIntervalMinutes *int `yaml:"usageIntervalMinutes,omitempty" json:"usageIntervalMinutes,omitempty"`
	// ActiveWindowMinutes 活跃账户判定窗口（分钟）。nil 表示默认 60；显式值 5-1440，写 0 报错。
	ActiveWindowMinutes *int `yaml:"activeWindowMinutes,omitempty" json:"activeWindowMinutes,omitempty"`
}

// 后台刷新周期的默认值与上下界（分钟），默认值只在这里定义。
const (
	defaultChatGPTUsageIntervalMinutes = 30
	minChatGPTUsageIntervalMinutes     = 30
	maxChatGPTUsageIntervalMinutes     = 1440
	defaultChatGPTActiveWindowMinutes  = 60
	minChatGPTActiveWindowMinutes      = 5
	maxChatGPTActiveWindowMinutes      = 1440
)

// Enabled 判断是否开启了任一后台功能。
func (b ChatGPTBackground) Enabled() bool { return b.TokenRefresh || b.UsageRefresh }

// UsageInterval 返回用量刷新周期（分钟），未配置时为 30。
func (b ChatGPTBackground) UsageInterval() int {
	return IntOr(b.UsageIntervalMinutes, defaultChatGPTUsageIntervalMinutes)
}

// ActiveWindow 返回活跃账户判定窗口（分钟），未配置时为 60。
func (b ChatGPTBackground) ActiveWindow() int {
	return IntOr(b.ActiveWindowMinutes, defaultChatGPTActiveWindowMinutes)
}

// ProviderHealthConfig 配置 Provider 健康检测的后台周期。
// 0 表示关闭周期检测，手动检测接口仍然可用。
type ProviderHealthConfig struct {
	CheckIntervalSeconds int `yaml:"checkIntervalSeconds" json:"checkIntervalSeconds"`
}

// Config 顶层配置
type Config struct {
	Port                  int                  `yaml:"port" json:"port"`
	Host                  string               `yaml:"host" json:"host"`
	Timeout               int                  `yaml:"timeout" json:"timeout"`                             // 请求超时（毫秒）
	StreamActivityTimeout int                  `yaml:"streamActivityTimeout" json:"streamActivityTimeout"` // 流式活跃超时（毫秒）
	Cache                 Cache                `yaml:"cache" json:"cache"`
	Metrics               Metrics              `yaml:"metrics" json:"metrics"`
	Providers             map[string]*Provider `yaml:"providers" json:"providers"`
	Routes                []Route              `yaml:"routes" json:"routes"`
	Failover              Failover             `yaml:"failover" json:"failover"`
	Breaker               Breaker              `yaml:"breaker" json:"breaker"`
	ProviderHealth        ProviderHealthConfig `yaml:"providerHealth" json:"providerHealth"`
	// ChatGPTAccountLimits 账户级共享约束，见 ChatGPTAccountLimits。
	ChatGPTAccountLimits ChatGPTAccountLimits `yaml:"chatgptAccountLimits,omitempty" json:"chatgptAccountLimits"`
	// ChatGPTBackground 后台令牌预刷新与用量刷新，见 ChatGPTBackground。
	ChatGPTBackground ChatGPTBackground `yaml:"chatgptBackground,omitempty" json:"chatgptBackground"`
	// Redaction 是请求敏感信息脱敏配置；零值时整段不写入 YAML。
	Redaction RedactionConfig `yaml:"redaction,omitempty" json:"redaction"`
	// ContextSafetyMargin 是估算输入 token 时预留的安全余量，nil 时使用默认值。
	ContextSafetyMargin *int `yaml:"contextSafetyMargin,omitempty" json:"contextSafetyMargin,omitempty"`
	// GlobalUserAgent 是按目标 Provider.Format 选择的专用 UA 兜底。Provider.userAgent
	// 更高优先级；两者都未配置时，正常转发仍保留客户端 UA，最后才交给 Go 默认 UA。
	GlobalUserAgent *GlobalUserAgents `yaml:"globalUserAgent,omitempty" json:"globalUserAgent,omitempty"`
	// GlobalUserAgentEnabled 按格式启用/禁用专用全局 UA；缺省为启用。
	GlobalUserAgentEnabled *GlobalUserAgentEnablement `yaml:"globalUserAgentEnabled,omitempty" json:"globalUserAgentEnabled,omitempty"`
	// GlobalUpstreamExtras 按实际的目标 Provider.Format 选择请求头和请求体默认值。
	// nil 与空对象都表示不追加，且绝不改变既有 Provider → Route → Target 的局部顺序。
	GlobalUpstreamExtras *GlobalUpstreamExtras `yaml:"globalUpstreamExtras,omitempty" json:"globalUpstreamExtras,omitempty"`
	Path                 string                `yaml:"-" json:"path,omitempty"`

	// ── 直通模式（direct mode）──────────────────────────────
	// 开启后请求不进队列：跳过并发控制、限速与排队等待，直接转发到上游。
	// 限流交给上游自己用 429 处理（网关原样透传，不重试）。仅保留超时保护。
	// 默认 false，保持原有队列行为；Node 版不识别这些字段会自动忽略，互不影响。
	DirectMode                bool `yaml:"directMode" json:"directMode"`                               // 直通开关
	DirectTimeoutNoStream     int  `yaml:"directTimeoutNoStream" json:"directTimeoutNoStream"`         // 非流式整体超时（毫秒），默认 60000
	DirectTimeoutStreamHeader int  `yaml:"directTimeoutStreamHeader" json:"directTimeoutStreamHeader"` // 流式等响应头超时（毫秒），默认 60000
	DirectTimeoutStreamActive int  `yaml:"directTimeoutStreamActive" json:"directTimeoutStreamActive"` // 流式活跃超时（毫秒，中途无数据即断），默认 120000
}

// Load 读取并校验配置，查找顺序对齐 Node 版（优先项目目录，其次 ~/.config）。
func Load() (*Config, error) {
	path := findConfigPath()
	if path == "" {
		return nil, fmt.Errorf("未找到配置文件，请将 config.example.yaml 复制为 config.yaml")
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取配置失败 (%s): %w", path, err)
	}

	c, err := DecodeAndValidate(raw)
	if err != nil {
		return nil, fmt.Errorf("配置解析失败 (%s): %w", path, err)
	}
	c.Path = path
	return c, nil
}

// findConfigPath 优先用项目目录下的 config.yaml，其次 ~/.config/ai-gateway/config.yaml
func findConfigPath() string {
	candidates := []string{"config.yaml"}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, ".config", "ai-gateway", "config.yaml"))
	}
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// applyDefaults 填充默认值并回写 provider 名称
func applyDefaults(c *Config) {
	if c.GlobalUserAgent != nil {
		if c.GlobalUserAgent.empty() {
			c.GlobalUserAgent = nil
		}
	}
	if c.GlobalUserAgentEnabled != nil {
		c.GlobalUserAgentEnabled.normalize()
		if c.GlobalUserAgentEnabled.empty() {
			c.GlobalUserAgentEnabled = nil
		}
	}
	if c.GlobalUpstreamExtras != nil {
		c.GlobalUpstreamExtras.normalize()
		if c.GlobalUpstreamExtras.empty() {
			c.GlobalUpstreamExtras = nil
		}
	}
	if c.Port == 0 {
		c.Port = 7789
	}
	if c.Host == "" {
		c.Host = "127.0.0.1"
	}
	if c.Timeout == 0 {
		c.Timeout = 120000
	}
	if c.StreamActivityTimeout == 0 {
		c.StreamActivityTimeout = 60000
	}
	// 直通模式超时默认值（仅 directMode 开启时实际生效）
	if c.DirectTimeoutNoStream == 0 {
		c.DirectTimeoutNoStream = 60000
	}
	if c.DirectTimeoutStreamHeader == 0 {
		c.DirectTimeoutStreamHeader = 60000
	}
	if c.DirectTimeoutStreamActive == 0 {
		c.DirectTimeoutStreamActive = 120000
	}
	if c.Cache.MaxAgeDays == 0 {
		c.Cache.MaxAgeDays = 7
	}
	if c.Cache.MaxRecords == 0 {
		c.Cache.MaxRecords = 1000
	}
	// 与 Cache 同样用「0 视为未写」：窗口不接受 0（0 分钟窗口没有意义），
	// 所以这里不需要 Failover/Breaker 那套 *int 区分「写了 0」和「没写」。
	if c.Metrics.WindowMinutes == 0 {
		c.Metrics.WindowMinutes = defaultMetricsWindowMinutes
	}
	if c.ContextSafetyMargin == nil {
		c.ContextSafetyMargin = intPtr(DefaultContextSafetyMargin)
	}
	for name, p := range c.Providers {
		if p == nil {
			continue
		}
		p.Name = name
		if p.MaxConcurrent == 0 {
			p.MaxConcurrent = 5
		}
		if p.MaxQueueWait == 0 {
			p.MaxQueueWait = 30000
		}
		// Enabled 有意不物化：nil 与 true 同义，填上会让每次 PUT 保存都给
		// 所有 provider 落一行 enabled: true。历史推理密文策略同样不物化，以免覆盖旧开关。
	}
	applyFailoverDefaults(&c.Failover)
	applyBreakerDefaults(&c.Breaker)
	applyRedactionDefaults(&c.Redaction)
}

// SafetyMargin 返回上下文预算的安全余量；未配置时使用默认值。
func (c *Config) SafetyMargin() int {
	if c == nil || c.ContextSafetyMargin == nil {
		return DefaultContextSafetyMargin
	}
	return *c.ContextSafetyMargin
}

// applyFailoverDefaults 只在字段未设置时填默认值。
// 全部字段都是指针，nil 才填；用户显式写的 false / 0 必须原样保留，
// 交给 validate 判合法性（maxAttempts: 0 应当报错，maxRetryAfterMs: 0 是合法的「不设上限」）。
func applyFailoverDefaults(f *Failover) {
	if f.MaxAttempts == nil {
		f.MaxAttempts = intPtr(defaultFailoverAttempts)
	}
	if f.MaxRetryAfterMs == nil {
		f.MaxRetryAfterMs = intPtr(defaultMaxRetryAfterMs)
	}
	if f.OnRequestTimeout == nil {
		f.OnRequestTimeout = boolPtr(false)
	}
	if f.OnTransportError == nil {
		f.OnTransportError = boolPtr(true)
	}
	if f.OnServerError == nil {
		f.OnServerError = boolPtr(true)
	}
	if f.OnClientError == nil {
		f.OnClientError = boolPtr(true)
	}
	if f.LocalRetryOnClientError == nil {
		f.LocalRetryOnClientError = boolPtr(false)
	}
	if f.OnRateLimit == nil {
		f.OnRateLimit = boolPtr(true)
	}
	if f.OnQueueTimeout == nil {
		f.OnQueueTimeout = boolPtr(true)
	}
	if f.OnStreamHeaderTimeout == nil {
		f.OnStreamHeaderTimeout = boolPtr(true)
	}
	if f.OnAuthError == nil {
		f.OnAuthError = boolPtr(true)
	}
}

// applyBreakerDefaults 只在字段未设置时填默认值。
// 同样 nil 才填：这三项都不接受 0，用户写了 0 要能从 validate 拿到报错。
func applyBreakerDefaults(b *Breaker) {
	if b.ConsecutiveFailures == nil {
		b.ConsecutiveFailures = intPtr(defaultBreakerFailures)
	}
	if b.OpenMs == nil {
		b.OpenMs = intPtr(defaultBreakerOpenMs)
	}
	if b.HalfOpenProbes == nil {
		b.HalfOpenProbes = intPtr(defaultBreakerHalfOpenProbes)
	}
}

// ReadRaw 读取 config.yaml 原始文本（给前端 YAML 编辑器用）
func ReadRaw(c *Config) ([]byte, error) {
	if c.Path == "" {
		return nil, fmt.Errorf("配置文件路径未知")
	}
	return os.ReadFile(c.Path)
}

// Save 将配置写回文件（先写同目录唯一临时文件再 rename，保证原子性）。
func Save(c *Config) error {
	if c == nil {
		return fmt.Errorf("配置为空")
	}
	if c.Path == "" {
		return fmt.Errorf("配置文件路径未知")
	}

	// 序列化为 YAML
	out, err := yaml.Marshal(c)
	if err != nil {
		return fmt.Errorf("配置序列化失败: %w", err)
	}

	saveMu.Lock()
	defer saveMu.Unlock()

	dir := filepath.Dir(c.Path)
	tmp, err := createConfigTemp(dir, "."+filepath.Base(c.Path)+".tmp-*")
	if err != nil {
		// Docker 单文件挂载场景下，配置文件本身可写，但 /app 目录可能不可写，
		// 因此无法创建临时文件。此时退回到受锁保护的直接覆盖写入。
		if !canDirectFallbackAfterCreate(err) {
			return fmt.Errorf("创建临时文件失败: %w", err)
		}
		if directErr := saveDirect(c.Path, out); directErr != nil {
			return fmt.Errorf("创建临时文件失败: %w；直接写入也失败: %w%s", err, directErr, mountPermHint(err, directErr))
		}
		return nil
	}
	tmpPath := tmp.Name()
	keepTemp := true
	defer func() {
		if keepTemp {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("设置临时文件权限失败: %w", err)
	}
	if err := writeAndSync(tmp, out); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("写入临时文件失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("关闭临时文件失败: %w", err)
	}
	if err := renameConfigFile(tmpPath, c.Path); err != nil {
		if !canDirectFallbackAfterRename(err) {
			keepTemp = false
			return fmt.Errorf("替换配置文件失败: %w；完整临时文件保留在 %s", err, tmpPath)
		}
		if directErr := saveDirect(c.Path, out); directErr != nil {
			keepTemp = false
			return fmt.Errorf("替换配置文件失败: %w；直接写入也失败: %w；完整临时文件保留在 %s%s", err, directErr, tmpPath, mountPermHint(directErr))
		}
		return nil
	}
	keepTemp = false
	return nil
}

func canDirectFallbackAfterCreate(err error) bool {
	return errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EROFS)
}

// mountPermHint 在错误由权限不足引起时，补充 Docker 挂载属主对齐的排查提示。
// 典型场景：容器进程以固定 UID/GID 运行，而 bind mount 的 config.yaml 属主不同
// （macOS Docker Desktop 会自动映射，原生 Linux/WSL 则严格穿透宿主属主）。
func mountPermHint(errs ...error) string {
	for _, e := range errs {
		if errors.Is(e, os.ErrPermission) {
			return "；提示：容器进程 UID/GID 可能与挂载的 config.yaml 属主不一致，" +
				"请用 scripts/up.sh 启动（自动对齐宿主用户），或手动对齐文件属主"
		}
	}
	return ""
}

func canDirectFallbackAfterRename(err error) bool {
	return errors.Is(err, syscall.EBUSY) || errors.Is(err, syscall.EXDEV)
}

func writeAndSync(file *os.File, data []byte) error {
	n, err := file.Write(data)
	if err != nil {
		return err
	}
	if n != len(data) {
		return io.ErrShortWrite
	}
	return file.Sync()
}

func saveDirect(path string, data []byte) error {
	original, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("读取原配置失败: %w", err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return fmt.Errorf("设置文件权限失败: %w", err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		_ = file.Close()
		return fmt.Errorf("定位配置文件失败: %w", err)
	}
	if err := overwriteAndSync(file, data); err != nil {
		_ = file.Close()
		return restoreDirect(path, original, err)
	}
	if err := file.Close(); err != nil {
		return restoreDirect(path, original, fmt.Errorf("关闭配置文件失败: %w", err))
	}
	return nil
}

func overwriteAndSync(file *os.File, data []byte) error {
	n, err := file.Write(data)
	if err != nil {
		return err
	}
	if n != len(data) {
		return io.ErrShortWrite
	}
	if err := file.Truncate(int64(len(data))); err != nil {
		return fmt.Errorf("调整配置文件长度失败: %w", err)
	}
	return file.Sync()
}

// ErrRestoreConfigFailed 表示直接写入失败后无法恢复原文件，磁盘状态需人工核验。
var ErrRestoreConfigFailed = errors.New("恢复原配置失败")

func restoreDirect(path string, original []byte, cause error) error {
	file, err := os.OpenFile(path, os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("%w；%w: %v", cause, ErrRestoreConfigFailed, err)
	}
	_, restoreErr := file.Seek(0, io.SeekStart)
	if restoreErr == nil {
		restoreErr = overwriteAndSync(file, original)
	}
	closeErr := file.Close()
	if restoreErr == nil {
		restoreErr = closeErr
	}
	if restoreErr != nil {
		return fmt.Errorf("%w；%w: %v", cause, ErrRestoreConfigFailed, restoreErr)
	}
	return cause
}

// DecodeAndValidate 从单个 YAML/JSON 文档加载并严格校验配置，不设置 Path。
func DecodeAndValidate(data []byte) (*Config, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)

	var c Config
	if err := decoder.Decode(&c); err != nil {
		if err == io.EOF {
			return nil, fmt.Errorf("配置内容为空")
		}
		return nil, fmt.Errorf("配置解析失败: %w", err)
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		if err != nil {
			return nil, fmt.Errorf("配置解析失败: %w", err)
		}
		return nil, fmt.Errorf("配置只能包含一个 YAML 文档")
	}
	for name, provider := range c.Providers {
		if provider == nil {
			return nil, fmt.Errorf("providers.%s 不能为空", name)
		}
	}
	applyDefaults(&c)
	if err := validate(&c); err != nil {
		return nil, err
	}
	return &c, nil
}

// LoadAndValidate 保留原有调用入口，内部使用严格解码。
func LoadAndValidate(data []byte) (*Config, error) {
	return DecodeAndValidate(data)
}

// RedactYAML 使用 YAML AST 脱敏 providers 下的 API Key、余额查询令牌与代理密码。
func RedactYAML(data []byte, sentinel string) ([]byte, error) {
	if sentinel == "" {
		return nil, fmt.Errorf("脱敏占位符不能为空")
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var document yaml.Node
	if err := decoder.Decode(&document); err != nil {
		return nil, fmt.Errorf("配置解析失败: %w", err)
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		if err != nil {
			return nil, fmt.Errorf("配置解析失败: %w", err)
		}
		return nil, fmt.Errorf("配置只能包含一个 YAML 文档")
	}
	if len(document.Content) == 0 {
		return nil, fmt.Errorf("配置内容为空")
	}
	root := document.Content[0]
	if err := rejectDuplicateMappingKeys(root, make(map[*yaml.Node]bool)); err != nil {
		return nil, err
	}
	providers := mappingValue(root, "providers")
	if providers == nil || providers.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("providers 字段缺失或格式错误")
	}
	for i := 1; i < len(providers.Content); i += 2 {
		provider := providers.Content[i]
		redactProviderSecrets(provider, sentinel, make(map[*yaml.Node]bool))
	}
	out, err := yaml.Marshal(&document)
	if err != nil {
		return nil, fmt.Errorf("配置脱敏序列化失败: %w", err)
	}
	return out, nil
}

func redactProviderSecrets(node *yaml.Node, sentinel string, visited map[*yaml.Node]bool) {
	if node == nil || visited[node] {
		return
	}
	visited[node] = true
	if node.Kind == yaml.AliasNode {
		redactProviderSecrets(node.Alias, sentinel, visited)
		return
	}
	if node.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			if key.Kind == yaml.ScalarNode && key.Value == "accessToken" {
				redactAPIKeyValue(value, BalanceTokenKeepSentinel)
				continue
			}
			if key.Kind == yaml.ScalarNode && key.Value == "apiKey" {
				redactAPIKeyValue(value, sentinel)
				continue
			}
			if key.Kind == yaml.ScalarNode && key.Value == "apiKeys" {
				redactProviderKeyValues(value, sentinel)
				continue
			}
			if key.Kind == yaml.ScalarNode && key.Value == "proxy" {
				redactProxyPasswordValue(value)
				continue
			}
			redactProviderSecrets(value, sentinel, visited)
		}
		return
	}
	for _, child := range node.Content {
		redactProviderSecrets(child, sentinel, visited)
	}
}

func redactProviderKeyValues(value *yaml.Node, sentinel string) {
	target := value
	seen := make(map[*yaml.Node]bool)
	for target != nil && target.Kind == yaml.AliasNode {
		if seen[target] {
			return
		}
		seen[target] = true
		target = target.Alias
	}
	if target == nil || target.Kind != yaml.SequenceNode {
		return
	}
	for _, item := range target.Content {
		mapping := item
		for mapping != nil && mapping.Kind == yaml.AliasNode {
			if seen[mapping] {
				mapping = nil
				break
			}
			seen[mapping] = true
			mapping = mapping.Alias
		}
		if mapping == nil || mapping.Kind != yaml.MappingNode {
			continue
		}
		for i := 0; i+1 < len(mapping.Content); i += 2 {
			key, entryValue := mapping.Content[i], mapping.Content[i+1]
			if key.Kind == yaml.ScalarNode && key.Value == "value" {
				redactAPIKeyValue(entryValue, sentinel)
				break
			}
		}
	}
}

func redactAPIKeyValue(value *yaml.Node, sentinel string) {
	target := value
	seen := make(map[*yaml.Node]bool)
	for target != nil && target.Kind == yaml.AliasNode {
		if seen[target] {
			return
		}
		seen[target] = true
		target = target.Alias
	}
	if target == nil || target.Kind == yaml.ScalarNode && (target.Tag == "!!null" || target.Value == "") {
		return
	}
	target.Kind = yaml.ScalarNode
	target.Tag = "!!str"
	target.Value = sentinel
	target.Style = yaml.DoubleQuotedStyle
	target.Content = nil
	target.Alias = nil
}

func redactProxyPasswordValue(value *yaml.Node) {
	target := value
	seen := make(map[*yaml.Node]bool)
	for target != nil && target.Kind == yaml.AliasNode {
		if seen[target] {
			return
		}
		seen[target] = true
		target = target.Alias
	}
	if target == nil || target.Kind != yaml.ScalarNode {
		return
	}
	redacted := RedactProxyPassword(target.Value)
	if redacted == target.Value {
		return
	}
	target.Kind = yaml.ScalarNode
	target.Tag = "!!str"
	target.Value = redacted
	target.Style = yaml.DoubleQuotedStyle
	target.Content = nil
	target.Alias = nil
}

// RedactProxyPassword 将代理 URL 中的密码替换为精确 sentinel；无密码时保持原样。
func RedactProxyPassword(proxyURL string) string {
	parsed, err := url.Parse(proxyURL)
	if err != nil || parsed.User == nil {
		return proxyURL
	}
	password, ok := parsed.User.Password()
	if !ok || password == "" {
		return proxyURL
	}
	parsed.User = url.UserPassword(parsed.User.Username(), ProxyPasswordKeepSentinel)
	return parsed.String()
}

func rejectDuplicateMappingKeys(node *yaml.Node, visited map[*yaml.Node]bool) error {
	if node == nil || visited[node] {
		return nil
	}
	visited[node] = true
	if node.Kind == yaml.AliasNode {
		return rejectDuplicateMappingKeys(node.Alias, visited)
	}
	if node.Kind == yaml.MappingNode {
		seen := make(map[string]bool, len(node.Content)/2)
		for i := 0; i+1 < len(node.Content); i += 2 {
			key := node.Content[i]
			if key.Kind != yaml.ScalarNode {
				return fmt.Errorf("配置包含不支持的复合 mapping key")
			}
			if seen[key.Value] {
				return fmt.Errorf("配置包含重复字段 %q，拒绝返回可能泄密的 YAML", key.Value)
			}
			seen[key.Value] = true
			if err := rejectDuplicateMappingKeys(node.Content[i+1], visited); err != nil {
				return err
			}
		}
		return nil
	}
	for _, child := range node.Content {
		if err := rejectDuplicateMappingKeys(child, visited); err != nil {
			return err
		}
	}
	return nil
}

func mappingValue(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}

// validate 校验当前 Go 运行时的完整配置边界；部分规则有意严于历史 Node 版。
func validate(c *Config) error {
	if len(c.Providers) == 0 {
		return fmt.Errorf("providers 字段缺失或为空")
	}
	if len(c.Routes) == 0 {
		return fmt.Errorf("routes 字段缺失或为空")
	}
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("port 应在 1-65535 之间")
	}
	if !validListenHost(c.Host) {
		return fmt.Errorf("host 须为不含端口和括号的有效 hostname、IPv4 或 IPv6 地址")
	}
	if c.Timeout < 1000 || c.Timeout > 300000 {
		return fmt.Errorf("timeout 应在 1000-300000 之间（1秒-5分钟）")
	}
	if c.StreamActivityTimeout < 5000 || c.StreamActivityTimeout > 600000 {
		return fmt.Errorf("streamActivityTimeout 应在 5000-600000 之间（5秒-10分钟）")
	}
	if c.DirectTimeoutNoStream < 1000 || c.DirectTimeoutNoStream > 300000 {
		return fmt.Errorf("directTimeoutNoStream 应在 1000-300000 之间")
	}
	if c.DirectTimeoutStreamHeader < 1000 || c.DirectTimeoutStreamHeader > 300000 {
		return fmt.Errorf("directTimeoutStreamHeader 应在 1000-300000 之间")
	}
	if c.DirectTimeoutStreamActive < 5000 || c.DirectTimeoutStreamActive > 600000 {
		return fmt.Errorf("directTimeoutStreamActive 应在 5000-600000 之间")
	}
	if c.Cache.MaxAgeDays < 1 || c.Cache.MaxAgeDays > maxCacheAgeDays {
		return fmt.Errorf("cache.maxAgeDays 应在 1-%d 之间", maxCacheAgeDays)
	}
	if c.Cache.MaxRecords < 1 || c.Cache.MaxRecords > maxCacheRecords {
		return fmt.Errorf("cache.maxRecords 应在 1-%d 之间", maxCacheRecords)
	}
	if c.Metrics.WindowMinutes < 1 || c.Metrics.WindowMinutes > maxMetricsWindowMinutes {
		return fmt.Errorf("metrics.windowMinutes 应在 1-%d 之间", maxMetricsWindowMinutes)
	}
	if c.ProviderHealth.CheckIntervalSeconds < 0 || c.ProviderHealth.CheckIntervalSeconds > 86400 {
		return fmt.Errorf("providerHealth.checkIntervalSeconds 应在 0-86400 之间")
	}
	if c.ContextSafetyMargin != nil && *c.ContextSafetyMargin < 0 {
		return fmt.Errorf("contextSafetyMargin 应大于等于 0")
	}
	if err := validateGlobalUserAgents(c.GlobalUserAgent); err != nil {
		return err
	}
	if err := validateGlobalUpstreamExtras(c.GlobalUpstreamExtras); err != nil {
		return err
	}
	if limit := c.ChatGPTAccountLimits.MaxConcurrent; limit != nil && (*limit < 1 || *limit > 100) {
		return fmt.Errorf("chatgptAccountLimits.maxConcurrent 应在 1-100 之间；不限制请删除该项")
	}
	if rate := c.ChatGPTAccountLimits.MaxPerSecond; rate < 0 || rate > 100 {
		return fmt.Errorf("chatgptAccountLimits.maxPerSecond 应在 0-100 之间（0 表示不限制）")
	}
	if v := c.ChatGPTBackground.UsageIntervalMinutes; v != nil && (*v < minChatGPTUsageIntervalMinutes || *v > maxChatGPTUsageIntervalMinutes) {
		return fmt.Errorf("chatgptBackground.usageIntervalMinutes 应在 %d-%d 之间；使用默认值请删除该项", minChatGPTUsageIntervalMinutes, maxChatGPTUsageIntervalMinutes)
	}
	if v := c.ChatGPTBackground.ActiveWindowMinutes; v != nil && (*v < minChatGPTActiveWindowMinutes || *v > maxChatGPTActiveWindowMinutes) {
		return fmt.Errorf("chatgptBackground.activeWindowMinutes 应在 %d-%d 之间；使用默认值请删除该项", minChatGPTActiveWindowMinutes, maxChatGPTActiveWindowMinutes)
	}
	for name, p := range c.Providers {
		if err := validateProvider(name, p, true); err != nil {
			return err
		}
	}
	for _, r := range c.Routes {
		if err := validateRoute(c, &r); err != nil {
			return err
		}
	}
	if err := validateFailover(&c.Failover); err != nil {
		return err
	}
	if err := validateBreaker(&c.Breaker); err != nil {
		return err
	}
	if err := validateRedaction(c); err != nil {
		return err
	}
	return nil
}

// ValidateProbeProvider 校验临时探测所需的 provider 字段。
// 探测不经过队列，因此并发、限速和排队字段不属于输入面。
func ValidateProbeProvider(name string, p *Provider) error {
	return validateProvider(name, p, false)
}

func validateProvider(name string, p *Provider, validateLimits bool) error {
	if p == nil {
		return fmt.Errorf("providers.%s 不能为空", name)
	}
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("provider 名称不能为空")
	}
	if n := utf8.RuneCountInString(name); n > maxProviderNameRunes {
		return fmt.Errorf("provider 名称长度应不超过 %d 个字符（当前 %d）", maxProviderNameRunes, n)
	}
	parsedURL, err := url.ParseRequestURI(p.BaseURL)
	if err != nil || parsedURL.Host == "" || parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
		return fmt.Errorf("providers.%s.baseUrl 须为有效的 http/https URL", name)
	}
	if p.Format != "anthropic" && p.Format != "openai" && p.Format != "openai-responses" && p.Format != "gemini" {
		return fmt.Errorf("providers.%s.format 须为 anthropic、openai、openai-responses 或 gemini", name)
	}
	if p.APIKey != "" && p.UsesKeyList() {
		return fmt.Errorf("providers.%s 不能同时配置 apiKey 与 apiKeys", name)
	}
	if p.AuthType == "chatgptOAuth" && p.UsesKeyList() {
		return fmt.Errorf("providers.%s 使用 ChatGPT OAuth 时不能同时配置 apiKeys", name)
	}
	if p.KeyCooldown != nil && !p.UsesKeyList() {
		return fmt.Errorf("providers.%s.keyCooldown 仅可与非空 apiKeys 一起使用", name)
	}
	if err := validateProviderKeys(name, p); err != nil {
		return err
	}
	switch p.AuthType {
	case "":
		if p.AccountID != "" {
			return fmt.Errorf("providers.%s.accountId 仅可与 authType: chatgptOAuth 一起使用", name)
		}
		if len(p.AccountIDs) > 0 {
			return fmt.Errorf("providers.%s.accountIds 仅可与 authType: chatgptOAuth 一起使用", name)
		}
	case "chatgptOAuth":
		if p.Format != "openai-responses" {
			return fmt.Errorf("providers.%s.format 必须为 openai-responses 才能使用 ChatGPT OAuth", name)
		}
		if p.APIKey != "" {
			return fmt.Errorf("providers.%s 使用 ChatGPT OAuth 时不能同时配置 apiKey", name)
		}
		if p.AccountID != "" && len(p.AccountIDs) > 0 {
			return fmt.Errorf("providers.%s 不能同时配置 accountId 与 accountIds", name)
		}
		if len(p.AccountIDs) > maxProviderAccounts {
			return fmt.Errorf("providers.%s.accountIds 最多 %d 个（当前 %d）", name, maxProviderAccounts, len(p.AccountIDs))
		}
		seenAccounts := make(map[string]struct{}, len(p.AccountIDs))
		for index, id := range p.AccountIDs {
			if strings.TrimSpace(id) == "" {
				return fmt.Errorf("providers.%s.accountIds[%d] 不能为空", name, index)
			}
			if len(id) > 128 || id != strings.TrimSpace(id) || hasControlCharacter(id) || strings.Contains(id, "/") {
				return fmt.Errorf("providers.%s.accountIds[%d] 格式不合法", name, index)
			}
			if _, exists := seenAccounts[id]; exists {
				return fmt.Errorf("providers.%s.accountIds[%d] 重复: %s", name, index, id)
			}
			seenAccounts[id] = struct{}{}
		}
		if p.IsEnabled() && (len(p.BoundAccountIDs()) == 0 || (p.AccountID != "" && strings.TrimSpace(p.AccountID) == "")) {
			return fmt.Errorf("providers.%s 使用 ChatGPT OAuth 时须配置 accountId 或 accountIds，除非 Provider 已禁用", name)
		}
		if p.BaseURL != "https://chatgpt.com/backend-api/codex" {
			return fmt.Errorf("providers.%s.baseUrl 使用 ChatGPT OAuth 时必须为 https://chatgpt.com/backend-api/codex", name)
		}
	default:
		return fmt.Errorf("providers.%s.authType 须为空或 chatgptOAuth", name)
	}
	if err := validateProviderQueries(name, p); err != nil {
		return err
	}
	if validateLimits {
		if p.MaxConcurrent < 1 || p.MaxConcurrent > 100 {
			return fmt.Errorf("providers.%s.maxConcurrent 应在 1-100 之间", name)
		}
		if p.MaxPerSecond < 0 || p.MaxPerSecond > 100 {
			return fmt.Errorf("providers.%s.maxPerSecond 应在 0-100 之间（0 表示不限制）", name)
		}
		if p.MaxQueueWait < 1 || p.MaxQueueWait > maxQueueWaitMs {
			return fmt.Errorf("providers.%s.maxQueueWait 应在 1-%d 之间", name, maxQueueWaitMs)
		}
	}
	// UserAgent 的 yaml 与 json 都带 omitempty：PUT 保存会按结构体重新序列化
	// 整个配置文件，yaml 少了 omitempty 就会给每个没配该字段的 provider 落一行
	// userAgent: ""，纯噪音；json 少了则前端拿到一堆空字段。
	// 空值是合法终态（语义为「不配置」），applyDefaults 不碰它。
	if err := validateUserAgent(fmt.Sprintf("providers.%s.userAgent", name), p.UserAgent); err != nil {
		return err
	}
	// Proxy 与 UserAgent 同样是可选字段：空值表示继承全局环境代理（或直连），
	// yaml/json 使用 omitempty，applyDefaults 不碰它，避免把空值物化进配置文件。
	if p.Proxy != "" {
		if n := utf8.RuneCountInString(p.Proxy); n > maxProviderProxyRunes {
			return fmt.Errorf("providers.%s.proxy 长度应不超过 %d 个字符（当前 %d）", name, maxProviderProxyRunes, n)
		}
		for _, r := range p.Proxy {
			if (r < 0x20 && r != '\t') || r == 0x7F {
				return fmt.Errorf("providers.%s.proxy 不能包含 ASCII 控制字符", name)
			}
		}
		proxyURL, err := url.Parse(p.Proxy)
		// socks5h 与 socks5 一并接受：实测 Go 1.23 的 http.Transport 对两者行为一致，
		// 都会去拨代理（而不是报 unsupported protocol scheme）。只放 socks5 会让校验
		// 比运行时更严——用户从 curl 那边抄来的 socks5h:// 明明能用却被拒。
		if err != nil || proxyURL.Host == "" || (proxyURL.Scheme != "http" && proxyURL.Scheme != "https" && proxyURL.Scheme != "socks5" && proxyURL.Scheme != "socks5h") {
			return fmt.Errorf("providers.%s.proxy 须为有效的 http/https/socks5/socks5h URL", name)
		}
	}
	if p.MaxTokens != nil {
		if *p.MaxTokens < 1 || *p.MaxTokens > MaxOutputTokensCeiling {
			return fmt.Errorf("providers.%s.maxTokens 应在 1-%d 之间", name, MaxOutputTokensCeiling)
		}
	}
	if err := validateContextWindow(fmt.Sprintf("providers.%s.contextWindow", name), p.ContextWindow); err != nil {
		return err
	}
	if err := validateTokenEstimator(fmt.Sprintf("providers.%s.tokenEstimator", name), p.TokenEstimator); err != nil {
		return err
	}
	if err := validateEncryptedContentPolicy(fmt.Sprintf("providers.%s.encryptedContentPolicy", name), p.EncryptedContentPolicy); err != nil {
		return err
	}
	if err := validateLocalRetry(fmt.Sprintf("providers.%s.localRetry", name), p.LocalRetry, false); err != nil {
		return err
	}
	if err := validateOneMContext(name, p.OneMContext); err != nil {
		return err
	}
	if err := validateExtraHeaders(name, p.ExtraHeaders); err != nil {
		return err
	}
	if err := validateExtraBody(fmt.Sprintf("providers.%s.extraBody", name), p.ExtraBody); err != nil {
		return err
	}
	if err := validateMaxReasoningEffort(fmt.Sprintf("providers.%s.maxReasoningEffort", name), p.MaxReasoningEffort); err != nil {
		return err
	}
	if err := validateRedactionBindingShape(fmt.Sprintf("providers.%s.redaction", name), p.Redaction); err != nil {
		return err
	}
	// Enabled 无需校验：nil 与 true 同义（默认启用），false 是合法的软停用状态。
	// 三种取值都合法，没有可报错的边界。
	return nil
}

func validateProviderKeys(name string, p *Provider) error {
	if len(p.APIKeys) > maxProviderKeys {
		return fmt.Errorf("providers.%s.apiKeys 最多 %d 个（当前 %d）", name, maxProviderKeys, len(p.APIKeys))
	}
	seenIDs := make(map[string]struct{}, len(p.APIKeys))
	for i, key := range p.APIKeys {
		if !validProviderKeyID(key.ID) {
			return fmt.Errorf("providers.%s.apiKeys[%d].id 须为 1-32 位字母、数字、下划线或连字符", name, i)
		}
		if _, exists := seenIDs[key.ID]; exists {
			return fmt.Errorf("providers.%s.apiKeys[%d].id 重复: %s", name, i, key.ID)
		}
		seenIDs[key.ID] = struct{}{}
		if count := utf8.RuneCountInString(key.Name); count > maxProviderKeyName {
			return fmt.Errorf("providers.%s.apiKeys[%d].name 长度应不超过 %d 个字符（当前 %d）", name, i, maxProviderKeyName, count)
		}
		if hasControlCharacter(key.Name) {
			return fmt.Errorf("providers.%s.apiKeys[%d].name 不能包含控制字符", name, i)
		}
	}
	if p.KeyCooldown != nil {
		for _, entry := range []struct {
			name  string
			value *int
		}{{"authMs", p.KeyCooldown.AuthMs}, {"quotaMs", p.KeyCooldown.QuotaMs}, {"rateLimitMs", p.KeyCooldown.RateLimitMs}} {
			if entry.value != nil && (*entry.value < 0 || *entry.value > maxKeyCooldownMs) {
				return fmt.Errorf("providers.%s.keyCooldown.%s 应在 0-%d 之间", name, entry.name, maxKeyCooldownMs)
			}
		}
	}
	return ValidateProviderKeyValues(name, p)
}

// ValidateProviderKeyValues 校验列表密钥不能为空、不能含控制字符且不能重复。
// sentinel 会跳过重复检查，供管理 API 在回填已存值之前先做结构校验。
func ValidateProviderKeyValues(providerName string, p *Provider) error {
	if p == nil {
		return fmt.Errorf("providers.%s 不能为空", providerName)
	}
	seen := make(map[string]int, len(p.APIKeys))
	for i, key := range p.APIKeys {
		label := fmt.Sprintf("providers.%s.apiKeys[%d].value", providerName, i)
		if key.Value == "" {
			return fmt.Errorf("%s 不能为空", label)
		}
		if hasControlCharacter(key.Value) {
			return fmt.Errorf("%s 不能包含控制字符", label)
		}
		if key.Value == APIKeyKeepSentinel {
			continue
		}
		if previous, exists := seen[key.Value]; exists {
			return fmt.Errorf("providers.%s.apiKeys[%d].value 与 apiKeys[%d] 重复", providerName, i, previous)
		}
		seen[key.Value] = i
	}
	return nil
}

func validProviderKeyID(id string) bool {
	if len(id) < 1 || len(id) > maxProviderKeyID {
		return false
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

func hasControlCharacter(value string) bool {
	for _, r := range value {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// validateOneMContext 校验 oneMContext 取值。空值合法（等同 strip），
// 其余只接受两个枚举值——写错的值必须报错而不是静默退回默认，否则
// 用户把 "preserved" 拼错成不生效的值时毫无提示。
func validateOneMContext(name, value string) error {
	switch value {
	case "", OneMContextStrip, OneMContextPreserve:
		return nil
	default:
		return fmt.Errorf("providers.%s.oneMContext 只能是 %q 或 %q（留空等同 %q）", name, OneMContextStrip, OneMContextPreserve, OneMContextStrip)
	}
}

// validateUserAgent 统一校验 Provider 与全局 UA。两层使用同一边界，避免全局兜底
// 变成一个能绕过头值控制字符防护的特殊入口。
func validateUserAgent(label, value string) error {
	if value == "" {
		return nil
	}
	if n := utf8.RuneCountInString(value); n > maxProviderUserAgentRunes {
		return fmt.Errorf("%s 长度应不超过 %d 个字符（当前 %d）", label, maxProviderUserAgentRunes, n)
	}
	for _, r := range value {
		if (r < 0x20 && r != '\t') || r == 0x7F {
			return fmt.Errorf("%s 不能包含 ASCII 控制字符", label)
		}
	}
	return nil
}

func validateGlobalUserAgents(all *GlobalUserAgents) error {
	if all == nil {
		return nil
	}
	for _, item := range []struct {
		format string
		value  string
	}{
		{format: "anthropic", value: all.Anthropic},
		{format: "openai", value: all.OpenAI},
		{format: "openai-responses", value: all.OpenAIResponses},
		{format: "gemini", value: all.Gemini},
	} {
		if err := validateUserAgent("globalUserAgent."+item.format, item.value); err != nil {
			return err
		}
	}
	return nil
}

// validateGlobalUpstreamExtras 校验按格式的全局默认扩展。格式键由具名结构保证严格，
// 每一项的 header/body 限制则完全复用 Provider 扩展的现有规则。
func validateGlobalUpstreamExtras(all *GlobalUpstreamExtras) error {
	if all == nil {
		return nil
	}
	for _, item := range []struct {
		format string
		extra  *UpstreamExtras
	}{
		{format: "anthropic", extra: all.Anthropic},
		{format: "openai", extra: all.OpenAI},
		{format: "openai-responses", extra: all.OpenAIResponses},
		{format: "gemini", extra: all.Gemini},
	} {
		if item.extra == nil {
			continue
		}
		label := "globalUpstreamExtras." + item.format
		if err := validateExtraHeadersAt(label+".headers", item.extra.Headers); err != nil {
			return err
		}
		if err := validateDisabledKeysAt(label+".disabledHeaders", item.extra.DisabledHeaders, item.extra.Headers, true, maxExtraHeaderEntries); err != nil {
			return err
		}
		if err := validateExtraBody(label+".body", item.extra.Body); err != nil {
			return err
		}
		if err := validateDisabledKeysAt(label+".disabledBody", item.extra.DisabledBody, item.extra.Body, false, maxExtraBodyEntries); err != nil {
			return err
		}
	}
	return nil
}

func validateDisabledKeysAt[T any](label string, disabled []string, values map[string]T, caseInsensitive bool, limit int) error {
	if len(disabled) > limit {
		return fmt.Errorf("%s 最多 %d 个条目（当前 %d）", label, limit, len(disabled))
	}
	seen := make(map[string]struct{}, len(disabled))
	for i, key := range disabled {
		trimmed := strings.TrimSpace(key)
		if trimmed == "" || trimmed != key {
			return fmt.Errorf("%s[%d] 必须是非空且无首尾空白的字段名", label, i)
		}
		identity := key
		if caseInsensitive {
			identity = strings.ToLower(identity)
		}
		if _, duplicate := seen[identity]; duplicate {
			return fmt.Errorf("%s 包含重复字段 %q", label, key)
		}
		seen[identity] = struct{}{}
		found := false
		for configured := range values {
			candidate := strings.TrimSpace(configured)
			if caseInsensitive {
				candidate = strings.ToLower(candidate)
			}
			if candidate == identity {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%s[%d] %q 没有对应的已配置字段", label, i, key)
		}
	}
	return nil
}

// validateExtraHeaders 校验自定义请求头的数量、名称与取值。
func validateExtraHeaders(name string, headers map[string]string) error {
	return validateExtraHeadersAt(fmt.Sprintf("providers.%s.extraHeaders", name), headers)
}

// validateExtraHeadersAt 与 validateExtraBody 一样接收完整路径，供 Provider 与顶层全局
// 默认项复用同一套边界。保留 validateExtraHeaders 包装器以维持已有错误路径与调用点。
func validateExtraHeadersAt(label string, headers map[string]string) error {
	if len(headers) == 0 {
		return nil
	}
	if len(headers) > maxExtraHeaderEntries {
		return fmt.Errorf("%s 最多 %d 个条目（当前 %d）", label, maxExtraHeaderEntries, len(headers))
	}
	// 遍历顺序随机，报错信息里带上头名即可定位，不依赖顺序稳定。
	for key, value := range headers {
		trimmed := strings.TrimSpace(key)
		if trimmed == "" {
			return fmt.Errorf("%s 的头名称不能为空", label)
		}
		if n := utf8.RuneCountInString(trimmed); n > maxExtraHeaderNameRunes {
			return fmt.Errorf("%s[%s] 头名称长度应不超过 %d 个字符（当前 %d）", label, trimmed, maxExtraHeaderNameRunes, n)
		}
		// HTTP 头名称只允许 RFC 7230 的 token 字符：放宽会让 http.Header.Set
		// 之后产出不合法的请求，错误现场跑到上游侧才暴露。
		if !isHTTPHeaderToken(trimmed) {
			return fmt.Errorf("%s[%s] 头名称含非法字符（只允许字母、数字与 !#$%%&'*+-.^_`|~）", label, trimmed)
		}
		if ExtraHeaderBlocked(trimmed) {
			userAgentField := "userAgent"
			if strings.HasPrefix(label, "globalUpstreamExtras.") {
				userAgentField = "globalUserAgent.<format>"
			}
			return fmt.Errorf("%s 不能设置 %s（鉴权与正文类型头由网关维护，User-Agent 请用 %s 字段）", label, trimmed, userAgentField)
		}
		if n := utf8.RuneCountInString(value); n > maxExtraHeaderValueRunes {
			return fmt.Errorf("%s[%s] 取值长度应不超过 %d 个字符（当前 %d）", label, trimmed, maxExtraHeaderValueRunes, n)
		}
		for _, r := range value {
			// 头值里的换行会被上游解析成新的头，属于请求头注入，必须拒绝。
			if (r < 0x20 && r != '\t') || r == 0x7F {
				return fmt.Errorf("%s[%s] 取值不能包含 ASCII 控制字符", label, trimmed)
			}
		}
	}
	return nil
}

// validateExtraBody 校验自定义请求体字段的数量、字段名与值大小。
// label 是错误信息里的完整路径前缀（如 providers.foo.extraBody / route "x".extraBody），
// 供 provider / route / target 三处共用同一套校验。
func validateExtraBody(label string, body map[string]any) error {
	if len(body) == 0 {
		return nil
	}
	if len(body) > maxExtraBodyEntries {
		return fmt.Errorf("%s 最多 %d 个条目（当前 %d）", label, maxExtraBodyEntries, len(body))
	}
	for key, value := range body {
		trimmed := strings.TrimSpace(key)
		if trimmed == "" {
			return fmt.Errorf("%s 的字段名不能为空", label)
		}
		if n := utf8.RuneCountInString(trimmed); n > maxExtraBodyKeyRunes {
			return fmt.Errorf("%s[%s] 字段名长度应不超过 %d 个字符（当前 %d）", label, trimmed, maxExtraBodyKeyRunes, n)
		}
		if ExtraBodyBlocked(trimmed) {
			return fmt.Errorf("%s 不能设置 %s（model / messages / input / contents / stream / max_tokens 系列由网关维护）", label, trimmed)
		}
		if strings.EqualFold(trimmed, "generationConfig") {
			if generation, ok := value.(map[string]any); ok {
				for subKey := range generation {
					if ExtraBodyGenerationConfigBlocked(subKey) {
						return fmt.Errorf("%s 不能设置 generationConfig.maxOutputTokens（由网关的 maxTokens / contextWindow 统一裁决）", label)
					}
				}
			}
		}
		// 值序列化一次校验大小：既确认它可编码进上游 JSON 请求体，又挡住把巨大对象
		// 塞进配置。map[string]any 里出现不可编码类型的概率极低，出现即视为非法。
		encoded, err := json.Marshal(value)
		if err != nil {
			return fmt.Errorf("%s[%s] 取值无法编码为 JSON: %v", label, trimmed, err)
		}
		if len(encoded) > maxExtraBodyValueBytes {
			return fmt.Errorf("%s[%s] 取值序列化后应不超过 %d 字节（当前 %d）", label, trimmed, maxExtraBodyValueBytes, len(encoded))
		}
	}
	return nil
}

// isHTTPHeaderToken 判断是否为合法的 HTTP 头名称（RFC 7230 token）。
func isHTTPHeaderToken(name string) bool {
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("!#$%&'*+-.^_`|~", r):
		default:
			return false
		}
	}
	return true
}

// validateRoute 校验单条路由；c 为 nil 时只校验形状，供迁移片段复用。
// 普通加载与保存始终传入完整配置，引用完整性要求保持不变。
func validateRoute(c *Config, r *Route) error {
	if strings.TrimSpace(r.Match) == "" {
		return fmt.Errorf("route 缺少 match 字段")
	}
	if err := validateTimeoutMode(fmt.Sprintf("route %q.timeoutMode", r.Match), r.TimeoutMode); err != nil {
		return err
	}
	if err := validateRouteTargets(c, r); err != nil {
		return err
	}
	if err := validateEffectiveRouteRetry(c, r); err != nil {
		return err
	}
	if err := validateRouteStrategy(r); err != nil {
		return err
	}
	if err := validateRouteQuotaAware(r); err != nil {
		return err
	}
	if r.MaxTokens != nil && (*r.MaxTokens < 1 || *r.MaxTokens > MaxOutputTokensCeiling) {
		return fmt.Errorf("route %q.maxTokens 应在 1-%d 之间", r.Match, MaxOutputTokensCeiling)
	}
	if err := validateContextWindow(fmt.Sprintf("route %q.contextWindow", r.Match), r.ContextWindow); err != nil {
		return err
	}
	if err := validateTokenEstimator(fmt.Sprintf("route %q.tokenEstimator", r.Match), r.TokenEstimator); err != nil {
		return err
	}
	if err := validateExtraBody(fmt.Sprintf("route %q.extraBody", r.Match), r.ExtraBody); err != nil {
		return err
	}
	if err := validateLocalRetry(fmt.Sprintf("route %q.localRetry", r.Match), r.LocalRetry, true); err != nil {
		return err
	}
	if err := validateRedactionBindingShape(fmt.Sprintf("route %q.redaction", r.Match), r.Redaction); err != nil {
		return err
	}
	if r.Vision != nil {
		if strings.TrimSpace(r.Vision.Provider) == "" {
			return fmt.Errorf("route %q.vision 缺少 provider 字段", r.Match)
		}
		if c != nil {
			if _, ok := c.Providers[r.Vision.Provider]; !ok {
				return fmt.Errorf("route %q.vision 引用了未定义的 provider: %s", r.Match, r.Vision.Provider)
			}
		}
		if strings.TrimSpace(r.Vision.Model) == "" {
			return fmt.Errorf("route %q.vision 缺少 model 字段", r.Match)
		}
	}
	return nil
}

// ValidateProviderFormatOverride 校验可选上游协议覆盖；provider 为 nil 时只校验枚举，供迁移片段复用。
func ValidateProviderFormatOverride(provider *Provider, format string) error {
	if format == "" {
		return nil
	}
	if format != "anthropic" && format != "openai" && format != "openai-responses" && format != "gemini" {
		return fmt.Errorf("format 须为 anthropic、openai、openai-responses 或 gemini")
	}
	if provider != nil && provider.AuthType == "chatgptOAuth" && format != "openai-responses" {
		return fmt.Errorf("format 必须为 openai-responses 才能使用 ChatGPT OAuth")
	}
	return nil
}

// ProviderWithFormat 返回请求级提供商值拷贝；跨协议时不继承提供商的协议私有扩展。
// 保留的 map 与其他引用字段只读共享，调用方不得就地修改共享配置。
func ProviderWithFormat(provider *Provider, format string) *Provider {
	return ProviderWithInheritance(provider, format, false, false)
}

// ProviderWithInheritance 按候选策略构造只读请求视图，不改变共享运行资源身份。
func ProviderWithInheritance(provider *Provider, format string, inheritHeaders, inheritBody bool) *Provider {
	if provider == nil {
		return nil
	}
	view := *provider
	view.AccountIDs = append([]string(nil), provider.AccountIDs...)
	if view.RuntimeSource == nil {
		view.RuntimeSource = provider
	}
	if format != "" && format != provider.Format {
		view.Format = format
		if !inheritBody {
			view.ExtraBody = nil
		}
		if !inheritHeaders {
			view.ExtraHeaders = nil
			view.UserAgent = ""
		}
	}
	return &view
}

// validateRouteTargets 校验单条路由的目标写法：单目标（provider/model）与多目标（targets）互斥。
func validateRouteTargets(c *Config, r *Route) error {
	hasSingle := strings.TrimSpace(r.Provider) != ""
	hasTargets := len(r.Targets) > 0

	switch {
	case hasSingle && hasTargets:
		return fmt.Errorf("route %q 不能同时配置 provider 与 targets，二者互斥", r.Match)
	case !hasSingle && !hasTargets:
		return fmt.Errorf("route %q 缺少 provider 或 targets 字段", r.Match)
	}

	if hasSingle {
		if c != nil {
			if _, ok := c.Providers[r.Provider]; !ok {
				return fmt.Errorf("route %q 引用了未定义的 provider: %s", r.Match, r.Provider)
			}
		}
		// 有意不校验该 provider 是否被禁用：禁用是软停用，任何时候都不该影响
		// 启动或保存。validate 同时服务 Load 与 PUT /api/config，在这里报错会让
		// 前端那个开关直接点不动，且一旦落盘网关就再也起不来。全部候选被禁用
		// 由运行时按 503 all_candidates_disabled 收口。
		if strings.TrimSpace(r.Model) == "" {
			return fmt.Errorf("route %q 缺少 model 字段", r.Match)
		}
		return nil
	}

	// 拒绝完全重复的 (provider, model) 对；同 provider 不同 model 合法（降级到便宜模型）。
	// 键只取 provider+model，不能直接用 Target 做键：Target 带了 MaxTokens *int，
	// 两个同 provider/model 的候选只要一个配了 maxTokens 指针就不相等，重复检查会失效。
	type targetKey struct{ provider, model string }
	seen := make(map[targetKey]struct{}, len(r.Targets))
	for i, t := range r.Targets {
		if strings.TrimSpace(t.Provider) == "" {
			return fmt.Errorf("route %q.targets[%d] 缺少 provider 字段", r.Match, i)
		}
		var provider *Provider
		if c != nil {
			var ok bool
			provider, ok = c.Providers[t.Provider]
			if !ok {
				return fmt.Errorf("route %q.targets[%d] 引用了未定义的 provider: %s", r.Match, i, t.Provider)
			}
		}
		if err := ValidateProviderFormatOverride(provider, t.Format); err != nil {
			return fmt.Errorf("route %q.targets[%d].%w", r.Match, i, err)
		}
		if provider != nil && provider.AuthType == "chatgptOAuth" && t.DisableStream {
			return fmt.Errorf("route %q.targets[%d].disableStream 不能与 authType: chatgptOAuth 同时启用（ChatGPT Codex 端点仅支持上游流式）", r.Match, i)
		}
		if t.MergeToolAdditions {
			effectiveFormat := t.Format
			if effectiveFormat == "" && provider != nil {
				effectiveFormat = provider.Format
			}
			// effectiveFormat 为空仅出现在迁移校验（c == nil）拿不到 provider 配置时，
			// 此时由合并后的完整配置校验兜底，避免误伤合法的 anthropic 候选。
			if effectiveFormat != "" && effectiveFormat != "anthropic" {
				return fmt.Errorf("route %q.targets[%d].mergeToolAdditions 仅支持有效上游协议为 anthropic 的候选（当前为 %s）", r.Match, i, effectiveFormat)
			}
		}
		if strings.TrimSpace(t.Model) == "" {
			return fmt.Errorf("route %q.targets[%d] 缺少 model 字段", r.Match, i)
		}
		if err := validateTimeoutMode(fmt.Sprintf("route %q.targets[%d].timeoutMode", r.Match, i), t.TimeoutMode); err != nil {
			return err
		}
		if t.MaxTokens != nil && (*t.MaxTokens < 1 || *t.MaxTokens > MaxOutputTokensCeiling) {
			return fmt.Errorf("route %q.targets[%d].maxTokens 应在 1-%d 之间", r.Match, i, MaxOutputTokensCeiling)
		}
		if err := validateContextWindow(fmt.Sprintf("route %q.targets[%d].contextWindow", r.Match, i), t.ContextWindow); err != nil {
			return err
		}
		if err := validateTokenEstimator(fmt.Sprintf("route %q.targets[%d].tokenEstimator", r.Match, i), t.TokenEstimator); err != nil {
			return err
		}
		if err := validateEncryptedContentPolicy(fmt.Sprintf("route %q.targets[%d].encryptedContentPolicy", r.Match, i), t.EncryptedContentPolicy); err != nil {
			return err
		}
		if err := validateMaxReasoningEffort(fmt.Sprintf("route %q.targets[%d].maxReasoningEffort", r.Match, i), t.MaxReasoningEffort); err != nil {
			return err
		}
		if err := validateLocalRetry(fmt.Sprintf("route %q.targets[%d].localRetry", r.Match, i), t.LocalRetry, true); err != nil {
			return err
		}
		if err := validateRedactionBindingShape(fmt.Sprintf("route %q.targets[%d].redaction", r.Match, i), t.Redaction); err != nil {
			return err
		}
		if err := validateExtraBody(fmt.Sprintf("route %q.targets[%d].extraBody", r.Match, i), t.ExtraBody); err != nil {
			return err
		}
		key := targetKey{provider: t.Provider, model: t.Model}
		if _, dup := seen[key]; dup {
			return fmt.Errorf("route %q.targets 存在重复候选: %s/%s", r.Match, t.Provider, t.Model)
		}
		seen[key] = struct{}{}
	}
	return nil
}

func validateEncryptedContentPolicy(path, policy string) error {
	switch policy {
	case "", EncryptedContentPreserve, EncryptedContentSmart, EncryptedContentStrip:
		return nil
	default:
		return fmt.Errorf("%s 须为 preserve、smart 或 strip", path)
	}
}

func validateTokenEstimator(path, mode string) error {
	switch mode {
	case "", TokenEstimatorHeuristic, TokenEstimatorO200K:
		return nil
	default:
		return fmt.Errorf("%s 只支持 heuristic 或 o200k_base", path)
	}
}

func validateContextWindow(path string, window *int) error {
	if window == nil {
		return nil
	}
	if *window < 1 || *window > ContextWindowCeiling {
		return fmt.Errorf("%s 应在 1-%d 之间", path, ContextWindowCeiling)
	}
	return nil
}

// validateLocalRetry 校验本地重试次数与固定间隔的边界；0 对两项都合法。
func validateLocalRetry(label string, retry *LocalRetry, allowMode bool) error {
	if retry == nil {
		return nil
	}
	if retry.Mode != "" {
		if !allowMode {
			return fmt.Errorf("%s.mode 仅可在 route 或 target 上配置", label)
		}
		if retry.Mode != LocalRetryModeLimited && retry.Mode != LocalRetryModeUntilDisconnect {
			return fmt.Errorf("%s.mode 须为 %s 或 %s", label, LocalRetryModeLimited, LocalRetryModeUntilDisconnect)
		}
	}
	if retry.MaxRetries != nil && *retry.MaxRetries < 0 {
		return fmt.Errorf("%s.maxRetries 不能为负数", label)
	}
	if retry.IntervalMs != nil && (*retry.IntervalMs < 0 || *retry.IntervalMs > maxLocalRetryIntervalMs) {
		return fmt.Errorf("%s.intervalMs 应在 0-%d 之间", label, maxLocalRetryIntervalMs)
	}
	return nil
}

func validateTimeoutMode(label, mode string) error {
	if mode != "" && mode != TimeoutModeGlobal && mode != TimeoutModeClient {
		return fmt.Errorf("%s 须为 %s 或 %s", label, TimeoutModeGlobal, TimeoutModeClient)
	}
	return nil
}

// validateMaxReasoningEffort 校验可选思考强度上限枚举；空值表示不限制或继承。
func validateMaxReasoningEffort(label, value string) error {
	switch value {
	case "", "minimal", "low", "medium", "high", "xhigh":
		return nil
	default:
		return fmt.Errorf("%s 须为 minimal、low、medium、high 或 xhigh", label)
	}
}

// validateEffectiveRouteRetry 校验持续模式下每个实际候选继承后的固定间隔。
// mode 仅允许 target/route 提供；provider 只能提供 maxRetries 与 intervalMs。
func validateEffectiveRouteRetry(c *Config, route *Route) error {
	for i, target := range route.TargetList() {
		providerRetry := (*LocalRetry)(nil)
		if c != nil {
			if provider := c.Providers[target.Provider]; provider != nil {
				providerRetry = provider.LocalRetry
			}
		}
		mode := LocalRetryModeLimited
		for _, retry := range []*LocalRetry{target.LocalRetry, route.LocalRetry} {
			if retry != nil && retry.Mode != "" {
				mode = retry.Mode
				break
			}
		}
		if mode != LocalRetryModeUntilDisconnect {
			continue
		}
		interval := defaultLocalRetryIntervalMs
		for _, retry := range []*LocalRetry{target.LocalRetry, route.LocalRetry, providerRetry} {
			if retry != nil && retry.IntervalMs != nil {
				interval = *retry.IntervalMs
				break
			}
		}
		if interval <= 0 {
			label := fmt.Sprintf("route %q.localRetry.intervalMs", route.Match)
			if len(route.Targets) > 0 {
				label = fmt.Sprintf("route %q.targets[%d].localRetry.intervalMs", route.Match, i)
			}
			return fmt.Errorf("%s 在 untilDisconnect 模式下须大于 0", label)
		}
	}
	return nil
}

// validateRouteStrategy 校验路由的候选选择策略。
//
// 取值表向 balancer 借，不在这里另写一份：两处各写一份必然会分叉。
//
// 单候选路由上写 strategy 直接报错而不是无声忽略：配置项被静默忽略
// 正是 LiteLLM #32425 那类难查的 bug，宁可让用户在启动时就看到。
func validateRouteStrategy(r *Route) error {
	if r.Strategy == "" {
		return nil
	}
	if !balancer.ValidStrategy(r.Strategy) {
		return fmt.Errorf("route %q.strategy 须为 %s、%s 或 %s",
			r.Match, balancer.StrategyFailover, balancer.StrategyRoundRobin, balancer.StrategyLeastQueue)
	}
	if len(r.TargetList()) < 2 && r.Strategy != balancer.StrategyFailover {
		return fmt.Errorf("route %q 只有一个候选，strategy: %s 不会生效；请配置 targets 或删掉 strategy",
			r.Match, r.Strategy)
	}
	return nil
}

// validateRouteQuotaAware 与 strategy 同理：单候选上的 quotaAware 不会生效，直接报错不静默忽略。
func validateRouteQuotaAware(r *Route) error {
	if r.QuotaAware && len(r.TargetList()) < 2 {
		return fmt.Errorf("route %q 只有一个候选，quotaAware 不会生效；请配置 targets 或删掉 quotaAware", r.Match)
	}
	return nil
}

// validateFailover 校验 failover 的数值边界。
func validateFailover(f *Failover) error {
	// 读 accessor 而不是解指针：validate 也会被 DecodeAndValidate 之外的路径调用，
	// 此时指针可能还没被 applyDefaults 填上。
	if f.AttemptLimit() < 1 {
		return fmt.Errorf("failover.maxAttempts 必须大于等于 1")
	}
	// 0 合法，表示不设上限
	if cap := f.RetryAfterCapMs(); cap < 0 || cap > maxRetryAfterCapMs {
		return fmt.Errorf("failover.maxRetryAfterMs 应在 0-%d 之间（0 表示不设上限）", maxRetryAfterCapMs)
	}
	return nil
}

// validateBreaker 校验 breaker 的数值边界。
func validateBreaker(b *Breaker) error {
	if failures := b.FailureThreshold(); failures < 1 || failures > maxBreakerFailures {
		return fmt.Errorf("breaker.consecutiveFailures 应在 1-%d 之间", maxBreakerFailures)
	}
	if openMs := b.CooldownMs(); openMs < 1 || openMs > maxBreakerOpenMs {
		return fmt.Errorf("breaker.openMs 应在 1-%d 之间", maxBreakerOpenMs)
	}
	if probes := b.ProbeLimit(); probes < 1 || probes > maxBreakerHalfOpenProbes {
		return fmt.Errorf("breaker.halfOpenProbes 应在 1-%d 之间", maxBreakerHalfOpenProbes)
	}
	return nil
}

func validListenHost(host string) bool {
	if host == "" || strings.TrimSpace(host) != host || strings.ContainsAny(host, "/\t\r\n []") {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	if strings.Contains(host, ":") {
		return false
	}
	hostname := strings.TrimSuffix(host, ".")
	if hostname == "" || len(hostname) > 253 {
		return false
	}
	for _, label := range strings.Split(hostname, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			ch := label[i]
			if ch != '-' && (ch < '0' || ch > '9') && (ch < 'A' || ch > 'Z') && (ch < 'a' || ch > 'z') {
				return false
			}
		}
	}
	return true
}

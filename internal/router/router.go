// Package router 对齐 Node 版 lib/router.js：按顺序匹配路由 + 解析 API Key。
package router

import (
	"net/http"
	"strings"
	"unicode"

	"ai-gateway/internal/config"
)

// Candidate 是一次路由匹配得到的单个候选上游目标。
// Provider 为值拷贝，隔离并发请求对 APIKey 等字段的写入。
type Candidate struct {
	Provider    *config.Provider
	TargetModel string
	// Disabled 仅表示当前路由显式停用了此候选，与 Provider 的全局状态独立。
	Disabled bool
	// TimeoutMode 是合成后的生成超时策略；仅 client 会关闭代理生成时限。
	TimeoutMode string
	// MaxTokens 该候选的输出上限，nil 表示不覆盖客户端值。
	// 优先级：target > route > provider，由 MatchRoute 合成。
	MaxTokens *int
	// ContextWindow 该候选的上下文窗口，nil 表示未配置（不启用预算裁决）。
	// 优先级：target > route > provider，由 MatchRoute 合成。
	ContextWindow  *int
	TokenEstimator string
	// ExtraBody 合并进上游请求体的自定义字段，nil 表示无。
	// 按键叠加 provider → route → target，同名键后者胜出，由 MatchRoute 合成。
	ExtraBody map[string]any
	// LocalRetryMax 是同一候选的额外重试次数，0 表示关闭。
	LocalRetryMax int
	// LocalRetryIntervalMs 是同一候选每次重试前等待的毫秒数。
	LocalRetryIntervalMs int
	// LocalRetryMode 为 limited 或 untilDisconnect；由 target > route 解析，默认 limited。
	LocalRetryMode string
	// DisableStream 为 true 时，网关对该候选强制发非流式请求；客户端要求流式时由网关合成 SSE。
	DisableStream bool
	// MergeToolAdditions 为 true 时，在 Anthropic 同格式透传前合并激活消息中的 tool_addition 块。
	MergeToolAdditions bool
	// EncryptedContentPolicy 已按最终协议和候选覆盖解析，非 Responses 一律保留。
	EncryptedContentPolicy string
	// MaxReasoningEffort 该候选允许发往上游的最高思考强度，空值表示不限制。
	// 优先级：target > provider，由 MatchRoute / CandidateForProvider 合成。
	MaxReasoningEffort string
}

// Match 路由匹配结果。
// Candidates 至少 1 个，按配置顺序排列。顺序是「默认尝试顺序」，
// 真实尝试顺序由 balancer 按 Strategy 重排，router 本身保持无状态。
type Match struct {
	RouteMatch string
	// Strategy 该路由的候选选择策略，空字符串等同 failover（按配置顺序）。
	Strategy string
	// QuotaAware 表示在策略顺序之后按账户额度做稳定分层，只对多候选路由有效。
	QuotaAware     bool
	Candidates     []Candidate
	VisionProvider *config.Provider // 可能为 nil
	VisionModel    string
	// VisionDisabled 表示路由配置了 vision，但 vision provider 被禁用。
	// 此时 VisionProvider 为 nil，main.go 据此把图片块记为识别失败（软降级）。
	VisionDisabled bool
}

// MatchRoute 根据模型名匹配路由规则，首条启用且命中规则生效（对齐 minimatch nocase）。
func MatchRoute(model string, cfg *config.Config) *Match {
	matched, _ := MatchRouteIndex(model, cfg)
	return matched
}

// MatchRouteIndex 返回首条命中路由及其在已保存配置中的下标。
func MatchRouteIndex(model string, cfg *config.Config) (*Match, int) {
	upstreamModel, oneMMarker, hasOneM := SplitOneMSuffix(model)
	for routeIndex, route := range cfg.Routes {
		if !route.IsEnabled() {
			continue
		}
		if !globMatch(strings.ToLower(route.Match), strings.ToLower(upstreamModel)) {
			continue
		}
		targets := route.TargetList()
		candidates := make([]Candidate, 0, len(targets))
		for _, target := range targets {
			src := cfg.Providers[target.Provider]
			if src == nil {
				// 校验期已拦截未定义 provider；此处保守跳过，避免运行时 panic。
				continue
			}
			// 保留禁用候选及其原始下标，供定向调试和转发循环记录跳过原因。
			// 全部禁用时由网关返回 503，不能穿透到后续路由。
			candidates = append(candidates, buildCandidate(target, route, src, upstreamModel, oneMMarker, hasOneM))
		}
		if len(candidates) == 0 {
			continue
		}
		m := &Match{RouteMatch: route.Match, Strategy: route.Strategy, QuotaAware: route.QuotaAware, Candidates: candidates}
		if route.Vision != nil {
			if vSrc := cfg.Providers[route.Vision.Provider]; vSrc != nil {
				if vSrc.IsEnabled() {
					vpCopy := *vSrc
					m.VisionProvider = &vpCopy
					m.VisionModel = route.Vision.Model
				} else {
					// vision provider 被禁用：标记后让 main.go 把图片块
					// 记为识别失败。vision 不走候选循环，这是它的唯一落点。
					m.VisionDisabled = true
					m.VisionModel = route.Vision.Model
				}
			}
		}
		return m, routeIndex
	}
	return nil, -1
}

// CandidateForProvider 按 Provider 级配置构造隔离调试所需的单候选。
// model 会按真实路由路径处理 [1M] 本地标记；Provider 级覆盖与三层解析共用同一实现。
func CandidateForProvider(provider *config.Provider, model string) Candidate {
	if provider == nil {
		return Candidate{}
	}
	upstreamModel, marker, hasOneM := SplitOneMSuffix(model)
	candidate := buildCandidate(config.Target{}, config.Route{}, provider, upstreamModel, marker, hasOneM)
	// Provider 调试是隔离单发，不运行 Provider 配置中的本地重试。
	candidate.LocalRetryMax = 0
	candidate.LocalRetryIntervalMs = 0
	return candidate
}

func buildCandidate(target config.Target, route config.Route, provider *config.Provider, upstreamModel, oneMMarker string, hasOneM bool) Candidate {
	// 先形成有效协议视图，再合并扩展，避免跨协议重新带入提供商私有字段。
	pCopy := config.ProviderWithInheritance(provider, target.Format, target.InheritProviderHeaders, target.InheritProviderBody)
	targetModel := target.Model
	if targetModel == "" {
		targetModel = upstreamModel
	}
	contextWindow := resolveContextWindow(target, route, provider)
	estimator := target.TokenEstimator
	if estimator == "" {
		estimator = route.TokenEstimator
	}
	if estimator == "" {
		estimator = provider.TokenEstimator
	}
	if estimator == "" {
		estimator = config.TokenEstimatorHeuristic
	}
	if hasOneM {
		// 旧模式保持 [1M] 的覆盖语义。显式分词预算不因客户端标记突破已配置的上限。
		oneMWindow := OneMContextWindow
		if estimator != config.TokenEstimatorO200K || contextWindow == nil || *contextWindow > oneMWindow {
			contextWindow = &oneMWindow
		}
		if pCopy.OneMContext == config.OneMContextPreserve {
			targetModel += oneMMarker
		}
	}
	localRetryMax, localRetryIntervalMs := resolveLocalRetry(target, route, provider)
	localRetryMode := resolveLocalRetryMode(target, route)
	return Candidate{
		Provider:               pCopy,
		TargetModel:            targetModel,
		Disabled:               !target.IsEnabled(),
		TimeoutMode:            resolveTimeoutMode(target, route),
		MaxTokens:              resolveMaxTokens(target, route, provider),
		ContextWindow:          contextWindow,
		TokenEstimator:         estimator,
		ExtraBody:              resolveExtraBody(target, route, pCopy),
		LocalRetryMax:          localRetryMax,
		LocalRetryIntervalMs:   localRetryIntervalMs,
		LocalRetryMode:         localRetryMode,
		DisableStream:          target.DisableStream,
		MergeToolAdditions:     target.MergeToolAdditions,
		EncryptedContentPolicy: resolveEncryptedContentPolicy(target, pCopy),
		MaxReasoningEffort:     resolveMaxReasoningEffort(target, provider),
	}
}

// 同一层新策略优先于旧开关，跨层则总是候选优先（包括旧配置显式 false）。
func resolveEncryptedContentPolicy(target config.Target, p *config.Provider) string {
	if p.Format != "openai-responses" {
		return config.EncryptedContentPreserve
	}
	if target.EncryptedContentPolicy != "" {
		return target.EncryptedContentPolicy
	}
	if target.StripEncryptedContent == nil && p.EncryptedContentPolicy != "" {
		return p.EncryptedContentPolicy
	}
	if config.BoolOr(target.StripEncryptedContent, p.StripEncryptedContent) {
		return config.EncryptedContentStrip
	}
	return config.EncryptedContentPreserve
}

// resolveMaxReasoningEffort 按优先级 target > provider 合成该候选的思考强度上限。
func resolveMaxReasoningEffort(target config.Target, provider *config.Provider) string {
	if target.MaxReasoningEffort != "" {
		return target.MaxReasoningEffort
	}
	if provider != nil {
		return provider.MaxReasoningEffort
	}
	return ""
}

func resolveTimeoutMode(target config.Target, route config.Route) string {
	if target.TimeoutMode != "" {
		return target.TimeoutMode
	}
	if route.TimeoutMode != "" {
		return route.TimeoutMode
	}
	return config.TimeoutModeGlobal
}

func resolveLocalRetryMode(target config.Target, route config.Route) string {
	for _, retry := range []*config.LocalRetry{target.LocalRetry, route.LocalRetry} {
		if retry != nil && retry.Mode != "" {
			return retry.Mode
		}
	}
	return config.LocalRetryModeLimited
}

// resolveLocalRetry 按字段级优先级 target > route > provider 合成本地重试配置。
// 显式 MaxRetries: 0 会覆盖下层开启值；未指定 intervalMs 时使用固定默认间隔。
func resolveLocalRetry(target config.Target, route config.Route, provider *config.Provider) (maxRetries int, intervalMs int) {
	intervalMs = config.DefaultLocalRetryIntervalMs

	for _, retry := range []*config.LocalRetry{target.LocalRetry, route.LocalRetry, provider.LocalRetry} {
		if retry != nil && retry.MaxRetries != nil {
			if *retry.MaxRetries > 0 {
				maxRetries = *retry.MaxRetries
			}
			break
		}
	}
	for _, retry := range []*config.LocalRetry{target.LocalRetry, route.LocalRetry, provider.LocalRetry} {
		if retry != nil && retry.IntervalMs != nil {
			intervalMs = *retry.IntervalMs
			break
		}
	}
	return maxRetries, intervalMs
}

// resolveMaxTokens 按优先级 target > route > provider 合成该候选的输出上限。
// 三层都未配置时返回 nil，由网关全局默认 32768 兜底。
func resolveMaxTokens(target config.Target, route config.Route, provider *config.Provider) *int {
	if target.MaxTokens != nil {
		return target.MaxTokens
	}
	if route.MaxTokens != nil {
		return route.MaxTokens
	}
	return provider.MaxTokens
}

// resolveContextWindow 按优先级 target > route > provider 合成该候选的上下文窗口。
// 三层都未配置时返回 nil，由调用方跳过预算估算与裁决。
func resolveContextWindow(target config.Target, route config.Route, provider *config.Provider) *int {
	if target.ContextWindow != nil {
		return target.ContextWindow
	}
	if route.ContextWindow != nil {
		return route.ContextWindow
	}
	return provider.ContextWindow
}

// resolveExtraBody 按键叠加 provider → route → target 合成该候选的 extraBody，
// 同名键后者胜出（target > route > provider）。与 maxTokens 的整值覆盖不同：
// extraBody 是一袋独立字段，叠加让 provider 声明的公共字段（如 enable_thinking）
// 无需在每个 target 重抄，target 只写它要额外覆盖的键。
//
// 返回全新 map，不引用任何一层的原始 map：候选的 Provider 是值拷贝但 map 是
// 引用，就地改会污染共享配置，也会让并发请求互相看到对方的写入。三层都为空时
// 返回 nil，与「未配置」逐字节等价。
func resolveExtraBody(target config.Target, route config.Route, provider *config.Provider) map[string]any {
	if len(provider.ExtraBody) == 0 && len(route.ExtraBody) == 0 && len(target.ExtraBody) == 0 {
		return nil
	}
	merged := make(map[string]any, len(provider.ExtraBody)+len(route.ExtraBody)+len(target.ExtraBody))
	for k, v := range provider.ExtraBody {
		merged[k] = v
	}
	for k, v := range route.ExtraBody {
		merged[k] = v
	}
	for k, v := range target.ExtraBody {
		merged[k] = v
	}
	return merged
}

// OneMContextMarker 是 Claude Code 声明 100 万上下文的本地标记。
const OneMContextMarker = "[1m]"

// OneMContextWindow 是带该标记时视为的窗口值。
const OneMContextWindow = 1_000_000

// StripOneMSuffix 剥离模型名尾部的 [1M] 标记（大小写不敏感，容忍标记前的空格）。
// 返回 (剥离后的模型名, 是否带有该标记)。无标记时原样返回。
func StripOneMSuffix(model string) (string, bool) {
	stripped, _, has := SplitOneMSuffix(model)
	return stripped, has
}

// SplitOneMSuffix 在 StripOneMSuffix 之外额外返回客户端原样书写的标记文本。
//
// 需要原始文本而非固定常量：转发给 preserve 型上游时要把标记拼回 model 名，
// 而中转站的识别逻辑不可知，客户端写 [1M] 就还它 [1M]、写 [1m] 就还 [1m]，
// 不做大小写归一化，最大保真。标记前的空格不保留——那只是容错，不是语义。
// 无标记时 marker 为空字符串。
func SplitOneMSuffix(model string) (stripped, marker string, has bool) {
	if !strings.HasSuffix(strings.ToLower(model), OneMContextMarker) {
		return model, "", false
	}
	cut := len(model) - len(OneMContextMarker)
	marker = model[cut:]
	stripped = strings.TrimRightFunc(model[:cut], unicode.IsSpace)
	return stripped, marker, true
}

// ResolveAPIKey 优先用 provider.apiKey，否则从请求头提取（x-api-key 或 Bearer）。
func ResolveAPIKey(p *config.Provider, h http.Header) string {
	k, _ := ResolveAPIKeyWithSource(p, h)
	return k
}

// ResolveAPIKeyWithSource 与 ResolveAPIKey 行为一致，但额外返回 key 的来源。
// 返回值:
// - string: 解析到的 key，未命中则空
// - string: key 来源，provider / x-api-key / authorization / none
func ResolveAPIKeyWithSource(p *config.Provider, h http.Header) (string, string) {
	if p.APIKey != "" {
		return p.APIKey, "provider"
	}
	if k := h.Get("x-api-key"); k != "" {
		return k, "x-api-key"
	}
	auth := h.Get("authorization")
	auth = strings.TrimSpace(auth)
	if auth == "" {
		return "", "none"
	}
	low := strings.ToLower(auth)
	if strings.HasPrefix(low, "bearer ") {
		auth = strings.TrimSpace(auth[len("bearer "):])
	}
	if auth == "" {
		return "", "none"
	}
	return auth, "authorization"
}

// globMatch 实现 minimatch 子集：支持 * 与 ?，足够覆盖路由场景（claude-opus* 等）。
func globMatch(pattern, s string) bool {
	// 经典动态规划通配匹配
	pi, si := 0, 0
	star, mark := -1, 0
	for si < len(s) {
		if pi < len(pattern) && (pattern[pi] == s[si] || pattern[pi] == '?') {
			pi++
			si++
		} else if pi < len(pattern) && pattern[pi] == '*' {
			star = pi
			mark = si
			pi++
		} else if star != -1 {
			pi = star + 1
			mark++
			si = mark
		} else {
			return false
		}
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}

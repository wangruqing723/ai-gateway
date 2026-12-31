package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"ai-gateway/internal/breaker"
	"ai-gateway/internal/config"
	"ai-gateway/internal/converter"
	"ai-gateway/internal/httpclient"
	"ai-gateway/internal/metrics"
	"ai-gateway/internal/proxy"
	"ai-gateway/internal/redaction"
	"ai-gateway/internal/router"
)

// compiledRuntimePolicy 是一份已编译的运行时脱敏策略。
// 编译后的正则 / 词表 / neverMask 均为只读，可被并发请求安全复用。
type compiledRuntimePolicy struct {
	name     string
	cfg      *config.RedactionPolicy
	compiled *redaction.CompiledPolicy
	engine   *redaction.Engine
	semantic redaction.SemanticDetector
}

// redactionManager 持有运行时脱敏配置与进程内兜底还原表。
// 配置热重载时原子替换策略快照，但保留 Vault 实例与既有映射，
// 保证正在进行的多轮对话不断链。
type redactionManager struct {
	mu            sync.RWMutex
	enabled       bool
	defaultPolicy string
	policies      map[string]*compiledRuntimePolicy
	vault         *redaction.Vault
	metrics       *metrics.Collector
}

func newRedactionManager(collector *metrics.Collector) *redactionManager {
	return &redactionManager{
		policies: make(map[string]*compiledRuntimePolicy),
		metrics:  collector,
	}
}

// Reconcile 原子编译全部策略并替换运行时快照。任一策略编译失败时返回错误且
// 保留旧策略，避免热重载留下半成品配置。
func (m *redactionManager) Reconcile(cfg *config.Config, httpPool *httpclient.Pool) error {
	enabled := false
	defaultPolicy := ""
	maxEntries := config.DefaultRedactionVaultMaxEntries
	ttlSeconds := config.DefaultRedactionVaultTTLSeconds
	var policiesCfg map[string]*config.RedactionPolicy
	if cfg != nil {
		enabled = cfg.Redaction.Enabled
		defaultPolicy = cfg.Redaction.DefaultPolicy
		maxEntries = cfg.Redaction.MaxEntries()
		ttlSeconds = cfg.Redaction.TTLSeconds()
		policiesCfg = cfg.Redaction.Policies
	}

	if m.vault == nil {
		// 首次创建时按配置建表；后续热重载保留同一实例与既有映射，
		// 即使上限 / TTL 变化也不丢正在进行的多轮会话。
		vault, err := redaction.NewVault(maxEntries, time.Duration(ttlSeconds)*time.Second)
		if err != nil {
			return err
		}
		m.mu.Lock()
		if m.vault == nil {
			m.vault = vault
		}
		m.mu.Unlock()
	}
	m.mu.RLock()
	vault := m.vault
	m.mu.RUnlock()

	compiled := make(map[string]*compiledRuntimePolicy, len(policiesCfg))
	for name, policy := range policiesCfg {
		rp, err := compileRuntimePolicy(name, policy, cfg, httpPool, vault)
		if err != nil {
			return fmt.Errorf("编译脱敏策略 %q 失败: %w", name, err)
		}
		compiled[name] = rp
	}

	m.mu.Lock()
	m.enabled = enabled
	m.defaultPolicy = defaultPolicy
	m.policies = compiled
	m.mu.Unlock()

	if m.metrics != nil {
		m.metrics.SetRedactionStatus(enabled, vault.Len)
	}
	return nil
}

// compileRuntimePolicy 把 internal/config 的策略模型转换为底层 redaction 包的可执行对象。
func compileRuntimePolicy(name string, policy *config.RedactionPolicy, cfg *config.Config, httpPool *httpclient.Pool, vault *redaction.Vault) (*compiledRuntimePolicy, error) {
	if policy == nil {
		return nil, errors.New("脱敏策略不能为空")
	}
	spec := configPolicyToSpec(name, policy)
	compiled, err := redaction.CompilePolicy(spec)
	if err != nil {
		return nil, err
	}
	semantic, err := buildSemanticDetector(cfg, policy, httpPool)
	if err != nil {
		return nil, err
	}
	return &compiledRuntimePolicy{
		name:     name,
		cfg:      policy,
		compiled: compiled,
		engine:   redaction.NewEngine(compiled, vault),
		semantic: semantic,
	}, nil
}

// configPolicyToSpec 把配置层策略映射为底层 PolicySpec。
func configPolicyToSpec(name string, policy *config.RedactionPolicy) redaction.PolicySpec {
	spec := redaction.PolicySpec{
		Name:             name,
		Description:      policy.Description,
		SkipSystem:       policy.SkipSystem,
		OrphanToolAction: policy.OrphanAction(),
		FailMode:         policy.FailureMode(),
	}
	if policy.InjectPreserveHint != nil {
		hint := *policy.InjectPreserveHint
		spec.InjectPreserveHint = &hint
	} else {
		hint := policy.PreserveHint()
		spec.InjectPreserveHint = &hint
	}

	categories := make(map[string]redaction.Action, len(redaction.KnownCategories()))
	for _, category := range redaction.KnownCategories() {
		categories[category] = redaction.Action(policy.CategoryAction(category))
	}
	spec.Categories = categories

	for _, word := range policy.CustomWords {
		action := word.Action
		if action == "" {
			action = config.RedactionActionMask
		}
		spec.CustomWords = append(spec.CustomWords, redaction.CustomWordSpec{
			Value:      word.Value,
			IgnoreCase: word.IgnoreCase,
			WholeWord:  word.WholeWord,
			Action:     redaction.Action(action),
		})
	}
	for _, rule := range policy.CustomRules {
		action := rule.Action
		if action == "" {
			action = config.RedactionActionMask
		}
		spec.CustomRules = append(spec.CustomRules, redaction.CustomRuleSpec{
			Name:    rule.Name,
			Prefix:  rule.Prefix,
			Pattern: rule.Pattern,
			Action:  redaction.Action(action),
		})
	}
	for _, entry := range policy.NeverMask {
		spec.NeverMask = append(spec.NeverMask, redaction.NeverMaskSpec{
			Value:   entry.Value,
			IsRegex: entry.IsRegex,
		})
	}
	return spec
}

// buildSemanticDetector 按需构建 Layer 2 语义检测适配器，并套上文本块级偏移缓存。
func buildSemanticDetector(cfg *config.Config, policy *config.RedactionPolicy, httpPool *httpclient.Pool) (redaction.SemanticDetector, error) {
	if policy == nil || policy.Semantic == nil || !policy.Semantic.Enabled {
		return nil, nil
	}
	s := policy.Semantic
	timeout := time.Duration(s.Timeout()) * time.Millisecond
	switch s.Mode {
	case config.RedactionSemanticModeNERHTTP:
		var client *http.Client
		if httpPool != nil {
			client = httpPool.Default()
		}
		detector := redaction.NewNERHTTPDetector(redaction.NERHTTPOptions{
			Endpoint:        s.Endpoint,
			Timeout:         timeout,
			MinScore:        s.MinConfidence(),
			Client:          client,
			FallbackToRules: s.FallbackToRules,
		})
		return redaction.NewCachedSemanticDetector(detector, 0, 0), nil
	case config.RedactionSemanticModeProvider:
		if cfg == nil {
			return nil, errors.New("语义检测缺少配置上下文")
		}
		provider := cfg.Providers[s.Provider]
		if provider == nil {
			return nil, fmt.Errorf("语义检测引用了不存在的 Provider: %s", s.Provider)
		}
		var client *http.Client
		if httpPool != nil {
			if c, err := httpPool.For(provider.Proxy); err == nil {
				client = c
			}
		}
		detector := redaction.NewProviderLLMDetector(redaction.ProviderLLMOptions{
			Format:          provider.Format,
			BaseURL:         provider.BaseURL,
			Model:           s.Model,
			APIKey:          semanticProviderAPIKey(provider),
			Timeout:         timeout,
			MinScore:        s.MinConfidence(),
			Client:          client,
			FallbackToRules: s.FallbackToRules,
		})
		return redaction.NewCachedSemanticDetector(detector, 0, 0), nil
	default:
		return nil, fmt.Errorf("不支持的语义检测模式 %q", s.Mode)
	}
}

func semanticProviderAPIKey(p *config.Provider) string {
	if p == nil {
		return ""
	}
	if p.APIKey != "" {
		return p.APIKey
	}
	for _, key := range p.APIKeys {
		if key.IsEnabled() {
			return key.Value
		}
	}
	return ""
}

// ResolvePolicy 解析候选最终生效的运行时策略。
// 全局关闭、未绑定或策略不存在时返回 (nil, "")。
func (m *redactionManager) ResolvePolicy(cfg *config.Config, provider *config.Provider, route *config.Route, target *config.Target) (*compiledRuntimePolicy, string) {
	if m == nil || cfg == nil || !cfg.Redaction.Enabled {
		return nil, ""
	}
	m.mu.RLock()
	enabled := m.enabled
	policies := m.policies
	m.mu.RUnlock()
	if !enabled {
		return nil, ""
	}
	name := config.ResolveRedactionPolicyName(cfg, provider, route, target)
	if name == "" {
		return nil, ""
	}
	policy := policies[name]
	if policy == nil {
		return nil, ""
	}
	return policy, name
}

// Enabled 返回最近一次 Reconcile 同步的全局开关。
func (m *redactionManager) Enabled() bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.enabled
}

// VaultLen 返回兜底还原表当前未过期条目数。
func (m *redactionManager) VaultLen() int {
	if m == nil {
		return 0
	}
	m.mu.RLock()
	vault := m.vault
	m.mu.RUnlock()
	return vault.Len()
}

// ClearVault 清空兜底还原表并返回清空前的条目数。
func (m *redactionManager) ClearVault() int {
	if m == nil {
		return 0
	}
	m.mu.RLock()
	vault := m.vault
	m.mu.RUnlock()
	return vault.Clear()
}

// vault 返回当前进程兜底还原表；仅同包运行时使用。
func (m *redactionManager) vaultRef() *redaction.Vault {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.vault
}

// ensureRedaction 延迟初始化脱敏管理器，兼容只构造 server 字面量的测试场景。
func (s *server) ensureRedaction(cfg *config.Config) *redactionManager {
	s.redactionInit.Do(func() {
		if s.redaction == nil {
			m := newRedactionManager(s.metrics)
			if err := m.Reconcile(cfg, s.httpPool); err != nil {
				logSystem("初始化脱敏管理器失败: %s", err)
			}
			s.redaction = m
		}
	})
	return s.redaction
}

// findCandidateRedactionBinding 按候选归属查找其 route / target 绑定对象。
// providerOnly 为 true（调试控制台 Provider 模式）时不参与路由查找。
func findCandidateRedactionBinding(cfg *config.Config, providerName, targetModel, routeMatch string, providerOnly bool) (*config.Route, *config.Target) {
	if cfg == nil || providerOnly {
		return nil, nil
	}
	var route *config.Route
	if routeMatch != "" {
		for i := range cfg.Routes {
			if cfg.Routes[i].IsEnabled() && cfg.Routes[i].Match == routeMatch {
				route = &cfg.Routes[i]
				break
			}
		}
	} else {
		for i := range cfg.Routes {
			r := &cfg.Routes[i]
			if !r.IsEnabled() {
				continue
			}
			for _, t := range r.TargetList() {
				if t.Provider == providerName && (t.Model == targetModel || t.Model == "" || targetModel == "") {
					route = r
					break
				}
			}
			if route != nil {
				break
			}
		}
	}
	if route == nil {
		return nil, nil
	}
	var target *config.Target
	for _, t := range route.TargetList() {
		if t.Provider != providerName {
			continue
		}
		if t.Model == targetModel || t.Model == "" || targetModel == "" {
			copied := t
			target = &copied
			break
		}
	}
	if target == nil {
		for _, t := range route.TargetList() {
			if t.Provider == providerName {
				copied := t
				target = &copied
				break
			}
		}
	}
	return route, target
}

// redactionTerminal 描述一次需要在候选循环内立即终止的脱敏终态。
type redactionTerminal struct {
	status     int
	errType    string
	message    string
	blocked    bool
	failClosed bool
}

// candidateRedactionState 保存单个候选在本地重试 / 密钥切换 / 账户切换之间复用的脱敏结果。
type candidateRedactionState struct {
	prepared bool
	active   bool
	rerouted bool

	candidateProviderName string
	policyName            string
	policy                *compiledRuntimePolicy
	summary               *metrics.RedactionSummary
	table                 *redaction.RequestTable
	vault                 *redaction.Vault
	body                  []byte
	headerValue           string
	headerHits            int
	orphanAction          string

	rerouteProviderName    string
	rerouteModel           string
	rerouteProvider        *config.Provider
	rerouteCandidate       router.Candidate
	rerouteBody            []byte
	rerouteBuilt           bool
	rerouteGlobalHeaders   map[string]string
	rerouteGlobalUserAgent string
	rerouteBreakerBorrowed bool

	terminal      *redactionTerminal
	totalDuration time.Duration
}

// prepareCandidateRedaction 在候选上游请求体构造完成后、正式转发前执行脱敏决策：
//   - 未启用 / 未绑定策略：跳过，明文转发；
//   - 开启本地分流且命中任意敏感信息：标记 rerouted，后续改发本地受信任目标；
//   - 命中 block 类别：400 redaction_blocked；
//   - 引擎 / Layer 2 异常：按 failMode 返回 503 或放行原请求；
//   - 常规命中：原地替换为占位符并生成请求级还原表。
func (s *server) prepareCandidateRedaction(st *candidateRedactionState, r *http.Request, cfg *config.Config, provider *config.Provider, targetModel, routeMatch string, providerOnly, diagnostic bool, upstreamFormat string, upstreamBody []byte, reqID string) {
	if st == nil || st.prepared {
		return
	}
	st.prepared = true
	if provider != nil {
		st.candidateProviderName = provider.Name
	}
	if cfg == nil || !cfg.Redaction.Enabled || provider == nil {
		return
	}
	mgr := s.ensureRedaction(cfg)
	if mgr == nil {
		return
	}
	route, target := findCandidateRedactionBinding(cfg, provider.Name, targetModel, routeMatch, providerOnly)
	pol, name := mgr.ResolvePolicy(cfg, provider, route, target)
	if pol == nil || name == "" {
		return
	}
	st.policy = pol
	st.policyName = name
	st.vault = mgr.vaultRef()
	st.orphanAction = pol.compiled.OrphanToolAction()

	summary := &metrics.RedactionSummary{
		Policy:       name,
		OrphanAction: st.orphanAction,
	}
	st.summary = summary
	start := time.Now()
	defer func() {
		st.totalDuration += time.Since(start)
		summary.DurationMs = st.totalDuration.Milliseconds()
	}()

	// 在分流干跑与正式脱敏前清理历史标记。查询真实 Vault，不能用干跑的临时表，
	// 也不能在本轮脱敏后清理，否则会误删刚生成的不可逆掩码。
	upstreamBody, _, err := redaction.SanitizeOrphanPlaceholdersJSON(upstreamFormat, upstreamBody, pol.compiled.SkipSystem(), nil, st.vault)
	if err != nil {
		if pol.compiled.FailMode() == "open" {
			logf(reqID, "清理历史脱敏占位符异常，按 fail-open 策略放行原请求: %s", err.Error())
			return
		}
		s.markRedactionFailure(st, err, reqID)
		return
	}

	rerouteCfg := pol.cfg.Reroute
	if rerouteCfg != nil && rerouteCfg.Enabled {
		// 干跑使用独立临时 Engine / Vault，绝不污染全局还原表。
		tmpVault, err := redaction.NewVault(16, time.Minute)
		if err != nil {
			s.markRedactionFailure(st, err, reqID)
			return
		}
		tmpEngine := redaction.NewEngine(pol.compiled, tmpVault)
		tmpTable := redaction.NewRequestTable(tmpVault)
		dryRes, dryErr := redaction.MaskRequestJSON(r.Context(), upstreamFormat, upstreamBody, tmpEngine, tmpTable, pol.semantic)
		if dryErr != nil {
			var blockedErr *redaction.BlockedError
			if errors.As(dryErr, &blockedErr) {
				mergeMaskResult(summary, dryRes)
				summary.Blocked = true
				st.terminal = blockedTerminal(blockedErr.Kind)
				st.headerValue = "blocked"
				st.headerHits = summary.HitCount
				return
			}
			if pol.compiled.FailMode() != "open" {
				s.markRedactionFailure(st, dryErr, reqID)
				return
			}
			// fail-open：分流检测异常时放行原始请求，不再做第二次扫描。
			logf(reqID, "脱敏分流检测异常，按 fail-open 策略放行原请求: %s", dryErr.Error())
			return
		} else {
			mergeMaskResult(summary, dryRes)
			if dryRes.HitCount > 0 {
				// 命中任意敏感信息：转向本地受信任目标，明文转发且不启响应还原。
				st.active = true
				st.rerouted = true
				st.headerValue = "rerouted"
				st.headerHits = dryRes.HitCount
				summary.Applied = true
				summary.ReroutedTo = strings.TrimSpace(rerouteCfg.Provider) + "/" + strings.TrimSpace(rerouteCfg.Model)
				if strings.TrimSpace(rerouteCfg.Provider) == "" || strings.TrimSpace(rerouteCfg.Model) == "" {
					st.terminal = rerouteFailedTerminal()
					summary.FailClosed = true
					return
				}
				rerouteProvider := cfg.Providers[rerouteCfg.Provider]
				if rerouteProvider == nil || !rerouteProvider.IsEnabled() {
					st.terminal = rerouteFailedTerminal()
					summary.FailClosed = true
					return
				}
				providerCopy := *rerouteProvider
				if providerCopy.Name == "" {
					providerCopy.Name = rerouteCfg.Provider
				}
				st.rerouteProviderName = providerCopy.Name
				st.rerouteModel = rerouteCfg.Model
				if s.breaker != nil && !diagnostic {
					allowed, _ := s.breaker.Allow(providerCopy.Name)
					if !allowed {
						st.terminal = rerouteFailedTerminal()
						summary.FailClosed = true
						return
					}
					st.rerouteBreakerBorrowed = true
				}
				cand := router.CandidateForProvider(&providerCopy, rerouteCfg.Model)
				cand.Provider = &providerCopy
				st.rerouteProvider = &providerCopy
				st.rerouteCandidate = cand
				return
			}
		}
	}

	table := redaction.NewRequestTable(st.vault)
	res, err := redaction.MaskRequestJSON(r.Context(), upstreamFormat, upstreamBody, pol.engine, table, pol.semantic)
	if err != nil {
		var blockedErr *redaction.BlockedError
		if errors.As(err, &blockedErr) {
			mergeMaskResult(summary, res)
			summary.Blocked = true
			st.terminal = blockedTerminal(blockedErr.Kind)
			st.headerValue = "blocked"
			st.headerHits = summary.HitCount
			return
		}
		if pol.compiled.FailMode() == "open" {
			logf(reqID, "脱敏处理异常，按 fail-open 策略放行原请求: %s", err.Error())
			return
		}
		s.markRedactionFailure(st, err, reqID)
		return
	}
	mergeMaskResult(summary, res)
	st.active = true
	st.table = table
	st.body = res.Body
	summary.Applied = true
	if res.HitCount > 0 {
		st.headerHits = res.HitCount
		if hasReplacementHit(res.Matches) {
			st.headerValue = "applied"
		} else {
			st.headerValue = "warn"
		}
	} else {
		st.headerValue = "applied"
	}
}

func blockedTerminal(kind string) *redactionTerminal {
	return &redactionTerminal{
		status:  http.StatusBadRequest,
		errType: "redaction_blocked",
		message: fmt.Sprintf("请求命中脱敏阻断类别（%s），已拒绝发送", kind),
		blocked: true,
	}
}

func rerouteFailedTerminal() *redactionTerminal {
	return &redactionTerminal{
		status:     http.StatusServiceUnavailable,
		errType:    "redaction_reroute_failed",
		message:    "敏感请求本地分流目标不可用或转发失败，已按 Fail-Closed 策略阻断",
		failClosed: true,
	}
}

func (s *server) markRedactionFailure(st *candidateRedactionState, err error, reqID string) {
	if st == nil {
		return
	}
	if st.summary != nil {
		st.summary.FailClosed = true
	}
	logf(reqID, "脱敏处理失败，按 Fail-Closed 阻断: %s", err.Error())
	st.terminal = &redactionTerminal{
		status:     http.StatusServiceUnavailable,
		errType:    "redaction_failed",
		message:    "脱敏处理失败，已按 Fail-Closed 策略阻断请求",
		failClosed: true,
	}
}

func mergeMaskResult(summary *metrics.RedactionSummary, res redaction.RequestMaskResult) {
	if summary == nil {
		return
	}
	summary.HitCount += res.HitCount
	const maxRedactionHitDetails = 50
	for _, hit := range res.Matches {
		if len(summary.HitDetails) < maxRedactionHitDetails {
			preview := hit.LogPreview
			if preview == "" {
				preview = "****"
			}
			summary.HitDetails = append(summary.HitDetails, metrics.RedactionHitDetail{
				Kind: hit.Kind, Action: string(hit.Action), Preview: preview, Placeholder: hit.Placeholder,
			})
		} else {
			summary.HitDetailsOmitted++
		}
	}
	for kind, count := range res.KindCounts {
		if count <= 0 {
			continue
		}
		if summary.KindCounts == nil {
			summary.KindCounts = make(map[string]int)
		}
		summary.KindCounts[kind] += count
	}
	if res.Layer2Used {
		summary.Layer2Used = true
	}
}

func hasReplacementHit(matches []redaction.Match) bool {
	for _, m := range matches {
		switch m.Action {
		case redaction.ActionMask, redaction.ActionRedact, redaction.ActionBlock:
			return true
		}
	}
	return false
}

// writeRedactionTerminal 写出脱敏安全终态，并归还候选已借出的熔断探针。
func (s *server) writeRedactionTerminal(w http.ResponseWriter, in *forwardAttemptInput, st *candidateRedactionState) forwardAttemptOutcome {
	term := st.terminal
	if term == nil {
		return forwardAttemptOutcome{}
	}
	if in.reqLog != nil {
		if st.summary != nil {
			in.reqLog.Redaction = st.summary
		}
		in.reqLog.ErrorSource = "gateway"
		in.reqLog.ErrorCategory = term.errType
		in.reqLog.Error = term.message
	}
	if in.detail != nil {
		in.detail.Kind = "redaction"
		in.detail.Outcome = "blocked"
		if !term.blocked {
			in.detail.Outcome = "failed"
		}
		in.detail.Reason = term.errType
		in.detail.Error = term.message
	}
	if term.blocked {
		w.Header().Set("x-ai-gateway-redaction", "blocked")
		if st.headerHits > 0 {
			w.Header().Set("x-ai-gateway-redaction-hits", strconv.Itoa(st.headerHits))
		}
	}
	writeJSONError(w, term.status, term.errType, term.message)
	if !in.diagnostic && s.breaker != nil {
		if st.candidateProviderName != "" {
			s.breaker.Report(st.candidateProviderName, breaker.OutcomeIgnored)
		}
		if st.rerouteBreakerBorrowed && st.rerouteProviderName != "" {
			s.breaker.Report(st.rerouteProviderName, breaker.OutcomeIgnored)
			st.rerouteBreakerBorrowed = false
		}
	}
	trail := ""
	if st.candidateProviderName != "" {
		trail = st.candidateProviderName + ":" + term.errType
	} else {
		trail = term.errType
	}
	return forwardAttemptOutcome{
		trail:             trail,
		breakerOutcome:    breaker.OutcomeIgnored,
		redactionTerminal: true,
	}
}

// failReroute 把本地分流目标失败收敛为固定 503 终态，绝不回退公网候选。
func (s *server) failReroute(w http.ResponseWriter, in *forwardAttemptInput, st *candidateRedactionState) forwardAttemptOutcome {
	if st.summary != nil {
		st.summary.FailClosed = true
	}
	st.terminal = rerouteFailedTerminal()
	return s.writeRedactionTerminal(w, in, st)
}

// buildRerouteUpstreamBody 按本地分流 Provider 的协议构造原始明文请求体。
// 与原候选的通路一致：同协议透传保留客户端原始字段，跨协议由内部格式转换。
func (s *server) buildRerouteUpstreamBody(in *forwardAttemptInput, st *candidateRedactionState) ([]byte, map[string]string, string, error) {
	p := st.rerouteProvider
	cand := st.rerouteCandidate
	targetModel := st.rerouteModel
	if p == nil {
		return nil, nil, "", errors.New("分流目标 Provider 为空")
	}
	isPassthrough := converter.IsPassthrough(p.Format, in.clientFormat)
	if in.internal.Err != nil && !isPassthrough {
		return nil, nil, "", in.internal.Err
	}
	var (
		upstreamMap map[string]any
		err         error
	)
	if isPassthrough {
		upstreamMap = make(map[string]any, len(in.rawBody)+1)
		for key, value := range in.rawBody {
			upstreamMap[key] = value
		}
		upstreamMap["model"] = targetModel
		if in.needVision {
			var translated map[string]any
			if p.Format == "anthropic" {
				translated = converter.ToAnthropicBody(in.internal, targetModel)
				upstreamMap["messages"] = mergeTranslatedMessageContent(in.rawBody["messages"], translated["messages"])
			} else if p.Format == "openai" {
				translated = converter.ToOpenAIChatBody(in.internal, targetModel)
				upstreamMap["messages"] = mergeTranslatedMessageContent(in.rawBody["messages"], translated["messages"])
			} else {
				translated = converter.ToOpenAIResponsesBody(in.internal, targetModel)
				upstreamMap["input"] = mergeTranslatedResponsesInput(in.rawBody["input"], translated["input"])
			}
		}
		if p.Format == "anthropic" && cand.MergeToolAdditions {
			converter.MergeAnthropicToolAdditions(upstreamMap)
		}
	} else {
		switch p.Format {
		case "anthropic":
			upstreamMap, err = converter.ToAnthropicBodyChecked(in.internal, targetModel)
		case "openai":
			upstreamMap, err = converter.ToOpenAIChatBodyChecked(in.internal, targetModel)
		case "gemini":
			upstreamMap, err = converter.ToGeminiBodyChecked(in.internal, targetModel)
		default:
			upstreamMap, err = converter.ToOpenAIResponsesBodyChecked(in.internal, targetModel)
		}
		if err != nil {
			return nil, nil, "", err
		}
	}
	if cand.MaxTokens != nil {
		converter.OverrideMaxTokens(upstreamMap, p.Format, *cand.MaxTokens)
	} else {
		converter.EnsureMaxTokens(upstreamMap, p.Format)
	}
	var (
		globalExtras    *config.UpstreamExtras
		globalHeaders   map[string]string
		globalUserAgent string
	)
	if in.cfg != nil {
		globalExtras = in.cfg.GlobalUpstreamExtras.ForFormat(p.Format)
		globalUserAgent = in.cfg.GlobalUserAgentForFormat(p.Format)
	}
	if globalExtras != nil {
		globalHeaders = globalExtras.ActiveHeaders()
		proxy.ApplyExtraBody(upstreamMap, globalExtras.ActiveBody())
	}
	proxy.ApplyExtraBody(upstreamMap, cand.ExtraBody)
	if in.debugReasoningEffort != "" {
		converter.OverrideReasoningEffort(upstreamMap, p.Format, targetModel, in.debugReasoningEffort)
	}
	if cand.MaxReasoningEffort != "" {
		converter.ClampReasoningEffort(upstreamMap, p.Format, cand.MaxReasoningEffort)
	}
	if cand.StripEncryptedContent {
		converter.StripResponsesEncryptedContent(upstreamMap)
	}
	if cand.DisableStream && p.Format != "gemini" {
		upstreamMap["stream"] = false
		delete(upstreamMap, "stream_options")
	}
	if p.AuthType == "chatgptOAuth" {
		upstreamMap["stream"] = true
		upstreamMap["store"] = false
		if _, stripErr := converter.StripUnsupportedCodexResponsesFields(upstreamMap); stripErr != nil {
			return nil, nil, "", stripErr
		}
	}
	body, err := json.Marshal(upstreamMap)
	if err != nil {
		return nil, nil, "", err
	}
	// 本地分流从原始请求按目标协议重建，保留明文但不能重新带入历史孤儿标记。
	body, _, err = redaction.SanitizeOrphanPlaceholdersJSON(p.Format, body, st.policy.compiled.SkipSystem(), nil, st.vault)
	if err != nil {
		return nil, nil, "", err
	}
	return body, globalHeaders, globalUserAgent, nil
}

// rerouteResponseWriter 缓冲本地分流响应，直到确认 2xx 再提交给客户端。
// 上游错误 / 连接失败 / 队列失败时可安全丢弃已缓冲内容并改写为 503 redaction_reroute_failed。
// 流式 2xx 在首次 Flush 时提交头部并切到直通写，不破坏流式输出。
type rerouteResponseWriter struct {
	underlying http.ResponseWriter
	header     http.Header
	status     int
	buf        bytes.Buffer
	committed  bool
}

func newRerouteResponseWriter(w http.ResponseWriter) *rerouteResponseWriter {
	return &rerouteResponseWriter{
		underlying: w,
		header:     make(http.Header),
	}
}

func (w *rerouteResponseWriter) Header() http.Header { return w.header }

func (w *rerouteResponseWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *rerouteResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.committed {
		return w.underlying.Write(p)
	}
	return w.buf.Write(p)
}

func (w *rerouteResponseWriter) Flush() {
	if !w.committed && w.status >= 200 && w.status < 300 {
		w.commit()
	}
	if flusher, ok := w.underlying.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *rerouteResponseWriter) Unwrap() http.ResponseWriter { return w.underlying }

func (w *rerouteResponseWriter) commit() {
	if w.committed || w.status == 0 {
		return
	}
	dst := w.underlying.Header()
	for name, values := range w.header {
		dst[name] = append([]string(nil), values...)
	}
	w.underlying.WriteHeader(w.status)
	if w.buf.Len() > 0 {
		_, _ = w.underlying.Write(w.buf.Bytes())
		w.buf.Reset()
	}
	w.committed = true
}

// finish 在 Forward 返回后裁决本地分流是否成功；失败时丢弃缓冲内容返回 false。
func (w *rerouteResponseWriter) finish(forwardErr error) bool {
	if w.committed {
		return true
	}
	if forwardErr == nil && w.status >= 200 && w.status < 300 {
		w.commit()
		return true
	}
	w.buf.Reset()
	return false
}

// --- 管理 API ---

type redactionTestRequest struct {
	Policy       string                  `json:"policy"`
	InlinePolicy *config.RedactionPolicy `json:"inlinePolicy"`
	Text         string                  `json:"text"`
	RunSemantic  bool                    `json:"runSemantic"`
}

type redactionTestResponse struct {
	RedactedText      string            `json:"redactedText"`
	RestoredText      string            `json:"restoredText"`
	RestoreExactMatch bool              `json:"restoreExactMatch"`
	Blocked           bool              `json:"blocked"`
	BlockedReason     string            `json:"blockedReason"`
	DurationMs        float64           `json:"durationMs"`
	Matches           []redaction.Match `json:"matches"`
}

// handleRedactionTest 实现无状态试跑沙箱：不落盘、不写请求日志、不污染全局 Vault。
func (s *server) handleRedactionTest(w http.ResponseWriter, r *http.Request) {
	raw, err := readBodyLimited(r, 1<<20)
	if err != nil {
		if errors.Is(err, errRequestBodyTooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", err.Error())
			return
		}
		writeJSONError(w, http.StatusBadRequest, "redaction_test_invalid", "读取试跑请求失败")
		return
	}
	var req redactionTestRequest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "redaction_test_invalid", "试跑请求 JSON 无效或包含未知字段")
		return
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "redaction_test_invalid", "试跑请求只能包含一个 JSON 值")
		return
	}

	s.cfgMu.RLock()
	cfg := s.cfg
	s.cfgMu.RUnlock()
	if cfg == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "gateway_error", "配置未加载")
		return
	}

	start := time.Now()
	var policyCfg *config.RedactionPolicy
	if req.InlinePolicy != nil {
		policyCfg = req.InlinePolicy
		if err := validateInlineRedactionPolicy(cfg, policyCfg); err != nil {
			writeJSONError(w, http.StatusBadRequest, "redaction_test_invalid", err.Error())
			return
		}
	} else {
		if strings.TrimSpace(req.Policy) == "" {
			writeJSONError(w, http.StatusBadRequest, "redaction_test_invalid", "必须提供 policy 或 inlinePolicy")
			return
		}
		policyCfg = cfg.Redaction.Policies[req.Policy]
		if policyCfg == nil {
			writeJSONError(w, http.StatusBadRequest, "redaction_test_invalid", "找不到指定的脱敏策略: "+req.Policy)
			return
		}
	}

	tmpVault, err := redaction.NewVault(1024, time.Minute)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "gateway_error", "初始化临时还原表失败")
		return
	}
	if req.InlinePolicy != nil {
		policyCfg = cloneRedactionPolicy(policyCfg)
	}
	// 试跑策略即便未保存也要走同一套编译校验。
	spec := configPolicyToSpec(req.Policy, policyCfg)
	compiled, err := redaction.CompilePolicy(spec)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "redaction_test_invalid", err.Error())
		return
	}
	var semantic redaction.SemanticDetector
	if req.RunSemantic && policyCfg.Semantic != nil && policyCfg.Semantic.Enabled {
		semantic, err = buildSemanticDetector(cfg, policyCfg, s.httpPool)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "redaction_test_invalid", err.Error())
			return
		}
	}
	eng := redaction.NewEngine(compiled, tmpVault)
	table := redaction.NewRequestTable(tmpVault)
	var extraSpans []redaction.Span
	if semantic != nil && req.Text != "" {
		spans, semErr := semantic.Detect(r.Context(), []string{req.Text})
		if semErr != nil {
			if !semanticAllowsFallback(semantic) {
				writeJSONError(w, http.StatusServiceUnavailable, "redaction_failed", "语义检测失败")
				return
			}
		} else if len(spans) > 0 {
			extraSpans = spans[0]
		}
	}

	result, redactErr := eng.RedactText(req.Text, table, extraSpans)
	resp := redactionTestResponse{
		RedactedText: result.Text,
		Matches:      result.Hits,
	}
	if resp.Matches == nil {
		resp.Matches = make([]redaction.Match, 0)
	}
	if redactErr != nil {
		var blockedErr *redaction.BlockedError
		if errors.As(redactErr, &blockedErr) {
			resp.Blocked = true
			resp.BlockedReason = blockedErr.Kind
		} else {
			writeJSONError(w, http.StatusInternalServerError, "gateway_error", "脱敏试跑失败")
			return
		}
	}
	restored, _, _ := redaction.RestoreText(result.Text, table, tmpVault)
	resp.RestoredText = restored
	resp.RestoreExactMatch = restored == req.Text && !resp.Blocked
	resp.DurationMs = math.Round(float64(time.Since(start).Microseconds())) / 1000

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func semanticAllowsFallback(d redaction.SemanticDetector) bool {
	if d == nil {
		return false
	}
	if cached, ok := d.(*redaction.CachedSemanticDetector); ok {
		if inner, ok := cached.Inner().(interface{ FallbackToRules() bool }); ok {
			return inner.FallbackToRules()
		}
	}
	if p, ok := d.(interface{ FallbackToRules() bool }); ok {
		return p.FallbackToRules()
	}
	return false
}

func cloneRedactionPolicy(p *config.RedactionPolicy) *config.RedactionPolicy {
	if p == nil {
		return nil
	}
	data, err := json.Marshal(p)
	if err != nil {
		return p
	}
	var out config.RedactionPolicy
	if err := json.Unmarshal(data, &out); err != nil {
		return p
	}
	return &out
}

// validateInlineRedactionPolicy 对未保存草稿补齐配置层的结构性校验。
// 编译期的动作 / 正则 / 白名单校验由 redaction.CompilePolicy 完成。
func validateInlineRedactionPolicy(cfg *config.Config, p *config.RedactionPolicy) error {
	if p == nil {
		return errors.New("inlinePolicy 不能为空")
	}
	if p.Semantic != nil && p.Semantic.Enabled {
		s := p.Semantic
		switch s.Mode {
		case config.RedactionSemanticModeNERHTTP:
			if strings.TrimSpace(s.Endpoint) == "" {
				return errors.New("semantic.endpoint 在 ner_http 模式下必填")
			}
			parsed, err := url.ParseRequestURI(s.Endpoint)
			if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
				return errors.New("semantic.endpoint 须为有效的 http/https URL")
			}
		case config.RedactionSemanticModeProvider:
			if strings.TrimSpace(s.Provider) == "" || strings.TrimSpace(s.Model) == "" {
				return errors.New("semantic.provider 与 semantic.model 在 provider 模式下必填")
			}
			if cfg != nil && cfg.Providers[s.Provider] == nil {
				return fmt.Errorf("semantic.provider 引用了未定义的 Provider: %s", s.Provider)
			}
		default:
			return errors.New("semantic.mode 须为 ner_http 或 provider")
		}
		if s.TimeoutMs != nil && (*s.TimeoutMs < 500 || *s.TimeoutMs > 30000) {
			return errors.New("semantic.timeoutMs 应在 500-30000 之间")
		}
		if s.MinScore != nil && (math.IsNaN(*s.MinScore) || math.IsInf(*s.MinScore, 0) || *s.MinScore < 0.1 || *s.MinScore > 1) {
			return errors.New("semantic.minScore 应在 0.10-1.00 之间")
		}
	}
	if p.Reroute != nil && p.Reroute.Enabled {
		if strings.TrimSpace(p.Reroute.Provider) == "" || strings.TrimSpace(p.Reroute.Model) == "" {
			return errors.New("reroute.provider 与 reroute.model 在启用本地分流时必填")
		}
		if cfg != nil {
			provider := cfg.Providers[p.Reroute.Provider]
			if provider == nil {
				return fmt.Errorf("reroute.provider 引用了未定义的 Provider: %s", p.Reroute.Provider)
			}
			if !provider.IsEnabled() {
				return fmt.Errorf("reroute.provider 引用的 Provider 已停用: %s", p.Reroute.Provider)
			}
		}
	}
	return nil
}

// handleRedactionVaultClear 清空进程内兜底还原表并返回清空前的条目数。
func (s *server) handleRedactionVaultClear(w http.ResponseWriter, r *http.Request) {
	s.cfgMu.RLock()
	cfg := s.cfg
	s.cfgMu.RUnlock()
	mgr := s.ensureRedaction(cfg)
	cleared := 0
	if mgr != nil {
		cleared = mgr.ClearVault()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]int{"cleared": cleared})
}

// hasStructuredOutput 只读协议的显式格式参数，不按提示词或回复内容猜测。
func hasStructuredOutput(format string, body map[string]any) bool {
	object := func(value any) map[string]any {
		m, _ := value.(map[string]any)
		return m
	}
	jsonFormat := func(value any) bool {
		switch object(value)["type"] {
		case "json_object", "json_schema":
			return true
		}
		return false
	}
	switch format {
	case "openai", "openai-chat":
		return jsonFormat(body["response_format"])
	case "openai-responses":
		return jsonFormat(object(body["text"])["format"])
	case "anthropic":
		return jsonFormat(object(body["output_config"])["format"]) || jsonFormat(body["output_format"])
	case "gemini":
		cfg := object(body["generationConfig"])
		mime, _ := cfg["responseMimeType"].(string)
		return strings.EqualFold(strings.TrimSpace(mime), "application/json") || cfg["responseSchema"] != nil || cfg["responseJsonSchema"] != nil
	}
	return false
}

func (s *server) handleLogRedactionDetails(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	id, startedAt := q.Get("id"), q.Get("startedAt")
	if _, err := time.Parse(time.RFC3339Nano, startedAt); id == "" || err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_log_key", "必须提供请求 ID 和日志中的 startedAt")
		return
	}
	details, found := s.metrics.LogRedactionDetails(id, startedAt)
	if !found {
		writeJSONError(w, http.StatusNotFound, "log_not_found", "找不到此条请求日志，可能已移出日志缓冲")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(details)
}

// Package providerhealth 提供上游 provider 的轻量健康检测。
package providerhealth

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ai-gateway/internal/config"
	"ai-gateway/internal/keypool"
	"ai-gateway/internal/proxy"
)

const (
	checkTimeout        = 5 * time.Second
	checkConcurrency    = 4
	checkResultCooldown = time.Second
)

// Status 是单个 provider 的最近健康检测结果。
type Status struct {
	Name      string `json:"name"`
	Status    string `json:"status"` // unchecked | ok | warn | error
	Endpoint  string `json:"endpoint,omitempty"`
	HTTPCode  int    `json:"httpCode,omitempty"`
	LatencyMs int64  `json:"latencyMs,omitempty"`
	Message   string `json:"message,omitempty"`
	CheckedAt string `json:"checkedAt,omitempty"`
}

// ClientResolver 按 provider 的代理配置返回该用的 HTTP client。
// 空代理串表示走全局环境代理或直连。
type ClientResolver func(proxyURL string) (*http.Client, error)

// Checker 保存最近一次检测结果。
type Checker struct {
	mu       sync.RWMutex
	statuses map[string]cachedStatus
	sem      chan struct{}
	keyPool  *keypool.Pool
	// OnStateChange 在正常与异常边界变化后调用，回调发生在状态锁释放之后。
	OnStateChange func(provider, fromStatus, toStatus string, status Status)

	runMu           sync.Mutex
	inflight        *checkRun
	currentConfig   string
	lastFingerprint string
	lastCompleted   time.Time
	generation      atomic.Uint64
}

type cachedStatus struct {
	status      Status
	fingerprint string
}

type checkRun struct {
	fingerprint string
	generation  uint64
	ctx         context.Context
	cancel      context.CancelFunc
	done        chan struct{}
}

func NewChecker() *Checker {
	return &Checker{
		statuses: make(map[string]cachedStatus),
		sem:      make(chan struct{}, checkConcurrency),
	}
}

// SetKeyPool 注入 Provider 密钥冷却池。
func (c *Checker) SetKeyPool(pool *keypool.Pool) {
	c.keyPool = pool
}

// Snapshot 返回所有配置 provider 的最近检测状态。
func (c *Checker) Snapshot(cfg *config.Config) map[string]Status {
	c.mu.RLock()
	defer c.mu.RUnlock()

	out := make(map[string]Status, len(cfg.Providers))
	for name, provider := range cfg.Providers {
		// 被禁用的 provider 不出现在健康快照里：前端靠 config.providers[name].enabled
		// 判定禁用态并渲染标记，这里给它一个 unchecked 反而会和「已禁用」混淆。
		// 周期检测与批量手动检测同样跳过（见 checkAll）；单 provider 显式检测
		// （CheckProvider）不跳过——那是禁用期间确认上游是否恢复的唯一入口。
		//
		// 必须先排除 nil：IsEnabled() 对 nil receiver 返回 false（候选路径上
		// 「取不到 provider 就不转发」是唯一安全答案），但那与「使用者禁用了它」
		// 是两件事。nil 是配置写坏了，checkAll 会给它落一条 error 状态，
		// 这里跟着跳过会把那条结论从快照里抹掉，界面上什么都看不到。
		if provider != nil && !provider.IsEnabled() {
			continue
		}
		// ChatGPT OAuth 的账户状态由网关账户管理器核验，不参与 /v1/models 健康检测。
		if isChatGPTOAuth(provider) {
			continue
		}
		fingerprint := providerFingerprint(name, provider)
		if cached, ok := c.statuses[name]; ok && cached.fingerprint == fingerprint {
			out[name] = cached.status
		} else {
			out[name] = Status{Name: name, Status: "unchecked", Message: "未检测"}
		}
	}
	return out
}

// CheckAll 并发检测所有 provider，返回检测后的快照。
func (c *Checker) CheckAll(ctx context.Context, cfg *config.Config, resolve ClientResolver) map[string]Status {
	fingerprint := configFingerprint(cfg)
	for {
		generation := c.generation.Load()
		c.runMu.Lock()
		if c.currentConfig == "" {
			c.currentConfig = fingerprint
		}
		if fingerprint != c.currentConfig {
			c.runMu.Unlock()
			return c.Snapshot(cfg)
		}
		if c.inflight != nil {
			done := c.inflight.done
			c.runMu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return c.Snapshot(cfg)
			}
		}
		if fingerprint == c.lastFingerprint && time.Since(c.lastCompleted) < checkResultCooldown {
			c.runMu.Unlock()
			return c.Snapshot(cfg)
		}
		batches := (len(cfg.Providers) + checkConcurrency - 1) / checkConcurrency
		if batches < 1 {
			batches = 1
		}
		runCtx, cancel := context.WithTimeout(context.Background(), time.Duration(batches)*checkTimeout+time.Second)
		run := &checkRun{
			fingerprint: fingerprint,
			generation:  generation,
			ctx:         runCtx,
			cancel:      cancel,
			done:        make(chan struct{}),
		}
		c.inflight = run
		c.runMu.Unlock()

		cfgCopy := copyConfig(cfg)
		go c.executeRun(run, cfgCopy, resolve)
		select {
		case <-run.done:
			return c.Snapshot(cfg)
		case <-ctx.Done():
			return c.Snapshot(cfg)
		}
	}
}

func (c *Checker) executeRun(run *checkRun, cfg *config.Config, resolve ClientResolver) {
	defer run.cancel()
	c.checkAll(run.ctx, cfg, resolve, run.generation)

	c.runMu.Lock()
	if c.inflight == run {
		if c.generation.Load() == run.generation {
			c.lastFingerprint = run.fingerprint
			c.lastCompleted = time.Now()
		}
		c.inflight = nil
	}
	close(run.done)
	c.runMu.Unlock()
}

func (c *Checker) checkAll(ctx context.Context, cfg *config.Config, resolve ClientResolver, generation uint64) {
	type result struct {
		name        string
		status      Status
		fingerprint string
	}
	results := make(chan result, len(cfg.Providers))
	var wg sync.WaitGroup

	for name, p := range cfg.Providers {
		if p == nil {
			results <- result{name: name, status: errorStatus(name, "", "provider 配置为空", 0), fingerprint: providerFingerprint(name, nil)}
			continue
		}
		// 周期检测与批量手动检测都跳过被禁用的 provider：禁用的常见起因恰恰是
		// 它挂了或 key 过期，继续探只会稳定失败、刷日志、刷异常计数。
		// 单 provider 显式检测走 CheckProvider，不在此处，不受这条限制。
		if !p.IsEnabled() {
			continue
		}
		// OAuth 账户状态由网关账户管理器核验，不生成通用健康探测结果或异常事件。
		if isChatGPTOAuth(p) {
			continue
		}
		pCopy := *p
		if pCopy.Name == "" {
			pCopy.Name = name
		}
		fingerprint := providerFingerprint(name, &pCopy)
		wg.Add(1)
		go func(provider config.Provider, fingerprint string) {
			defer wg.Done()
			select {
			case c.sem <- struct{}{}:
				defer func() { <-c.sem }()
			case <-ctx.Done():
				results <- result{name: provider.Name, status: errorStatus(provider.Name, "", ctx.Err().Error(), 0), fingerprint: fingerprint}
				return
			}
			client, err := resolve(provider.Proxy)
			if err != nil {
				results <- result{name: provider.Name, status: errorStatus(provider.Name, modelsEndpointForProvider(&provider), err.Error(), 0), fingerprint: fingerprint}
				return
			}
			results <- result{name: provider.Name, status: c.checkOne(ctx, &provider, client), fingerprint: fingerprint}
		}(pCopy, fingerprint)
	}

	wg.Wait()
	close(results)

	c.mu.Lock()
	changes := make([]healthStateChange, 0, len(cfg.Providers))
	var callback func(provider, fromStatus, toStatus string, status Status)
	if c.generation.Load() == generation {
		for res := range results {
			fromStatus := "unchecked"
			if cached, ok := c.statuses[res.name]; ok && cached.fingerprint == res.fingerprint {
				fromStatus = cached.status.Status
			}
			c.statuses[res.name] = cachedStatus{status: res.status, fingerprint: res.fingerprint}
			if healthStateTransition(fromStatus, res.status.Status) {
				changes = append(changes, healthStateChange{
					provider: res.name,
					from:     fromStatus,
					to:       res.status.Status,
					status:   res.status,
				})
			}
		}
	}
	callback = c.OnStateChange
	c.mu.Unlock()
	if callback != nil {
		for _, change := range changes {
			callback(change.provider, change.from, change.to, change.status)
		}
	}
}

// CheckProvider 只检测一个 provider，返回它的检测结果。
//
// 不复用 CheckAll 的去重与冷却：那套是为「整表刷新」设计的，
// 按整份配置指纹判定，而单点检测是用户对着某一行明确点的，
// 撞上冷却窗口就什么也不做、界面毫无反应，比多探一次更糟。
// 并发上限仍走同一个 sem，避免绕开全局节流。
//
// generation 判据保留：配置在探测期间被改掉时结果直接丢弃，
// 否则会把旧上游的结论写到新配置的名字上。
func (c *Checker) CheckProvider(ctx context.Context, cfg *config.Config, resolve ClientResolver, name string) (Status, bool) {
	provider, ok := cfg.Providers[name]
	if !ok {
		return Status{}, false
	}
	if isChatGPTOAuth(provider) {
		c.mu.Lock()
		delete(c.statuses, name)
		c.mu.Unlock()
		return uncheckedOAuthStatus(name), true
	}

	generation := c.generation.Load()
	if provider == nil {
		status := errorStatus(name, "", "provider 配置为空", 0)
		c.storeStatus(name, status, providerFingerprint(name, nil), generation)
		return status, true
	}

	pCopy := *provider
	if pCopy.Name == "" {
		pCopy.Name = name
	}
	fingerprint := providerFingerprint(name, &pCopy)

	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-ctx.Done():
		// 没拿到槽位就退出：不写缓存，避免把「网关侧排队超时」
		// 记成上游异常，那会让用户以为上游挂了。
		return Status{}, false
	}

	client, err := resolve(pCopy.Proxy)
	if err != nil {
		status := errorStatus(pCopy.Name, modelsEndpointForProvider(&pCopy), err.Error(), 0)
		c.storeStatus(name, status, fingerprint, generation)
		return status, true
	}
	status := c.checkOne(ctx, &pCopy, client)
	c.storeStatus(name, status, fingerprint, generation)
	return status, true
}

// ProbeAdHoc 用给定的临时 provider 配置探测上游，不读配置也不写健康缓存。
// ok=false 表示没有取得并发槽位，调用方应将其视为网关繁忙而非上游异常。
func (c *Checker) ProbeAdHoc(ctx context.Context, p *config.Provider, resolve ClientResolver) (Status, bool) {
	if p == nil {
		return Status{}, false
	}
	if isChatGPTOAuth(p) {
		return uncheckedOAuthStatus(p.Name), true
	}
	pCopy := *p
	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-ctx.Done():
		return Status{}, false
	}
	client, err := resolve(pCopy.Proxy)
	if err != nil {
		return errorStatus(pCopy.Name, modelsEndpointForProvider(&pCopy), err.Error(), 0), true
	}
	return checkOne(ctx, &pCopy, client), true
}

// storeStatus 在 generation 未变时写入检测结果。
func (c *Checker) storeStatus(name string, status Status, fingerprint string, generation uint64) {
	c.mu.Lock()
	if c.generation.Load() != generation {
		c.mu.Unlock()
		return
	}
	fromStatus := "unchecked"
	if cached, ok := c.statuses[name]; ok && cached.fingerprint == fingerprint {
		fromStatus = cached.status.Status
	}
	c.statuses[name] = cachedStatus{status: status, fingerprint: fingerprint}
	callback := c.OnStateChange
	c.mu.Unlock()
	if callback != nil && healthStateTransition(fromStatus, status.Status) {
		callback(name, fromStatus, status.Status, status)
	}
}

type healthStateChange struct {
	provider string
	from     string
	to       string
	status   Status
}

// healthStateTransition 只关注正常(ok)与异常(warn/error)的边界。
// unchecked -> ok 是首次成功探测，不作为事件；warn 与 error 之间互转也不产生事件。
func healthStateTransition(from, to string) bool {
	if from == "" {
		from = "unchecked"
	}
	if from == "ok" {
		return to == "warn" || to == "error"
	}
	if from == "warn" || from == "error" {
		return to == "ok"
	}
	return from == "unchecked" && (to == "warn" || to == "error")
}

// InvalidateChanged 清理被删除或身份字段发生变化的 provider 健康状态。
func (c *Checker) InvalidateChanged(oldCfg *config.Config, newCfg *config.Config) {
	oldFingerprint := configFingerprint(oldCfg)
	newFingerprint := configFingerprint(newCfg)
	fingerprintChanged := oldFingerprint != newFingerprint
	c.mu.Lock()
	if fingerprintChanged {
		c.generation.Add(1)
	}
	for name, cached := range c.statuses {
		provider, ok := newCfg.Providers[name]
		if !ok || cached.fingerprint != providerFingerprint(name, provider) {
			delete(c.statuses, name)
		}
	}
	c.mu.Unlock()

	c.runMu.Lock()
	c.currentConfig = newFingerprint
	var cancel context.CancelFunc
	if fingerprintChanged {
		c.lastFingerprint = ""
		c.lastCompleted = time.Time{}
		if c.inflight != nil {
			cancel = c.inflight.cancel
		}
	}
	c.runMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func copyConfig(cfg *config.Config) *config.Config {
	copyCfg := *cfg
	copyCfg.Providers = make(map[string]*config.Provider, len(cfg.Providers))
	for name, provider := range cfg.Providers {
		if provider == nil {
			copyCfg.Providers[name] = nil
			continue
		}
		providerCopy := *provider
		copyCfg.Providers[name] = &providerCopy
	}
	return &copyCfg
}

func configFingerprint(cfg *config.Config) string {
	names := make([]string, 0, len(cfg.Providers))
	for name := range cfg.Providers {
		names = append(names, name)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, name := range names {
		fmt.Fprintln(h, providerFingerprint(name, cfg.Providers[name]))
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func providerFingerprint(name string, provider *config.Provider) string {
	h := sha256.New()
	if provider == nil {
		fmt.Fprintf(h, "%s\x00<nil>", name)
	} else {
		// 认证类型、User-Agent 与代理会改变探测语义或实际出网请求，变更后旧缓存不能继续表示新配置。
		fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s", name, provider.AuthType, provider.BaseURL, provider.Format, provider.APIKey, provider.UserAgent, provider.Proxy)
		for _, key := range provider.APIKeys {
			valueHash := sha256.Sum256([]byte(key.Value))
			fmt.Fprintf(h, "\x00key:%s:%x:enabled=%t", key.ID, valueHash, key.IsEnabled())
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func isChatGPTOAuth(p *config.Provider) bool {
	return p != nil && p.AuthType == "chatgptOAuth"
}

func uncheckedOAuthStatus(name string) Status {
	return Status{Name: name, Status: "unchecked", Message: "ChatGPT OAuth 账户状态由网关单独检查"}
}

func (c *Checker) checkOne(parent context.Context, p *config.Provider, client *http.Client) Status {
	return checkOneWithPool(parent, p, client, c.keyPool)
}

func checkOne(parent context.Context, p *config.Provider, client *http.Client) Status {
	return checkOneWithPool(parent, p, client, nil)
}

func checkOneWithPool(parent context.Context, p *config.Provider, client *http.Client, pool *keypool.Pool) Status {
	if isChatGPTOAuth(p) {
		return uncheckedOAuthStatus(p.Name)
	}
	ctx, cancel := context.WithTimeout(parent, checkTimeout)
	defer cancel()
	if !p.UsesKeyList() {
		return checkOneRequest(ctx, p, client)
	}

	excluded := make(map[string]struct{}, len(p.APIKeys))
	var lastStatus *Status
	var failedIDs []string
	for {
		var key config.ProviderKey
		if pool != nil {
			ticket, _ := pool.Select(p.Name, p, excluded)
			if ticket == nil {
				if lastStatus != nil {
					return *lastStatus
				}
				return noSelectableKeyStatus(p.Name, modelsEndpointForProvider(p))
			}
			key = ticket.Key
		} else {
			found := false
			for _, candidate := range p.APIKeys {
				if !candidate.IsEnabled() {
					continue
				}
				if _, skip := excluded[candidate.ID]; skip {
					continue
				}
				key = candidate
				found = true
				break
			}
			if !found {
				if lastStatus != nil {
					return *lastStatus
				}
				return noSelectableKeyStatus(p.Name, modelsEndpointForProvider(p))
			}
		}

		attemptProvider := *p
		attemptProvider.APIKey = key.Value
		attemptProvider.APIKeys = nil
		status := checkOneRequest(ctx, &attemptProvider, client)
		if status.Status == "ok" {
			if len(failedIDs) > 0 {
				status.Message = "可用；此前密钥身份失败：" + strings.Join(failedIDs, "、")
			}
			return status
		}
		if !isKeyRelatedStatus(status.HTTPCode) {
			return status
		}
		excluded[key.ID] = struct{}{}
		failedIDs = append(failedIDs, key.ID)
		lastStatus = &status
	}
}

func noSelectableKeyStatus(name, endpoint string) Status {
	return Status{
		Name:      name,
		Status:    "warn",
		Endpoint:  endpoint,
		Message:   "没有可选择的 Provider 密钥",
		CheckedAt: time.Now().Format(time.RFC3339),
	}
}

func isKeyRelatedStatus(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden, http.StatusTooManyRequests:
		return true
	default:
		return false
	}
}

func checkOneRequest(ctx context.Context, p *config.Provider, client *http.Client) Status {
	endpoint := modelsEndpointForProvider(p)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return errorStatus(p.Name, endpoint, err.Error(), 0)
	}
	req.Header.Set("accept", "application/json")
	// 健康检测探测的也是 /v1/models，同样受上游的 User-Agent 准入影响。
	// 不带这个头，UA 门禁型 provider（实测 agentrouter.org）会被永久判成不健康，
	// 而它的转发路径其实是好的——那才是真正的误判。
	// 这里没有客户端请求可转发（网关自己发起），故只有「配了就用」一档。
	if p.UserAgent != "" {
		req.Header.Set("User-Agent", p.UserAgent)
	}
	if p.APIKey != "" {
		proxy.SetUpstreamAuthHeaders(req.Header, p.Format, p.APIKey)
	}
	// 理由同上面的 UA：探测请求缺了转发路径带的自定义头，同样会把好 provider 判成坏的。
	proxy.ApplyExtraHeaders(req.Header, p.ExtraHeaders)

	start := time.Now()
	resp, err := client.Do(req)
	latencyMs := time.Since(start).Milliseconds()
	if err != nil {
		return errorStatus(p.Name, endpoint, err.Error(), latencyMs)
	}
	defer resp.Body.Close()

	st := Status{
		Name:      p.Name,
		Endpoint:  endpoint,
		HTTPCode:  resp.StatusCode,
		LatencyMs: latencyMs,
		CheckedAt: time.Now().Format(time.RFC3339),
	}
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		st.Status = "ok"
		st.Message = "可用"
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		st.Status = "error"
		st.Message = "鉴权失败"
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed:
		st.Status = "warn"
		st.Message = "检测端点不可用，但上游可达"
	case resp.StatusCode >= 500:
		st.Status = "error"
		st.Message = "上游服务异常"
	default:
		st.Status = "warn"
		st.Message = http.StatusText(resp.StatusCode)
		if st.Message == "" {
			st.Message = "状态未知"
		}
	}
	return st
}

func errorStatus(name, endpoint, message string, latencyMs int64) Status {
	return Status{
		Name:      name,
		Status:    "error",
		Endpoint:  endpoint,
		LatencyMs: latencyMs,
		Message:   message,
		CheckedAt: time.Now().Format(time.RFC3339),
	}
}

// modelsEndpointForProvider 按上游协议选择轻量模型列表探测端点。
func modelsEndpointForProvider(p *config.Provider) string {
	if p == nil {
		return modelsEndpoint("")
	}
	if p.Format == "gemini" {
		return proxy.BuildGeminiBaseURL(p.BaseURL) + "/models?pageSize=1"
	}
	return modelsEndpoint(p.BaseURL)
}

func modelsEndpoint(baseURL string) string {
	base := baseURL
	if !strings.HasPrefix(base, "http") {
		base = "https://" + base
	}
	base = strings.TrimRight(base, "/")
	base = strings.TrimSuffix(base, "/v1")
	return base + "/v1/models"
}

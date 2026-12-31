// Command ai-gateway 是当前主版本的 Go 网关实现。
//
// 已实现：配置加载、路由匹配、per-provider 并发/限速队列、流式/非流式转发、context 超时、
// 三格式互转 converter、vision 图片识别、SQLite 缓存、健康检查。
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	_ "time/tzdata" // 嵌入时区数据库，使 distroless 等无 tzdata 的镜像也能解析 Asia/Shanghai

	"ai-gateway/internal/balancer"
	"ai-gateway/internal/breaker"
	"ai-gateway/internal/cache"
	"ai-gateway/internal/chatgptauth"
	"ai-gateway/internal/config"
	"ai-gateway/internal/converter"
	"ai-gateway/internal/httpclient"
	"ai-gateway/internal/keypool"
	"ai-gateway/internal/metrics"
	"ai-gateway/internal/providerbalance"
	"ai-gateway/internal/providerhealth"
	"ai-gateway/internal/providermodels"
	"ai-gateway/internal/proxy"
	"ai-gateway/internal/queue"
	"ai-gateway/internal/redaction"
	"ai-gateway/internal/router"
	"ai-gateway/internal/tokenest"
	"ai-gateway/internal/vision"
	"ai-gateway/internal/webbuild"
)

//go:embed web/index.html web/vendor/*
var webFS embed.FS

var reqCounter uint64

const healthStatsCacheTTL = 10 * time.Second

// MinOutputBudget 是候选能够承载请求所需的最小输出预算。
const MinOutputBudget = 1024

func main() {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "[gateway] %s\n", err)
		os.Exit(1)
	}

	qm := queue.NewManager()

	// Pool 按 provider 代理配置复用连接；空代理仍使用环境变量代理或直连。
	httpPool := httpclient.NewPool()

	// 初始化 SQLite 图片缓存
	imgCache, err := cache.Open()
	if err != nil {
		fmt.Fprintf(os.Stderr, "[gateway] 缓存初始化失败: %s\n", err)
		os.Exit(1)
	}
	// 启动时清理过期缓存
	maxAgeDays := cfg.Cache.MaxAgeDays
	if maxAgeDays == 0 {
		maxAgeDays = 7
	}
	maxRecords := cfg.Cache.MaxRecords
	if maxRecords == 0 {
		maxRecords = 1000
	}
	if res, err := imgCache.Cleanup(maxAgeDays, maxRecords); err == nil && res.Deleted > 0 {
		fmt.Fprintf(os.Stderr, "[ai-gateway] 缓存清理: 删除 %d 条过期记录\n", res.Deleted)
	}

	translator := vision.New(imgCache, qm, httpPool.For, cfg.DirectMode)
	// OAuth 优先使用专用代理；未设置时继续继承 HTTP(S)_PROXY 环境代理。
	authHTTPClient, err := httpPool.For(os.Getenv("AI_GATEWAY_OAUTH_PROXY"))
	if err != nil {
		_ = imgCache.Close()
		fmt.Fprintf(os.Stderr, "[gateway] OAuth HTTP 客户端初始化失败: %s\n", err)
		os.Exit(1)
	}
	chatgptAuth, err := chatgptauth.New(filepath.Join("data", "chatgpt-accounts.json"), authHTTPClient)
	if err != nil {
		_ = imgCache.Close()
		fmt.Fprintf(os.Stderr, "[gateway] ChatGPT OAuth 账户存储初始化失败: %s\n", err)
		os.Exit(1)
	}
	oauthCallbackServer, callbackErr := chatgptAuth.StartCallbackServer(os.Getenv("AI_GATEWAY_OAUTH_CALLBACK_BIND"))
	if callbackErr != nil {
		logSystem("ChatGPT OAuth 回调不可用: %s", callbackErr)
	}
	eventLog := metrics.NewEventLog()
	keyPool := keypool.New(nil)
	translator.SetKeyPool(keyPool)
	healthChecker := providerhealth.NewChecker()
	healthChecker.SetKeyPool(keyPool)
	revision, err := newConfigRevision()
	if err != nil {
		_ = imgCache.Close()
		fmt.Fprintf(os.Stderr, "[gateway] 生成配置 revision 失败: %s\n", err)
		os.Exit(1)
	}

	srv := &server{
		cfg:               cfg,
		revision:          revision,
		listenHost:        cfg.Host,
		listenPort:        cfg.Port,
		qm:                qm,
		keyPool:           keyPool,
		httpPool:          httpPool,
		resolveHTTPClient: httpPool.For,
		cache:             imgCache,
		translator:        translator,
		metrics:           metrics.NewCollectorWithWindow(1000, cfg.Metrics.WindowMinutes),
		providerHealth:    healthChecker,
		chatgptAuth:       chatgptAuth,
		breaker:           breaker.New(breakerSettings(cfg)),
		eventLog:          eventLog,
		selector:          balancer.New(),
		webDevDir:         os.Getenv("AI_GATEWAY_WEB_DIR"),
	}
	srv.redaction = newRedactionManager(srv.metrics)
	if err := srv.redaction.Reconcile(cfg, httpPool); err != nil {
		fmt.Fprintf(os.Stderr, "[gateway] 初始化脱敏策略失败: %s\n", err)
	}
	keyPool.SetEventHandler(srv.onKeyPoolEvent)
	keyPool.Reconcile(cfg)
	chatgptAuth.SetStatsWindow(cfg.Metrics.WindowMinutes)
	chatgptAuth.SetEventHandler(srv.onChatGPTAccountEvent)
	srv.applyChatGPTAccountLimits(cfg)
	healthChecker.OnStateChange = srv.onProviderHealthStateChange
	srv.breaker.SetSettings(breakerSettingsWithCallback(cfg, srv.onBreakerStateChange))
	initialLimits := make(map[string]queue.Limits, len(cfg.Providers))
	for name, provider := range cfg.Providers {
		// 被禁用的 provider 不建立队列槽：走 queue.Reconcile 的 retired/drain，
		// 新 Acquire 返回 ErrProviderRemoved，是候选过滤之外的第二道闸。
		if !provider.IsEnabled() {
			continue
		}
		initialLimits[name] = queue.Limits{MaxConcurrent: provider.MaxConcurrent, MaxPerSecond: provider.MaxPerSecond}
	}
	qm.Reconcile(initialLimits)

	mux := http.NewServeMux()
	mux.HandleFunc("/", srv.handle)

	addr := net.JoinHostPort(cfg.Host, fmt.Sprintf("%d", cfg.Port))
	printBanner(cfg, imgCache)

	httpServer := newGatewayHTTPServer(addr, mux)
	srv.startProviderHealthLoop(context.Background())
	srv.applyChatGPTBackground(cfg)
	srv.initProviderQueries()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	shutdownDone := make(chan struct{})
	go func() {
		<-stop
		srv.stopProviderHealthLoop()
		srv.stopChatGPTBackground()
		srv.stopProviderQueries()
		logSystem("收到退出信号，正在关闭...")
		if err := shutdownThenClose(httpServer, 30*time.Second, func() error {
			var callbackShutdownErr error
			if oauthCallbackServer != nil {
				callbackCtx, callbackCancel := context.WithTimeout(context.Background(), 5*time.Second)
				callbackShutdownErr = oauthCallbackServer.Shutdown(callbackCtx)
				callbackCancel()
			}
			return errors.Join(callbackShutdownErr, imgCache.Close())
		}); err != nil {
			logSystem("优雅关闭异常: %s", err)
		}
		close(shutdownDone)
	}()

	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		srv.stopProviderHealthLoop()
		srv.stopChatGPTBackground()
		srv.stopProviderQueries()
		signal.Stop(stop)
		_ = imgCache.Close()
		if oauthCallbackServer != nil {
			_ = oauthCallbackServer.Close()
		}
		logSystem("服务器错误: %s", err)
		os.Exit(1)
	}
	<-shutdownDone
}

type httpShutdowner interface {
	Shutdown(context.Context) error
}

type cacheRuntime interface {
	GetStats() cache.Stats
	Cleanup(maxAgeDays, maxRecords int) (cache.CleanupResult, error)
}

type visionRuntime interface {
	Translate(context.Context, []any, *config.Provider, string, vision.LogFunc, ...vision.RequestExtras) ([]any, vision.Result)
	SetDirectMode(bool)
}

type providerHealthRuntime interface {
	Snapshot(*config.Config) map[string]providerhealth.Status
	CheckAll(context.Context, *config.Config, providerhealth.ClientResolver) map[string]providerhealth.Status
	CheckProvider(context.Context, *config.Config, providerhealth.ClientResolver, string) (providerhealth.Status, bool)
	ProbeAdHoc(context.Context, *config.Provider, providerhealth.ClientResolver) (providerhealth.Status, bool)
	InvalidateChanged(*config.Config, *config.Config)
}

func newGatewayHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadTimeout:       60 * time.Second,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
}

func shutdownThenClose(server httpShutdowner, timeout time.Duration, closeResource func() error) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	shutdownErr := server.Shutdown(ctx)
	closeErr := closeResource()
	return errors.Join(shutdownErr, closeErr)
}

type server struct {
	cfg               *config.Config
	cfgMu             sync.RWMutex // 保护 cfg 的并发读写
	configOpMu        sync.Mutex   // 串行化保存、重载与运行时应用
	healthStatsMu     sync.Mutex   // 串行化 /health 的缓存刷新，避免并发请求击穿 TTL
	healthStatsAt     time.Time
	healthCache       cache.Stats
	healthHeapMB      uint64
	healthSysMB       uint64
	revision          string
	revisionSource    func() (string, error)
	transferOnce      sync.Once
	transferKey       [32]byte
	transferKeyErr    error
	transferNow       func() time.Time // 测试可替换时钟；生产使用本机时间
	listenHost        string
	listenPort        int
	qm                *queue.Manager
	keyPool           *keypool.Pool
	httpPool          *httpclient.Pool
	resolveHTTPClient func(proxyURL string) (*http.Client, error)
	cache             cacheRuntime
	reasoningOrigins  proxy.ReasoningOrigins
	translator        visionRuntime
	metrics           *metrics.Collector
	providerHealth    providerHealthRuntime
	chatgptAuth       *chatgptauth.Manager
	// 查询服务与转发隔离；配置发布时协调，网络期间不持有查询控制锁。
	providerQueryMu        sync.Mutex
	providerBalances       *providerbalance.Manager
	providerQueryContext   context.Context
	providerQueryCancel    context.CancelFunc
	providerQueriesStopped bool
	modelCatalogCache      providermodels.Cache
	accountCatalogCache    providermodels.Cache
	chatGPTBatchDiagnosing atomic.Bool
	// chatGPTDiagnosing 记录正在诊断的账户 ID，同一账户同一时间只允许一个诊断，避免重复消耗额度。
	chatGPTDiagnosing sync.Map
	// chatGPTBatchRefreshing 保证同一时间只有一个批量用量刷新，避免重复消耗查询额度。
	chatGPTBatchRefreshing atomic.Bool
	breaker                *breaker.Breaker
	eventLog               *metrics.EventLog
	healthLoopMu           sync.Mutex
	healthLoopParent       context.Context
	healthLoopCancel       context.CancelFunc
	// selector 持有跨请求的候选选择状态（per-route 轮转计数器 + prompt cache 粘性映射）。
	// router 是无状态纯函数，这些状态只能由 server 持有并显式传入。
	selector  *balancer.Selector
	webDevDir string
	// redaction 持有运行时请求脱敏策略与进程内兜底还原表；redactionInit 用于
	// 仅构造 server 字面量的测试场景延迟初始化。
	redaction     *redactionManager
	redactionInit sync.Once
}

func (s *server) startProviderHealthLoop(parent context.Context) {
	if parent == nil {
		parent = context.Background()
	}
	s.healthLoopMu.Lock()
	s.healthLoopParent = parent
	s.healthLoopMu.Unlock()
	s.restartProviderHealthLoop(s.providerHealthInterval())
}

func (s *server) stopProviderHealthLoop() {
	s.healthLoopMu.Lock()
	cancel := s.healthLoopCancel
	s.healthLoopCancel = nil
	s.healthLoopParent = nil
	s.healthLoopMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *server) restartProviderHealthLoop(interval int) {
	s.healthLoopMu.Lock()
	if s.healthLoopCancel != nil {
		s.healthLoopCancel()
		s.healthLoopCancel = nil
	}
	parent := s.healthLoopParent
	if parent == nil || interval <= 0 || s.providerHealth == nil {
		s.healthLoopMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(parent)
	s.healthLoopCancel = cancel
	s.healthLoopMu.Unlock()
	go s.providerHealthLoop(ctx, interval)
}

func (s *server) providerHealthInterval() int {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	if s.cfg == nil {
		return 0
	}
	return s.cfg.ProviderHealth.CheckIntervalSeconds
}

func (s *server) providerHealthLoop(ctx context.Context, interval int) {
	ticker := time.NewTicker(time.Duration(interval) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.cfgMu.RLock()
			cfg := s.cfg
			s.cfgMu.RUnlock()
			if cfg != nil && s.providerHealth != nil {
				s.providerHealth.CheckAll(ctx, cfg, s.resolveClient)
			}
		}
	}
}

func (s *server) onBreakerStateChange(provider, fromState, toState string) {
	if s.eventLog == nil {
		return
	}
	if toState == breaker.StateOpen {
		detail := "连续失败达到阈值后打开"
		if s.breaker != nil {
			if state, ok := s.breaker.Snapshot()[provider]; ok && state.ConsecutiveFailures > 0 {
				detail = fmt.Sprintf("连续失败 %d 次后打开", state.ConsecutiveFailures)
			}
		}
		s.eventLog.Add("breaker_open", provider, detail)
		return
	}
	if toState == breaker.StateClosed {
		detail := "手动复位"
		if fromState == breaker.StateHalfOpen {
			detail = "探针成功，熔断恢复"
		}
		s.eventLog.Add("breaker_recovered", provider, detail)
	}
}

func (s *server) onProviderHealthStateChange(provider, fromStatus, toStatus string, status providerhealth.Status) {
	if s.eventLog == nil {
		return
	}
	detail := status.Message
	if status.HTTPCode > 0 {
		detail = fmt.Sprintf("HTTP %d", status.HTTPCode)
		if status.Message != "" {
			detail += ": " + status.Message
		}
	}
	if detail == "" {
		detail = toStatus
	}
	if toStatus == "ok" {
		s.eventLog.Add("health_recovered", provider, detail)
		return
	}
	s.eventLog.Add("health_down", provider, detail)
}

func (s *server) onKeyPoolEvent(event keypool.Event) {
	if s.eventLog != nil {
		s.eventLog.Add(event.Kind, event.Provider, event.Detail)
	}
}

// onChatGPTAccountEvent 把账户状态变化写入共享运行事件流。由账户管理器在持锁时同步调用，
// 只做有界追加，不回调账户管理器。
func (s *server) onChatGPTAccountEvent(event chatgptauth.Event) {
	if s.eventLog != nil {
		s.eventLog.AddEvent(metrics.Event{Kind: event.Kind, Provider: event.Provider, AccountIDs: event.AccountIDs, Account: event.Account, Detail: event.Detail})
	}
}

// chatGPTBindingChange 是一次配置生效中某个 OAuth Provider 的绑定账户变化。
type chatGPTBindingChange struct {
	provider string
	from, to string
	// fromIDs / toIDs 是完整的有序绑定账户列表；单账户场景 from / to 仍与首元素一致。
	fromIDs []string
	toIDs   []string
}

func chatGPTProviderBoundAccounts(cfg *config.Config, name string) []string {
	if cfg == nil {
		return nil
	}
	provider := cfg.Providers[name]
	if provider == nil || provider.AuthType != "chatgptOAuth" {
		return nil
	}
	return provider.BoundAccountIDs()
}

func sameStringSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// chatGPTBindingChanges 比较新旧配置中 OAuth Provider 绑定的本地账户，按 Provider 名排序返回。
// 删除仍绑定账户的 Provider 视为解绑；新建的 OAuth Provider 带绑定视为绑定。调用方持有 cfgMu。
func chatGPTBindingChanges(oldCfg, newCfg *config.Config) []chatGPTBindingChange {
	names := make(map[string]struct{})
	for _, cfg := range []*config.Config{oldCfg, newCfg} {
		if cfg == nil {
			continue
		}
		for name := range cfg.Providers {
			names[name] = struct{}{}
		}
	}
	sorted := make([]string, 0, len(names))
	for name := range names {
		sorted = append(sorted, name)
	}
	sort.Strings(sorted)
	var changes []chatGPTBindingChange
	for _, name := range sorted {
		fromIDs, toIDs := chatGPTProviderBoundAccounts(oldCfg, name), chatGPTProviderBoundAccounts(newCfg, name)
		if sameStringSlice(fromIDs, toIDs) {
			continue
		}
		change := chatGPTBindingChange{provider: name, fromIDs: fromIDs, toIDs: toIDs}
		if len(fromIDs) == 1 {
			change.from = fromIDs[0]
		}
		if len(toIDs) == 1 {
			change.to = toIDs[0]
		}
		changes = append(changes, change)
	}
	return changes
}

// emitChatGPTBindingEvents 为每个绑定变化的 Provider 写一条账户事件。只在释放 cfgMu 后调用：
// 读取账户显示名需要账户锁，不与配置锁嵌套。
func (s *server) emitChatGPTBindingEvents(changes []chatGPTBindingChange) {
	if s.eventLog == nil || len(changes) == 0 {
		return
	}
	label := func(id string) string {
		if s.chatgptAuth != nil {
			if view, ok := s.chatgptAuth.Account(id); ok && view.Email != "" {
				return view.Email
			}
		}
		return id
	}
	for _, change := range changes {
		event := metrics.Event{Kind: "account_binding_changed", Provider: change.provider}
		fromSet := make(map[string]struct{}, len(change.fromIDs))
		toSet := make(map[string]struct{}, len(change.toIDs))
		for _, id := range change.fromIDs {
			fromSet[id] = struct{}{}
		}
		for _, id := range change.toIDs {
			toSet[id] = struct{}{}
		}
		var added, removed []string
		for _, id := range change.toIDs {
			if _, ok := fromSet[id]; !ok {
				added = append(added, id)
			}
		}
		for _, id := range change.fromIDs {
			if _, ok := toSet[id]; !ok {
				removed = append(removed, id)
			}
		}
		switch {
		case len(change.fromIDs) == 0:
			event.AccountIDs = append([]string(nil), change.toIDs...)
			event.Account = label(change.toIDs[0])
			if len(change.toIDs) == 1 {
				event.Detail = "Provider 已绑定该账户"
			} else {
				event.Detail = "Provider 已绑定 " + strings.Join(labelsOf(change.toIDs, label), "、")
			}
		case len(change.toIDs) == 0:
			event.AccountIDs = append([]string(nil), change.fromIDs...)
			event.Account = label(change.fromIDs[0])
			if len(change.fromIDs) == 1 {
				event.Detail = "Provider 已解除绑定"
			} else {
				event.Detail = "Provider 已解除全部账户绑定"
			}
		case len(change.fromIDs) == 1 && len(change.toIDs) == 1:
			event.AccountIDs = []string{change.fromIDs[0], change.toIDs[0]}
			event.Account = label(change.toIDs[0])
			event.Detail = "Provider 已从 " + label(change.fromIDs[0]) + " 改绑到该账户"
		default:
			event.AccountIDs = append(append([]string(nil), change.fromIDs...), change.toIDs...)
			event.Account = label(change.toIDs[0])
			switch {
			case len(added) > 0 && len(removed) > 0:
				event.Detail = "Provider 绑定账户已调整：新增 " + strings.Join(labelsOf(added, label), "、") + "，移除 " + strings.Join(labelsOf(removed, label), "、")
			case len(added) > 0:
				event.Detail = "Provider 已追加绑定账户 " + strings.Join(labelsOf(added, label), "、")
			case len(removed) > 0:
				event.Detail = "Provider 已移除绑定账户 " + strings.Join(labelsOf(removed, label), "、")
			default:
				event.Detail = "Provider 绑定账户顺序已调整"
			}
		}
		s.eventLog.AddEvent(event)
	}
}

func labelsOf(ids []string, label func(string) string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, label(id))
	}
	return out
}

func (s *server) resolveClient(proxyURL string) (*http.Client, error) {
	if s.resolveHTTPClient == nil {
		return nil, errors.New("HTTP client 池未初始化")
	}
	return s.resolveHTTPClient(proxyURL)
}

func (s *server) handle(w http.ResponseWriter, r *http.Request) {
	urlPath := strings.Split(r.URL.Path, "?")[0]
	setSecurityHeaders(w)
	if isProviderQueryPath(urlPath) {
		setProviderQueryHeaders(w)
	}

	// 前端页面：GET/HEAD / 返回 index.html
	if urlPath == "/" {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead)
			return
		}
		s.handleIndex(w, r)
		return
	}

	if strings.HasPrefix(urlPath, "/vendor/") {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead)
			return
		}
		s.handleStatic(w, r, urlPath)
		return
	}

	// 非静态请求只接受本机 loopback、配置中的 host，或 0.0.0.0/:: 监听时的 IP 字面量。
	// 这一层独立于 Origin 校验，用来阻断 DNS rebinding 下同源页面读取网关响应。
	s.cfgMu.RLock()
	requestCfg := s.cfg
	s.cfgMu.RUnlock()
	if !allowRequestHost(r, requestCfg) {
		writeForbiddenHost(w)
		return
	}

	// 开发模式前端热加载：仅 AI_GATEWAY_WEB_DIR 启用时可用
	if urlPath == "/__dev/reload" && s.webDevDir != "" {
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleDevReload(w, r)
		return
	}

	// 配置管理 API：/api/config/*
	if strings.HasPrefix(urlPath, "/api/config") {
		s.handleConfigAPI(w, r)
		return
	}

	if strings.HasPrefix(urlPath, "/api/chatgpt/") {
		s.handleChatGPTAuthAPI(w, r, urlPath)
		return
	}

	if urlPath == "/api/metrics" {
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleMetrics(w, r)
		return
	}

	if urlPath == "/api/logs/redaction-details" {
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		if isCrossSiteRequest(r) {
			writeForbiddenOrigin(w)
			return
		}
		s.handleLogRedactionDetails(w, r)
		return
	}

	if urlPath == "/api/logs" {
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleLogs(w, r)
		return
	}

	if urlPath == "/api/debug/run" {
		s.handleDebugRun(w, r)
		return
	}

	// 脱敏试跑沙箱：无状态、零落盘、不写请求日志。
	if urlPath == "/api/redaction/test" {
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		if isCrossSiteRequest(r) {
			writeForbiddenOrigin(w)
			return
		}
		if requestMediaType(r) != "application/json" {
			writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "脱敏试跑请求须使用 application/json")
			return
		}
		s.handleRedactionTest(w, r)
		return
	}

	// 清空进程内兜底还原表。
	if urlPath == "/api/redaction/vault/clear" {
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		if isCrossSiteRequest(r) {
			writeForbiddenOrigin(w)
			return
		}
		s.handleRedactionVaultClear(w, r)
		return
	}

	if urlPath == "/api/providers/health" {
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		if isCrossSiteRequest(r) {
			writeForbiddenOrigin(w)
			return
		}
		s.handleProviderHealthCheck(w, r)
		return
	}

	// 手动重置熔断器。不与 /api/providers/health 合并：两者判据不同，
	// 耦合起来「为什么这个上游被放行了」会变得难以解释。
	if urlPath == "/api/providers/breaker/reset" {
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		if isCrossSiteRequest(r) {
			writeForbiddenOrigin(w)
			return
		}
		s.handleBreakerReset(w, r)
		return
	}

	if urlPath == "/api/providers/keys/cooldown/reset" {
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		if isCrossSiteRequest(r) {
			writeForbiddenOrigin(w)
			return
		}
		s.handleKeyCooldownReset(w, r)
		return
	}

	// 拉取某 provider 上游的 /v1/models 真实模型列表（非网关自己的 /v1/models）。
	// 用已落盘配置里的 apiKey 探测；供前端配置路由时选择目标模型。
	if urlPath == "/api/providers/models" {
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		if isCrossSiteRequest(r) {
			writeForbiddenOrigin(w)
			return
		}
		s.handleProviderModels(w, r)
		return
	}

	if urlPath == "/api/providers/models/refresh" {
		s.handleProviderModelsRefresh(w, r)
		return
	}
	if urlPath == "/api/providers/balances/refresh" {
		s.handleProviderBalancesRefresh(w, r)
		return
	}
	if urlPath == "/api/providers/balances" {
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		if isCrossSiteRequest(r) {
			writeForbiddenOrigin(w)
			return
		}
		s.handleProviderBalances(w, r)
		return
	}

	// 用弹窗当前表单值临时探测 provider；不读入配置作为探测目标，也绝不写首页健康缓存。
	if urlPath == "/api/providers/probe" {
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		if isCrossSiteRequest(r) {
			writeForbiddenOrigin(w)
			return
		}
		if requestMediaType(r) != "application/json" {
			writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "检测请求须使用 application/json")
			return
		}
		s.handleProviderProbe(w, r)
		return
	}

	// /health 端点
	if urlPath == "/health" {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead)
			return
		}
		s.handleHealth(w, r.Method == http.MethodHead)
		return
	}

	// /v1/models 端点：返回已配置的可用模型列表
	if urlPath == "/v1/models" {
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleModels(w)
		return
	}

	// 获取配置快照（避免长时间持有读锁）
	s.cfgMu.RLock()
	cfg := s.cfg
	s.cfgMu.RUnlock()

	clientFormat := converter.DetectClientFormat(urlPath)
	if clientFormat == "" {
		writeJSONError(w, http.StatusNotFound, "gateway_error", "未知端点: "+urlPath)
		return
	}
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w, http.MethodPost)
		return
	}
	if isCrossSiteRequest(r) {
		writeForbiddenOrigin(w)
		return
	}
	if requestMediaType(r) != "application/json" {
		writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "推理请求须使用 application/json")
		return
	}

	s.runInference(w, r, urlPath, cfg, clientFormat, inferenceHooks{})
}

func (s *server) runInference(w http.ResponseWriter, r *http.Request, urlPath string, cfg *config.Config, clientFormat string, hooks inferenceHooks) (result *metrics.RequestLog) {
	reqID := hooks.RequestID
	if reqID == "" {
		reqID = nextReqID()
	}
	start := time.Now()
	responseWriter := w
	rec := &statusRecorder{ResponseWriter: w}
	w = rec
	reqLog := metrics.RequestLog{
		ID:           reqID,
		Started:      start,
		StartedAt:    start.Format(time.RFC3339Nano),
		Time:         start.In(beijingLoc).Format("2006-01-02 15:04:05"),
		Method:       r.Method,
		Path:         urlPath,
		ClientIP:     clientIP(r),
		ClientFormat: clientFormat,
		Format:       clientFormat,
		Debug:        hooks.DebugMode != "",
		DebugMode:    hooks.DebugMode,
	}
	defer func() {
		reqLog.Status = rec.Status()
		reqLog.ResponseBytes = rec.Bytes()
		reqLog.DurationMs = time.Since(start).Milliseconds()
		if reqLog.Error == "" && reqLog.Status >= 400 {
			reqLog.Error = http.StatusText(reqLog.Status)
		}
		finalizeErrorProvenance(&reqLog, r)
		if reqLog.Error != "" {
			logf(reqID, "错误来源=%s 类别=%s: %s", reqLog.ErrorSource, reqLog.ErrorCategory, reqLog.Error)
		}
		if hooks.DebugMode != "" {
			if response, ok := responseWriter.(interface {
				DebugResponseStatus() int
				DebugResponseBytes() int64
			}); ok {
				reqLog.Status = response.DebugResponseStatus()
				reqLog.ResponseBytes = response.DebugResponseBytes()
			}
		}
		s.metrics.Add(reqLog)
		result = &reqLog
	}()

	logf(reqID, "→ %s %s [%s]", r.Method, urlPath, clientFormat)

	raw, err := readBodyLimited(r, maxProxyBodyBytes)
	if err != nil {
		if errors.Is(err, errRequestBodyTooLarge) {
			reqLog.ErrorSource = "gateway"
			reqLog.ErrorCategory = "request_too_large"
			reqLog.Error = err.Error()
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", err.Error())
			return
		}
		reqLog.ErrorSource = "client"
		reqLog.ErrorCategory = "request_read_error"
		reqLog.Error = "读取请求失败: " + err.Error()
		writeJSONError(w, http.StatusBadRequest, "gateway_error", reqLog.Error)
		return
	}

	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		reqLog.ErrorSource = "gateway"
		reqLog.ErrorCategory = "request_invalid_json"
		reqLog.Error = "请求体 JSON 解析失败: " + err.Error()
		writeJSONError(w, http.StatusBadRequest, "gateway_error", reqLog.Error)
		return
	}

	model, _ := body["model"].(string)
	reqLog.Model = model

	// 规范化为内部格式
	var internal *converter.Internal
	switch clientFormat {
	case "anthropic":
		internal = converter.FromAnthropic(body)
	case "openai-chat":
		internal = converter.FromOpenAIChat(body)
	default:
		internal = converter.FromOpenAIResponses(body)
	}
	model = internal.Model
	reqLog.Model = model
	reqLog.Stream = internal.Stream

	// 路由匹配：得到按配置顺序排列的候选列表，作为故障转移的尝试顺序
	var (
		matched  *router.Match
		routeErr error
	)
	if hooks.RouteResolver != nil {
		matched, routeErr = hooks.RouteResolver(model, cfg)
	} else {
		matched = router.MatchRoute(model, cfg)
	}
	if routeErr != nil {
		if matched != nil {
			reqLog.Route = matched.RouteMatch
		}
		var debugErr *routeResolutionError
		if errors.As(routeErr, &debugErr) {
			reqLog.ErrorSource = "gateway"
			reqLog.ErrorCategory = debugErr.Type
			reqLog.Error = debugErr.Message
			if debugErr.Status > 0 {
				writeJSONError(w, debugErr.Status, debugErr.Type, debugErr.Message)
			}
			return
		}
		reqLog.ErrorSource = "gateway"
		reqLog.ErrorCategory = "route_resolution_error"
		reqLog.Error = routeErr.Error()
		writeJSONError(w, http.StatusBadGateway, "gateway_error", reqLog.Error)
		return
	}
	if matched == nil {
		reqLog.ErrorSource = "gateway"
		reqLog.ErrorCategory = "route_not_found"
		reqLog.Error = fmt.Sprintf("没有匹配 model %q 的路由规则", model)
		writeJSONError(w, http.StatusBadRequest, "gateway_error", reqLog.Error)
		return
	}
	reqLog.Route = matched.RouteMatch

	// 是否需要视觉识别：路由配了 vision 且消息含图片
	needVision := matched.VisionProvider != nil && vision.HasImages(internal.Messages)

	// vision provider 被禁用：路由配了 vision 但该 provider enabled=false，
	// MatchRoute 把 VisionProvider 置 nil 并标记 VisionDisabled。此时图片翻译
	// 整段跳过，请求带原始图片块打到目标模型。按 Q10/F1 把每张图片记为一次
	// 识别失败，复用现有软降级通道，让这个降级在 /api/metrics 与运行异常区可见。
	if matched.VisionDisabled && vision.HasImages(internal.Messages) {
		imgCount := vision.CountImages(internal.Messages)
		reqLog.VisionImages = imgCount
		reqLog.VisionFailed = imgCount
		reqLog.VisionFailCategory = "other"
		reqLog.VisionFailMessage = "vision provider 已禁用，跳过图片翻译"
	}

	// 目标格式兼容性只由客户端请求和目标协议决定，与 provider 地址、模型名无关。
	// 同格式透传保留原始请求体，不做 canonical 校验；其他格式每种只预检一次。
	conversionErrors := make(map[string]error)
	checkedFormats := make(map[string]struct{})
	hasCompatibleFormat := false
	hasDisabledCandidate := false
	var firstConversionErr error
	for _, candidate := range matched.Candidates {
		if candidate.Disabled || !candidate.Provider.IsEnabled() {
			hasDisabledCandidate = true
			continue
		}
		format := candidate.Provider.Format
		if converter.IsPassthrough(format, clientFormat) {
			hasCompatibleFormat = true
			continue
		}
		// 视觉翻译会替换 URL 图片；Gemini 的图片兼容性须对翻译后的消息裁决。
		if needVision && format == "gemini" {
			hasCompatibleFormat = true
			continue
		}
		if _, checked := checkedFormats[format]; !checked {
			checkedFormats[format] = struct{}{}
			conversionErrors[format] = converter.ValidateTargetCompatibility(internal, format)
		}
		if err := conversionErrors[format]; err != nil {
			if firstConversionErr == nil {
				firstConversionErr = err
			}
			continue
		}
		hasCompatibleFormat = true
	}
	// 没有可转发目标时无需调用视觉模型。人工禁用由候选循环优先记录并裁决终态。
	needVision = needVision && hasCompatibleFormat
	reqLog.Vision = needVision
	if !hasCompatibleFormat && !hasDisabledCandidate {
		reqLog.ErrorSource = "gateway"
		reqLog.ErrorCategory = "gateway_conversion_unsupported"
		var trail trailBuffer
		for index, candidate := range matched.Candidates {
			err := conversionErrors[candidate.Provider.Format]
			if err == nil {
				err = firstConversionErr
			}
			started := time.Now()
			detail := metrics.AttemptDetail{
				Sequence:       index + 1,
				Provider:       candidate.Provider.Name,
				TargetModel:    candidate.TargetModel,
				ProviderFormat: candidate.Provider.Format,
				StartedAt:      started.In(beijingLoc).Format(time.RFC3339Nano),
				Outcome:        "build_error",
			}
			setAttemptBuildError(&detail, err)
			detail.DurationMs = time.Since(started).Milliseconds()
			appendAttemptDetail(&reqLog, detail)
			trail.Add(candidate.Provider.Name + ":build_error")
		}
		reqLog.Attempts = 0
		reqLog.AttemptTrail = trail.String()
		reqLog.Error = "请求协议转换失败: " + firstConversionErr.Error()
		logf(reqID, "  所有目标格式均不兼容，返回 conversion_error: %s", firstConversionErr)
		writeJSONError(w, http.StatusBadRequest, "conversion_error", reqLog.Error)
		return
	}

	// 粘性键必须在 vision 翻译之前算：翻译会把图片块换成文字描述，
	// 而描述随缓存命中情况变化，会让同一会话前后算出两个不同的键。
	//
	// 只在真的会用到时才算：单候选路由和 failover 策略下 Select 根本不看这个键，
	// 而默认配置正是这一档，没必要为每个请求把 10-25 KB 的 system prompt 过一遍 SHA-256。
	stickyKey := ""
	if len(matched.Candidates) > 1 && balancer.UsesSticky(matched.Strategy) {
		stickyKey = balancer.StickyKey(internal.System, internal.Messages)
	}
	// 候选尝试顺序：strategy 决定「先试谁」，failover 决定「失败了还能试谁」，两者正交。
	order := s.candidateOrder(matched, stickyKey)

	// 首个候选决定日志与提示里的展示信息（真实使用的候选在循环里逐次覆盖）
	first := matched.Candidates[order[0]]
	reqLog.Provider = first.Provider.Name
	reqLog.TargetModel = first.TargetModel
	reqLog.UpstreamFormat = first.Provider.Format
	displayModel := first.TargetModel
	if needVision {
		displayModel = matched.VisionModel
	}
	logf(reqID, "→ %s → %s [%d msgs, stream=%v]", model, displayModel, len(internal.Messages), internal.Stream)

	// 图片翻译放在候选循环之外：产出的是文字描述，与具体目标无关，重复调用纯浪费
	if needVision {
		vp := matched.VisionProvider
		if !vp.UsesKeyList() {
			vp.APIKey = router.ResolveAPIKey(vp, r.Header)
		}
		// Gemini 使用原生视觉请求，其余格式沿用 OpenAI Chat；全局扩展按实际出网协议选择。
		// Provider 局部 extraHeaders/body 仍不参与视觉请求；UA 保持 Provider > 全局。
		visionFormat := "openai"
		if vp.Format == "gemini" {
			visionFormat = "gemini"
		}
		visionExtras := vision.RequestExtras{GlobalUserAgent: cfg.GlobalUserAgentForFormat(visionFormat)}
		if extras := cfg.GlobalUpstreamExtras.ForFormat(visionFormat); extras != nil {
			visionExtras.GlobalHeaders = extras.ActiveHeaders()
			visionExtras.GlobalBody = extras.ActiveBody()
		}
		reqLog.VisionModel = matched.VisionModel
		var visionResult vision.Result
		internal.Messages, visionResult = s.translator.Translate(r.Context(), internal.Messages, vp, matched.VisionModel,
			func(f string, a ...any) { logf(reqID, f, a...) }, visionExtras)
		reqLog.VisionImages = visionResult.Total
		reqLog.VisionCached = visionResult.Cached
		reqLog.VisionRecognized = visionResult.Recognized
		reqLog.VisionFailed = visionResult.Failed
		if visionResult.FirstFailure != nil {
			reqLog.VisionFailCategory = visionResult.FirstFailure.Category
			reqLog.VisionFailMessage = visionResult.FirstFailure.Message
		}
		for _, candidate := range matched.Candidates {
			if !candidate.Disabled && candidate.Provider.Format == "gemini" {
				conversionErrors["gemini"] = converter.ValidateTargetCompatibility(internal, "gemini")
				break
			}
		}
	}

	// 只有字符估算可以跨候选共享；分词模式按实际尝试的协议和请求字段分别计算。
	estimator := requestEstimator{origins: &s.reasoningOrigins}
	var skippedWindows []string

	// 候选尝试范围：failover 关闭时只试首个候选，行为与单目标时代一致。
	// 注意这里不看 strategy：round-robin 关掉 failover 是合法组合，
	// 表示「分流但不转移」——选中的那个失败就直接返回。
	attemptLimit := 1
	if cfg.Failover.Enabled && len(matched.Candidates) > 1 {
		attemptLimit = cfg.Failover.AttemptLimit()
		if attemptLimit > len(matched.Candidates) {
			attemptLimit = len(matched.Candidates)
		}
		if attemptLimit < 1 {
			attemptLimit = 1
		}
	}

	var (
		trail         trailBuffer
		buildErr      string
		attempts      int
		lastAbandoned bool
		breakerSkips  int
		// 人工禁用不消耗额度。单独统计其中的候选级禁用，便于终态区分原因。
		disabledSkips       int
		targetDisabledSkips int
		// pausedSkips 因绑定的 ChatGPT OAuth 账户被暂停而跳过的次数，与停用同档：
		// 不消耗额度、不借熔断探针（D01）。
		pausedSkips int
		// cooldownSkips 因绑定账户处于共享冷却而跳过的次数；soonestCooldown 是其中最早的到期时间。
		// cooldownTriggered 表示本请求的某次真实尝试触发了冷却，lastCooldown 表示最后一个候选的放弃由它导致。
		cooldownSkips     int
		soonestCooldown   time.Time
		cooldownTriggered bool
		lastCooldown      bool
		// lastCooldownClass 记录最后一次放弃触发的账户冷却分类，用于终态区分额度耗尽与其他冷却。
		lastCooldownClass chatgptauth.CooldownClass
		// accountAuthSkips 因绑定账户需重新授权或缺失而跳过的次数（无冷却时优先于暂停终态）。
		accountAuthSkips int
		// freeSkips 因上游自报限流而放弃、且未消耗额度的次数
		freeSkips          int
		keySkips           int
		soonestRetry       time.Duration
		soonestKeyRetry    time.Time
		nextHTTPAttemptNo  int
		nextDetailSequence int
		localRetryCanceled bool
		redactionTerminal  bool
	)
	// 按 order 遍历全部候选，但真实尝试次数受 attemptLimit 约束：
	// 被熔断跳过的候选不消耗尝试额度，否则熔断反而会削弱可用性。
	for pos := 0; pos < len(order) && attempts < attemptLimit; pos++ {
		candidate := matched.Candidates[order[pos]]
		name := candidate.Provider.Name
		continuousRetry := candidate.LocalRetryMode == config.LocalRetryModeUntilDisconnect
		providerUnavailable := false
		if !candidate.Disabled && continuousRetry {
			// 持续模式在候选前置冷却等待后刷新 Provider，避免配置已停用或删除时
			// 仍使用路由匹配时的旧快照发出请求。
			currentProvider := s.currentProviderSnapshot(name)
			if currentProvider == nil {
				providerUnavailable = true
			} else {
				candidate.Provider = currentProvider
			}
		}

		// 人工禁用优先于账户、密钥和熔断检查。两级同时禁用时记录当前路由的直接原因。
		if candidate.Disabled || providerUnavailable || !candidate.Provider.IsEnabled() {
			disabledSkips++
			reason := "provider_disabled"
			if candidate.Disabled {
				targetDisabledSkips++
				reason = "target_disabled"
			}
			trail.Add(name + ":" + reason)
			skipStarted := time.Now()
			nextDetailSequence++
			appendAttemptDetail(&reqLog, metrics.AttemptDetail{
				Sequence:       nextDetailSequence,
				Kind:           reason,
				Provider:       name,
				TargetModel:    candidate.TargetModel,
				ProviderFormat: candidate.Provider.Format,
				StartedAt:      skipStarted.In(beijingLoc).Format(time.RFC3339Nano),
				DurationMs:     time.Since(skipStarted).Milliseconds(),
				Outcome:        "skipped",
				Reason:         reason,
			})
			if candidate.Disabled {
				logf(reqID, "  候选 %s/%s 已禁用，跳过", name, candidate.TargetModel)
			} else {
				logf(reqID, "  候选 %s 已禁用，跳过", name)
			}
			continue
		}

		// ChatGPT OAuth 账户前置过滤：一次性快照检查全部绑定账户是否存在可选择项。
		// 无可选账户时不消耗额度、不调用 breaker.Allow（与 Provider 停用、熔断跳过同档）。
		if candidate.Provider.AuthType == "chatgptOAuth" && s.chatgptAuth != nil {
			accountIDs := candidate.Provider.BoundAccountIDs()
			if len(accountIDs) == 0 {
				// 停用 Provider 已在上面跳过；异常出现空绑定按构建错误处理。
				buildErr = "ChatGPT OAuth Provider 未绑定任何账户"
				trail.Add(name + ":build_error")
				nextDetailSequence++
				skipStarted := time.Now()
				appendAttemptDetail(&reqLog, metrics.AttemptDetail{
					Sequence:       nextDetailSequence,
					Kind:           "build_skip",
					Provider:       name,
					TargetModel:    candidate.TargetModel,
					ProviderFormat: candidate.Provider.Format,
					StartedAt:      skipStarted.In(beijingLoc).Format(time.RFC3339Nano),
					DurationMs:     time.Since(skipStarted).Milliseconds(),
					Outcome:        "build_error",
					Reason:         "oauth_no_account",
					Error:          buildErr,
				})
				logf(reqID, "  候选 %s 的 ChatGPT OAuth Provider 未绑定任何账户，跳过", name)
				continue
			}
			summary := s.chatgptAuth.InspectAccounts(accountIDs)
			if len(summary.SelectableIDs) == 0 {
				if continuousRetry {
					if !summary.SoonestCooldown.IsZero() {
						if waitUntilContext(r.Context(), summary.SoonestCooldown) {
							pos--
							continue
						}
						localRetryCanceled = true
						break
					}
					// 全暂停 / 全需重授权 / 缺失：没有自动恢复时间，不死等，直接按下方终态中止。
				}
				for _, id := range summary.PausedIDs {
					s.recordChatGPTAccountAdmissionSkip(r.Context(), id, false, chatgptauth.SkipAccountPaused)
				}
				for _, id := range summary.CooldownIDs {
					s.recordChatGPTAccountAdmissionSkip(r.Context(), id, false, chatgptauth.SkipCooldown)
				}
				for _, id := range summary.ReauthIDs {
					s.recordChatGPTAccountAdmissionSkip(r.Context(), id, false, chatgptauth.SkipAuthorization)
				}
				for _, id := range summary.MissingIDs {
					s.recordChatGPTAccountAdmissionSkip(r.Context(), id, false, chatgptauth.SkipAuthorization)
				}
				nextDetailSequence++
				skipStarted := time.Now()
				switch {
				case len(summary.CooldownIDs) > 0:
					cooldownSkips++
					if !summary.SoonestCooldown.IsZero() && (soonestCooldown.IsZero() || summary.SoonestCooldown.Before(soonestCooldown)) {
						soonestCooldown = summary.SoonestCooldown
					}
					trail.Add(name + ":account_cooldown")
					appendAttemptDetail(&reqLog, metrics.AttemptDetail{
						Sequence:       nextDetailSequence,
						Kind:           "account_cooldown",
						Provider:       name,
						AccountID:      summary.CooldownIDs[0],
						TargetModel:    candidate.TargetModel,
						ProviderFormat: candidate.Provider.Format,
						StartedAt:      skipStarted.In(beijingLoc).Format(time.RFC3339Nano),
						DurationMs:     time.Since(skipStarted).Milliseconds(),
						Outcome:        "skipped",
						Reason:         "account_cooldown",
						RetryAfterMs:   time.Until(summary.SoonestCooldown).Milliseconds(),
					})
					logf(reqID, "  候选 %s 的 ChatGPT OAuth 账户处于共享冷却中，跳过", name)
				case len(summary.ReauthIDs) > 0 || len(summary.MissingIDs) > 0:
					accountAuthSkips++
					blockedID := candidate.Provider.PrimaryAccountID()
					if len(summary.ReauthIDs) > 0 {
						blockedID = summary.ReauthIDs[0]
					} else if len(summary.MissingIDs) > 0 {
						blockedID = summary.MissingIDs[0]
					}
					trail.Add(name + ":account_reauth_required")
					appendAttemptDetail(&reqLog, metrics.AttemptDetail{
						Sequence:       nextDetailSequence,
						Kind:           "account_auth_skip",
						Provider:       name,
						AccountID:      blockedID,
						TargetModel:    candidate.TargetModel,
						ProviderFormat: candidate.Provider.Format,
						StartedAt:      skipStarted.In(beijingLoc).Format(time.RFC3339Nano),
						DurationMs:     time.Since(skipStarted).Milliseconds(),
						Outcome:        "skipped",
						Reason:         "account_reauth_required",
					})
					logf(reqID, "  候选 %s 的 ChatGPT OAuth 账户需要重新授权，跳过", name)
				default:
					pausedSkips++
					pausedID := candidate.Provider.PrimaryAccountID()
					if len(summary.PausedIDs) > 0 {
						pausedID = summary.PausedIDs[0]
					}
					trail.Add(name + ":account_paused")
					appendAttemptDetail(&reqLog, metrics.AttemptDetail{
						Sequence:       nextDetailSequence,
						Kind:           "account_paused",
						Provider:       name,
						AccountID:      pausedID,
						TargetModel:    candidate.TargetModel,
						ProviderFormat: candidate.Provider.Format,
						StartedAt:      skipStarted.In(beijingLoc).Format(time.RFC3339Nano),
						DurationMs:     time.Since(skipStarted).Milliseconds(),
						Outcome:        "skipped",
						Reason:         "account_paused",
					})
					logf(reqID, "  候选 %s 的 ChatGPT OAuth 账户已暂停，跳过", name)
				}
				continue
			}
		}

		// 目标协议不兼容是本地跳过：不占真实尝试额度，也不借用熔断探针。
		if err := conversionErrors[candidate.Provider.Format]; err != nil {
			buildErr = err.Error()
			trail.Add(name + ":build_error")
			nextDetailSequence++
			started := time.Now()
			detail := metrics.AttemptDetail{
				Sequence:       nextDetailSequence,
				Provider:       name,
				TargetModel:    candidate.TargetModel,
				ProviderFormat: candidate.Provider.Format,
				StartedAt:      started.In(beijingLoc).Format(time.RFC3339Nano),
				Outcome:        "build_error",
			}
			setAttemptBuildError(&detail, err)
			detail.DurationMs = time.Since(started).Milliseconds()
			appendAttemptDetail(&reqLog, detail)
			logf(reqID, "  候选 %s 目标格式不兼容，跳过: %s", name, err)
			continue
		}

		if candidate.Provider.UsesKeyList() && (s.keyPool == nil || !s.keyPool.HasSelectable(name, candidate.Provider, nil)) {
			if continuousRetry {
				retryAt := s.keyPool.EarliestRecovery(name, candidate.Provider)
				if !retryAt.IsZero() {
					if waitUntilContext(r.Context(), retryAt) {
						pos--
						continue
					}
					localRetryCanceled = true
					break
				}
			}
			keySkips++
			retryAt := s.keyPool.EarliestRecovery(name, candidate.Provider)
			if !retryAt.IsZero() && (soonestKeyRetry.IsZero() || retryAt.Before(soonestKeyRetry)) {
				soonestKeyRetry = retryAt
			}
			trail.Add(name + ":no_selectable_key")
			nextDetailSequence++
			skipStarted := time.Now()
			appendAttemptDetail(&reqLog, metrics.AttemptDetail{
				Sequence:       nextDetailSequence,
				Kind:           "key_skip",
				Provider:       name,
				TargetModel:    candidate.TargetModel,
				ProviderFormat: candidate.Provider.Format,
				StartedAt:      skipStarted.In(beijingLoc).Format(time.RFC3339Nano),
				DurationMs:     time.Since(skipStarted).Milliseconds(),
				Outcome:        "skipped",
				Reason:         "no_selectable_key",
			})
			logf(reqID, "  候选 %s 没有可选择的 Provider 密钥，跳过", name)
			continue
		}

		// 熔断过滤：开路的 provider 直接跳过，不占用尝试额度
		if s.breaker != nil {
			allowed, retryAfter := s.breaker.Allow(name)
			if !allowed {
				breakerSkips++
				trail.Add(name + ":breaker_open")
				nextDetailSequence++
				appendAttemptDetail(&reqLog, metrics.AttemptDetail{
					Sequence:       nextDetailSequence,
					Kind:           "breaker_skip",
					Provider:       name,
					TargetModel:    candidate.TargetModel,
					ProviderFormat: candidate.Provider.Format,
					StartedAt:      time.Now().In(beijingLoc).Format(time.RFC3339Nano),
					Outcome:        "skipped",
					Reason:         "breaker_open",
				})
				if retryAfter > 0 && (soonestRetry == 0 || retryAfter < soonestRetry) {
					soonestRetry = retryAfter
				}
				logf(reqID, "  候选 %s 已熔断，跳过（剩余冷却 %dms）", name, retryAfter.Milliseconds())
				continue
			}
		}

		plan, prepareErr := estimator.plan(r.Context(), forwardAttemptInput{
			cfg: cfg, reqID: reqID, clientFormat: clientFormat, internal: internal, rawBody: body, needVision: needVision,
			candidate: candidate, targetCompatibilityPrevalidated: true, debugReasoningEffort: hooks.DebugReasoningEffort,
		})
		if prepareErr != nil {
			if s.breaker != nil {
				s.breaker.Report(name, breaker.OutcomeIgnored)
			}
			buildErr = prepareErr.Error()
			trail.Add(name + ":build_error")
			nextDetailSequence++
			detail := metrics.AttemptDetail{
				Sequence: nextDetailSequence, Provider: name, TargetModel: candidate.TargetModel,
				ProviderFormat: candidate.Provider.Format, StartedAt: time.Now().In(beijingLoc).Format(time.RFC3339Nano),
			}
			setAttemptBuildError(&detail, prepareErr)
			appendAttemptDetail(&reqLog, detail)
			continue
		}
		if candidate.ContextWindow != nil {
			reqLog.EstimatedInputTokens = plan.input
		}
		if plan.exceeded {
			skippedWindows = append(skippedWindows, plan.message(candidate, cfg.SafetyMargin()))
			trail.Add(name + ":context_exceeded")
			nextDetailSequence++
			skipStarted := time.Now()
			appendAttemptDetail(&reqLog, metrics.AttemptDetail{
				Sequence:       nextDetailSequence,
				Kind:           "context_skip",
				Provider:       name,
				TargetModel:    candidate.TargetModel,
				ProviderFormat: candidate.Provider.Format,
				StartedAt:      skipStarted.In(beijingLoc).Format(time.RFC3339Nano),
				DurationMs:     time.Since(skipStarted).Milliseconds(),
				Outcome:        "skipped",
				Reason:         "context_window_exceeded",
			})
			// Allow 返回 true 时在半开状态下已经借出探针额度（probesInFlight++），
			// context skip 没有进入 forwardAttempt、拿不到上游结论，必须归还探针，
			// 否则该 provider 会被永久卡在「探针额度已满」。OutcomeIgnored 正是为此
			// 设计：归还探针、不改判据，与 buildErr 分支同构。
			if s.breaker != nil {
				s.breaker.Report(name, breaker.OutcomeIgnored)
			}
			logf(reqID, "  候选 %s 装不下请求，跳过（估算输入 %d、可用预算 %d）", name, plan.input, plan.budget)
			continue
		}
		persistentCandidateEntered := continuousRetry

		// 是否还有后续候选可试：额度未用尽且 order 里后面还有候选
		hasCompatibleNext := false
		for nextPos := pos + 1; nextPos < len(order); nextPos++ {
			next := matched.Candidates[order[nextPos]]
			// 人工禁用或账户已暂停/冷却/需重授权的候选不能算作「还有后续可试」，
			// 否则最后一个真实候选的失败会被放弃，客户端只拿到合成的 502。
			if !next.Disabled && next.Provider.IsEnabled() && conversionErrors[next.Provider.Format] == nil && !s.candidateAccountBlocked(next.Provider) {
				hasCompatibleNext = true
				break
			}
		}
		hasNext := attempts+1 < attemptLimit && hasCompatibleNext
		localRetriesRemaining := candidate.LocalRetryMax
		localRetryAttempt := false
		excludedKeys := make(map[string]struct{})
		excludedAccounts := make(map[string]struct{})
		candidateActualAttempts := 0
		candidateAllFreeAttempts := true
		candidateNoKey := false
		candidateKeySelectionExhausted := false
		candidateAccountExhausted := false
		candidateAccountUnavailable := false
		// candidatePaused 表示本候选在准入阶段因账户暂停放弃；有过真实尝试时保留最后一次真实结论。
		candidatePaused := false
		// candidateCooledDown 表示准入阶段的放弃来自账户共享冷却而不是暂停。
		candidateCooledDown := false
		outcomeTrailRecorded := false
		retryAfterAdmission := false
		var outcome forwardAttemptOutcome
		// 同候选的本地重试 / 多密钥 / 多账户切换复用同一份脱敏结果与还原表。
		redactionState := &candidateRedactionState{}
		for {
			if persistentCandidateEntered && localRetryAttempt {
				currentProvider := s.currentProviderSnapshot(name)
				if currentProvider == nil || !currentProvider.IsEnabled() {
					candidatePaused = true
					trail.Add(name + ":provider_disabled")
					break
				}
				candidate.Provider = currentProvider
			}
			disableGenerationTimeout := candidate.TimeoutMode == config.TimeoutModeClient
			chainRemaining := time.Duration(requestChainBudgetMsForMode(cfg, internal.Stream && !candidate.DisableStream, disableGenerationTimeout)) * time.Millisecond
			isOAuth := candidate.Provider.AuthType == "chatgptOAuth" && s.chatgptAuth != nil
			accountIDs := candidate.Provider.BoundAccountIDs()
			multiAccount := isOAuth && (candidate.Provider.UsesAccountList() || len(accountIDs) > 1)
			for {
				var ticket *keypool.Ticket
				allowKeySwitch := false
				selAccountID := ""
				allowAccountSwitch := false
				if candidate.Provider.UsesKeyList() {
					var retryAt time.Time
					ticket, retryAt = s.keyPool.Select(name, candidate.Provider, excludedKeys)
					if ticket == nil {
						if persistentCandidateEntered {
							recoverAt := retryAt
							if recoverAt.IsZero() {
								recoverAt = s.keyPool.EarliestRecovery(name, candidate.Provider)
							}
							if !recoverAt.IsZero() {
								if waitUntilContext(r.Context(), recoverAt) {
									excludedKeys = make(map[string]struct{})
									localRetryAttempt = true
									retryAfterAdmission = true
									break
								}
								localRetryCanceled = true
							}
						}
						if !retryAt.IsZero() && (soonestKeyRetry.IsZero() || retryAt.Before(soonestKeyRetry)) {
							soonestKeyRetry = retryAt
						}
						if candidateActualAttempts == 0 {
							candidateNoKey = true
							keySkips++
							trail.Add(name + ":no_selectable_key")
							nextDetailSequence++
							started := time.Now()
							appendAttemptDetail(&reqLog, metrics.AttemptDetail{
								Sequence:       nextDetailSequence,
								Kind:           "key_skip",
								Provider:       name,
								TargetModel:    candidate.TargetModel,
								ProviderFormat: candidate.Provider.Format,
								StartedAt:      started.In(beijingLoc).Format(time.RFC3339Nano),
								DurationMs:     time.Since(started).Milliseconds(),
								Outcome:        "skipped",
								Reason:         "no_selectable_key",
							})
							if s.breaker != nil {
								s.breaker.Report(name, breaker.OutcomeIgnored)
							}
						} else {
							candidateKeySelectionExhausted = true
						}
						break
					}
					excludedForSwitch := make(map[string]struct{}, len(excludedKeys)+1)
					for id := range excludedKeys {
						excludedForSwitch[id] = struct{}{}
					}
					excludedForSwitch[ticket.Key.ID] = struct{}{}
					allowKeySwitch = s.keyPool.HasSelectable(name, candidate.Provider, excludedForSwitch)
				} else if isOAuth {
					sel := s.chatgptAuth.SelectAccount(accountIDs, excludedAccounts)
					if sel.AccountID == "" {
						if persistentCandidateEntered {
							summary := s.chatgptAuth.InspectAccounts(accountIDs)
							if !summary.SoonestCooldown.IsZero() {
								waitAt := summary.SoonestCooldown
								if candidate.LocalRetryIntervalMs > 0 {
									if next := time.Now().Add(time.Duration(candidate.LocalRetryIntervalMs) * time.Millisecond); next.After(waitAt) {
										waitAt = next
									}
								}
								if waitUntilContext(r.Context(), waitAt) {
									excludedAccounts = make(map[string]struct{})
									localRetryAttempt = true
									retryAfterAdmission = true
									break
								}
								localRetryCanceled = true
							}
						}
						if candidateActualAttempts == 0 {
							summary := s.chatgptAuth.InspectAccounts(accountIDs)
							nextDetailSequence++
							skipStarted := time.Now()
							switch {
							case len(summary.CooldownIDs) > 0:
								candidateCooledDown = true
								cooldownSkips++
								if !summary.SoonestCooldown.IsZero() && (soonestCooldown.IsZero() || summary.SoonestCooldown.Before(soonestCooldown)) {
									soonestCooldown = summary.SoonestCooldown
								}
								trail.Add(name + ":account_cooldown")
								appendAttemptDetail(&reqLog, metrics.AttemptDetail{
									Sequence:       nextDetailSequence,
									Kind:           "account_cooldown",
									Provider:       name,
									AccountID:      summary.CooldownIDs[0],
									TargetModel:    candidate.TargetModel,
									ProviderFormat: candidate.Provider.Format,
									StartedAt:      skipStarted.In(beijingLoc).Format(time.RFC3339Nano),
									DurationMs:     time.Since(skipStarted).Milliseconds(),
									Outcome:        "skipped",
									Reason:         "account_cooldown",
									RetryAfterMs:   time.Until(summary.SoonestCooldown).Milliseconds(),
								})
								logf(reqID, "  候选 %s 的 ChatGPT OAuth 账户处于共享冷却中，跳过", name)
							case len(summary.ReauthIDs) > 0 || len(summary.MissingIDs) > 0:
								candidateAccountUnavailable = true
								accountAuthSkips++
								blockedID := candidate.Provider.PrimaryAccountID()
								if len(summary.ReauthIDs) > 0 {
									blockedID = summary.ReauthIDs[0]
								} else if len(summary.MissingIDs) > 0 {
									blockedID = summary.MissingIDs[0]
								}
								trail.Add(name + ":account_reauth_required")
								appendAttemptDetail(&reqLog, metrics.AttemptDetail{
									Sequence:       nextDetailSequence,
									Kind:           "account_auth_skip",
									Provider:       name,
									AccountID:      blockedID,
									TargetModel:    candidate.TargetModel,
									ProviderFormat: candidate.Provider.Format,
									StartedAt:      skipStarted.In(beijingLoc).Format(time.RFC3339Nano),
									DurationMs:     time.Since(skipStarted).Milliseconds(),
									Outcome:        "skipped",
									Reason:         "account_reauth_required",
								})
								logf(reqID, "  候选 %s 的 ChatGPT OAuth 账户需要重新授权，跳过", name)
							default:
								candidatePaused = true
								pausedSkips++
								pausedID := candidate.Provider.PrimaryAccountID()
								if len(summary.PausedIDs) > 0 {
									pausedID = summary.PausedIDs[0]
								}
								trail.Add(name + ":account_paused")
								appendAttemptDetail(&reqLog, metrics.AttemptDetail{
									Sequence:       nextDetailSequence,
									Kind:           "account_paused",
									Provider:       name,
									AccountID:      pausedID,
									TargetModel:    candidate.TargetModel,
									ProviderFormat: candidate.Provider.Format,
									StartedAt:      skipStarted.In(beijingLoc).Format(time.RFC3339Nano),
									DurationMs:     time.Since(skipStarted).Milliseconds(),
									Outcome:        "skipped",
									Reason:         "account_paused",
								})
								logf(reqID, "  候选 %s 的 ChatGPT OAuth 账户已暂停，跳过", name)
							}
							if s.breaker != nil {
								s.breaker.Report(name, breaker.OutcomeIgnored)
							}
						} else {
							candidateAccountExhausted = true
						}
						break
					}
					selAccountID = sel.AccountID
					allowAccountSwitch = sel.HasMore && (disableGenerationTimeout || chainRemaining >= time.Second)
				}

				nextDetailSequence++
				attemptStarted := time.Now()
				detail := metrics.AttemptDetail{
					Sequence:       nextDetailSequence,
					Provider:       name,
					TargetModel:    candidate.TargetModel,
					ProviderFormat: candidate.Provider.Format,
					StartedAt:      attemptStarted.In(beijingLoc).Format(time.RFC3339Nano),
					LocalRetry:     localRetryAttempt,
				}
				if ticket != nil {
					detail.KeyID = ticket.Key.ID
					detail.KeyName = ticket.Key.Name
					detail.KeyFingerprint = ticket.Fingerprint
				}

				previousOutcome := outcome
				outcome = s.forwardAttempt(w, r, forwardAttemptInput{
					cfg:                             cfg,
					reqID:                           reqID,
					start:                           start,
					clientFormat:                    clientFormat,
					debugReasoningEffort:            hooks.DebugReasoningEffort,
					originalModel:                   model,
					internal:                        internal,
					targetCompatibilityPrevalidated: true,
					rawBody:                         body,
					needVision:                      needVision,
					candidate:                       candidate,
					keyTicket:                       ticket,
					allowKeySwitch:                  allowKeySwitch,
					oauthAccountID:                  selAccountID,
					allowAccountSwitch:              allowAccountSwitch,
					chainBudgetMs:                   int(chainRemaining / time.Millisecond),
					disableGenerationTimeout:        disableGenerationTimeout,
					contextBudget:                   plan.budget,
					preparedBody:                    plan.body,
					allowFailoverTransfer:           hasNext,
					allowLocalRetry:                 localRetriesRemaining > 0 || candidate.LocalRetryMode == config.LocalRetryModeUntilDisconnect,
					continuousRetry:                 candidate.LocalRetryMode == config.LocalRetryModeUntilDisconnect,
					attemptNo:                       attempts + 1,
					httpAttemptNo:                   nextHTTPAttemptNo + 1,
					reqLog:                          &reqLog,
					detail:                          &detail,
					onBeforeRequest:                 hooks.UpstreamRequest,
					redactionState:                  redactionState,
					routeMatch:                      matched.RouteMatch,
				})
				outcomeTrailRecorded = false
				detail.DurationMs = time.Since(attemptStarted).Milliseconds()
				appendAttemptDetail(&reqLog, detail)
				if outcome.redactionTerminal {
					if outcome.trail != "" {
						trail.Add(outcome.trail)
					}
					redactionTerminal = true
					break
				}
				// 准入前竞态暂停/冷却：未发出请求，多账户候选直接无缝切下一个可选择账户。
				if outcome.accountPaused || outcome.accountCooldown {
					if isOAuth && selAccountID != "" {
						excludedAccounts[selAccountID] = struct{}{}
						if nextSel := s.chatgptAuth.SelectAccount(accountIDs, excludedAccounts); nextSel.AccountID != "" {
							trail.Add(accountAttemptTrail(name, selAccountID, multiAccount, nil, 0, strings.TrimPrefix(outcome.trail, name+":")))
							outcomeTrailRecorded = true
							continue
						}
					}
					if persistentCandidateEntered && outcome.accountCooldown {
						if until := s.candidateAccountCooldown(candidate.Provider); !until.IsZero() {
							if waitRetryUntil(r.Context(), candidate.LocalRetryIntervalMs, time.Time{}, until) {
								if candidateActualAttempts > 0 {
									outcome = previousOutcome
								} else {
									outcome = forwardAttemptOutcome{breakerOutcome: breaker.OutcomeIgnored}
								}
								candidatePaused = false
								candidateCooledDown = false
								localRetryAttempt = true
								trail.Add(name + ":local_retry")
								retryAfterAdmission = true
								break
							}
							localRetryCanceled = true
						}
					}
					candidatePaused = true
					candidateCooledDown = outcome.accountCooldown
					if candidateActualAttempts > 0 {
						// 本地重试准入前被暂停：沿用上一次真实尝试的结论上报熔断和终态。
						outcome = previousOutcome
						trail.Add(name + ":account_paused")
						outcomeTrailRecorded = true
					}
					break
				}
				// 本地取令牌或刷新失败：多账户候选尝试切到下一个账户。
				if isOAuth && outcome.oauthErr != nil && !outcome.requestStarted {
					reauth := chatGPTReauthFailure(outcome.oauthErr)
					if r.Context().Err() == nil && !reauth && !errors.Is(outcome.oauthErr, chatgptauth.ErrAccountNotFound) {
						s.chatgptAuth.ReportRefreshCooldown(selAccountID, name)
					}
					reason := "account_refresh_failed"
					if reauth {
						reason = "account_reauth_required"
					}
					excludedAccounts[selAccountID] = struct{}{}
					if nextSel := s.chatgptAuth.SelectAccount(accountIDs, excludedAccounts); nextSel.AccountID != "" && (disableGenerationTimeout || chainRemaining >= time.Second) {
						if detail.Outcome != "" {
							detail.Outcome = "account_switched"
						}
						detail.Reason = reason
						updateLastAttemptDetail(&reqLog, detail)
						trail.Add(accountAttemptTrail(name, selAccountID, multiAccount, nil, 0, reason))
						outcomeTrailRecorded = true
						continue
					}
					if candidateActualAttempts > 0 {
						// 已有真实尝试且无更多可切换账户：保留上一次真实结论，本次刷新失败只记轨迹。
						outcome = previousOutcome
						trail.Add(accountAttemptTrail(name, selAccountID, multiAccount, nil, 0, reason))
						outcomeTrailRecorded = true
						candidateAccountExhausted = true
						break
					}
					if reauth {
						candidateAccountUnavailable = true
						accountAuthSkips++
						detail.Kind = "account_auth_skip"
						detail.Outcome = "skipped"
						detail.Reason = "account_reauth_required"
						updateLastAttemptDetail(&reqLog, detail)
						trail.Add(name + ":account_reauth_required")
						outcomeTrailRecorded = true
						if s.breaker != nil {
							s.breaker.Report(name, breaker.OutcomeIgnored)
						}
						break
					}
				}
				if outcome.requestStarted {
					nextHTTPAttemptNo++
					candidateActualAttempts++
					if !outcome.freeAttempt {
						candidateAllFreeAttempts = false
					}
					if chainRemaining > 0 {
						chainRemaining -= outcome.upstreamDuration
					}
				}

				willLocalRetry := outcome.abandoned && outcome.allowLocalRetry && !outcome.keySwitch && !outcome.accountSwitch && !outcome.freeAttempt && localRetriesRemaining > 0
				if persistentCandidateEntered {
					willLocalRetry = outcome.abandoned && !outcome.keySwitch && !outcome.accountSwitch
				}
				// 最后一个可选账户的短暂普通 429：先交外层按 LocalRetryIntervalMs 本地重试同一账户，
				// 暂缓写入冷却；重试耗尽或不再本地重试时才落冷却。
				deferShortRateLimitCooldown := outcome.upstreamStatus == http.StatusTooManyRequests &&
					willLocalRetry && !persistentCandidateEntered && !isLongRetryAfter(&cfg.Failover, outcome.retryAfter) &&
					(ticket != nil || (isOAuth && outcome.cooldownClass == chatgptauth.CooldownRateLimit && !outcome.accountSwitch))
				if isOAuth && outcome.cooldownClass == chatgptauth.CooldownRateLimit && outcome.accountCooldownTicket != nil && !deferShortRateLimitCooldown {
					if reported := s.chatgptAuth.ReportAccountCooldown(outcome.accountCooldownTicket, chatgptauth.CooldownRateLimit, outcome.accountCooldownStatus, outcome.accountCooldownUntil); !reported.IsZero() {
						outcome.cooldownUntil = reported
					}
				}
				if !outcome.cooldownUntil.IsZero() {
					cooldownTriggered = true
					if soonestCooldown.IsZero() || outcome.cooldownUntil.Before(soonestCooldown) {
						soonestCooldown = outcome.cooldownUntil
					}
				}
				if ticket != nil && outcome.requestStarted && !deferShortRateLimitCooldown {
					s.keyPool.Report(ticket, outcome.upstreamStatus, outcome.retryAfter)
				}

				if outcome.keySwitch {
					excludedKeys[ticket.Key.ID] = struct{}{}
					trail.Add(outcome.trail)
					outcomeTrailRecorded = true
					if !disableGenerationTimeout && chainRemaining <= 0 {
						candidateKeySelectionExhausted = true
						break
					}
					continue
				}
				if outcome.accountSwitch {
					excludedAccounts[selAccountID] = struct{}{}
					trail.Add(outcome.trail)
					outcomeTrailRecorded = true
					if !disableGenerationTimeout && chainRemaining <= 0 {
						candidateAccountExhausted = true
						break
					}
					continue
				}
				break
			}

			if redactionTerminal {
				break
			}
			if candidateNoKey || candidateKeySelectionExhausted || candidatePaused || candidateAccountUnavailable || candidateAccountExhausted {
				break
			}
			if retryAfterAdmission {
				retryAfterAdmission = false
				continue
			}
			if persistentCandidateEntered {
				if outcome.buildErr != "" || outcome.accountSwitch {
					break
				}
				if !outcome.abandoned && outcome.cooldownClass == "" {
					break
				}
				trail.Add(name + ":local_retry")
				waitCooldown := outcome.cooldownUntil
				if isOAuth {
					// 多账户持续模式：以全部绑定账户中最早的冷却恢复时间为准，而不是最后一个失败账户。
					if summary := s.chatgptAuth.InspectAccounts(accountIDs); !summary.SoonestCooldown.IsZero() &&
						(waitCooldown.IsZero() || summary.SoonestCooldown.Before(waitCooldown)) {
						waitCooldown = summary.SoonestCooldown
					}
				}
				if !waitRetryUntil(r.Context(), candidate.LocalRetryIntervalMs, time.Now().Add(outcome.retryAfter), waitCooldown) {
					localRetryCanceled = true
					break
				}
				excludedKeys = make(map[string]struct{})
				excludedAccounts = make(map[string]struct{})
				localRetryAttempt = true
				continue
			}
			// 触发共享冷却的那次失败不在同一账户上本地重试：重试一定会被冷却拦下。
			if outcome.buildErr != "" || !outcome.abandoned || !outcome.allowLocalRetry || outcome.freeAttempt || localRetriesRemaining <= 0 || !outcome.cooldownUntil.IsZero() ||
				outcome.accountSwitch ||
				((candidate.Provider.UsesKeyList() || candidate.Provider.AuthType == "chatgptOAuth") && (outcome.upstreamStatus == http.StatusUnauthorized || outcome.upstreamStatus == http.StatusPaymentRequired || outcome.upstreamStatus == http.StatusForbidden)) {
				break
			}

			localRetriesRemaining--
			trail.Add(name + ":local_retry")
			if !waitLocalRetry(r.Context(), candidate.LocalRetryIntervalMs) {
				localRetryCanceled = true
				break
			}
			localRetryAttempt = true
		}
		if redactionTerminal {
			// 脱敏终态已在 forwardAttempt 中写出：直接结束外层候选循环。
			break
		}
		if candidateNoKey {
			if persistentCandidateEntered || localRetryCanceled {
				break
			}
			continue
		}
		if candidateAccountUnavailable {
			if persistentCandidateEntered || localRetryCanceled {
				break
			}
			continue
		}
		if candidatePaused && candidateActualAttempts == 0 {
			// 取令牌后或排队中被暂停或进入冷却：没有发出请求。熔断 Allow 已借出的半开探针要归还。
			if s.breaker != nil {
				s.breaker.Report(name, breaker.OutcomeIgnored)
			}
			trail.Add(outcome.trail)
			if candidateCooledDown {
				cooldownSkips++
				if until := s.candidateAccountCooldown(candidate.Provider); !until.IsZero() && (soonestCooldown.IsZero() || until.Before(soonestCooldown)) {
					soonestCooldown = until
				}
				logf(reqID, "  候选 %s 的 ChatGPT OAuth 账户在准入前进入共享冷却，跳过", name)
				if persistentCandidateEntered || localRetryCanceled {
					break
				}
				continue
			}
			pausedSkips++
			logf(reqID, "  候选 %s 的 ChatGPT OAuth 账户在准入前被暂停，跳过", name)
			if persistentCandidateEntered || localRetryCanceled {
				break
			}
			continue
		}
		if candidateActualAttempts > 0 {
			outcome.freeAttempt = outcome.freeAttempt && candidateAllFreeAttempts
		}

		if outcome.buildErr != "" {
			// 该候选构建不出上游请求（协议不兼容等）：跳过，换下一个。
			// 未发起网络请求，须归还熔断的探针额度。
			if s.breaker != nil {
				s.breaker.Report(name, breaker.OutcomeIgnored)
			}
			buildErr = outcome.buildErr
			trail.Add(fmt.Sprintf("%s:build_error", name))
			logf(reqID, "  候选 %s 构建失败，跳过: %s", name, outcome.buildErr)
			if persistentCandidateEntered {
				break
			}
			continue
		}

		if s.breaker != nil {
			s.breaker.Report(name, outcome.breakerOutcome)
		}
		if persistentCandidateEntered {
			outcome.freeAttempt = false
		}
		if outcome.freeAttempt {
			// 上游自报「这段时间不可用」（429 + 超阈值的 Retry-After）：与熔断跳过同等
			// 待遇，不消耗额度，否则一个自曝限流的上游会挤掉本来还能试的健康候选。
			freeSkips++
			if !outcomeTrailRecorded {
				trail.Add(outcome.trail)
			}
			lastAbandoned = true
			lastCooldown = !outcome.cooldownUntil.IsZero()
			lastCooldownClass = outcome.cooldownClass
			logf(reqID, "  候选 %s 放弃（%s），不计入尝试额度", name, outcome.trail)
			continue
		}
		attempts++
		if !outcomeTrailRecorded {
			trail.Add(outcome.trail)
		}
		lastAbandoned = outcome.abandoned
		lastCooldown = outcome.abandoned && !outcome.cooldownUntil.IsZero()
		lastCooldownClass = outcome.cooldownClass
		if !outcome.abandoned {
			// 只在确实成功后绑定粘性：绑定失败过的目标会把整条会话钉在坏上游上。
			// 复用 breakerOutcome 判定成功，避免再写一份状态码分类。
			if outcome.breakerOutcome == breaker.OutcomeSuccess {
				s.rememberSticky(matched, stickyKey, candidate)
			}
			break
		}
		logf(reqID, "  候选 %s 放弃（%s），尝试下一个", name, outcome.trail)
		if localRetryCanceled {
			break
		}
		if persistentCandidateEntered {
			break
		}
	}

	reqLog.Attempts = attempts
	if trail.Len() > 1 {
		reqLog.AttemptTrail = trail.String()
	}
	if redactionTerminal {
		// 脱敏阻断 / Fail-Closed / 分流失败已由 forwardAttempt 写出终态响应：
		// 不消耗 maxAttempts、不登记熔断，也不再尝试后续候选。
		if trail.Len() > 0 {
			reqLog.AttemptTrail = trail.String()
		}
		return
	}
	if localRetryCanceled {
		// 客户端在本地重试等待期间断开，不再转向下一个候选，也不写合成终态。
		reqLog.Error = "客户端在本地重试等待期间断开连接"
		return
	}

	if attempts == 0 && (disabledSkips > 0 || pausedSkips > 0 || accountAuthSkips > 0 || keySkips > 0 || breakerSkips > 0 || len(skippedWindows) > 0 || buildErr != "") {
		reqLog.ErrorSource = "gateway"
		reqLog.ErrorCategory = "gateway_admission_error"
	}
	switch {
	case attempts == 0 && (cooldownSkips > 0 || cooldownTriggered):
		// Q12：只要存在冷却不可用的账户（即使其余候选仅停用/暂停），返回 429 account_usage_limited + retry-after。
		reqLog.AttemptTrail = trail.String()
		reqLog.Error = writeAccountUsageLimited(w, soonestCooldown)
	case attempts == 0 && accountAuthSkips > 0:
		// 无冷却账户但存在需重授权或缺失的 OAuth 账户：503 account_reauth_required。
		reqLog.AttemptTrail = trail.String()
		reqLog.Error = writeAccountReauthRequired(w)
	case attempts == 0 && (disabledSkips > 0 || pausedSkips > 0):
		// 候选或 Provider 被禁用、账户被暂停：人工状态优先于自动熔断，单独一档。
		// 503 表达「服务端暂时不可用」，成因在配置侧、不是客户端请求问题。
		// 不带 retry-after：人工禁用没有恢复时间，给假数字会误导客户端重试。
		reqLog.AttemptTrail = trail.String()
		errorType := "all_candidates_disabled"
		switch {
		case targetDisabledSkips > 0:
			reasons := []string{"路由候选已禁用"}
			if disabledSkips > targetDisabledSkips {
				reasons = append(reasons, "Provider 已停用")
			}
			if pausedSkips > 0 {
				reasons = append(reasons, "ChatGPT OAuth 账户已暂停")
			}
			reqLog.Error = "全部候选上游均不可用：" + strings.Join(reasons, "，")
		case disabledSkips > 0 && pausedSkips > 0:
			reqLog.Error = "全部候选上游均不可用：部分 Provider 已停用，部分 ChatGPT OAuth 账户已暂停"
		case pausedSkips > 0:
			errorType = "all_candidates_paused"
			reqLog.Error = "全部候选上游绑定的 ChatGPT OAuth 账户均已暂停"
		default:
			reqLog.Error = "全部候选上游均已禁用"
		}
		writeJSONError(w, http.StatusServiceUnavailable, errorType, reqLog.Error)
	case attempts == 0 && keySkips > 0:
		reqLog.AttemptTrail = trail.String()
		reqLog.Error = "没有可选择的 Provider 密钥"
		if !soonestKeyRetry.IsZero() {
			remaining := time.Until(soonestKeyRetry)
			if remaining > 0 {
				seconds := int((remaining + time.Second - 1) / time.Second)
				if seconds < 1 {
					seconds = 1
				}
				w.Header().Set("retry-after", strconv.Itoa(seconds))
			}
		}
		writeJSONError(w, http.StatusServiceUnavailable, "no_selectable_provider_key", reqLog.Error)
	case attempts == 0 && breakerSkips > 0:
		// 全部候选被熔断：给出最早恢复者的剩余冷却，让客户端知道何时重试
		reqLog.AttemptTrail = trail.String()
		reqLog.Error = "全部候选上游已熔断"
		if soonestRetry > 0 {
			seconds := int(soonestRetry.Seconds())
			if seconds < 1 {
				seconds = 1
			}
			w.Header().Set("retry-after", strconv.Itoa(seconds))
		}
		writeJSONError(w, http.StatusServiceUnavailable, "breaker_open", reqLog.Error)
	case attempts == 0 && freeSkips > 0:
		// 全部候选都自报限流（429 + 超阈值 Retry-After）且都没消耗额度：
		// 这不是协议错误，必须透传 429 语义，否则客户端会收到误导性的 400。
		reqLog.AttemptTrail = trail.String()
		reqLog.Error = "全部候选上游均在限流中"
		writeJSONError(w, http.StatusTooManyRequests, "all_candidates_rate_limited", reqLog.Error)
	case attempts == 0 && len(skippedWindows) > 0:
		reqLog.AttemptTrail = trail.String()
		reqLog.Error = strings.Join(skippedWindows, "；")
		writeJSONError(w, http.StatusRequestEntityTooLarge, "context_window_exceeded", reqLog.Error)
	case attempts == 0 && buildErr != "":
		// 全部候选都构建失败：此时没有任何一次真实转发，需自行写终态
		reqLog.Error = "上游请求协议转换失败: " + buildErr
		reqLog.AttemptTrail = trail.String()
		writeJSONError(w, http.StatusBadRequest, "conversion_error", reqLog.Error)
	case attempts == 0:
		// 兜底：一次都没真实尝试，但既没熔断跳过也没构建失败（理论上不可达）
		reqLog.AttemptTrail = trail.String()
		reqLog.Error = "没有可用的候选上游"
		writeJSONError(w, http.StatusBadGateway, "all_candidates_failed", reqLog.Error)
	case lastAbandoned && lastCooldown:
		// 最后一次真实尝试触发了账户冷却并被放弃（不在同账户上本地重试），后面没有可用候选。
		// 鉴权拒绝属于需要重新授权，其余（额度耗尽/普通限流/付费拒绝）按 429 冷却终态返回。
		if lastCooldownClass == chatgptauth.CooldownAuth {
			reqLog.Error = writeAccountReauthRequired(w)
		} else {
			reqLog.Error = writeAccountUsageLimited(w, soonestCooldown)
		}
	case lastAbandoned:
		// 兜底：最后一次尝试被放弃却没有后续候选可试（例如剩余候选全被熔断）。
		// 放弃时未向客户端写入任何字节，必须在这里补一个终态响应。
		reqLog.Error = "全部候选上游均不可用"
		writeJSONError(w, http.StatusBadGateway, "all_candidates_failed", reqLog.Error)
	}
	return
}

func requestChainBudgetMs(cfg *config.Config, streaming bool) int {
	return requestChainBudgetMsForMode(cfg, streaming, false)
}

func requestChainBudgetMsForMode(cfg *config.Config, streaming, disableGenerationTimeout bool) int {
	if disableGenerationTimeout {
		return 0
	}
	if cfg.DirectMode {
		if streaming {
			return cfg.DirectTimeoutStreamHeader
		}
		return cfg.DirectTimeoutNoStream
	}
	return cfg.Timeout
}

// forwardAttemptTimeouts 解析单次转发超时；密钥链预算只覆盖列表模式的真实请求。
func forwardAttemptTimeouts(cfg *config.Config, streaming, keyListMode bool, chainBudgetMs int) (timeoutMs, headerTimeoutMs, activityTimeoutMs int) {
	return forwardAttemptTimeoutsForMode(cfg, streaming, keyListMode, chainBudgetMs, false)
}

func forwardAttemptTimeoutsForMode(cfg *config.Config, streaming, keyListMode bool, chainBudgetMs int, disableGenerationTimeout bool) (timeoutMs, headerTimeoutMs, activityTimeoutMs int) {
	if disableGenerationTimeout {
		return 0, 0, 0
	}
	timeoutMs = cfg.Timeout
	headerTimeoutMs = 0 // 0 表示 proxy 回退用 timeoutMs
	activityTimeoutMs = cfg.StreamActivityTimeout
	if cfg.DirectMode {
		timeoutMs = cfg.DirectTimeoutNoStream
		headerTimeoutMs = cfg.DirectTimeoutStreamHeader
		activityTimeoutMs = cfg.DirectTimeoutStreamActive
	}
	if keyListMode && chainBudgetMs > 0 {
		if streaming {
			headerTimeoutMs = chainBudgetMs
		} else {
			timeoutMs = chainBudgetMs
		}
	}
	return timeoutMs, headerTimeoutMs, activityTimeoutMs
}

// requestEstimator 仅在同一请求的候选之间共享字符估算值，不跨请求保留输入。
type requestEstimator struct {
	heuristic *int
	origins   *proxy.ReasoningOrigins
}

type contextPlan struct {
	input, budget int
	exceeded      bool
	body          map[string]any // 仅离线分词时提前构建，密钥切换和重试时仍可复用。
}

// plan 在选密钥和排队前执行。按协议转换、扩展合并、密文过滤后的输入计数，
// 后续脱敏和上游隐藏提示的变化由安全余量覆盖。
func (e *requestEstimator) plan(ctx context.Context, in forwardAttemptInput) (contextPlan, error) {
	var plan contextPlan
	if in.candidate.ContextWindow == nil {
		return plan, nil
	}
	if in.candidate.TokenEstimator == config.TokenEstimatorO200K {
		body, err := buildUpstreamMap(in, e.origins)
		if err != nil {
			return plan, err
		}
		plan.body = body
		plan.input, err = tokenest.EstimateO200K(ctx, body)
		if err != nil {
			return plan, fmt.Errorf("输入分词失败: %w", err)
		}
	} else {
		if e.heuristic == nil {
			n := tokenest.Estimate(in.internal.System, in.internal.Messages, in.internal.Tools)
			e.heuristic = &n
		}
		plan.input = *e.heuristic
	}
	var fits bool
	plan.budget, fits = resolveContextBudget(in.candidate.ContextWindow, plan.input, in.cfg.SafetyMargin())
	plan.exceeded = !fits
	// 已合并候选输出上限并剔除不兼容字段。不能给 Codex 端点重新添加 max_output_tokens。
	if plan.body != nil && fits && in.candidate.Provider.AuthType != "chatgptOAuth" {
		converter.LimitMaxTokens(plan.body, in.candidate.Provider.Format, plan.budget)
	}
	return plan, nil
}

func (p contextPlan) message(candidate router.Candidate, safetyMargin int) string {
	return fmt.Sprintf("估算输入约 %d token，安全余量 %d；候选窗口：%s=%d/可用输出预算=%d", p.input, safetyMargin, candidate.Provider.Name, *candidate.ContextWindow, p.budget)
}

// resolveContextBudget 计算单个候选允许的输出预算。
// nil 窗口表示该候选不启用本机制；低于 MinOutputBudget 则视为装不下。
func resolveContextBudget(window *int, estimatedInput, safetyMargin int) (budget int, ok bool) {
	if window == nil {
		return 0, true
	}
	budget = *window - estimatedInput - safetyMargin
	return budget, budget >= MinOutputBudget
}

// waitLocalRetry 等待固定间隔；客户端断开时立即返回，不继续重试。
func waitLocalRetry(ctx context.Context, intervalMs int) bool {
	if ctx.Err() != nil {
		return false
	}
	timer := time.NewTimer(time.Duration(intervalMs) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

func waitUntilContext(ctx context.Context, until time.Time) bool {
	if ctx.Err() != nil {
		return false
	}
	delay := time.Until(until)
	if delay <= 0 {
		return true
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

// waitRetryUntil 同时满足固定重试间隔与上游/账户给出的冷却截止时间。
func waitRetryUntil(ctx context.Context, intervalMs int, retryAfterUntil, cooldownUntil time.Time) bool {
	if intervalMs <= 0 {
		intervalMs = config.DefaultLocalRetryIntervalMs
	}
	next := time.Now().Add(time.Duration(intervalMs) * time.Millisecond)
	if retryAfterUntil.After(next) {
		next = retryAfterUntil
	}
	if cooldownUntil.After(next) {
		next = cooldownUntil
	}
	return waitUntilContext(ctx, next)
}

// candidateOrder 计算候选的尝试顺序（返回下标序列），长度恒等于候选数，不丢候选。
//
// 策略只改「先试谁」；剩余候选仍按该顺序留在后面，供 failover 继续转移。
func (s *server) candidateOrder(matched *router.Match, stickyKey string) []int {
	n := len(matched.Candidates)
	if s.selector == nil || n <= 1 {
		order := make([]int, n)
		for i := range order {
			order[i] = i
		}
		return s.applyQuotaOrder(matched, order, -1)
	}
	keys := make([]string, n)
	for i, c := range matched.Candidates {
		keys[i] = candidateKey(c)
	}
	// load 取队列的真实在途量（running + queued），比轮询计数更准。
	// directMode 下队列未被使用，StatusOf 恒返回 0，least-queue 因此自然退化成
	// 轮询而不是静默退回配置顺序 —— 后者等于用户选的策略被忽略。
	load := func(i int) int {
		p := matched.Candidates[i].Provider
		st := s.qm.StatusOf(p.Name, p.MaxConcurrent, p.MaxPerSecond)
		return st.Running + st.Queued
	}
	order, sticky := s.selector.SelectWithSticky(matched.RouteMatch, matched.Strategy, keys, stickyKey, load)
	return s.applyQuotaOrder(matched, order, sticky)
}

// candidateKey 候选的稳定身份，用作粘性映射的值。
// 用 provider/model 而不是下标：热重载改了 targets 顺序后，下标会指向另一个上游。
// ChatGPT OAuth 候选再带上绑定账户：同名 Provider 换绑到其他账户后，旧映射不再命中，
// 上游侧的 prompt cache 属于原账户。
func candidateKey(c router.Candidate) string {
	key := c.Provider.Name + "/" + c.TargetModel
	if c.Provider.AuthType == "chatgptOAuth" {
		key += "@" + strings.Join(c.Provider.BoundAccountIDs(), ",")
	}
	return key
}

// rememberSticky 记下「该前缀下次仍走这个候选」，保住上游侧的 prompt cache 前缀。
//
// failover 策略跳过：它本来就按配置顺序，粘性没有作用对象，
// 记了反而白占 LRU 容量、挤掉真正需要粘性的路由。
func (s *server) rememberSticky(matched *router.Match, stickyKey string, c router.Candidate) {
	if s.selector == nil || stickyKey == "" {
		return
	}
	if !balancer.UsesSticky(matched.Strategy) {
		return
	}
	s.selector.Remember(matched.RouteMatch, stickyKey, candidateKey(c))
}

func (s *server) currentProviderSnapshot(name string) *config.Provider {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	if s.cfg == nil || s.cfg.Providers[name] == nil {
		return nil
	}
	copy := *s.cfg.Providers[name]
	copy.Name = name
	return &copy
}

// buildUpstreamMap 统一透传、协议转换及候选级字段处理，尚未执行请求脱敏。
func buildUpstreamMap(in forwardAttemptInput, origins *proxy.ReasoningOrigins) (map[string]any, error) {
	p, targetModel := in.candidate.Provider, in.candidate.TargetModel
	isPassthrough := converter.IsPassthrough(p.Format, in.clientFormat)
	// 这里只兜住「部分候选是透传、部分不是」的情况：全部候选都不透传时 handle()
	// 已在 vision 之前返回了。buildErr 不自带前缀，终态由调用方统一加。
	if in.internal.Err != nil && !isPassthrough {
		return nil, in.internal.Err
	}

	// 内部格式 → 上游 provider 请求体
	var (
		upstreamMap map[string]any
		err         error
	)
	if isPassthrough {
		// 同格式请求无需 canonical 重建；保留 provider 原生扩展字段，只替换路由后的 model。
		// 必须浅拷贝：直接改 in.rawBody 会污染后续候选的输入。
		upstreamMap = make(map[string]any, len(in.rawBody)+1)
		for key, value := range in.rawBody {
			upstreamMap[key] = value
		}
		upstreamMap["model"] = targetModel
		if in.needVision {
			// 图片翻译只覆盖消息输入，system/tools 等 provider 原生扩展仍保留原值。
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
		if p.Format == "anthropic" && in.candidate.MergeToolAdditions {
			// 部分第三方 Anthropic 兼容上游不识别 tool_addition 内容块；按候选显式开关
			// 将其合并激活到顶层 tools 并移除对应块，且写时拷贝不污染共享的 in.rawBody。
			converter.MergeAnthropicToolAdditions(upstreamMap)
		}
	} else if in.targetCompatibilityPrevalidated {
		switch p.Format {
		case "anthropic":
			upstreamMap = converter.ToAnthropicBody(in.internal, targetModel)
		case "openai":
			upstreamMap = converter.ToOpenAIChatBody(in.internal, targetModel)
		case "gemini":
			upstreamMap = converter.ToGeminiBody(in.internal, targetModel)
		default:
			upstreamMap = converter.ToOpenAIResponsesBody(in.internal, targetModel)
		}
	} else if p.Format == "anthropic" {
		upstreamMap, err = converter.ToAnthropicBodyChecked(in.internal, targetModel)
	} else if p.Format == "openai" {
		upstreamMap, err = converter.ToOpenAIChatBodyChecked(in.internal, targetModel)
	} else if p.Format == "gemini" {
		upstreamMap, err = converter.ToGeminiBodyChecked(in.internal, targetModel)
	} else {
		upstreamMap, err = converter.ToOpenAIResponsesBodyChecked(in.internal, targetModel)
	}
	if err != nil {
		return nil, err
	}
	// 输出上限的完整优先级：target > route > provider > 客户端传入值 > DefaultMaxTokens。
	//
	// 前三层由 router 合成到 candidate.MaxTokens，非 nil 就硬覆盖（含透传路径里客户端
	// 原始 body 带来的值）。为 nil 表示三层都没配，此时客户端传了什么就用什么——
	// 但客户端一个都没传时得有人兜底，否则透传路径会把「没有 max_tokens」原样发给
	// 上游，而 Anthropic 该字段必填。跨格式路径的 ToXxxBody 已无条件写入，
	// EnsureMaxTokens 在那里恒为空操作。
	if in.candidate.MaxTokens != nil {
		effective := *in.candidate.MaxTokens
		if in.contextBudget > 0 && effective > in.contextBudget {
			effective = in.contextBudget
		}
		converter.OverrideMaxTokens(upstreamMap, p.Format, effective)
	} else if in.contextBudget > 0 {
		// 三层都未配置时，LimitMaxTokens 负责把「客户端值或默认值」向下压；
		// 未超预算的客户端值保持原样，不能因为启用 contextWindow 就被重写。
		converter.LimitMaxTokens(upstreamMap, p.Format, in.contextBudget)
	} else {
		// 无 contextBudget 时保留 EnsureMaxTokens：透传路径客户端未带必填字段时，
		// 仍须补上现有的全局默认值，保证改动前逐字节兼容。
		converter.EnsureMaxTokens(upstreamMap, p.Format)
	}
	// 全局按格式 body 是最低优先级默认层，先于既有的 Provider → Route → Target
	// 局部合并写入；不改动候选 ExtraBody 内已经固定的相对顺序或覆盖语义。
	// model / messages / input / stream / max_tokens 系列仍由 ApplyExtraBody 的黑名单挡住。
	if in.cfg != nil {
		if extra := in.cfg.GlobalUpstreamExtras.ForFormat(p.Format); extra != nil {
			proxy.ApplyExtraBody(upstreamMap, extra.ActiveBody())
		}
	}
	// extraBody 在所有网关维护字段（maxTokens 等）写完之后合并，配置值最终生效；
	// 候选的 ExtraBody 已由 router 按 provider → route → target 叠加好，用于上游
	// 要求而三种标准格式都不产出的私有字段，典型如 enable_thinking: true。
	proxy.ApplyExtraBody(upstreamMap, in.candidate.ExtraBody)
	if in.debugReasoningEffort != "" {
		converter.OverrideReasoningEffort(upstreamMap, p.Format, targetModel, in.debugReasoningEffort)
	}
	if in.candidate.MaxReasoningEffort != "" {
		converter.ClampReasoningEffort(upstreamMap, p.Format, in.candidate.MaxReasoningEffort)
	}
	origins.Filter(upstreamMap, p, in.candidate.EncryptedContentPolicy)
	if in.candidate.DisableStream && p.Format != "gemini" {
		upstreamMap["stream"] = false
		// include_usage 等选项仅对流式请求有效，透传客户端的字段不能带入非流式请求。
		delete(upstreamMap, "stream_options")
	}
	if p.AuthType == "chatgptOAuth" {
		// ChatGPT Codex Responses 端点只接受流式请求；非流式客户端由 proxy 在
		// 收到 response.completed 后聚合成常规 JSON 响应。
		upstreamMap["stream"] = true
		upstreamMap["store"] = false
		// 该端点对请求体做字段名白名单校验，标准 Responses 的多数可选字段会被 400
		// 拒绝。配置校验已保证 authType=chatgptOAuth 必然是 openai-responses 且
		// baseUrl 固定为 codex 端点，故此处无需再判 format。
		//
		// 位置必须在两条构造路径（透传浅拷贝 / 跨格式转换）汇合之后，也在 ApplyExtraBody
		// 之后：透传路径不经过 converter 的字段放行名单，客户端原始字段会原样进 body。
		dropped, stripErr := converter.StripUnsupportedCodexResponsesFields(upstreamMap)
		if stripErr != nil {
			return nil, stripErr
		}
		if len(dropped) > 0 && !in.diagnostic {
			logf(in.reqID, "  ChatGPT Codex 端点不接受 %s，已从上游请求体剔除", strings.Join(dropped, "、"))
		}
	}
	return upstreamMap, nil
}

// forwardAttemptInput 单次候选尝试的输入，字段在循环内不被修改。
type forwardAttemptInput struct {
	cfg           *config.Config
	reqID         string
	start         time.Time
	clientFormat  string
	originalModel string
	internal      *converter.Internal
	// targetCompatibilityPrevalidated 表示 handle 已在候选循环前完成按格式预检。
	targetCompatibilityPrevalidated bool
	rawBody                         map[string]any
	needVision                      bool
	candidate                       router.Candidate
	keyTicket                       *keypool.Ticket
	allowKeySwitch                  bool
	// oauthAccountID 本次尝试锁定的 ChatGPT OAuth 账户 ID；为空时回落到 Provider 首个绑定账户。
	oauthAccountID string
	// allowAccountSwitch 表示当前候选是否还有下一个可选择 OAuth 账户。
	allowAccountSwitch       bool
	chainBudgetMs            int
	disableGenerationTimeout bool
	// contextBudget 本次允许的输出上限硬顶，0 表示不限制。
	contextBudget int
	preparedBody  map[string]any // 分词预算已构造的候选请求，重试时复用。
	attemptNo     int            // 从 1 开始，用于 x-ai-gateway-attempts
	// httpAttemptNo 只对实际调用 proxy 的请求递增；与保留兼容语义的 attemptNo 分开。
	httpAttemptNo int
	// 是否允许本次失败换候选 / 在当前候选内重试；两种决策互相独立。
	allowFailoverTransfer bool
	allowLocalRetry       bool
	continuousRetry       bool
	onBeforeRequest       debugUpstreamHook
	allowInactiveQueue    bool
	reqLog                *metrics.RequestLog
	detail                *metrics.AttemptDetail
	// diagnostic 禁止诊断调用打印原文或参与上游抓包，只由独立诊断入口设为 true。
	diagnostic bool
	// accountPreflight 复用协议与凭据路径，但只进入账户共享队列，使用管理代理客户端。
	accountPreflight bool
	// redactionState 在同一候选的本地重试 / 密钥切换 / 账户切换之间共享脱敏结果。
	redactionState *candidateRedactionState
	// routeMatch 是该请求命中的路由规则；用于解析候选的 target > route > provider 脱敏绑定。
	routeMatch string
	// providerOnlyDebug 表示调试控制台 Provider 模式：只按 Provider 绑定，不查找路由目标。
	providerOnlyDebug bool
	// debugReasoningEffort 仅对本次调试生效，在合并扩展后、应用候选上限前写入。
	debugReasoningEffort string
}

// localRetryAllowedByStatus 将普通 4xx 的有限次本地重试与候选转移解耦。
func localRetryAllowedByStatus(f *config.Failover, upstreamCode int) bool {
	if upstreamCode < 400 || upstreamCode >= 500 || upstreamCode == http.StatusTooManyRequests || upstreamCode == http.StatusRequestTimeout {
		return true
	}
	return f.RetryLocallyOnClientError()
}

// forwardAttemptOutcome 单次尝试结果。
// buildErr 非空表示该候选无法构建上游请求，未发起任何网络请求；
// abandoned 表示已发起请求但按 failover 策略放弃，且未向客户端写入任何字节。
type forwardAttemptOutcome struct {
	buildErr  string
	abandoned bool
	// allowLocalRetry 是本次失败的本地重试裁决，不等同于允许跨候选转移。
	allowLocalRetry bool
	// requestStarted 表示已实际调用上游 HTTP；构建/队列跳过不计入此编号。
	requestStarted bool
	trail          string // "provider:429/ratelimit"
	// breakerOutcome 本次尝试对熔断计数的影响，由调用方汇报给 breaker。
	breakerOutcome breaker.Outcome
	// freeAttempt 本次放弃不消耗 maxAttempts 额度，见 failoverDecision.freeAttempt。
	freeAttempt      bool
	keySwitch        bool
	accountSwitch    bool
	upstreamStatus   int
	retryAfter       time.Duration
	upstreamDuration time.Duration
	// oauthErr 是获取 ChatGPT OAuth 凭据失败的原始错误，仅供诊断归类，不写给客户端。
	oauthErr error
	// invocation 是本次尝试写回账户的调用结论；nil 表示未写回（未发出请求或客户端取消）。
	invocation *chatgptauth.InvocationResult
	// accountPaused 表示绑定的 ChatGPT OAuth 账户在准入前（取令牌后或排队中）被暂停，
	// 本次没有发出上游请求，按候选循环的暂停跳过处理。
	accountPaused bool
	// accountCooldown 表示绑定账户在准入前进入共享额度冷却，同样没有发出上游请求。
	accountCooldown bool
	// cooldownUntil 非零表示本次真实尝试触发的账户冷却已生效（或由调用方判定生效）。
	cooldownUntil time.Time
	// cooldownClass 是本次账户级失败对应的共享冷却分类；空表示不需要写入冷却。
	cooldownClass chatgptauth.CooldownClass
	// accountCooldown* 供外层统一决定是否暂缓普通 429 冷却后调用 ReportAccountCooldown。
	accountCooldownTicket *chatgptauth.InvocationTicket
	accountCooldownUntil  time.Time
	accountCooldownStatus int
	// redactionTerminal 表示脱敏安全边界已写出终态响应（阻断 / Fail-Closed / 分流失败），
	// 候选循环须立即停止且不消耗尝试额度、不上报熔断。
	redactionTerminal bool
}

// accountCooldownOutcome 生成准入阶段因账户共享冷却而放弃的结果：未发出请求、不计尝试、不影响熔断。
func accountCooldownOutcome(detail *metrics.AttemptDetail, providerName string) forwardAttemptOutcome {
	if detail != nil {
		detail.Kind = "account_cooldown"
		detail.Outcome = "skipped"
		detail.Reason = "account_cooldown"
	}
	return forwardAttemptOutcome{accountCooldown: true, trail: providerName + ":account_cooldown", breakerOutcome: breaker.OutcomeIgnored}
}

// updateLastAttemptDetail 回写刚追加的最后一条尝试明细（appendAttemptDetail 按值复制，修改局部变量不会生效）。
func updateLastAttemptDetail(reqLog *metrics.RequestLog, detail metrics.AttemptDetail) {
	if reqLog == nil || len(reqLog.AttemptDetails) == 0 {
		return
	}
	reqLog.AttemptDetails[len(reqLog.AttemptDetails)-1] = detail
}

// recordChatGPTAccountAdmissionSkip 记录指定 OAuth 账户的一次准入跳过（未发出上游请求）。
// 诊断调用单列、客户端已断开的放弃没有结论，两者都不计入。
func (s *server) recordChatGPTAccountAdmissionSkip(ctx context.Context, accountID string, diagnostic bool, reason string) {
	if diagnostic || s.chatgptAuth == nil || accountID == "" || ctx.Err() != nil {
		return
	}
	s.chatgptAuth.RecordAdmissionSkip(accountID, reason)
}

// recordChatGPTAdmissionSkip 按 Provider 主绑定账户记录一次准入跳过。
func (s *server) recordChatGPTAdmissionSkip(ctx context.Context, p *config.Provider, diagnostic bool, reason string) {
	if p == nil || p.AuthType != "chatgptOAuth" {
		return
	}
	s.recordChatGPTAccountAdmissionSkip(ctx, p.PrimaryAccountID(), diagnostic, reason)
}

// accountPausedOutcome 生成准入阶段因账户暂停而放弃的结果：未发出请求、不计尝试、不影响熔断。

func accountPausedOutcome(detail *metrics.AttemptDetail, providerName string) forwardAttemptOutcome {
	if detail != nil {
		detail.Kind = "account_paused"
		detail.Outcome = "skipped"
		detail.Reason = "account_paused"
	}
	return forwardAttemptOutcome{accountPaused: true, trail: providerName + ":account_paused", breakerOutcome: breaker.OutcomeIgnored}
}

// forwardAttempt 执行单个候选的一次转发尝试。
// 队列 slot 的 release 收在本函数的 defer 里，循环多次尝试也不会累积占用。
func (s *server) forwardAttempt(w http.ResponseWriter, r *http.Request, in forwardAttemptInput) forwardAttemptOutcome {
	cfg := in.cfg
	reqID := in.reqID
	// 每次尝试从干净响应头开始：前一候选/前一次本地重试留下的脱敏标记不应泄漏到本次结果。
	if w != nil {
		h := w.Header()
		h.Del("x-ai-gateway-redaction")
		h.Del("x-ai-gateway-redaction-hits")
		h.Del("x-ai-gateway-redaction-orphan")
	}
	if in.reqLog != nil {
		in.reqLog.Redaction = nil
	}
	attemptLog := func(format string, args ...any) {
		if !in.diagnostic {
			logf(reqID, format, args...)
		}
	}
	p := in.candidate.Provider
	if p != nil {
		providerCopy := *p
		p = &providerCopy
	}
	targetModel := in.candidate.TargetModel
	upstreamStreaming := in.internal.Stream && !in.candidate.DisableStream
	accountID := ""
	multiAccountOAuth := false
	if p != nil && p.AuthType == "chatgptOAuth" {
		accountID = in.oauthAccountID
		if accountID == "" {
			accountID = p.PrimaryAccountID()
		}
		multiAccountOAuth = p.UsesAccountList() || len(p.BoundAccountIDs()) > 1
	}

	apiKey, keySource := "", "provider"
	if in.keyTicket != nil {
		apiKey = in.keyTicket.Key.Value
	} else {
		apiKey, keySource = router.ResolveAPIKeyWithSource(p, r.Header)
	}
	if p.AuthType == "chatgptOAuth" {
		// OAuth Provider 始终使用绑定账户的凭据，不能回退到客户端传入的 API Key。
		apiKey = ""
		keySource = "chatgptOAuth"
	}
	p.APIKey = apiKey
	if in.detail != nil {
		if in.keyTicket != nil {
			in.detail.KeyID = in.keyTicket.Key.ID
			in.detail.KeyName = in.keyTicket.Key.Name
			in.detail.KeyFingerprint = in.keyTicket.Fingerprint
		} else {
			in.detail.KeyFingerprint = keyFingerprint(apiKey)
		}
	}

	var globalHeaders map[string]string
	var globalUserAgent string
	if cfg != nil {
		globalUserAgent = cfg.GlobalUserAgentForFormat(p.Format)
		if extra := cfg.GlobalUpstreamExtras.ForFormat(p.Format); extra != nil {
			globalHeaders = extra.ActiveHeaders()
		}
	}
	upstreamMap := in.preparedBody
	if upstreamMap == nil {
		var buildErr error
		upstreamMap, buildErr = buildUpstreamMap(in, &s.reasoningOrigins)
		if buildErr != nil {
			setAttemptBuildError(in.detail, buildErr)
			return forwardAttemptOutcome{buildErr: buildErr.Error()}
		}
	}
	upstreamBody, err := json.Marshal(upstreamMap)
	if err != nil {
		buildErr := "上游请求体序列化失败: " + err.Error()
		if in.detail != nil {
			in.detail.Kind = "build_skip"
			in.detail.Outcome = "build_error"
			in.detail.Reason = "conversion_error"
			in.detail.Error = buildErr
		}
		// 这是构建阶段错误，尚未向客户端写入字节；允许后续候选继续尝试，
		// 并由外层在全部候选均不可构建时生成统一终态。
		return forwardAttemptOutcome{buildErr: buildErr}
	}

	// 候选级脱敏：在最终上游请求体构造完成后、进入队列与转发前执行。
	// 同一候选的本地重试 / 多密钥 / 多账户切换复用同一份结果。
	st := in.redactionState
	if st == nil {
		st = &candidateRedactionState{}
	}
	s.prepareCandidateRedaction(st, r, cfg, p, targetModel, in.routeMatch, in.providerOnlyDebug, in.diagnostic, p.Format, upstreamBody, reqID)
	if in.reqLog != nil && st.summary != nil {
		in.reqLog.Redaction = st.summary
	}
	if st.terminal != nil {
		return s.writeRedactionTerminal(w, &in, st)
	}
	if st.active && !st.rerouted {
		upstreamBody = st.body
		hdr := w.Header()
		if st.headerValue != "" {
			hdr.Set("x-ai-gateway-redaction", st.headerValue)
		}
		if st.headerHits > 0 {
			hdr.Set("x-ai-gateway-redaction-hits", strconv.Itoa(st.headerHits))
		}
	}
	if st.rerouted {
		if !st.rerouteBuilt {
			rerouteBody, rerouteHeaders, rerouteUA, buildRerouteErr := s.buildRerouteUpstreamBody(&in, st)
			if buildRerouteErr != nil {
				return s.failReroute(w, &in, st)
			}
			st.rerouteBody = rerouteBody
			st.rerouteGlobalHeaders = rerouteHeaders
			st.rerouteGlobalUserAgent = rerouteUA
			st.rerouteBuilt = true
		}
		// 本地分流：切换 Provider / 模型并始终按原始明文请求体转发，同时关闭
		// 公网候选的转移与重试，失败严格 Fail-Closed。
		rerouteProvider := *st.rerouteProvider
		p = &rerouteProvider
		targetModel = st.rerouteModel
		in.candidate = st.rerouteCandidate
		in.candidate.Provider = p
		in.keyTicket = nil
		in.allowKeySwitch = false
		in.allowAccountSwitch = false
		in.allowFailoverTransfer = false
		in.allowLocalRetry = false
		in.continuousRetry = false
		upstreamBody = st.rerouteBody
		var rerouteKey, rerouteSource string
		if p.UsesKeyList() && s.keyPool != nil {
			keyTicket, _ := s.keyPool.Select(p.Name, p, nil)
			if keyTicket == nil {
				return s.failReroute(w, &in, st)
			}
			rerouteKey = keyTicket.Key.Value
			rerouteSource = "provider"
		} else {
			rerouteKey, rerouteSource = router.ResolveAPIKeyWithSource(p, r.Header)
		}
		apiKey, keySource = rerouteKey, rerouteSource
		if p.AuthType == "chatgptOAuth" {
			apiKey = ""
			keySource = "chatgptOAuth"
		}
		p.APIKey = apiKey
		if in.detail != nil {
			in.detail.KeyID = ""
			in.detail.KeyName = ""
			in.detail.KeyFingerprint = keyFingerprint(apiKey)
		}
		accountID = ""
		multiAccountOAuth = false
		if p.AuthType == "chatgptOAuth" {
			accountID = p.PrimaryAccountID()
			multiAccountOAuth = p.UsesAccountList() || len(p.BoundAccountIDs()) > 1
		}
		globalHeaders = st.rerouteGlobalHeaders
		globalUserAgent = st.rerouteGlobalUserAgent
		upstreamStreaming = in.internal.Stream && !in.candidate.DisableStream
	}
	var client *http.Client
	if in.accountPreflight {
		client = s.chatgptAuth.ManagementClient()
	} else {
		client, err = s.resolveClient(p.Proxy)
	}
	if err != nil {
		buildErr := "解析 provider 代理失败: " + err.Error()
		if in.detail != nil {
			in.detail.Kind = "build_skip"
			in.detail.Outcome = "build_error"
			in.detail.Reason = "proxy_error"
			in.detail.Error = buildErr
		}
		return forwardAttemptOutcome{buildErr: buildErr}
	}
	oauthAccessToken, chatgptAccountID := "", ""
	// invocation 在取令牌之前捕获账户身份和顺序号；只有真正发出上游请求后才写回结果。
	var invocation *chatgptauth.InvocationTicket
	// admission 只在 OAuth Provider 上非 nil；nil 的 Context/Paused/Release 都安全。
	var admission *chatgptauth.AdmissionWatch
	if p.AuthType == "chatgptOAuth" {
		if st.rerouted {
			return s.failReroute(w, &in, st)
		}
		if s.chatgptAuth == nil {
			buildErr := "ChatGPT OAuth 账户管理器未初始化"
			if in.detail != nil {
				in.detail.Kind = "build_skip"
				in.detail.Outcome = "build_error"
				in.detail.Reason = "oauth_unavailable"
				in.detail.Error = buildErr
			}
			return forwardAttemptOutcome{buildErr: buildErr}
		}
		// 准入监听覆盖取令牌到获得执行槽的整段等待：期间账户被暂停时，排队的等待者被立即唤醒。
		// 令牌交换本身仍用请求 context，避免中途取消导致已轮换的刷新凭据来不及落盘。
		// 尝试归属取请求开始时的 Provider 快照：请求途中换绑只影响之后的请求。
		if in.detail != nil {
			in.detail.AccountID = accountID
		}
		var watchErr error
		admission, watchErr = s.chatgptAuth.WatchAdmission(r.Context(), accountID)
		if errors.Is(watchErr, chatgptauth.ErrAccountPaused) {
			s.recordChatGPTAccountAdmissionSkip(r.Context(), accountID, in.diagnostic, chatgptauth.SkipAccountPaused)
			return accountPausedOutcome(in.detail, p.Name)
		}
		if errors.Is(watchErr, chatgptauth.ErrAccountCooldown) {
			s.recordChatGPTAccountAdmissionSkip(r.Context(), accountID, in.diagnostic, chatgptauth.SkipCooldown)
			return accountCooldownOutcome(in.detail, p.Name)
		}
		if watchErr != nil {
			return forwardAttemptOutcome{oauthErr: watchErr, buildErr: "账户不可用"}
		}
		defer admission.Release()
		invocation = s.chatgptAuth.BeginInvocationWith(accountID, p.Name, targetModel, chatgptauth.InvocationSource{
			Diagnostic:       in.diagnostic,
			AccountPreflight: in.accountPreflight,
			LocalRetry:       in.detail != nil && in.detail.LocalRetry,
		})
		oauthAccessToken, chatgptAccountID, err = s.chatgptAuth.AccessToken(r.Context(), accountID, client)
		if err == nil && (admission.Paused() || s.chatgptAuth.IsPaused(accountID)) {
			s.recordChatGPTAccountAdmissionSkip(r.Context(), accountID, in.diagnostic, chatgptauth.SkipAccountPaused)
			return accountPausedOutcome(in.detail, p.Name)
		}
		if err == nil && (admission.CooledDown() || !s.chatgptAuth.CooldownUntil(accountID).IsZero()) {
			s.recordChatGPTAccountAdmissionSkip(r.Context(), accountID, in.diagnostic, chatgptauth.SkipCooldown)
			return accountCooldownOutcome(in.detail, p.Name)
		}
		if err != nil {
			s.recordChatGPTAccountAdmissionSkip(r.Context(), accountID, in.diagnostic, chatgptauth.SkipAuthorization)
			buildErr := "获取 ChatGPT OAuth 凭据失败: " + err.Error()
			if in.detail != nil {
				in.detail.Kind = "build_skip"
				in.detail.Outcome = "build_error"
				in.detail.Reason = "oauth_auth_error"
				in.detail.Error = buildErr
			}
			return forwardAttemptOutcome{buildErr: buildErr, oauthErr: err}
		}
	}

	// 本次尝试真正会用到该候选，更新日志归属
	in.reqLog.Provider = p.Name
	in.reqLog.TargetModel = targetModel
	in.reqLog.UpstreamFormat = p.Format
	in.reqLog.KeySource = keySource
	in.reqLog.KeyFingerprint = keyFingerprint(apiKey)

	// 直通模式：跳过队列（并发/限速/排队），请求直接转发；超时用 direct* 配置。
	// 非直通模式：先经队列获取执行槽位（并发 + 限速 + 等待超时）。
	if !cfg.DirectMode || in.accountPreflight {
		waitCtx := r.Context()
		if admission != nil {
			waitCtx = admission.Context()
		}
		var (
			release func()
			waitMs  int64
			err     error
		)
		if in.accountPreflight {
			release, waitMs, err = s.qm.AcquireGroupOnly(waitCtx, accountID, int(chatGPTDiagnoseBudget.Milliseconds()))
		} else if admission != nil && cfg.ChatGPTAccountLimits.Enabled() {
			// 账户共享约束：账户与 Provider 同时有空位才准入，等待期间不占用任何一方（DESIGN 6.4）。
			if in.allowInactiveQueue {
				release, waitMs, err = s.qm.AcquireGroupForDebug(waitCtx, p.Name, p.MaxConcurrent, p.MaxPerSecond, p.MaxQueueWait, accountID)
			} else {
				release, waitMs, err = s.qm.AcquireGroup(waitCtx, p.Name, p.MaxConcurrent, p.MaxPerSecond, p.MaxQueueWait, accountID)
			}
		} else {
			if in.allowInactiveQueue {
				release, waitMs, err = s.qm.AcquireForDebug(waitCtx, p.Name, p.MaxConcurrent, p.MaxPerSecond, p.MaxQueueWait)
			} else {
				release, waitMs, err = s.qm.Acquire(waitCtx, p.Name, p.MaxConcurrent, p.MaxPerSecond, p.MaxQueueWait)
			}
		}
		in.reqLog.QueueWaitMs += waitMs
		if st.rerouted && err != nil {
			attemptLog("  本地分流目标 %s 队列异常: %s", p.Name, err.Error())
			return s.failReroute(w, &in, st)
		}
		if err != nil && admission.Paused() && r.Context().Err() == nil {
			attemptLog("  候选 %s 的 ChatGPT OAuth 账户在排队期间被暂停，放弃本次尝试", p.Name)
			s.recordChatGPTAccountAdmissionSkip(r.Context(), accountID, in.diagnostic, chatgptauth.SkipAccountPaused)
			return accountPausedOutcome(in.detail, p.Name)
		}
		if err != nil && admission.CooledDown() && r.Context().Err() == nil {
			attemptLog("  候选 %s 的 ChatGPT OAuth 账户在排队期间进入共享冷却，放弃本次尝试", p.Name)
			s.recordChatGPTAccountAdmissionSkip(r.Context(), accountID, in.diagnostic, chatgptauth.SkipCooldown)
			return accountCooldownOutcome(in.detail, p.Name)
		}
		if err != nil {
			// 客户端断开时由 recordChatGPTAccountAdmissionSkip 自行排除；这里只剩队列超时与队列错误。
			s.recordChatGPTAccountAdmissionSkip(r.Context(), accountID, in.diagnostic, chatgptauth.SkipQueue)
			if in.detail != nil {
				in.detail.Kind = "queue_skip"
				in.detail.Error = err.Error()
			}
			attemptLog("  队列处理异常: %s", err.Error())
			if errors.Is(err, queue.ErrQueueTimeout) {
				if in.detail != nil {
					in.detail.Reason = "queue_timeout"
					in.detail.Outcome = "skipped"
				}
				decision := classifyFailure(&cfg.Failover, 0, 0, queue.ErrQueueTimeout)
				failoverOK := !in.continuousRetry && cfg.Failover.Enabled && in.allowFailoverTransfer && decision.transfer
				localOK := in.allowLocalRetry && decision.transfer && !decision.freeAttempt
				if failoverOK || localOK {
					if in.detail != nil {
						in.detail.Outcome = "transferred"
						in.detail.Reason = decision.reason
					}
					// 本地队列背压，不是上游故障
					return forwardAttemptOutcome{abandoned: true, allowLocalRetry: localOK, trail: p.Name + ":" + decision.reason, breakerOutcome: breaker.OutcomeIgnored}
				}
				in.reqLog.Error = err.Error()
				writeJSONError(w, http.StatusServiceUnavailable, "queue_timeout", err.Error())
			} else if r.Context().Err() != nil {
				if in.detail != nil {
					in.detail.Reason = "client_disconnected"
					in.detail.Outcome = "skipped"
				}
				// 客户端已断开，net/http 会忽略写入，无需也不应写响应
				in.reqLog.Error = err.Error()
				attemptLog("  客户端已断开，跳过响应")
			} else {
				if in.detail != nil {
					in.detail.Reason = "queue_error"
					in.detail.Outcome = "skipped"
				}
				in.reqLog.Error = err.Error()
				writeJSONError(w, http.StatusBadGateway, "gateway_error", "队列错误: "+err.Error())
			}
			return forwardAttemptOutcome{trail: p.Name + ":queue_error", breakerOutcome: breaker.OutcomeIgnored}
		}
		defer release()
		if admission.Paused() || (admission != nil && s.chatgptAuth.IsPaused(accountID)) {
			// 拿到执行槽的同时账户被暂停：归还槽（defer release），不发请求。
			s.recordChatGPTAccountAdmissionSkip(r.Context(), accountID, in.diagnostic, chatgptauth.SkipAccountPaused)
			if st.rerouted {
				return s.failReroute(w, &in, st)
			}
			return accountPausedOutcome(in.detail, p.Name)
		}
		if admission.CooledDown() || (admission != nil && !s.chatgptAuth.CooldownUntil(accountID).IsZero()) {
			s.recordChatGPTAccountAdmissionSkip(r.Context(), accountID, in.diagnostic, chatgptauth.SkipCooldown)
			if st.rerouted {
				return s.failReroute(w, &in, st)
			}
			return accountCooldownOutcome(in.detail, p.Name)
		}
	}
	// 诊断不能将排队前的消费确认应用到之后被替换的账户凭据。
	if in.diagnostic && invocation != nil && !s.chatgptAuth.InvocationCurrent(accountID, invocation) {
		return forwardAttemptOutcome{oauthErr: chatgptauth.ErrCredentialsReplaced, buildErr: "账户凭据已变化"}
	}
	if in.diagnostic && r.Context().Err() != nil {
		return forwardAttemptOutcome{oauthErr: r.Context().Err(), buildErr: "诊断已取消"}
	}
	// 从这里开始即视为已准入：之后的暂停与冷却不再截断本次请求。
	admission.Release()

	accountChainMode := in.keyTicket != nil || (p.AuthType == "chatgptOAuth" && (in.allowAccountSwitch || p.UsesAccountList()))
	timeoutMs, headerTimeoutMs, activityTimeoutMs := forwardAttemptTimeoutsForMode(cfg, upstreamStreaming, accountChainMode, in.chainBudgetMs, in.disableGenerationTimeout)

	// 告知客户端实际服务的候选与尝试次数（对齐 Cloudflare 的 cf-aig-step 思路）。
	// 所有放弃都发生在 WriteHeader 之前，因此这里覆盖写入是安全的，流式响应也能带上。
	h := w.Header()
	h.Set("x-ai-gateway-provider", p.Name)
	h.Set("x-ai-gateway-attempts", strconv.Itoa(in.attemptNo))
	if in.detail != nil {
		in.detail.Kind = "request"
		in.detail.AttemptNumber = in.httpAttemptNo
	}

	var (
		// abandonReason / abandonBreaker / abandonFree 由 ShouldRetry 回调写、
		// Forward 返回后读。与 OnUpstreamStatus 一样，回调与 Forward 同 goroutine
		// 同步执行，用普通变量即可；atomic.Value 只会多一层装箱和类型断言的失败路径。
		abandonLocalRetry    bool
		abandonReason        string
		abandonFree          bool
		abandonKeySwitch     bool
		abandonAccountSwitch bool
		abandonRetryAfter    time.Duration
		abandonStatus        int
		// 必须显式初始化成 OutcomeIgnored：Outcome 的零值是 OutcomeSuccess，
		// 万一回调没写入就用零值，会把一次放弃当成成功上报给熔断器。
		abandonBreaker = breaker.OutcomeIgnored
		// attemptStatus 本次尝试拿到的上游状态码，0 表示上游没给出响应头。
		// 必须用本次尝试的局部变量，不能直接读 in.reqLog.UpstreamStatus：后者跨候选
		// 共享，候选 1 的 502 会在候选 2 传输失败（不上报）时被当成候选 2 的状态码。
		attemptStatus     int
		attemptRetryAfter time.Duration
		// firstByteDone 保证首字耗时只记一次。放在尝试作用域是安全的：
		// 流式一旦开始写客户端就不再询问 ShouldRetry，至多一个候选能写出内容事件，
		// 不存在两个候选各记一次、后者覆盖前者的情况。
		firstByteDone bool
		// upstreamStarted 是发出上游请求的时刻；headerLatency 计到收到响应头为止，
		// 不含排队和正文生成，只进入账户统计的延迟样本。
		upstreamStarted time.Time
		headerLatency   time.Duration
		headersReceived bool
		// errorBody 是脱敏后的上游错误正文，用于识别账户级额度耗尽。
		errorBody string
		// abandonErr 记录被转移/本地重试尝试的底层错误。传输错误与超时在
		// Forward 返回后只剩 ErrAttemptAbandoned，不回填就永远看不到 EOF、
		// connection reset、context deadline exceeded 等排障信息。
		abandonErr error
	)
	var rerouteWriter *rerouteResponseWriter
	clientRes := w
	if st.rerouted {
		rerouteWriter = newRerouteResponseWriter(w)
		clientRes = rerouteWriter
	}
	opts := &proxy.Options{
		ClientReq:                  r,
		ClientRes:                  clientRes,
		UpstreamBody:               upstreamBody,
		ReasoningOrigins:           &s.reasoningOrigins,
		Provider:                   p,
		OAuthAccessToken:           oauthAccessToken,
		ChatGPTAccountID:           chatgptAccountID,
		ClientFormat:               in.clientFormat,
		OriginalModel:              in.originalModel,
		TargetModel:                targetModel,
		IsStreaming:                in.internal.Stream,
		ForceNonStream:             in.candidate.DisableStream,
		Log:                        attemptLog,
		StartTime:                  in.start,
		TimeoutMs:                  timeoutMs,
		HeaderTimeoutMs:            headerTimeoutMs,
		StreamActivityTimeout:      activityTimeoutMs,
		DisableGenerationTimeout:   in.disableGenerationTimeout,
		RetryReadErrorBeforeCommit: in.continuousRetry,
		HTTPClient:                 client,
		GlobalUserAgent:            globalUserAgent,
		GlobalHeaders:              globalHeaders,
		// Codex 的 namespace 工具在请求侧被展平成顶层 function，响应侧要按这张映射
		// 把扁平名改回 {name, namespace}，否则 Codex 报 unsupported call。
		ToolNamespaces: in.internal.ToolNamespaces,
		CustomTools:    in.internal.CustomTools,
		// 记录真实上游状态码：熔断判据和请求日志都要用。proxy 只在确实拿到
		// 响应头时回调，因此 0 恒表示「上游没给状态码」而非「上游返回 0」。
		// 回调与 Forward 同 goroutine 同步执行，无需额外同步。
		OnUpstreamStatus: func(code int) {
			attemptStatus = code
			in.reqLog.UpstreamStatus = code
			if !headersReceived {
				headersReceived = true
				headerLatency = time.Since(upstreamStarted)
			}
		},
		OnUpstreamHeaders: func(code int, requestID string, retryAfter time.Duration) {
			attemptRetryAfter = retryAfter
			if in.detail == nil {
				return
			}
			in.detail.UpstreamStatus = code
			in.detail.UpstreamRequestID = requestID
			in.detail.RetryAfterMs = retryAfter.Milliseconds()
		},
		OnDiagnostic: func(d proxy.ErrorDiagnostic) {
			if in.detail == nil {
				return
			}
			in.detail.ErrorSource = d.Source
			in.detail.ErrorCategory = d.Category
			in.detail.UpstreamErrorType = d.Type
			in.detail.UpstreamErrorCode = d.Code
			in.detail.UpstreamErrorMessage = d.Message
			in.detail.ErrorBodyState = d.BodyState
			in.detail.ErrorBody = d.Body
			in.detail.ErrorBodyTruncated = d.Truncated
		},
		OnErrorBody: func(body string, truncated bool) {
			errorBody = body
			if in.detail != nil {
				in.detail.ErrorBody = body
				in.detail.ErrorBodyTruncated = truncated
			}
		},
		OnResponseStarted: func() {
			if in.detail != nil {
				in.detail.ResponseStarted = true
			}
		},
		// 首字耗时按请求进入时刻（in.start）起算，与 DurationMs 同起点，
		// 因此天然包含排队等待、图片翻译与前面失败候选的时间，两个数也可直接相减。
		// 回调与 Forward 同 goroutine 同步执行，无需额外同步。
		OnFirstByte: func() {
			if firstByteDone {
				return
			}
			firstByteDone = true
			in.reqLog.FirstByteMs = time.Since(in.start).Milliseconds()
		},
	}
	// 本地分流可能改变 Provider、模型与协议，调试事件使用最终选中的候选。
	if in.onBeforeRequest != nil && in.detail != nil {
		opts.OnBeforeRequest = func(method, requestURL string, headers http.Header, body []byte) {
			candidate := in.candidate
			if st.rerouted {
				candidate = st.rerouteCandidate
			}
			if candidate.Provider != nil {
				in.onBeforeRequest(in.detail.Sequence, candidate, method, requestURL, headers, body)
			}
		}
	}
	if st.active && !st.rerouted && st.table != nil {
		opts.ResponseRedaction = &proxy.ResponseRedaction{
			Table:            st.table,
			Vault:            st.vault,
			OrphanToolAction: st.orphanAction,
			// 不能因跨协议转换删掉格式字段而降级，也要覆盖 ExtraBody 启用的 JSON 输出。
			StructuredOutput: hasStructuredOutput(in.clientFormat, in.rawBody) || hasStructuredOutput(p.Format, upstreamMap),
			OnStats: func(stats redaction.RestoreStats) {
				if st.summary == nil {
					return
				}
				st.summary.RestoredCount += stats.RestoredCount
				st.summary.OrphanCount += stats.OrphanCount
				st.summary.OrphanBlocked = st.summary.OrphanBlocked || stats.OrphanBlocked
				if st.orphanAction != "" {
					st.summary.OrphanAction = st.orphanAction
				}
			},
		}
	}
	if st.rerouted && rerouteWriter != nil {
		hdr := rerouteWriter.Header()
		if st.headerValue != "" {
			hdr.Set("x-ai-gateway-redaction", st.headerValue)
		}
		if st.headerHits > 0 {
			hdr.Set("x-ai-gateway-redaction-hits", strconv.Itoa(st.headerHits))
		}
	}
	// 只在排查开关开启时挂回调：为 nil 时 proxy 完全不缓冲原始流。
	if !in.diagnostic && os.Getenv("AI_GATEWAY_DEBUG_UPSTREAM_STREAM") != "" {
		opts.OnStreamConversionError = func(raw []byte, truncated bool, convErr error) {
			captureUpstreamStream(reqID, p.Name, targetModel, in.clientFormat, p.Format, raw, truncated, convErr)
		}
	}
	if in.keyTicket != nil || in.allowFailoverTransfer || in.allowLocalRetry || in.allowAccountSwitch {
		opts.ShouldRetry = func(upstreamCode int, retryAfter time.Duration, err error) bool {
			if in.keyTicket != nil && in.allowKeySwitch && isKeyRelatedFailure(upstreamCode) {
				remaining := time.Duration(in.chainBudgetMs)*time.Millisecond - time.Since(upstreamStarted)
				if in.disableGenerationTimeout || remaining >= time.Second {
					abandonReason = keyFailureReason(upstreamCode)
					abandonBreaker = breakerOutcomeFor(upstreamCode, err)
					abandonFree = isKeySwitchFreeAttempt(upstreamCode, &cfg.Failover, retryAfter)
					abandonKeySwitch = true
					abandonRetryAfter = retryAfter
					abandonStatus = upstreamCode
					abandonErr = err
					return true
				}
			}
			if p.AuthType == "chatgptOAuth" && in.allowAccountSwitch && isAccountRelatedFailure(upstreamCode) {
				remaining := time.Duration(in.chainBudgetMs)*time.Millisecond - time.Since(upstreamStarted)
				if in.disableGenerationTimeout || remaining >= time.Second {
					abandonReason = fmt.Sprintf("%d/account", upstreamCode)
					abandonBreaker = breaker.OutcomeIgnored
					abandonAccountSwitch = true
					abandonFree = isKeySwitchFreeAttempt(upstreamCode, &cfg.Failover, retryAfter)
					abandonRetryAfter = retryAfter
					abandonStatus = upstreamCode
					abandonErr = err
					return true
				}
			}
			decision := classifyFailure(&cfg.Failover, upstreamCode, retryAfter, err)
			failoverOK := !in.continuousRetry && cfg.Failover.Enabled && in.allowFailoverTransfer && decision.transfer
			localOK := in.allowLocalRetry && decision.transfer && !decision.freeAttempt && localRetryAllowedByStatus(&cfg.Failover, upstreamCode)
			if in.continuousRetry {
				localOK = in.allowLocalRetry && decision.transfer && continuousFailureRetryable(upstreamCode, err)
			}
			if (in.keyTicket != nil || p.AuthType == "chatgptOAuth") && (upstreamCode == http.StatusUnauthorized || upstreamCode == http.StatusForbidden || upstreamCode == http.StatusPaymentRequired) {
				localOK = false
			}
			if !failoverOK && !localOK {
				return false
			}
			abandonLocalRetry = localOK
			abandonReason = decision.reason
			abandonBreaker = breakerOutcomeFor(upstreamCode, err)
			abandonFree = decision.freeAttempt
			abandonRetryAfter = retryAfter
			abandonStatus = upstreamCode
			abandonErr = err
			return true
		}
	}

	upstreamStarted = time.Now()
	forwardErr := proxy.Forward(opts)
	upstreamDuration := time.Since(upstreamStarted)
	if st.rerouted && rerouteWriter != nil {
		if !rerouteWriter.finish(forwardErr) {
			attemptLog("  本地分流目标 %s 转发失败，按 Fail-Closed 阻断: %v", p.Name, forwardErr)
			return s.failReroute(w, &in, st)
		}
	}
	var orphanErr *redaction.OrphanPlaceholderError
	orphanPlaceholder := errors.As(forwardErr, &orphanErr)
	if orphanPlaceholder && orphanErr.Code() == "redaction_failed" && st.summary != nil {
		st.summary.FailClosed = true
	}
	_, clientToken, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	// 诊断失败不能反馈到重试与熔断判据；同格式流显式错误只修正观测结果。
	defer func() {
		if in.detail == nil {
			return
		}
		secrets := []string{p.APIKey, oauthAccessToken, r.Header.Get("x-api-key"), r.Header.Get("x-goog-api-key"), clientToken}
		in.detail.Error = truncateDiagnosticText(proxy.SanitizeDiagnostic(in.detail.Error, secrets...), maxAttemptErrorBytes)
		in.reqLog.Error = proxy.SanitizeDiagnostic(in.reqLog.Error, secrets...)
		if in.detail.ErrorSource == "client" {
			in.detail.Error = "客户端中断"
			if in.reqLog.Error == "" {
				in.reqLog.Error = in.detail.Error
			}
		}
		if in.detail.ErrorSource == "upstream" && in.detail.ErrorCategory == "upstream_error" {
			in.detail.Error = in.detail.UpstreamErrorMessage
			if in.detail.Outcome == "success" {
				in.detail.Outcome = "final_error"
			}
			if !errors.Is(forwardErr, proxy.ErrAttemptAbandoned) {
				in.reqLog.Error = in.detail.UpstreamErrorMessage
			}
			attemptLog("  错误来源=upstream 类别=%s 错误码=%s 消息=%s", in.detail.ErrorCategory, in.detail.UpstreamErrorCode, in.detail.UpstreamErrorMessage)
		}
	}()
	if errors.Is(forwardErr, proxy.ErrAttemptAbandoned) {
		// ErrAttemptAbandoned 只可能由上面的回调返回 true 触发，此时三个变量必已写入；
		// 兜底值仅防御 proxy 侧未来改动，不代表正常路径。
		reason := abandonReason
		if reason == "" {
			reason = "abandoned"
		}
		if in.detail != nil {
			in.detail.Outcome = "transferred"
			if abandonKeySwitch {
				in.detail.Outcome = "key_switched"
			}
			in.detail.Reason = reason
			in.detail.FreeAttempt = abandonFree
			// 只在还没有任何错误摘要时补写底层错误。流内上游错误已由
			// UpstreamErrorMessage 与 ErrorBody 承载，不能再把 UpstreamStreamError
			// 的格式化文本塞进来重复展示。
			if in.detail.Error == "" && abandonErr != nil {
				var streamErr *proxy.UpstreamStreamError
				if !errors.As(abandonErr, &streamErr) {
					in.detail.Error = abandonErr.Error()
				}
			}
		}
		// 被转移的 4xx/5xx 同样要抓取转发请求体：排查「哪个字段触发上游拒绝」
		// 只需要这个。终态分支（下面的 upstreamStatus >= 400）抓不到这里，因为
		// 转移在它之前就 return 了。attemptStatus 由 OnUpstreamStatus 回调写入，
		// 在 abandonAttempt 判定之前就已赋值（proxy.go 里 recordUpstreamHeaders
		// 先于 ShouldRetry），所以这里拿得到真实上游状态码。传输错误/超时转移时
		// attemptStatus == 0，不进这个分支。
		captureStatus := attemptStatus
		if abandonStatus >= 400 {
			captureStatus = abandonStatus
		}
		if !in.diagnostic && shouldCaptureUpstreamBody(captureStatus) {
			captureUpstreamBody(reqID, p.Name, targetModel, captureStatus, upstreamBody)
		}
		var abandonedInvocation *chatgptauth.InvocationResult
		var cooldownUntil time.Time
		var cooldownClass chatgptauth.CooldownClass
		var cdTicket *chatgptauth.InvocationTicket
		var cdUntil time.Time
		var cdStatus int
		if invocation != nil {
			invocationStatus := abandonStatus
			if invocationStatus == 0 {
				invocationStatus = attemptStatus
			}
			resultReason := reason
			if p.AuthType == "chatgptOAuth" && isAccountRelatedFailure(invocationStatus) {
				if class, until, cdReason, ok := classifyAccountCooldown(invocationStatus, errorBody, attemptRetryAfter, time.Now()); ok {
					cooldownClass = class
					resultReason = cdReason
					reason = cdReason
					if in.detail != nil {
						in.detail.Reason = cdReason
						if abandonAccountSwitch {
							in.detail.Outcome = "account_switched"
						}
					}
					if !in.diagnostic {
						if abandonAccountSwitch || class != chatgptauth.CooldownRateLimit {
							cooldownUntil = s.chatgptAuth.ReportAccountCooldown(invocation, class, invocationStatus, until)
							if class == chatgptauth.CooldownUsageLimit && !cooldownUntil.IsZero() && isLongRetryAfter(&cfg.Failover, time.Until(cooldownUntil)) {
								// 冷却超过 maxRetryAfterMs：与长 Retry-After 的 429 同等待遇，不消耗尝试额度。
								abandonFree = true
								if in.detail != nil {
									in.detail.FreeAttempt = true
								}
							}
						} else {
							// 最后一个可选账户的普通 429：由外层决定是否先本地重试、暂缓写入冷却。
							cdTicket, cdUntil, cdStatus = invocation, until, invocationStatus
						}
					}
				}
			}
			result := chatgptauth.InvocationResult{HTTPStatus: invocationStatus, Reason: resultReason, HeaderLatency: headerLatency, HeadersReceived: headersReceived}
			s.chatgptAuth.FinishInvocation(invocation, result)
			abandonedInvocation = &result
		}
		return forwardAttemptOutcome{
			invocation:            abandonedInvocation,
			abandoned:             true,
			allowLocalRetry:       abandonLocalRetry,
			requestStarted:        true,
			trail:                 accountAttemptTrail(p.Name, accountID, multiAccountOAuth, in.keyTicket, attemptStatus, reason),
			breakerOutcome:        abandonBreaker,
			freeAttempt:           abandonFree,
			keySwitch:             abandonKeySwitch,
			accountSwitch:         abandonAccountSwitch,
			upstreamStatus:        abandonStatus,
			retryAfter:            abandonRetryAfter,
			upstreamDuration:      upstreamDuration,
			cooldownUntil:         cooldownUntil,
			cooldownClass:         cooldownClass,
			accountCooldownTicket: cdTicket,
			accountCooldownUntil:  cdUntil,
			accountCooldownStatus: cdStatus,
		}
	}

	upstreamStatus := attemptStatus
	// 上游还没给出响应头时客户端就断开了：proxy 在 Do 阶段命中
	// clientRequestCanceled 会返回 nil（客户端已走，不该写响应也不该算上游故障）。
	// 但 forwardErr == nil 且 upstreamStatus == 0 落到下面的分类里会被打成
	// outcome=final_error 而 reason 为空，同时没人写响应、statusRecorder 回落成
	// 200，结果一次客户端中断在日志里显示绿色 200、还被 metrics.isSuccess
	// （要求 Error 为空且 2xx）算成成功，污染成功率。
	//
	// 用词与队列那条路的 client_disconnected 对齐。只覆盖「上游未响应」这一种：
	// 响应头之后再断开时 upstreamStatus 已是 200、字节已经写给客户端，那种记
	// success 是对的。
	if forwardErr == nil && upstreamStatus == 0 && r.Context().Err() != nil {
		in.reqLog.Error = "客户端在上游响应前断开连接"
		if in.detail != nil {
			in.detail.Outcome = "skipped"
			in.detail.Reason = "client_disconnected"
		}
		return forwardAttemptOutcome{
			trail:          p.Name + ":client_disconnected",
			requestStarted: true,
			breakerOutcome: breaker.OutcomeIgnored,
		}
	}
	if forwardErr != nil {
		logSecrets := []string{p.APIKey, oauthAccessToken, r.Header.Get("x-api-key"), r.Header.Get("x-goog-api-key"), clientToken}
		sanitizedErr := proxy.SanitizeDiagnostic(forwardErr.Error(), logSecrets...)
		in.reqLog.Error = sanitizedErr
		if in.detail != nil {
			in.detail.Error = sanitizedErr
		}
		// 区分客户端断开、超时、其他错误，避免把正常断开误报为异常
		if errors.Is(forwardErr, context.Canceled) {
			attemptLog("  客户端断开连接")
		} else if errors.Is(forwardErr, context.DeadlineExceeded) {
			attemptLog("  转发超时（%d秒）: %s", timeoutMs/1000, sanitizedErr)
		} else {
			attemptLog("  转发结束（异常）: %s", sanitizedErr)
		}
	}
	status := upstreamStatus
	// 流内失败：上游真实状态码是 200，但 trail 记 200 会掩盖故障。改用等效状态码，
	// 与 header 阶段的同类失败在日志里保持同一口径（如 limited:429）。
	var streamFailure *proxy.UpstreamStreamError
	if errors.As(forwardErr, &streamFailure) {
		status = streamFailure.Status
	}
	if status == 0 {
		status = statusFromRecorder(w)
	}
	// 熔断判据用 upstreamStatus 而非 status：后者在上游无响应时会回落到网关自己写的
	// 状态码，据此判断会把网关侧错误算到上游头上。upstreamStatus 为 0 时按 forwardErr
	// 分类，正好覆盖传输错误与超时。
	//
	// 这里必须显式赋值：OutcomeSuccess 是零值，漏赋会让最后一个候选（allowFailoverTransfer=false，
	// 不触发放弃）的 5xx 被当成成功上报，既开不了路还会清零此前累积的失败streak。
	baseBreakerOutcome := breakerOutcomeFor(upstreamStatus, forwardErr)
	breakerOutcome := baseBreakerOutcome
	if st.rerouted {
		// 本地分流成功时不对原公网候选记账；分流目标自身的熔断由本函数单独上报。
		breakerOutcome = breaker.OutcomeIgnored
		if st.rerouteBreakerBorrowed && !in.diagnostic && s.breaker != nil {
			if forwardErr == nil {
				s.breaker.Report(st.rerouteProviderName, breaker.OutcomeSuccess)
			} else {
				s.breaker.Report(st.rerouteProviderName, breaker.OutcomeIgnored)
			}
			st.rerouteBreakerBorrowed = false
		}
	}
	if orphanPlaceholder {
		// 孤儿占位符 / 不可逆掩码是响应还原拦截，不是上游故障，不计熔断。
		breakerOutcome = breaker.OutcomeIgnored
	}
	if in.detail != nil {
		reroutedOK := st.rerouted && forwardErr == nil && upstreamStatus >= 200 && upstreamStatus < 300
		switch {
		case orphanPlaceholder:
			in.detail.Outcome = "final_error"
			in.detail.Reason = orphanErr.Code()
		case reroutedOK || (baseBreakerOutcome == breaker.OutcomeSuccess && !st.rerouted):
			in.detail.Outcome = "success"
		case !st.rerouted:
			in.detail.Outcome = "final_error"
			in.detail.Reason = attemptFailureReason(upstreamStatus, forwardErr)
		default:
			in.detail.Outcome = "final_error"
			in.detail.Reason = attemptFailureReason(upstreamStatus, forwardErr)
		}
	}
	if !in.diagnostic && shouldCaptureUpstreamBody(status) {
		captureUpstreamBody(reqID, p.Name, targetModel, status, upstreamBody)
	}
	var finalInvocation *chatgptauth.InvocationResult
	var cooldownUntil time.Time
	var cooldownClass chatgptauth.CooldownClass
	var cdTicket *chatgptauth.InvocationTicket
	var cdUntil time.Time
	var cdStatus int
	trailReason := keyFailureReasonIfNeeded(in.keyTicket, status)
	if invocation != nil {
		if result, ok := chatGPTInvocationResult(upstreamStatus, forwardErr); ok {
			result.HeaderLatency, result.HeadersReceived = headerLatency, headersReceived
			s.chatgptAuth.FinishInvocation(invocation, result)
			finalInvocation = &result
		}
		// 最后一个候选的账户级失败原样透传给客户端，但仍让账户进入冷却，后续请求不再发往该账户。
		if p.AuthType == "chatgptOAuth" && isAccountRelatedFailure(status) {
			if class, until, cdReason, ok := classifyAccountCooldown(status, errorBody, attemptRetryAfter, time.Now()); ok {
				cooldownClass = class
				trailReason = cdReason
				if in.detail != nil {
					in.detail.Reason = cdReason
				}
				if !in.diagnostic {
					if class == chatgptauth.CooldownRateLimit {
						// 普通 429：由外层决定是否先本地重试、暂缓写入冷却。
						cdTicket, cdUntil, cdStatus = invocation, until, status
					} else {
						cooldownUntil = s.chatgptAuth.ReportAccountCooldown(invocation, class, status, until)
					}
				}
			}
		}
	}
	return forwardAttemptOutcome{
		invocation:            finalInvocation,
		trail:                 accountAttemptTrail(p.Name, accountID, multiAccountOAuth, in.keyTicket, status, trailReason),
		requestStarted:        true,
		breakerOutcome:        breakerOutcome,
		upstreamStatus:        status,
		retryAfter:            attemptRetryAfter,
		upstreamDuration:      upstreamDuration,
		cooldownUntil:         cooldownUntil,
		cooldownClass:         cooldownClass,
		accountCooldownTicket: cdTicket,
		accountCooldownUntil:  cdUntil,
		accountCooldownStatus: cdStatus,
	}
}

func keyFailureReasonIfNeeded(ticket *keypool.Ticket, status int) string {
	if ticket != nil && isKeyRelatedFailure(status) {
		return keyFailureReason(status)
	}
	return ""
}

func isKeyRelatedFailure(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusPaymentRequired || status == http.StatusForbidden || status == http.StatusTooManyRequests
}

func keyFailureReason(status int) string {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Sprintf("%d/key_auth", status)
	case http.StatusPaymentRequired:
		return "402/key_quota"
	case http.StatusTooManyRequests:
		return "429/key_rate_limit"
	default:
		return fmt.Sprintf("%d/key_error", status)
	}
}

func isLongRetryAfter(f *config.Failover, retryAfter time.Duration) bool {
	capMs := f.RetryAfterCapMs()
	return capMs > 0 && retryAfter > time.Duration(capMs)*time.Millisecond
}

// isKeySwitchFreeAttempt 只有超过阈值的 429 才能免除候选尝试额度。
func isKeySwitchFreeAttempt(status int, f *config.Failover, retryAfter time.Duration) bool {
	return status == http.StatusTooManyRequests && isLongRetryAfter(f, retryAfter)
}

func attemptTrail(provider string, ticket *keypool.Ticket, status int, reason string) string {
	if ticket != nil {
		provider += "#" + ticket.Key.ID
	}
	if reason != "" {
		return provider + ":" + reason
	}
	return fmt.Sprintf("%s:%d", provider, status)
}

// accountAttemptTrail 为多账户 OAuth Provider 的尝试轨迹带上账户身份；单账户保持原格式。
func accountAttemptTrail(provider, accountID string, multiAccount bool, ticket *keypool.Ticket, status int, reason string) string {
	if ticket != nil {
		provider += "#" + ticket.Key.ID
	} else if multiAccount && accountID != "" {
		provider += "#" + accountID
	}
	if reason != "" {
		return provider + ":" + reason
	}
	return fmt.Sprintf("%s:%d", provider, status)
}

// maxAttemptErrorBytes 限制尝试明细里本地错误摘要的长度，避免极端底层错误
// 信息膨胀内存日志；截断保持完整 UTF-8。
const maxAttemptErrorBytes = 512

// truncateDiagnosticText 按字节上限截断诊断文本，并移除截断处不完整的 UTF-8 序列。
func truncateDiagnosticText(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return strings.ToValidUTF8(value[:limit], "")
}

func setAttemptBuildError(detail *metrics.AttemptDetail, err error) {
	if detail == nil {
		return
	}
	detail.Kind = "build_skip"
	detail.Outcome = "build_error"
	detail.Reason = "conversion_error"
	detail.Error = err.Error()
}

// shouldCaptureUpstreamBody 判定本次尝试的请求体要不要落盘。
//
// 默认只抓 4xx/5xx：成功请求体量大且没有排查价值，全量落盘会写爆磁盘。
// AI_GATEWAY_DEBUG_UPSTREAM_BODY_ALL 非空时放宽为「所有尝试都落盘」，用于
// 构造「成功样本 vs 失败样本」的字段级对照——有些上游（如 znrx 的 glm-5.3）
// 对同构请求随机返 400，只看失败样本无法区分是字段问题还是上游侧状态。
//
// 两个开关都为空时恒为 false，两个调用点因此不会进入 captureUpstreamBody。
func shouldCaptureUpstreamBody(upstreamStatus int) bool {
	if os.Getenv("AI_GATEWAY_DEBUG_UPSTREAM_BODY_ALL") != "" {
		return true
	}
	return upstreamStatus >= 400
}

// captureUpstreamBody 把上游 4xx/5xx 时的转发请求体追加到 AI_GATEWAY_DEBUG_UPSTREAM_BODY
// 指向的文件（JSONL），用于排查不指向字段的上游 400。
//
// 起因：GLM-5.3（常驻思考）对真实 Claude Code 请求返回 [1210]「不支持关闭思考」，
// 但直接拿 config 的 key 对上游盲探几十个 thinking/temperature/system/tools/多轮
// 变体全部 200，无法复现——触发字段藏在真实转发体里。anthropic→anthropic 走透传
// （upstreamMap = 客户端原始 body 浅拷贝 + 改 model），所以这里落盘的是真实转发体。
//
// env 为空（默认）时完全跳过，不影响主流程；设为输出文件路径即启用。每行一个 JSON：
// {time, reqID, provider, targetModel, upstreamStatus, body}。写盘失败只记一行日志。
//
// 要有选择地落盘，调用方先用 shouldCaptureUpstreamBody 判定；本函数只负责打开
// 文件后无脑写（env 为空时提前 return，保持零开销）。
func captureUpstreamBody(reqID, provider, targetModel string, upstreamStatus int, body []byte) {
	path := os.Getenv("AI_GATEWAY_DEBUG_UPSTREAM_BODY")
	if path == "" {
		return
	}
	rec := struct {
		Time           string          `json:"time"`
		ReqID          string          `json:"reqID"`
		Provider       string          `json:"provider"`
		TargetModel    string          `json:"targetModel"`
		UpstreamStatus int             `json:"upstreamStatus"`
		Body           json.RawMessage `json:"body"`
	}{
		Time:           time.Now().Format(time.RFC3339),
		ReqID:          reqID,
		Provider:       provider,
		TargetModel:    targetModel,
		UpstreamStatus: upstreamStatus,
		Body:           json.RawMessage(body),
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return
	}
	line = append(line, '\n')
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		logf(reqID, "  upstream body 抓包写盘失败: %s", err.Error())
		return
	}
	defer f.Close()
	if _, err := f.Write(line); err != nil {
		logf(reqID, "  upstream body 抓包写入失败: %s", err.Error())
	}
}

// captureUpstreamStream 把跨格式流式转换失败时收到的上游原始 SSE 追加到
// AI_GATEWAY_DEBUG_UPSTREAM_STREAM 指向的文件（JSONL）。
//
// 起因：Codex 走 /v1/responses 打到 anthropic 上游时报
// `stream function call "toolu_…" arguments: invalid JSON: unexpected end of JSON input`。
// 那是「累积到的 tool_use 参数是一段被砍断的合法 JSON 前缀」的专属报错，但只看网关
// 日志分不清是上游撞 max_tokens 自然截断，还是上游那层 anthropic 门面丢了参数尾块——
// 两者的修法完全不同。既有的 AI_GATEWAY_DEBUG_UPSTREAM_BODY 只抓 4xx/5xx 的请求体，
// 这条链路上游返 200，抓不到。
//
// 只在转换失败时落盘：成功的流没有排查价值，而 467 KB 级别的流全量落盘一天就撑爆磁盘。
// env 为空（默认）时连缓冲都不开，主流程零额外开销。每行一个 JSON：
// {time, reqID, provider, targetModel, clientFormat, providerFormat, convErr, truncated, rawStream}。
func captureUpstreamStream(reqID, provider, targetModel, clientFormat, providerFormat string, raw []byte, truncated bool, convErr error) {
	path := os.Getenv("AI_GATEWAY_DEBUG_UPSTREAM_STREAM")
	if path == "" {
		return
	}
	rec := struct {
		Time           string `json:"time"`
		ReqID          string `json:"reqID"`
		Provider       string `json:"provider"`
		TargetModel    string `json:"targetModel"`
		ClientFormat   string `json:"clientFormat"`
		ProviderFormat string `json:"providerFormat"`
		ConvErr        string `json:"convErr"`
		Truncated      bool   `json:"truncated"`
		RawStream      string `json:"rawStream"`
	}{
		Time:           time.Now().Format(time.RFC3339),
		ReqID:          reqID,
		Provider:       provider,
		TargetModel:    targetModel,
		ClientFormat:   clientFormat,
		ProviderFormat: providerFormat,
		Truncated:      truncated,
		RawStream:      string(raw),
	}
	if convErr != nil {
		rec.ConvErr = convErr.Error()
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return
	}
	line = append(line, '\n')
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		logf(reqID, "  upstream stream 抓包写盘失败: %s", err.Error())
		return
	}
	defer f.Close()
	if _, err := f.Write(line); err != nil {
		logf(reqID, "  upstream stream 抓包写入失败: %s", err.Error())
		return
	}
	logf(reqID, "  已落盘上游原始流 %d 字节（截断=%t）到 %s", len(raw), truncated, path)
}

func attemptFailureReason(status int, err error) string {
	// 上游先回 200、随后在流里报错：真实状态码是 200，失败语义由等效状态码决定，
	// reason 与 header 阶段的同类失败保持一致（429/ratelimit 等），便于聚合筛选。
	var streamErr *proxy.UpstreamStreamError
	if errors.As(err, &streamErr) {
		switch {
		case streamErr.Status == http.StatusTooManyRequests:
			return "429/ratelimit"
		case streamErr.Status == http.StatusUnauthorized || streamErr.Status == http.StatusForbidden:
			return fmt.Sprintf("%d/auth", streamErr.Status)
		case streamErr.Status >= 500:
			return fmt.Sprintf("%d/server", streamErr.Status)
		case streamErr.Status > 0:
			return fmt.Sprintf("%d/client", streamErr.Status)
		}
	}
	if isGeminiPromptBlockedError(err) {
		return "prompt_blocked"
	}
	if errors.Is(err, proxy.ErrConversion) {
		return "conversion_error"
	}
	if status == http.StatusTooManyRequests {
		return "429/ratelimit"
	}
	if status >= 500 {
		return fmt.Sprintf("%d/server", status)
	}
	if status > 0 {
		return fmt.Sprintf("%d/error", status)
	}
	switch {
	case errors.Is(err, proxy.ErrStreamHeaderTimeout):
		return "header_timeout"
	case errors.Is(err, proxy.ErrRequestTimeout), errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case err != nil:
		return "transport_error"
	default:
		return ""
	}
}

// failoverDecision 一次失败的转移判定结果。
type failoverDecision struct {
	// reason trail 里用的分类名，transfer 为 false 时无意义。
	reason string
	// transfer 是否放弃本候选、交给下一个。
	transfer bool
	// freeAttempt 本次失败不消耗 maxAttempts 额度。
	//
	// 仅用于「上游明确告知自己这段时间不可用」（429 且 Retry-After 超过
	// failover.maxRetryAfterMs），语义与熔断跳过一致：否则一个自曝限流的上游
	// 会挤掉本来还能试的健康候选。
	freeAttempt bool
}

// failoverReason 按 failover 配置判定一次失败能否转移。
func failoverReason(f *config.Failover, upstreamCode int, retryAfter time.Duration, err error) failoverDecision {
	if !f.Enabled {
		return failoverDecision{}
	}
	return classifyFailure(f, upstreamCode, retryAfter, err)
}

// classifyFailure 只按失败类型与开关分类，不读取 failover.enabled。
// localRetry 复用同一码表，但不依赖「是否还有下一个候选」这个全局开关。
func classifyFailure(f *config.Failover, upstreamCode int, retryAfter time.Duration, err error) failoverDecision {
	if upstreamCode == 0 {
		if errors.Is(err, queue.ErrQueueTimeout) {
			return failoverDecision{reason: "queue_timeout", transfer: f.TransferOnQueueTimeout()}
		}
		// 传输层失败：连接错误 / 超时
		switch {
		case errors.Is(err, proxy.ErrStreamHeaderTimeout):
			return failoverDecision{reason: "header_timeout", transfer: f.TransferOnStreamHeaderTimeout()}
		case errors.Is(err, proxy.ErrRequestTimeout), errors.Is(err, context.DeadlineExceeded):
			// 非流式整体超时单独一个开关，默认 false：已经等满一整个 timeout 预算，
			// 转移会让总耗时接近翻倍。不能并入 onTransportError —— 真正的连接失败
			// 几乎不耗时，是 failover 最该覆盖的场景，不该被一起关掉。
			return failoverDecision{reason: "timeout", transfer: f.TransferOnRequestTimeout()}
		default:
			return failoverDecision{reason: "transport_error", transfer: f.TransferOnTransportError()}
		}
	}
	switch {
	case upstreamCode == http.StatusTooManyRequests:
		if !f.TransferOnRateLimit() {
			return failoverDecision{}
		}

		// Retry-After 超过阈值：上游自己说了这段时间没戏，转移且不消耗额度。
		// cap 为 0 表示不设上限，此时所有 429 照常消耗额度。
		cap := f.RetryAfterCapMs()
		if cap > 0 && retryAfter > time.Duration(cap)*time.Millisecond {
			return failoverDecision{reason: "429/retry_after_too_long", transfer: true, freeAttempt: true}
		}
		return failoverDecision{reason: "429/ratelimit", transfer: true}
	case upstreamCode == http.StatusUnauthorized || upstreamCode == http.StatusForbidden:
		return failoverDecision{reason: fmt.Sprintf("%d/auth", upstreamCode), transfer: f.TransferOnAuthError()}
	case upstreamCode >= 400 && upstreamCode < 500:
		return failoverDecision{reason: fmt.Sprintf("%d/client", upstreamCode), transfer: f.TransferOnClientError()}
	case upstreamCode >= 500 && upstreamCode < 600:
		return failoverDecision{reason: fmt.Sprintf("%d/server", upstreamCode), transfer: f.TransferOnServerError()}
	default:
		return failoverDecision{}
	}
}

// continuousFailureRetryable 限定 untilDisconnect 可以长期重试的错误范围。
// 普通 4xx（包括鉴权与配额状态）不能因为 failover 开关而变成无限循环。
func continuousFailureRetryable(upstreamCode int, err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, proxy.ErrConversion) {
		return false
	}
	if upstreamCode == http.StatusTooManyRequests || upstreamCode >= 500 && upstreamCode < 600 {
		return true
	}
	if upstreamCode != 0 || err == nil {
		return false
	}
	return true
}

// isGeminiPromptBlockedError 识别 Gemini promptFeedback.blockReason 触发的安全拦截错误。
// 当前 converter 返回普通错误文本，此处以固定前缀识别，确保安全策略拒绝不计入熔断。
func isGeminiPromptBlockedError(err error) bool {
	var blocked *converter.PromptBlockedError
	return errors.As(err, &blocked)
}

// breakerOutcomeFor 把一次尝试结果归类成熔断判据。
//
// 计入失败：传输错误、超时、5xx、以及「拿到 2xx 响应头之后才失败」（流中途断开、
// 流式活跃超时、响应体转换失败）。
// 不计入：所有 4xx（候选转移由 failover 单独控制）、客户端主动断开、上游安全策略拒绝。
//
// err 在任何状态码下都要参与判定，不能只在 upstreamCode == 0 时看。
func breakerOutcomeFor(upstreamCode int, err error) breaker.Outcome {
	// 安全策略拒绝属于请求内容触发的正常拦截，与上游服务健康无关，绝不计入熔断。
	if isGeminiPromptBlockedError(err) {
		return breaker.OutcomeIgnored
	}
	// 流内失败：上游真实状态码是 200，但失败语义由等效状态码决定。判据与 header
	// 阶段的同类失败一致——4xx（含限流）不计入熔断，5xx / 未知错误计失败。
	var streamErr *proxy.UpstreamStreamError
	if errors.As(err, &streamErr) {
		if streamErr.Status >= 500 {
			return breaker.OutcomeFailure
		}
		return breaker.OutcomeIgnored
	}
	if upstreamCode == 0 {
		switch {
		case errors.Is(err, context.Canceled):
			// 客户端断开，与上游健康无关
			return breaker.OutcomeIgnored
		case err != nil:
			return breaker.OutcomeFailure
		default:
			return breaker.OutcomeIgnored
		}
	}
	switch {
	case upstreamCode == http.StatusTooManyRequests:
		return breaker.OutcomeIgnored
	case upstreamCode == http.StatusUnauthorized || upstreamCode == http.StatusForbidden:
		return breaker.OutcomeIgnored
	case upstreamCode >= 500:
		return breaker.OutcomeFailure
	case upstreamCode >= 200 && upstreamCode < 400:
		// 2xx/3xx 也要看 err：上游给了成功响应头之后仍可能中途失败（流被掐断、
		// 流式活跃超时、响应体超限或转换失败）。只按状态码判会把这些记成成功，
		// 而 OutcomeSuccess 会清零失败计数并强制闭合，导致一个每次都在流中途
		// 崩掉的上游永远熔断不了；还会让粘性把整条会话钉在它上面。
		switch {
		case errors.Is(err, context.Canceled):
			// 客户端自己断开，与上游健康无关
			return breaker.OutcomeIgnored
		case errors.Is(err, proxy.ErrConversion):
			// 协议转换失败是网关自己的能力缺口，上游给的响应完全正常。记成失败会
			// 让一个健康 provider 被连着几个同类请求熔断掉（默认阈值 3 次），而熔断
			// 它并不能让转换变得可行。也不记成功：本次请求确实失败了，强制闭合会
			// 抹掉此前累积的真实失败计数。
			return breaker.OutcomeIgnored
		case err != nil:
			return breaker.OutcomeFailure
		default:
			return breaker.OutcomeSuccess
		}
	default:
		// 所有 4xx 都不作为上游故障计入熔断；故障转移由 failover 单独判断。
		return breaker.OutcomeIgnored
	}
}

// statusFromRecorder 读取已写回客户端的状态码，用于 trail 记录。
func statusFromRecorder(w http.ResponseWriter) int {
	if rec, ok := w.(*statusRecorder); ok {
		return rec.Status()
	}
	return 0
}

func mergeTranslatedMessageContent(original, translated any) any {
	originalMessages, originalOK := original.([]any)
	translatedMessages, translatedOK := translated.([]any)
	if !originalOK || !translatedOK || len(originalMessages) != len(translatedMessages) {
		return translated
	}
	merged := make([]any, len(originalMessages))
	for i := range originalMessages {
		originalMessage, originalOK := originalMessages[i].(map[string]any)
		translatedMessage, translatedOK := translatedMessages[i].(map[string]any)
		if !originalOK || !translatedOK || originalMessage["role"] != translatedMessage["role"] {
			return translated
		}
		message := make(map[string]any, len(originalMessage))
		for key, value := range originalMessage {
			message[key] = value
		}
		if content, exists := translatedMessage["content"]; exists {
			message["content"] = content
		}
		merged[i] = message
	}
	return merged
}

// mergeTranslatedResponsesInput 是 Responses 直通模式的视觉翻译合并。
// Responses input 不是 Chat 的 messages 数组：function_call / function_call_output
// 与 message 同级。只替换 message.content，其他原生 item 完整保留，避免把
// Responses 的 item id、状态或扩展字段在“直通 + vision”时意外丢掉。
func mergeTranslatedResponsesInput(original, translated any) any {
	originalItems, originalOK := original.([]any)
	translatedItems, translatedOK := translated.([]any)
	if !originalOK || !translatedOK || len(originalItems) != len(translatedItems) {
		return translated
	}
	merged := make([]any, len(originalItems))
	for i := range originalItems {
		originalItem, originalOK := originalItems[i].(map[string]any)
		translatedItem, translatedOK := translatedItems[i].(map[string]any)
		if !originalOK || !translatedOK {
			return translated
		}
		originalType := originalItem["type"]
		if originalType == nil {
			originalType = "message"
		}
		translatedType := translatedItem["type"]
		if translatedType == nil {
			translatedType = "message"
		}
		if originalType != translatedType {
			return translated
		}
		if originalType != "message" {
			merged[i] = originalItem
			continue
		}
		if originalItem["role"] != translatedItem["role"] {
			return translated
		}
		item := make(map[string]any, len(originalItem))
		for key, value := range originalItem {
			item[key] = value
		}
		item["content"] = translatedItem["content"]
		merged[i] = item
	}
	return merged
}

func (s *server) handleHealth(w http.ResponseWriter, head bool) {
	s.cfgMu.RLock()
	cfg := s.cfg
	listenHost := s.listenHost
	listenPort := s.listenPort
	s.cfgMu.RUnlock()
	if listenHost == "" {
		listenHost = cfg.Host
	}
	if listenPort == 0 {
		listenPort = cfg.Port
	}

	queues := make(map[string]queue.Status)
	for name, p := range cfg.Providers {
		// 被禁用的 provider 没有 queue 槽（Reconcile 已排除），不进 /health 的 queues，
		// 前端靠 config.providers[name].enabled 判定禁用态并渲染灰行。
		if !p.IsEnabled() {
			continue
		}
		queues[name] = s.qm.StatusOf(name, p.MaxConcurrent, p.MaxPerSecond)
	}
	cs, heapAllocMB, sysMB := s.healthStats(time.Now())
	providerHealth := s.providerHealth.Snapshot(cfg)
	providerKeys := s.keyPool.Snapshot(cfg)
	for name, provider := range cfg.Providers {
		if provider != nil && provider.AuthType == "chatgptOAuth" {
			providerHealth[name] = s.chatGPTProviderStatus(name, provider)
		}
	}
	health := map[string]any{
		"status":         "ok",
		"timeout":        cfg.Timeout,
		"listenAddress":  net.JoinHostPort(listenHost, strconv.Itoa(listenPort)),
		"queues":         queues,
		"providerHealth": providerHealth,
		"providerKeys":   providerKeys,
		"cache": map[string]any{
			"total":       cs.Total,
			"contentSize": cs.ContentSize,
		},
		// breakers 为 null 表示熔断未启用，与「全部健康」区分开
		"breakers": s.breakerSnapshot(),
		// stickyMappings 当前有效的 prompt cache 粘性映射数，
		// 用来判断粘性是否真的在生效（长期为 0 说明前缀太短或策略是 failover）
		"stickyMappings": s.stickyMappings(),
		"redaction":      s.redactionHealthInfo(cfg),
		"memory": map[string]any{
			"heapAllocMB": heapAllocMB,
			"sysMB":       sysMB,
		},
	}
	out, err := json.Marshal(health)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "gateway_error", "健康状态序列化失败: "+err.Error())
		return
	}
	w.Header().Set("content-type", "application/json")
	w.Header().Set("content-length", fmt.Sprintf("%d", len(out)))
	w.WriteHeader(http.StatusOK)
	if !head {
		_, _ = w.Write(out)
	}
}

// redactionHealthInfo 返回 /health 中的脱敏运行状态摘要。
func (s *server) redactionHealthInfo(cfg *config.Config) map[string]any {
	enabled := false
	if cfg != nil {
		enabled = cfg.Redaction.Enabled
	}
	vaultEntries := 0
	if s.redaction != nil {
		enabled = s.redaction.Enabled()
		vaultEntries = s.redaction.VaultLen()
	}
	return map[string]any{
		"enabled":      enabled,
		"vaultEntries": vaultEntries,
	}
}

// healthStats 返回 /health 展示的缓存与内存概览。两类数据共用 10 秒 TTL，
// 并在独立锁下完成一次刷新，避免并发 /health 请求同时触发 SQLite 查询和 STW。
func (s *server) healthStats(now time.Time) (cache.Stats, uint64, uint64) {
	s.healthStatsMu.Lock()
	defer s.healthStatsMu.Unlock()

	if !s.healthStatsAt.IsZero() && now.Sub(s.healthStatsAt) < healthStatsCacheTTL {
		return s.healthCache, s.healthHeapMB, s.healthSysMB
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	var cs cache.Stats
	if s.cache != nil {
		cs = s.cache.GetStats()
	}

	s.healthCache = cs
	s.healthHeapMB = m.HeapAlloc / 1024 / 1024
	s.healthSysMB = m.Sys / 1024 / 1024
	s.healthStatsAt = now
	return s.healthCache, s.healthHeapMB, s.healthSysMB
}

// stickyMappings 返回当前有效的 prompt cache 粘性映射数，未装 selector 时返回 0。
func (s *server) stickyMappings() int {
	if s.selector == nil {
		return 0
	}
	return s.selector.StickyMappings()
}

// breakerSnapshot 返回熔断状态快照，未启用或未构造时返回 nil。
func (s *server) breakerSnapshot() map[string]breaker.State {
	if s.breaker == nil {
		return nil
	}
	return s.breaker.Snapshot()
}

// handleBreakerReset 手动闭合熔断器。带 provider 参数时只重置该 provider，否则全部重置。
//
// 不与 POST /api/providers/health 合并：两者判据不同（一个探 /v1/models，
// 一个看真实请求结果），耦合起来行为难解释。
func (s *server) handleBreakerReset(w http.ResponseWriter, r *http.Request) {
	if s.breaker == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "gateway_error", "熔断器未启用")
		return
	}
	provider := r.URL.Query().Get("provider")
	payload := map[string]any{}
	if provider != "" {
		payload["provider"] = provider
		payload["reset"] = s.breaker.Reset(provider)
	} else {
		payload["reset"] = s.breaker.ResetAll()
	}
	payload["breakers"] = s.breaker.Snapshot()
	out, _ := json.Marshal(payload)
	w.Header().Set("content-type", "application/json")
	w.Header().Set("content-length", fmt.Sprintf("%d", len(out)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

func (s *server) handleKeyCooldownReset(w http.ResponseWriter, r *http.Request) {
	providerName := r.URL.Query().Get("provider")
	keyID := r.URL.Query().Get("key")
	if strings.TrimSpace(providerName) == "" || strings.TrimSpace(keyID) == "" {
		writeJSONError(w, http.StatusBadRequest, "gateway_error", "provider 与 key 参数均为必填")
		return
	}
	if s.keyPool == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "gateway_error", "密钥状态池不可用")
		return
	}
	s.cfgMu.RLock()
	cfg := s.cfg
	provider := cfg.Providers[providerName]
	s.cfgMu.RUnlock()
	if provider == nil || !provider.UsesKeyList() {
		writeJSONError(w, http.StatusNotFound, "gateway_error", "未找到列表模式 Provider")
		return
	}
	found := false
	for _, key := range provider.APIKeys {
		if key.ID == keyID {
			found = true
			break
		}
	}
	if !found {
		writeJSONError(w, http.StatusNotFound, "gateway_error", "未找到 Provider 密钥身份")
		return
	}
	payload := map[string]any{
		"provider": providerName,
		"key":      keyID,
		"reset":    s.keyPool.Release(providerName, keyID),
		"keys":     s.keyPool.Snapshot(cfg)[providerName],
	}
	out, _ := json.Marshal(payload)
	w.Header().Set("content-type", "application/json")
	w.Header().Set("content-length", fmt.Sprintf("%d", len(out)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

// handleProviderHealthCheck 触发健康检测。
//
// 带 ?provider= 时只检测该 provider，用于表格里的单行检测按钮：
// provider 一多时整表检测要等最慢的那个，而用户往往只关心刚改过的那一个。
// 响应结构与整表检测保持一致（都返回 providers 映射），前端只需合并同一份数据。
func (s *server) handleProviderHealthCheck(w http.ResponseWriter, r *http.Request) {
	s.cfgMu.RLock()
	cfg := s.cfg
	s.cfgMu.RUnlock()

	if name := r.URL.Query().Get("provider"); name != "" {
		if provider := cfg.Providers[name]; provider != nil && provider.AuthType == "chatgptOAuth" {
			status := s.chatGPTProviderStatus(name, provider)
			writeProviderHealthResponse(w, map[string]providerhealth.Status{name: status})
			return
		}
		status, ok := s.providerHealth.CheckProvider(r.Context(), cfg, s.resolveClient, name)
		if !ok {
			writeJSONError(w, http.StatusNotFound, "gateway_error", fmt.Sprintf("未找到 provider: %s", name))
			return
		}
		writeProviderHealthResponse(w, map[string]providerhealth.Status{name: status})
		return
	}

	statuses := s.providerHealth.CheckAll(r.Context(), cfg, s.resolveClient)
	for name, provider := range cfg.Providers {
		if provider != nil && provider.AuthType == "chatgptOAuth" {
			statuses[name] = s.chatGPTProviderStatus(name, provider)
		}
	}
	writeProviderHealthResponse(w, statuses)
}

func (s *server) chatGPTProviderStatus(name string, provider *config.Provider) providerhealth.Status {
	status := providerhealth.Status{Name: name, Endpoint: provider.BaseURL + "/responses", CheckedAt: time.Now().Format(time.RFC3339)}
	if s.chatgptAuth == nil {
		status.Status = "error"
		status.Message = "ChatGPT OAuth 账户管理器不可用"
		return status
	}
	ids := provider.BoundAccountIDs()
	if len(ids) == 0 {
		// 解绑后的合法状态：Provider 已停用且没有账户引用，不是异常。
		status.Status = "unchecked"
		status.Message = "未绑定 ChatGPT OAuth 账户"
		return status
	}
	if len(ids) == 1 {
		return s.chatGPTSingleAccountStatus(name, provider, ids[0], status)
	}
	return s.chatGPTMultiAccountStatus(name, provider, ids, status)
}

// chatGPTSingleAccountStatus 保持既有单账户健康检测语义（T03/T04）。
func (s *server) chatGPTSingleAccountStatus(name string, provider *config.Provider, accountID string, status providerhealth.Status) providerhealth.Status {
	account, ok := s.chatgptAuth.Account(accountID)
	if !ok {
		status.Status = "error"
		status.Message = "绑定的 ChatGPT OAuth 账户不存在"
		return status
	}
	if account.Status != "ready" {
		status.Status = "error"
		status.Message = "ChatGPT OAuth 账户需要重新授权"
		return status
	}
	if !account.Enabled {
		// 暂停是人工状态，不是故障；网关不会经该账户发起调用，所以没有可报告的健康结论。
		status.Status = "unchecked"
		status.Message = "ChatGPT OAuth 账户已暂停，不接收新请求"
		return status
	}
	// 本地凭据条件只说明能尝试取令牌；健康结论只来自经该 Provider 的真实调用。
	invocation, _ := s.chatgptAuth.ProviderInvocation(accountID, name)
	if failedAt := account.Authorization.LastRefreshFailedAt; failedAt != "" && (invocation.State == "unknown" || failedAt > invocation.ObservedAt) {
		status.Status = "warn"
		status.Message = account.Authorization.LastRefreshError
		status.CheckedAt = failedAt
		return status
	}
	switch invocation.State {
	case "success":
		status.Status = "ok"
		status.Message = "最近一次真实调用成功"
		if invocation.Model != "" {
			status.Message += "（模型 " + invocation.Model + "）"
		}
		status.CheckedAt = invocation.ObservedAt
	case "failure":
		status.Status = chatGPTInvocationHealth(invocation)
		status.HTTPCode = invocation.HTTPStatus
		status.Message = invocation.Message
		if invocation.Model != "" {
			status.Message += "（模型 " + invocation.Model + "）"
		}
		status.CheckedAt = invocation.ObservedAt
	default:
		status.Status = "unverified"
		status.Message = account.Authorization.Message + "；尚未经网关实际调用验证"
	}
	return status
}

// chatGPTMultiAccountStatus 聚合多账户绑定 Provider 的健康状态：有可选账户时按可选账户
// 的最近真实调用结论取最优档（ok > unverified > warn > error），并标明可选账户计数。
func (s *server) chatGPTMultiAccountStatus(name string, provider *config.Provider, ids []string, status providerhealth.Status) providerhealth.Status {
	summary := s.chatgptAuth.InspectAccounts(ids)
	total := len(ids)
	selectable := len(summary.SelectableIDs)
	if selectable == 0 {
		switch {
		case len(summary.CooldownIDs) > 0:
			status.Status = "warn"
			status.Message = fmt.Sprintf("0/%d 个账户可选；全部账户冷却中", total)
			if !summary.SoonestCooldown.IsZero() {
				status.Message += "（最早恢复 " + summary.SoonestCooldown.UTC().Format(time.RFC3339) + "）"
			}
			status.CheckedAt = time.Now().Format(time.RFC3339)
		case len(summary.ReauthIDs) > 0 || len(summary.MissingIDs) > 0:
			status.Status = "error"
			status.Message = fmt.Sprintf("0/%d 个账户可选；绑定账户需要重新授权或不存在", total)
		default:
			status.Status = "unchecked"
			status.Message = "绑定账户均已暂停，不接收新请求"
		}
		return status
	}
	prefix := fmt.Sprintf("%d/%d 个账户可选", selectable, total)
	bestRank := 1 // 0 ok, 1 unverified, 2 warn, 3 error
	bestStatus := "unverified"
	bestMessage := ""
	bestCheckedAt := ""
	bestHTTP := 0
	for _, id := range summary.SelectableIDs {
		account, ok := s.chatgptAuth.Account(id)
		if !ok {
			continue
		}
		invocation, _ := s.chatgptAuth.ProviderInvocation(id, name)
		var candidateStatus, candidateMessage, candidateCheckedAt string
		var candidateHTTP int
		if failedAt := account.Authorization.LastRefreshFailedAt; failedAt != "" && (invocation.State == "unknown" || failedAt > invocation.ObservedAt) {
			candidateStatus, candidateMessage, candidateCheckedAt = "warn", account.Authorization.LastRefreshError, failedAt
		} else {
			switch invocation.State {
			case "success":
				candidateStatus = "ok"
				candidateMessage = "最近一次真实调用成功"
				if invocation.Model != "" {
					candidateMessage += "（模型 " + invocation.Model + "）"
				}
				candidateCheckedAt = invocation.ObservedAt
			case "failure":
				candidateStatus = chatGPTInvocationHealth(invocation)
				candidateHTTP = invocation.HTTPStatus
				candidateMessage = invocation.Message
				if invocation.Model != "" {
					candidateMessage += "（模型 " + invocation.Model + "）"
				}
				candidateCheckedAt = invocation.ObservedAt
			default:
				candidateStatus = "unverified"
				candidateMessage = account.Authorization.Message + "；尚未经网关实际调用验证"
			}
		}
		rank := 1
		switch candidateStatus {
		case "ok":
			rank = 0
		case "warn":
			rank = 2
		case "error":
			rank = 3
		}
		if bestMessage == "" || rank < bestRank {
			bestRank = rank
			bestStatus = candidateStatus
			bestMessage = candidateMessage
			bestCheckedAt = candidateCheckedAt
			bestHTTP = candidateHTTP
		}
		if bestRank == 0 {
			break
		}
	}
	status.Status = bestStatus
	status.HTTPCode = bestHTTP
	status.Message = prefix + "；" + bestMessage
	if bestCheckedAt != "" {
		status.CheckedAt = bestCheckedAt
	}
	return status
}

// chatGPTInvocationHealth 把真实调用失败映射到 Provider 健康档位，口径与 providerhealth.checkOne 一致：
// 鉴权拒绝、上游 5xx 和没有响应计异常，限流、其他 4xx 和网关转换失败计「可达」。
func chatGPTInvocationHealth(invocation chatgptauth.InvocationView) string {
	switch {
	case invocation.Reason == "conversion_error":
		return "warn"
	case invocation.Reason == "stream_interrupted":
		return "error"
	case invocation.HTTPStatus == http.StatusUnauthorized || invocation.HTTPStatus == http.StatusForbidden:
		return "error"
	case invocation.HTTPStatus == 0 || invocation.HTTPStatus >= 500:
		return "error"
	default:
		return "warn"
	}
}

// chatGPTInvocationResult 把一次已发出的上游尝试归纳成账户调用结果。
// 客户端主动取消不说明上游好坏，返回 false 表示不记录。
func chatGPTInvocationResult(upstreamStatus int, forwardErr error) (chatgptauth.InvocationResult, bool) {
	if errors.Is(forwardErr, context.Canceled) {
		return chatgptauth.InvocationResult{}, false
	}
	status := upstreamStatus
	var streamErr *proxy.UpstreamStreamError
	if errors.As(forwardErr, &streamErr) {
		status = streamErr.Status
	}
	if status == 0 && forwardErr == nil {
		return chatgptauth.InvocationResult{}, false
	}
	if forwardErr == nil && status >= 200 && status < 300 {
		return chatgptauth.InvocationResult{Success: true, HTTPStatus: status}, true
	}
	if streamErr == nil && status >= 200 && status < 300 && !errors.Is(forwardErr, proxy.ErrConversion) {
		// 上游已返回成功响应头，之后流中断、活跃超时或读取失败：不是参数问题。
		return chatgptauth.InvocationResult{HTTPStatus: status, Reason: "stream_interrupted"}, true
	}
	return chatgptauth.InvocationResult{HTTPStatus: status, Reason: attemptFailureReason(upstreamStatus, forwardErr)}, true
}

func writeProviderHealthResponse(w http.ResponseWriter, statuses map[string]providerhealth.Status) {
	out, _ := json.Marshal(map[string]any{"providers": statuses})
	w.Header().Set("content-type", "application/json")
	w.Header().Set("content-length", fmt.Sprintf("%d", len(out)))
	w.WriteHeader(http.StatusOK)
	w.Write(out)
}

// handleProviderModels 使用已保存的提供商查询真实目录，OAuth 与 API Key 认证分别处理。
func (s *server) handleProviderModels(w http.ResponseWriter, r *http.Request) {
	setProviderQueryHeaders(w)
	name := r.URL.Query().Get("provider")
	if name == "" {
		writeJSONError(w, http.StatusBadRequest, "gateway_error", "缺少 provider 参数")
		return
	}
	inheritHeaders := false
	if values, present := r.URL.Query()["inheritProviderHeaders"]; present {
		if len(values) != 1 || (values[0] != "true" && values[0] != "false") {
			writeJSONError(w, http.StatusBadRequest, "invalid_provider_inheritance", "inheritProviderHeaders 必须为 true 或 false")
			return
		}
		inheritHeaders = values[0] == "true"
	}
	provider, err := s.providerModelsSnapshot(name, r.URL.Query().Get("format"), inheritHeaders)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_provider_format", err.Error())
		return
	}
	if provider == nil {
		writeJSONError(w, http.StatusNotFound, "gateway_error", "未找到指定提供商")
		return
	}
	s.writeProviderModels(w, r, name, provider, false)
}

func (s *server) handleChatGPTAuthAPI(w http.ResponseWriter, r *http.Request, path string) {
	if strings.HasSuffix(path, "/diagnose") || strings.HasSuffix(path, "/diagnose/batch") || strings.HasSuffix(path, "/models") || strings.HasSuffix(path, "/models/refresh") {
		setProviderQueryHeaders(w)
	}
	if path == "/api/chatgpt/accounts/backup/export" || path == "/api/chatgpt/accounts/backup/preview" || path == "/api/chatgpt/accounts/backup/apply" {
		// 备份端点的所有响应（含下面的跨站 403 与管理器不可用 503）都不缓存。
		setChatGPTBackupHeaders(w)
	}
	if isCrossSiteRequest(r) {
		writeForbiddenOrigin(w)
		return
	}
	if s.chatgptAuth == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "oauth_unavailable", "ChatGPT OAuth 账户管理器不可用")
		return
	}
	switch path {
	case "/api/chatgpt/accounts/import/preview":
		s.handleChatGPTImportPlan(w, r, false)
	case "/api/chatgpt/accounts/import/apply":
		s.handleChatGPTImportPlan(w, r, true)
	case "/api/chatgpt/accounts/backup/export":
		s.handleChatGPTBackupExport(w, r)
	case "/api/chatgpt/accounts/backup/preview":
		s.handleChatGPTBackupRestore(w, r, false)
	case "/api/chatgpt/accounts/backup/apply":
		s.handleChatGPTBackupRestore(w, r, true)
	case "/api/chatgpt/accounts/import":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		mediaType := requestMediaType(r)
		if mediaType != "application/json" && mediaType != "application/zip" {
			writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "导入文件须使用 application/json 或 application/zip")
			return
		}
		body, err := readBodyLimited(r, 16<<20)
		if err != nil {
			if errors.Is(err, errRequestBodyTooLarge) {
				writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "导入文件超过 16 MiB 限制")
				return
			}
			writeJSONError(w, http.StatusBadRequest, "invalid_import", "读取导入文件失败")
			return
		}
		result, err := s.chatgptAuth.Import(body, mediaType == "application/zip")
		if errors.Is(err, chatgptauth.ErrImportTooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "导入账户数量或 ZIP 解压大小超过限制")
			return
		}
		if errors.Is(err, chatgptauth.ErrInvalidImport) {
			writeJSONError(w, http.StatusBadRequest, "invalid_import", err.Error())
			return
		}
		if errors.Is(err, chatgptauth.ErrAccountImportPersist) {
			writeJSONError(w, http.StatusInternalServerError, "account_import_failed", "保存导入账户失败，未保留本批次变更")
			return
		}
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "account_import_failed", "导入 ChatGPT 账户失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": result})
	case "/api/chatgpt/accounts/export":
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		if requestMediaType(r) != "application/json" {
			writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "导出请求须使用 application/json")
			return
		}
		body, err := readBodyLimited(r, 16<<10)
		if err != nil {
			if errors.Is(err, errRequestBodyTooLarge) {
				writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "导出请求超过大小限制")
				return
			}
			writeJSONError(w, http.StatusBadRequest, "invalid_export", "读取导出请求失败")
			return
		}
		var input struct {
			Format     string   `json:"format"`
			AccountIDs []string `json:"accountIds"`
		}
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&input); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_export", "导出请求 JSON 无效")
			return
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			writeJSONError(w, http.StatusBadRequest, "invalid_export", "导出请求只能包含一个 JSON 对象")
			return
		}
		file, err := s.chatgptAuth.Export(input.Format, input.AccountIDs)
		if errors.Is(err, chatgptauth.ErrInvalidExport) {
			writeJSONError(w, http.StatusBadRequest, "invalid_export", err.Error())
			return
		}
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "account_export_failed", "生成 ChatGPT 账户导出文件失败")
			return
		}
		w.Header().Set("Content-Type", file.ContentType)
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": file.Name}))
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Length", strconv.Itoa(len(file.Data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(file.Data)
	case "/api/chatgpt/accounts":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		s.cfgMu.RLock()
		cfg := s.cfg
		refs := chatGPTAccountReferences(cfg)
		s.cfgMu.RUnlock()
		accounts, version := s.chatgptAuth.ListWithVersion(refs)
		// 账户控制版本作为 ETag，供导入应用等写入接口做精确 If-Match。
		w.Header().Set("ETag", strconv.Quote(version))
		writeJSON(w, http.StatusOK, map[string]any{"data": accounts})
	case "/api/chatgpt/accounts/events":
		s.handleChatGPTAccountEvents(w, r)
	case "/api/chatgpt/background":
		s.handleChatGPTBackground(w, r)
	case "/api/chatgpt/accounts/batch/preview":
		s.handleChatGPTAccountBatch(w, r, false)
	case "/api/chatgpt/accounts/batch/apply":
		s.handleChatGPTAccountBatch(w, r, true)
	case "/api/chatgpt/accounts/diagnose/batch":
		s.handleChatGPTDiagnoseBatch(w, r)
	case "/api/chatgpt/accounts/usage/batch-refresh":
		s.handleChatGPTUsageBatchRefresh(w, r)
	case "/api/chatgpt/accounts/usage/refresh":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		s.cfgMu.RLock()
		cfg := s.cfg
		refs := chatGPTAccountReferences(cfg)
		s.cfgMu.RUnlock()
		force := strings.EqualFold(r.URL.Query().Get("force"), "true")
		accounts := s.chatgptAuth.RefreshUsage(r.Context(), refs, force)
		writeJSON(w, http.StatusOK, map[string]any{"data": accounts})
	case "/api/chatgpt/oauth/callback":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		body, err := readBodyLimited(r, 16<<10)
		if err != nil {
			if errors.Is(err, errRequestBodyTooLarge) {
				writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "OAuth 回调链接超过大小限制")
				return
			}
			writeJSONError(w, http.StatusBadRequest, "gateway_error", "读取 OAuth 回调链接失败")
			return
		}
		if requestMediaType(r) != "application/json" {
			writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "OAuth 回调链接请求须使用 application/json")
			return
		}
		var input struct {
			CallbackURL string `json:"callbackUrl"`
		}
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&input); err != nil {
			writeJSONError(w, http.StatusBadRequest, "gateway_error", "OAuth 回调链接 JSON 无效: "+err.Error())
			return
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			writeJSONError(w, http.StatusBadRequest, "gateway_error", "OAuth 回调链接请求只能包含一个 JSON 对象")
			return
		}
		status, err := s.chatgptAuth.CompleteLoginFromCallback(r.Context(), input.CallbackURL)
		if errors.Is(err, chatgptauth.ErrInvalidOAuthCallback) {
			writeJSONError(w, http.StatusBadRequest, "invalid_oauth_callback", err.Error())
			return
		}
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "oauth_callback_failed", "处理 OAuth 回调链接失败")
			return
		}
		writeJSON(w, http.StatusOK, status)
	case "/api/chatgpt/oauth/start":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		started, err := s.chatgptAuth.StartLogin()
		if err != nil {
			writeJSONError(w, http.StatusServiceUnavailable, "oauth_unavailable", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, started)
	case "/api/chatgpt/oauth/status":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		status, ok := s.chatgptAuth.Status(r.URL.Query().Get("sessionId"))
		if !ok {
			writeJSONError(w, http.StatusNotFound, "oauth_session_not_found", "授权会话不存在或已过期")
			return
		}
		writeJSON(w, http.StatusOK, status)
	default:
		if strings.HasPrefix(path, "/api/chatgpt/accounts/") {
			relativePath := strings.TrimPrefix(path, "/api/chatgpt/accounts/")
			if strings.HasSuffix(relativePath, "/models/refresh") {
				s.handleChatGPTAccountModels(w, r, strings.TrimSuffix(relativePath, "/models/refresh"), true)
				return
			}
			if strings.HasSuffix(relativePath, "/models") {
				s.handleChatGPTAccountModels(w, r, strings.TrimSuffix(relativePath, "/models"), false)
				return
			}
			if strings.HasSuffix(relativePath, "/usage/refresh") {
				accountID := strings.TrimSuffix(relativePath, "/usage/refresh")
				s.handleRefreshChatGPTAccountUsage(w, r, accountID)
				return
			}
			if strings.HasSuffix(relativePath, "/diagnose") {
				s.handleChatGPTAccountDiagnose(w, r, strings.TrimSuffix(relativePath, "/diagnose"))
				return
			}
			if strings.HasSuffix(relativePath, "/state") {
				s.handleChatGPTAccountState(w, r, strings.TrimSuffix(relativePath, "/state"))
				return
			}
			if strings.HasSuffix(relativePath, "/metrics") {
				s.handleChatGPTAccountMetrics(w, r, strings.TrimSuffix(relativePath, "/metrics"))
				return
			}
			if strings.HasSuffix(relativePath, "/cooldown") {
				s.handleChatGPTAccountCooldown(w, r, strings.TrimSuffix(relativePath, "/cooldown"))
				return
			}
			if parts := strings.Split(relativePath, "/bindings/"); len(parts) == 2 {
				switch r.Method {
				case http.MethodDelete:
					s.handleUnbindChatGPTAccountProvider(w, parts[0], parts[1])
				case http.MethodPut:
					s.handleBindChatGPTAccountProvider(w, r, parts[0], parts[1])
				default:
					writeMethodNotAllowed(w, http.MethodDelete, http.MethodPut)
				}
				return
			}
			switch r.Method {
			case http.MethodPatch:
				s.handleUpdateChatGPTAccountMetadata(w, r, relativePath)
			case http.MethodDelete:
				s.handleDeleteChatGPTAccount(w, r, relativePath)
			default:
				writeMethodNotAllowed(w, http.MethodPatch, http.MethodDelete)
			}
			return
		}
		writeJSONError(w, http.StatusNotFound, "gateway_error", "未知的 ChatGPT OAuth API 端点")
	}
}

// handleUnbindChatGPTAccountProvider 清除 Provider 对 ChatGPT OAuth 账户的引用并停用它。
// 保留 OAuth 认证方式，用户之后可以把该 Provider 绑定到其他账户。
func (s *server) handleUnbindChatGPTAccountProvider(w http.ResponseWriter, escapedID, escapedProviderName string) {
	id, err := url.PathUnescape(escapedID)
	if err != nil || id == "" || strings.Contains(id, "/") {
		writeJSONError(w, http.StatusBadRequest, "invalid_account_id", "账户 ID 无效")
		return
	}
	providerName, err := url.PathUnescape(escapedProviderName)
	if err != nil || providerName == "" || strings.Contains(providerName, "/") {
		writeJSONError(w, http.StatusBadRequest, "invalid_provider_name", "Provider 名称无效")
		return
	}

	s.configOpMu.Lock()
	defer s.configOpMu.Unlock()

	if _, ok := s.chatgptAuth.Account(id); !ok {
		writeJSONError(w, http.StatusNotFound, "account_not_found", "ChatGPT OAuth 账户不存在")
		return
	}

	s.cfgMu.RLock()
	oldCfg := s.cfg
	s.cfgMu.RUnlock()
	if oldCfg == nil {
		writeJSONError(w, http.StatusInternalServerError, "config_update_failed", "当前配置不可用")
		return
	}
	provider, ok := oldCfg.Providers[providerName]
	if !ok || provider == nil {
		writeJSONError(w, http.StatusNotFound, "provider_not_found", "Provider 不存在")
		return
	}
	if provider.AuthType != "chatgptOAuth" || !provider.HasBoundAccount(id) {
		writeJSONError(w, http.StatusConflict, "binding_not_found", "该 Provider 当前未绑定此 ChatGPT 账户，配置未变更")
		return
	}
	remaining := make([]string, 0, len(provider.BoundAccountIDs()))
	for _, bound := range provider.BoundAccountIDs() {
		if bound != id {
			remaining = append(remaining, bound)
		}
	}

	newCfg := *oldCfg
	newCfg.Providers = make(map[string]*config.Provider, len(oldCfg.Providers))
	for name, current := range oldCfg.Providers {
		if name != providerName {
			newCfg.Providers[name] = current
			continue
		}
		providerCopy := *current
		switch len(remaining) {
		case 0:
			providerCopy.AccountID = ""
			providerCopy.AccountIDs = nil
			disabled := false
			providerCopy.Enabled = &disabled
		case 1:
			providerCopy.AccountID = remaining[0]
			providerCopy.AccountIDs = nil
		default:
			providerCopy.AccountID = ""
			providerCopy.AccountIDs = remaining
		}
		newCfg.Providers[name] = &providerCopy
	}

	revision, err := s.issueConfigRevision()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "config_update_failed", "生成配置 revision 失败")
		return
	}
	newCfg.Path = oldCfg.Path
	if err := config.Save(&newCfg); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "config_update_failed", "解除绑定时保存配置失败: "+err.Error())
		return
	}
	s.applyRuntimeConfig(&newCfg, revision)

	w.Header().Set("ETag", strconv.Quote(revision))
	enabled := len(remaining) > 0 && provider.IsEnabled()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":            "unbound",
		"provider":          providerName,
		"enabled":           enabled,
		"remainingAccounts": len(remaining),
	})
}

// handleBindChatGPTAccountProvider 将已有的 OAuth Provider 绑定到目标账户。
// Provider 可以尚未绑定或绑定在其他账户上；若原先已禁用，绑定成功后自动启用。
func (s *server) handleBindChatGPTAccountProvider(w http.ResponseWriter, r *http.Request, escapedID, escapedProviderName string) {
	id, err := url.PathUnescape(escapedID)
	if err != nil || id == "" || strings.Contains(id, "/") {
		writeJSONError(w, http.StatusBadRequest, "invalid_account_id", "账户 ID 无效")
		return
	}
	providerName, err := url.PathUnescape(escapedProviderName)
	if err != nil || providerName == "" || strings.Contains(providerName, "/") {
		writeJSONError(w, http.StatusBadRequest, "invalid_provider_name", "Provider 名称无效")
		return
	}

	s.configOpMu.Lock()
	defer s.configOpMu.Unlock()

	account, ok := s.chatgptAuth.Account(id)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "account_not_found", "ChatGPT OAuth 账户不存在")
		return
	}
	if account.Status != "ready" {
		writeJSONError(w, http.StatusConflict, "account_not_ready", "目标 ChatGPT OAuth 账户需要重新授权")
		return
	}

	s.cfgMu.RLock()
	oldCfg := s.cfg
	s.cfgMu.RUnlock()
	if oldCfg == nil {
		writeJSONError(w, http.StatusInternalServerError, "config_update_failed", "当前配置不可用")
		return
	}
	provider, ok := oldCfg.Providers[providerName]
	if !ok || provider == nil {
		writeJSONError(w, http.StatusNotFound, "provider_not_found", "Provider 不存在")
		return
	}
	if provider.AuthType != "chatgptOAuth" {
		writeJSONError(w, http.StatusConflict, "provider_not_oauth", "目标 Provider 不是 ChatGPT OAuth Provider")
		return
	}
	if provider.HasBoundAccount(id) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "bound", "provider": providerName, "accountId": id, "mode": "unchanged"})
		return
	}
	appendMode := (r != nil && r.URL.Query().Get("mode") == "append") || len(provider.BoundAccountIDs()) >= 2 || provider.UsesAccountList()
	mode := "replaced"
	nextIDs := []string{id}
	if appendMode {
		nextIDs = append(append([]string(nil), provider.BoundAccountIDs()...), id)
		if len(nextIDs) > 100 {
			writeJSONError(w, http.StatusBadRequest, "config_validation_error", "Provider 绑定账户数量超过上限 100")
			return
		}
		mode = "appended"
	}

	newCfg := *oldCfg
	newCfg.Providers = make(map[string]*config.Provider, len(oldCfg.Providers))
	for name, current := range oldCfg.Providers {
		if name != providerName {
			newCfg.Providers[name] = current
			continue
		}
		providerCopy := *current
		if len(nextIDs) == 1 {
			providerCopy.AccountID = nextIDs[0]
			providerCopy.AccountIDs = nil
		} else {
			providerCopy.AccountID = ""
			providerCopy.AccountIDs = nextIDs
		}
		// Enabled=nil 表示默认启用；绑定成功后恢复该默认值，避免保留旧的禁用状态。
		if !providerCopy.IsEnabled() {
			providerCopy.Enabled = nil
		}
		newCfg.Providers[name] = &providerCopy
	}

	revision, err := s.issueConfigRevision()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "config_update_failed", "生成配置 revision 失败")
		return
	}
	newCfg.Path = oldCfg.Path
	if err := config.Save(&newCfg); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "config_update_failed", "更换绑定时保存配置失败: "+err.Error())
		return
	}
	s.applyRuntimeConfig(&newCfg, revision)

	w.Header().Set("ETag", strconv.Quote(revision))
	payload := map[string]any{"status": "bound", "provider": providerName, "accountId": id, "mode": mode}
	if mode == "appended" {
		payload["accountIds"] = nextIDs
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *server) handleUpdateChatGPTAccountMetadata(w http.ResponseWriter, r *http.Request, escapedID string) {
	if requestMediaType(r) != "application/json" {
		writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "账户标签和备注须使用 application/json")
		return
	}
	body, err := readBodyLimited(r, 16<<10)
	if err != nil {
		if errors.Is(err, errRequestBodyTooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "账户标签和备注请求超过 16 KiB 限制")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "invalid_account_metadata", "读取账户标签和备注失败")
		return
	}
	var patch chatgptauth.AccountMetadataPatch
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&patch); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_account_metadata", "账户标签和备注 JSON 无效")
		return
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "invalid_account_metadata", "账户标签和备注请求只能包含一个 JSON 对象")
		return
	}

	id, err := url.PathUnescape(escapedID)
	if err != nil || id == "" || strings.Contains(id, "/") {
		writeJSONError(w, http.StatusBadRequest, "invalid_account_metadata", "账户 ID 无效")
		return
	}
	view, version, err := s.chatgptAuth.UpdateMetadataVersioned(id, patch)
	if errors.Is(err, chatgptauth.ErrInvalidAccountMetadata) {
		writeJSONError(w, http.StatusBadRequest, "invalid_account_metadata", err.Error())
		return
	}
	if errors.Is(err, chatgptauth.ErrAccountNotFound) {
		writeJSONError(w, http.StatusNotFound, "account_not_found", "ChatGPT OAuth 账户不存在")
		return
	}
	if errors.Is(err, chatgptauth.ErrAccountMetadataPersist) {
		writeJSONError(w, http.StatusInternalServerError, "account_metadata_update_failed", "保存账户标签和备注失败，未保留本次变更")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "account_metadata_update_failed", "更新 ChatGPT 账户信息失败")
		return
	}

	s.cfgMu.RLock()
	view.Providers = append([]string(nil), chatGPTAccountReferences(s.cfg)[id]...)
	s.cfgMu.RUnlock()
	// 返回写入后的账户控制版本，前端据此更新后续暂停、批量操作的 If-Match。
	w.Header().Set("ETag", strconv.Quote(version))
	writeJSON(w, http.StatusOK, map[string]any{"data": view})
}

func (s *server) handleRefreshChatGPTAccountUsage(w http.ResponseWriter, r *http.Request, escapedID string) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w, http.MethodPost)
		return
	}
	id, err := url.PathUnescape(escapedID)
	if err != nil || id == "" || strings.Contains(id, "/") {
		writeJSONError(w, http.StatusBadRequest, "invalid_account_id", "账户 ID 无效")
		return
	}
	account, err := s.chatgptAuth.RefreshAccountUsage(r.Context(), id, !strings.EqualFold(r.URL.Query().Get("force"), "false"))
	if errors.Is(err, chatgptauth.ErrAccountNotFound) {
		writeJSONError(w, http.StatusNotFound, "account_not_found", err.Error())
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "usage_refresh_failed", "刷新 ChatGPT 用量失败")
		return
	}
	s.cfgMu.RLock()
	account.Providers = append([]string(nil), chatGPTAccountReferences(s.cfg)[id]...)
	s.cfgMu.RUnlock()
	writeJSON(w, http.StatusOK, map[string]any{"data": account})
}

func (s *server) handleDeleteChatGPTAccount(w http.ResponseWriter, r *http.Request, escapedID string) {
	id, err := url.PathUnescape(escapedID)
	if err != nil || id == "" || strings.Contains(id, "/") {
		writeJSONError(w, http.StatusBadRequest, "invalid_account_id", "账户 ID 无效")
		return
	}
	s.configOpMu.Lock()
	defer s.configOpMu.Unlock()
	s.cfgMu.RLock()
	refs := chatGPTAccountReferences(s.cfg)[id]
	s.cfgMu.RUnlock()
	if len(refs) > 0 {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{
				"type":      "account_in_use",
				"message":   "该账户仍被 Provider 使用，请先解除绑定",
				"providers": refs,
			},
		})
		return
	}
	if err := s.chatgptAuth.Delete(id); err != nil {
		if errors.Is(err, chatgptauth.ErrAccountNotFound) {
			writeJSONError(w, http.StatusNotFound, "account_not_found", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "gateway_error", "删除账户失败: "+err.Error())
		return
	}
	s.reconcileAccountCatalogs()
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// chatGPTReferenceError 是普通配置保存时 OAuth 账户引用校验失败的 HTTP 结果。
type chatGPTReferenceError struct {
	status  int
	errType string
	message string
}

// validateChatGPTAccountReference 让普通配置保存与 config.validateProvider 采用同一空引用语义：
// 停用且 accountId 为空的 OAuth Provider 合法（解绑后的状态），启用的 Provider 必须绑定现有账户；
// 非空 accountId 即使 Provider 已停用也必须指向现有账户，避免错拼的 ID 被静默保存。
func (s *server) validateChatGPTAccountReference(name string, p *config.Provider) *chatGPTReferenceError {
	if p == nil || p.AuthType != "chatgptOAuth" {
		return nil
	}
	ids := p.BoundAccountIDs()
	if len(ids) == 0 {
		if !p.IsEnabled() {
			return nil
		}
		return &chatGPTReferenceError{
			status:  http.StatusBadRequest,
			errType: "config_validation_error",
			message: fmt.Sprintf("providers.%s 使用 ChatGPT OAuth 时须配置 accountId 或 accountIds，除非 Provider 已禁用", name),
		}
	}
	if s.chatgptAuth == nil {
		return &chatGPTReferenceError{status: http.StatusServiceUnavailable, errType: "oauth_unavailable", message: "ChatGPT OAuth 账户管理器不可用"}
	}
	for _, id := range ids {
		if _, ok := s.chatgptAuth.Account(id); !ok {
			field := "accountId"
			if p.UsesAccountList() {
				field = "accountIds"
			}
			return &chatGPTReferenceError{
				status:  http.StatusBadRequest,
				errType: "config_validation_error",
				message: fmt.Sprintf("providers.%s.%s 引用了不存在的 ChatGPT OAuth 账户", name, field),
			}
		}
	}
	return nil
}

func chatGPTAccountReferences(cfg *config.Config) map[string][]string {
	refs := make(map[string][]string)
	if cfg == nil {
		return refs
	}
	for name, provider := range cfg.Providers {
		if provider == nil || provider.AuthType != "chatgptOAuth" {
			continue
		}
		for _, id := range provider.BoundAccountIDs() {
			if id == "" {
				continue
			}
			refs[id] = append(refs[id], name)
		}
	}
	for id, names := range refs {
		sort.Strings(names)
		refs[id] = dedupeSorted(names)
	}
	return refs
}

func dedupeSorted(items []string) []string {
	if len(items) <= 1 {
		return items
	}
	out := items[:1]
	for _, item := range items[1:] {
		if item != out[len(out)-1] {
			out = append(out, item)
		}
	}
	return out
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

type providerProbeRequest struct {
	Name      string             `json:"name"`
	BaseURL   string             `json:"baseUrl"`
	Format    string             `json:"format"`
	APIKey    string             `json:"apiKey"`
	APIKeys   []providerProbeKey `json:"apiKeys"`
	TestKeyID string             `json:"testKeyId"`
	UserAgent string             `json:"userAgent"`
	Proxy     string             `json:"proxy"`
}

type providerProbeKey struct {
	ID      string `json:"id"`
	Value   string `json:"value"`
	Enabled *bool  `json:"enabled,omitempty"`
}

// handleProviderProbe 用临时 provider 配置探测 /v1/models。其结果仅属于当前弹窗，
// 因而不能复用会写 Checker.statuses 的 CheckProvider。
func (s *server) handleProviderProbe(w http.ResponseWriter, r *http.Request) {
	body, err := readBodyLimited(r, maxConfigBodyBytes)
	if err != nil {
		if errors.Is(err, errRequestBodyTooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", err.Error())
			return
		}
		writeJSONError(w, http.StatusBadRequest, "gateway_error", "读取请求体失败: "+err.Error())
		return
	}
	var input providerProbeRequest
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSONError(w, http.StatusBadRequest, "config_validation_error", "请求体 JSON 解析失败: "+err.Error())
		return
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "config_validation_error", "请求体 JSON 只能包含一个对象")
		return
	}
	p := &config.Provider{
		Name:      input.Name,
		BaseURL:   input.BaseURL,
		Format:    input.Format,
		APIKey:    input.APIKey,
		UserAgent: input.UserAgent,
		Proxy:     input.Proxy,
	}
	for _, key := range input.APIKeys {
		p.APIKeys = append(p.APIKeys, config.ProviderKey{ID: key.ID, Value: key.Value, Enabled: key.Enabled})
	}
	if input.TestKeyID != "" && len(p.APIKeys) == 0 {
		writeJSONError(w, http.StatusBadRequest, "config_validation_error", "testKeyId 只能与 apiKeys 一起出现")
		return
	}
	selectedKey := -1
	if input.TestKeyID != "" {
		for index, key := range p.APIKeys {
			if key.ID == input.TestKeyID {
				selectedKey = index
				break
			}
		}
		if selectedKey < 0 {
			writeJSONError(w, http.StatusBadRequest, "config_validation_error", "testKeyId 未命中 apiKeys 中的密钥身份")
			return
		}
	}

	// sentinel 仅可引用同名已落盘 provider 的秘密；不要求 URL 或格式未改变，
	// 这与 PUT /api/config 的宽松回填语义一致。
	s.cfgMu.RLock()
	var stored *config.Provider
	exists := false
	if s.cfg != nil {
		stored, exists = s.cfg.Providers[p.Name]
	}
	s.cfgMu.RUnlock()
	if p.APIKey == config.APIKeyKeepSentinel {
		if !exists || stored == nil || stored.APIKey == "" {
			writeJSONError(w, http.StatusBadRequest, "config_validation_error", "无法保留已有 apiKey：磁盘上没有已存密钥")
			return
		}
		p.APIKey = stored.APIKey
	}
	if p.UsesKeyList() {
		sentinelCount := 0
		for _, key := range p.APIKeys {
			if key.Value == config.APIKeyKeepSentinel {
				sentinelCount++
			}
		}
		if exists && stored != nil && stored.UsesKeyList() {
			oldValues := make(map[string]string, len(stored.APIKeys))
			for _, key := range stored.APIKeys {
				oldValues[key.ID] = key.Value
			}
			for index := range p.APIKeys {
				if p.APIKeys[index].Value != config.APIKeyKeepSentinel {
					continue
				}
				value, ok := oldValues[p.APIKeys[index].ID]
				if !ok || value == "" {
					writeJSONError(w, http.StatusBadRequest, "config_validation_error", fmt.Sprintf("apiKeys[%s] 无法保留已有密钥：磁盘上没有该身份的已存密钥", p.APIKeys[index].ID))
					return
				}
				p.APIKeys[index].Value = value
			}
		} else if sentinelCount > 0 {
			if sentinelCount > 1 {
				writeJSONError(w, http.StatusBadRequest, "config_validation_error", "apiKeys 不能从单值 apiKey 同时回填多个密钥")
				return
			}
			if !exists || stored == nil || stored.APIKey == "" {
				for _, key := range p.APIKeys {
					if key.Value == config.APIKeyKeepSentinel {
						writeJSONError(w, http.StatusBadRequest, "config_validation_error", fmt.Sprintf("apiKeys[%s] 无法保留已有密钥：磁盘上没有该身份的已存密钥", key.ID))
						return
					}
				}
			}
			for index := range p.APIKeys {
				if p.APIKeys[index].Value == config.APIKeyKeepSentinel {
					p.APIKeys[index].Value = stored.APIKey
					break
				}
			}
		}
	}
	if proxyPasswordIsSentinel(p.Proxy) {
		password, ok := proxyPassword(stored, exists)
		if !ok {
			writeJSONError(w, http.StatusBadRequest, "config_validation_error", "无法保留已有代理密码：磁盘上没有已存密码")
			return
		}
		p.Proxy = replaceProxyPassword(p.Proxy, password)
	}
	if err := config.ValidateProbeProvider(p.Name, p); err != nil {
		writeJSONError(w, http.StatusBadRequest, "config_validation_error", err.Error())
		return
	}
	if p.UsesKeyList() {
		if err := config.ValidateProviderKeyValues(p.Name, p); err != nil {
			writeJSONError(w, http.StatusBadRequest, "config_validation_error", err.Error())
			return
		}
	}
	probeProvider := p
	if selectedKey >= 0 {
		selected := p.APIKeys[selectedKey]
		enabled := true
		selected.Enabled = &enabled
		probeCopy := *p
		probeCopy.APIKeys = []config.ProviderKey{selected}
		probeProvider = &probeCopy
	}
	status, ok := s.providerHealth.ProbeAdHoc(r.Context(), probeProvider, s.resolveClient)
	if !ok {
		writeJSONError(w, http.StatusServiceUnavailable, "gateway_error", "健康检测繁忙，请稍后重试")
		return
	}
	status.Message = redactProbeMessage(status.Message, p)
	out, _ := json.Marshal(map[string]providerhealth.Status{"status": status})
	w.Header().Set("content-type", "application/json")
	w.Header().Set("content-length", fmt.Sprintf("%d", len(out)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

func redactProbeMessage(message string, p *config.Provider) string {
	if p == nil {
		return message
	}
	if p.Proxy != "" {
		message = strings.ReplaceAll(message, p.Proxy, config.RedactProxyPassword(p.Proxy))
		// Transport 的错误文本可能使用 URL 规范化后的转义串（例如密码含空格），
		// 不能只替换配置原文，否则认证代理密码仍可能从错误消息漏回管理页面。
		if parsed, err := url.Parse(p.Proxy); err == nil {
			message = strings.ReplaceAll(message, parsed.String(), config.RedactProxyPassword(parsed.String()))
		}
	}
	if p.APIKey != "" {
		message = strings.ReplaceAll(message, p.APIKey, config.APIKeyKeepSentinel)
	}
	keyValues := make([]string, 0, len(p.APIKeys))
	for _, key := range p.APIKeys {
		if key.Value != "" {
			keyValues = append(keyValues, key.Value)
		}
	}
	sort.Slice(keyValues, func(i, j int) bool { return len(keyValues[i]) > len(keyValues[j]) })
	for _, value := range keyValues {
		message = strings.ReplaceAll(message, value, config.APIKeyKeepSentinel)
	}
	return message
}

type noSelectableProviderKeyError struct {
	provider string
}

func (e *noSelectableProviderKeyError) Error() string {
	return fmt.Sprintf("provider %s 没有可选择的 Provider 密钥", e.provider)
}

// fetchUpstreamModels 按配置顺序查询模型；列表模式共用一次 10 秒预算且不更新冷却。
func fetchUpstreamModels(parent context.Context, p *config.Provider, client *http.Client, pools ...*keypool.Pool) ([]string, error) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()

	if p.UsesKeyList() {
		var pool *keypool.Pool
		if len(pools) > 0 {
			pool = pools[0]
		}
		providerName := p.Name
		if providerName == "" {
			providerName = "provider"
		}
		if pool == nil {
			return nil, &noSelectableProviderKeyError{provider: providerName}
		}
		excluded := make(map[string]struct{}, len(p.APIKeys))
		var lastErr error
		for {
			ticket, _ := pool.Select(providerName, p, excluded)
			if ticket == nil {
				if lastErr != nil {
					return nil, lastErr
				}
				return nil, &noSelectableProviderKeyError{provider: providerName}
			}
			attemptProvider := *p
			attemptProvider.APIKey = ticket.Key.Value
			attemptProvider.APIKeys = nil
			models, status, err := fetchUpstreamModelsOnce(ctx, &attemptProvider, client)
			if err == nil {
				return models, nil
			}
			if !isProviderKeySwitchStatus(status) {
				return nil, err
			}
			excluded[ticket.Key.ID] = struct{}{}
			lastErr = err
		}
	}

	models, _, err := fetchUpstreamModelsOnce(ctx, p, client)
	return models, err
}

const maxGeminiModelPages = 5

func fetchUpstreamModelsOnce(ctx context.Context, p *config.Provider, client *http.Client) ([]string, int, error) {
	if p.Format == "gemini" {
		return fetchGeminiUpstreamModelsOnce(ctx, p, client)
	}
	endpoint := modelsEndpoint(p.BaseURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("构建请求失败: %w", err)
	}
	req.Header.Set("accept", "application/json")
	// 与转发路径同源的需求：部分上游按 User-Agent 做准入，模型查询也须带上配置值。
	if p.UserAgent != "" {
		req.Header.Set("User-Agent", p.UserAgent)
	}
	if p.APIKey != "" {
		proxy.SetUpstreamAuthHeaders(req.Header, p.Format, p.APIKey)
	}
	proxy.ApplyExtraHeaders(req.Header, p.ExtraHeaders)

	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("上游不可达: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := fmt.Sprintf("上游返回 %d", resp.StatusCode)
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			msg = "上游鉴权失败（apiKey 无效或无权访问 /v1/models）"
		} else if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
			msg = "上游不支持 /v1/models 端点"
		}
		return nil, resp.StatusCode, errors.New(msg)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxConfigBodyBytes))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("读取上游响应失败: %w", err)
	}

	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("解析上游模型列表失败: %w", err)
	}
	models := make([]string, 0, len(payload.Data))
	for _, m := range payload.Data {
		if m.ID != "" {
			models = append(models, m.ID)
		}
	}
	return models, resp.StatusCode, nil
}

// fetchGeminiUpstreamModelsOnce 拉取 Gemini /models 列表：按 nextPageToken 翻页（最多 5 页，
// 共用上层 10s ctx 预算），只保留支持 generateContent 的模型并剥离 models/ 前缀去重。
func fetchGeminiUpstreamModelsOnce(ctx context.Context, p *config.Provider, client *http.Client) ([]string, int, error) {
	baseEndpoint := proxy.BuildGeminiBaseURL(p.BaseURL) + "/models"
	models := make([]string, 0)
	seen := make(map[string]struct{})
	seenTokens := make(map[string]struct{})
	pageToken := ""
	lastStatus := http.StatusOK

	for page := 0; page < maxGeminiModelPages; page++ {
		endpoint := baseEndpoint
		if pageToken != "" {
			parsed, err := url.Parse(baseEndpoint)
			if err != nil {
				return nil, 0, fmt.Errorf("构建请求失败: %w", err)
			}
			query := parsed.Query()
			query.Set("pageToken", pageToken)
			parsed.RawQuery = query.Encode()
			endpoint = parsed.String()
		}
		pageModels, nextToken, status, err := fetchGeminiModelsPage(ctx, endpoint, p, client)
		if err != nil {
			return nil, status, err
		}
		lastStatus = status
		for _, id := range pageModels {
			if _, exists := seen[id]; exists {
				continue
			}
			seen[id] = struct{}{}
			models = append(models, id)
		}
		nextToken = strings.TrimSpace(nextToken)
		if nextToken == "" {
			break
		}
		if _, visited := seenTokens[nextToken]; visited {
			break
		}
		seenTokens[nextToken] = struct{}{}
		pageToken = nextToken
	}
	return models, lastStatus, nil
}

func fetchGeminiModelsPage(ctx context.Context, endpoint string, p *config.Provider, client *http.Client) ([]string, string, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, "", 0, fmt.Errorf("构建请求失败: %w", err)
	}
	req.Header.Set("accept", "application/json")
	if p.UserAgent != "" {
		req.Header.Set("User-Agent", p.UserAgent)
	}
	if p.APIKey != "" {
		proxy.SetUpstreamAuthHeaders(req.Header, p.Format, p.APIKey)
	}
	proxy.ApplyExtraHeaders(req.Header, p.ExtraHeaders)

	resp, err := client.Do(req)
	if err != nil {
		return nil, "", 0, fmt.Errorf("上游不可达: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := fmt.Sprintf("上游返回 %d", resp.StatusCode)
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			msg = "上游鉴权失败（apiKey 无效或无权访问 /models）"
		} else if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
			msg = "上游不支持 /models 端点"
		}
		return nil, "", resp.StatusCode, errors.New(msg)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxConfigBodyBytes))
	if err != nil {
		return nil, "", resp.StatusCode, fmt.Errorf("读取上游响应失败: %w", err)
	}

	var payload struct {
		Models []struct {
			Name                       string   `json:"name"`
			SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
		} `json:"models"`
		NextPageToken string `json:"nextPageToken"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, "", resp.StatusCode, fmt.Errorf("解析上游模型列表失败: %w", err)
	}

	models := make([]string, 0, len(payload.Models))
	for _, m := range payload.Models {
		if !supportsGeminiGenerateContent(m.SupportedGenerationMethods) {
			continue
		}
		id := proxy.NormalizeGeminiModel(m.Name)
		if id != "" {
			models = append(models, id)
		}
	}
	return models, payload.NextPageToken, resp.StatusCode, nil
}

func supportsGeminiGenerateContent(methods []string) bool {
	for _, method := range methods {
		if method == "generateContent" {
			return true
		}
	}
	return false
}

func isProviderKeySwitchStatus(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden, http.StatusTooManyRequests:
		return true
	default:
		return false
	}
}

// modelsEndpoint 由 baseURL 拼出标准 /v1/models 路径。
func modelsEndpoint(baseURL string) string {
	base := baseURL
	if !strings.HasPrefix(base, "http") {
		base = "https://" + base
	}
	base = strings.TrimRight(base, "/")
	base = strings.TrimSuffix(base, "/v1")
	return base + "/v1/models"
}

func (s *server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	response := s.metrics.Metrics(time.Now())
	if s.eventLog != nil {
		response.Events = s.eventLog.Events()
	}
	out, _ := json.Marshal(response)
	w.Header().Set("content-type", "application/json")
	w.Header().Set("content-length", fmt.Sprintf("%d", len(out)))
	w.WriteHeader(http.StatusOK)
	w.Write(out)
}

func (s *server) handleLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	debugFilter := ""
	for _, value := range q["debug"] {
		if value == "" {
			continue
		}
		if (value != "only" && value != "exclude") || (debugFilter != "" && debugFilter != value) {
			writeJSONError(w, http.StatusBadRequest, "invalid_debug_filter", "debug 参数只能是 only 或 exclude")
			return
		}
		debugFilter = value
	}
	filter := metrics.LogFilter{
		Provider:        q.Get("provider"),
		Model:           q.Get("model"),
		Status:          q.Get("status"),
		VisionFailed:    q.Get("visionFailed"),
		Stream:          q.Get("stream"),
		Query:           q.Get("q"),
		AttemptProvider: q.Get("attemptProvider"),
		AttemptStatus:   q.Get("attemptStatus"),
		AttemptOutcome:  q.Get("attemptOutcome"),
		Debug:           debugFilter,
	}
	if limit, err := strconv.Atoi(q.Get("limit")); err == nil {
		filter.Limit = limit
	}
	if offset, err := strconv.Atoi(q.Get("offset")); err == nil {
		filter.Offset = offset
	}
	if since := q.Get("since"); since != "" {
		if t, err := time.Parse(time.RFC3339, since); err == nil {
			filter.Since = t
		}
	}

	logs := s.metrics.Logs(filter)
	out, _ := json.Marshal(map[string]any{
		"data":  logs,
		"limit": filter.Limit,
	})
	w.Header().Set("content-type", "application/json")
	w.Header().Set("content-length", fmt.Sprintf("%d", len(out)))
	w.WriteHeader(http.StatusOK)
	w.Write(out)
}

// handleModels 返回已配置的可用模型列表（OpenAI 兼容格式）
// 注意：返回的 id 是路由匹配模式（支持通配符 * 和 ?），而非具体模型名称。
// 客户端请求时，网关会按顺序匹配这些模式，首条命中生效。
func (s *server) handleModels(w http.ResponseWriter) {
	s.cfgMu.RLock()
	cfg := s.cfg
	s.cfgMu.RUnlock()

	// 从路由规则中提取唯一的 match 模型模式
	seen := make(map[string]bool)
	models := make([]map[string]any, 0, len(cfg.Routes))
	for _, route := range cfg.Routes {
		if !seen[route.Match] {
			seen[route.Match] = true
			// 必须走 TargetList()：多候选写法下 route.Provider / route.Model 恒为空
			// （校验强制二者互斥），直接读会让所有 targets 路由输出空的 owned_by。
			targets := route.TargetList()
			entry := map[string]any{
				"id":           route.Match,
				"object":       "model",
				"owned_by":     targets[0].Provider,
				"target_model": targets[0].Model,
			}
			if len(targets) > 1 {
				// 多候选时额外列出全部目标，首个即默认起点（strategy 会改变实际顺序）
				list := make([]map[string]any, 0, len(targets))
				for _, t := range targets {
					list = append(list, map[string]any{"provider": t.Provider, "model": t.Model})
				}
				entry["targets"] = list
				if route.Strategy != "" {
					entry["strategy"] = route.Strategy
				}
			}
			// 如果配置了 vision，添加视觉模型信息
			if route.Vision != nil {
				entry["vision"] = map[string]any{
					"provider": route.Vision.Provider,
					"model":    route.Vision.Model,
				}
			}
			models = append(models, entry)
		}
	}

	result := map[string]any{
		"object":      "list",
		"data":        models,
		"description": "返回网关已配置的路由匹配模式（支持通配符 * 和 ?）。客户端请求时按顺序匹配，首条命中生效。",
	}
	out, _ := json.Marshal(result)
	w.Header().Set("content-type", "application/json")
	w.Header().Set("content-length", fmt.Sprintf("%d", len(out)))
	w.WriteHeader(http.StatusOK)
	w.Write(out)
}

func nextReqID() string {
	n := atomic.AddUint64(&reqCounter, 1)
	return fmt.Sprintf("r%05d", (n-1)%100000+1)
}

// handleIndex 返回前端页面。默认使用嵌入资源；开发模式下从 AI_GATEWAY_WEB_DIR 实时读取。
//
// 开发模式优先实时拼装 src/ 下的模板与片段，而不是读产物 index.html：
// 页面已拆成 src/app/*.js.part，只读产物的话，改片段必须先跑一遍 `make web-html`
// 才能在浏览器里看到效果，热加载就等于半废。src/ 不存在时（比如挂载的是产物快照）
// 退回直接读 index.html，保持旧行为。
func (s *server) handleIndex(w http.ResponseWriter, r *http.Request) {
	var data []byte
	var err error
	if s.webDevDir != "" {
		if webbuild.HasSources(s.webDevDir) {
			data, err = webbuild.Assemble(s.webDevDir)
		} else {
			data, err = os.ReadFile(filepath.Join(s.webDevDir, "index.html"))
		}
		if err == nil {
			data = injectDevReload(data)
		}
		w.Header().Set("Cache-Control", "no-store")
	} else {
		data, err = webFS.ReadFile("web/index.html")
	}
	if err != nil {
		http.Error(w, "前端页面加载失败: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func (s *server) handleStatic(w http.ResponseWriter, r *http.Request, urlPath string) {
	relative := strings.TrimPrefix(urlPath, "/")
	if relative == "" || strings.Contains(relative, "..") || strings.ContainsRune(relative, '\\') {
		writeJSONError(w, http.StatusNotFound, "gateway_error", "静态资源不存在")
		return
	}
	var data []byte
	var err error
	if s.webDevDir != "" {
		data, err = os.ReadFile(filepath.Join(s.webDevDir, filepath.FromSlash(relative)))
	} else {
		data, err = webFS.ReadFile("web/" + relative)
	}
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "gateway_error", "静态资源不存在")
		return
	}
	w.Header().Set("Content-Type", staticContentType(relative))
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func injectDevReload(data []byte) []byte {
	script := []byte(`<script>
(() => {
  const events = new EventSource('/__dev/reload');
  events.onmessage = (event) => {
    if (event.data === 'reload') window.location.reload();
  };
})();
</script>`)
	if bytes.Contains(data, script) {
		return data
	}
	if idx := bytes.LastIndex(data, []byte("</body>")); idx >= 0 {
		out := make([]byte, 0, len(data)+len(script))
		out = append(out, data[:idx]...)
		out = append(out, script...)
		out = append(out, data[idx:]...)
		return out
	}
	return append(data, script...)
}

func (s *server) handleDevReload(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "当前响应不支持流式刷新", http.StatusInternalServerError)
		return
	}
	lastMod := s.webSourcesModTime()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			current := s.webSourcesModTime()
			if !current.IsZero() && current.After(lastMod) {
				lastMod = current
				fmt.Fprint(w, "data: reload\n\n")
				flusher.Flush()
			}
		}
	}
}

func fileModTime(path string) time.Time {
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}

// webSourcesModTime 取开发目录下参与页面构建的全部文件里最新的 mtime。
//
// 页面拆分后不能只盯 index.html：那是构建产物，改片段时它根本不变，
// 只盯它会让 SSE 永不触发、浏览器不刷新——热加载看着还在，实际已经废了。
// src/ 不存在时退回只看 index.html，与拆分前行为一致。
func (s *server) webSourcesModTime() time.Time {
	paths := []string{filepath.Join(s.webDevDir, "index.html")}
	if webbuild.HasSources(s.webDevDir) {
		if sources, err := webbuild.SourcePaths(s.webDevDir); err == nil {
			paths = sources
		}
	}
	var latest time.Time
	for _, path := range paths {
		if mod := fileModTime(path); mod.After(latest) {
			latest = mod
		}
	}
	return latest
}

// handleConfigAPI 处理配置管理相关的 API 请求
func (s *server) handleConfigAPI(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/config")

	switch path {
	case "":
		switch r.Method {
		case http.MethodGet:
			s.handleGetConfig(w, r)
		case http.MethodPut:
			if isCrossSiteRequest(r) {
				writeForbiddenOrigin(w)
				return
			}
			if !isAllowedConfigMediaType(requestMediaType(r)) {
				writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "配置须使用 JSON 或 YAML Content-Type")
				return
			}
			s.handlePutConfig(w, r)
		default:
			writeMethodNotAllowed(w, http.MethodGet, http.MethodPut)
		}
	case "/raw":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleGetConfigRaw(w, r)
	case "/export", "/import/preview", "/import/apply":
		s.handleConfigTransfer(w, r, path)
	case "/reload":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		if isCrossSiteRequest(r) {
			writeForbiddenOrigin(w)
			return
		}
		s.handleReloadConfig(w, r)
	default:
		writeJSONError(w, http.StatusNotFound, "gateway_error", "未知的配置 API 端点")
	}
}

// handleGetConfig 返回配置 JSON（apiKey 脱敏）
func (s *server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	cfg, revision, restartRequired, keyViews, err := s.configViewSnapshot()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "gateway_error", "生成配置 revision 失败: "+err.Error())
		return
	}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "gateway_error", "配置序列化失败: "+err.Error())
		return
	}
	var response map[string]any
	if err := json.Unmarshal(encoded, &response); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "gateway_error", "配置序列化失败: "+err.Error())
		return
	}
	providers, _ := response["providers"].(map[string]any)
	for name, provider := range cfg.Providers {
		view, _ := providers[name].(map[string]any)
		view["apiKeyConfigured"] = provider.APIKey == config.APIKeyKeepSentinel
		if balanceView, ok := view["balance"].(map[string]any); ok && provider.Balance != nil {
			balanceView["accessTokenConfigured"] = provider.Balance.AccessToken == config.BalanceTokenKeepSentinel
		}
		encodedKeys, _ := view["apiKeys"].([]any)
		for index, encodedKey := range encodedKeys {
			keyView, _ := encodedKey.(map[string]any)
			if index >= len(keyViews[name]) || keyView == nil {
				continue
			}
			keyView["valueConfigured"] = keyViews[name][index].valueConfigured
			keyView["fingerprint"] = keyViews[name][index].fingerprint
		}
	}
	response["revision"] = revision
	response["restartRequired"] = restartRequired

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("ETag", strconv.Quote(revision))
	_ = json.NewEncoder(w).Encode(response)
}

type providerKeyViewMetadata struct {
	valueConfigured bool
	fingerprint     string
}

func (s *server) configViewSnapshot() (*config.Config, string, []string, map[string][]providerKeyViewMetadata, error) {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	if s.revision == "" {
		revision, err := s.issueConfigRevision()
		if err != nil {
			return nil, "", nil, nil, err
		}
		s.revision = revision
	}
	if s.listenHost == "" {
		s.listenHost = s.cfg.Host
	}
	if s.listenPort == 0 {
		s.listenPort = s.cfg.Port
	}
	cfgCopy := *s.cfg
	cfgCopy.Providers = make(map[string]*config.Provider, len(s.cfg.Providers))
	keyViews := make(map[string][]providerKeyViewMetadata)
	for name, provider := range s.cfg.Providers {
		providerCopy := *provider
		providerCopy.Name = ""
		if provider.Balance != nil {
			balanceCopy := *provider.Balance
			if balanceCopy.AccessToken != "" {
				balanceCopy.AccessToken = config.BalanceTokenKeepSentinel
			}
			providerCopy.Balance = &balanceCopy
		}
		if provider.APIKey != "" {
			providerCopy.APIKey = config.APIKeyKeepSentinel
		}
		providerCopy.APIKeys = append([]config.ProviderKey(nil), provider.APIKeys...)
		if provider.UsesKeyList() {
			keyViews[name] = make([]providerKeyViewMetadata, len(provider.APIKeys))
			for index, key := range provider.APIKeys {
				keyViews[name][index] = providerKeyViewMetadata{
					valueConfigured: key.Value != "",
					fingerprint:     keypool.Fingerprint(key.Value),
				}
				if key.Value != "" {
					providerCopy.APIKeys[index].Value = config.APIKeyKeepSentinel
				}
			}
		}
		providerCopy.Proxy = config.RedactProxyPassword(provider.Proxy)
		cfgCopy.Providers[name] = &providerCopy
	}
	return &cfgCopy, s.revision, restartRequiredFields(s.cfg, s.listenHost, s.listenPort), keyViews, nil
}

func proxyPasswordIsSentinel(proxyURL string) bool {
	parsed, err := url.Parse(proxyURL)
	if err != nil || parsed.User == nil {
		return false
	}
	password, ok := parsed.User.Password()
	return ok && password == config.ProxyPasswordKeepSentinel
}

func proxyPassword(provider *config.Provider, exists bool) (string, bool) {
	if !exists || provider == nil {
		return "", false
	}
	parsed, err := url.Parse(provider.Proxy)
	if err != nil || parsed.User == nil {
		return "", false
	}
	password, ok := parsed.User.Password()
	return password, ok && password != ""
}

func replaceProxyPassword(proxyURL, password string) string {
	parsed, err := url.Parse(proxyURL)
	if err != nil || parsed.User == nil {
		return proxyURL
	}
	parsed.User = url.UserPassword(parsed.User.Username(), password)
	return parsed.String()
}

// handleGetConfigRaw 返回原始 YAML 文本（apiKey 脱敏）
func (s *server) handleGetConfigRaw(w http.ResponseWriter, r *http.Request) {
	s.configOpMu.Lock()
	s.cfgMu.RLock()
	cfg := s.cfg
	s.cfgMu.RUnlock()

	data, err := config.ReadRaw(cfg)
	if err != nil {
		s.configOpMu.Unlock()
		writeJSONError(w, http.StatusInternalServerError, "gateway_error", "读取配置失败: "+err.Error())
		return
	}

	redacted, err := config.RedactYAML(data, config.APIKeyKeepSentinel)
	s.configOpMu.Unlock()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "gateway_error", "配置脱敏失败: "+err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	_, _ = w.Write(redacted)
}

// handlePutConfig 保存配置
func (s *server) handlePutConfig(w http.ResponseWriter, r *http.Request) {
	body, err := readBodyLimited(r, maxConfigBodyBytes)
	if err != nil {
		if errors.Is(err, errRequestBodyTooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", err.Error())
			return
		}
		writeJSONError(w, http.StatusBadRequest, "gateway_error", "读取请求体失败: "+err.Error())
		return
	}

	newCfg, err := config.DecodeAndValidate(body)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "config_validation_error", err.Error())
		return
	}

	s.configOpMu.Lock()
	defer s.configOpMu.Unlock()

	s.cfgMu.Lock()
	oldCfg := s.cfg
	var revisionErr error
	if s.revision == "" {
		s.revision, revisionErr = s.issueConfigRevision()
	}
	currentRevision := s.revision
	s.cfgMu.Unlock()
	if revisionErr != nil {
		writeJSONError(w, http.StatusInternalServerError, "gateway_error", "生成配置 revision 失败: "+revisionErr.Error())
		return
	}
	if ifMatch := normalizeETag(r.Header.Get("If-Match")); ifMatch != "" && ifMatch != "*" && ifMatch != currentRevision {
		writeJSONError(w, http.StatusConflict, "revision_conflict", "配置已被其他操作更新，请重新加载")
		return
	}

	for name, p := range newCfg.Providers {
		oldProvider, exists := oldCfg.Providers[name]
		if err := refillBalanceToken(name, p, oldProvider); err != nil {
			writeJSONError(w, http.StatusBadRequest, "config_validation_error", err.Error())
			return
		}
		if p.APIKey == config.APIKeyKeepSentinel {
			// 只校验磁盘上该 provider 名确有密钥可保留，不再用 SameProviderIdentity
			// 限制「url/format 必须没变」：编辑 provider 改了 url 或格式时，
			// 只要用户在弹窗里把 apiKey 留空（发回 sentinel），就沿用原密钥，
			// 不强制重新填写。若该 provider 是新加的、磁盘上没有已存密钥，照旧拒绝——
			// 那是凭空带 sentinel，不该静默吞成空密钥。
			if !exists || oldProvider.APIKey == "" {
				writeJSONError(w, http.StatusBadRequest, "config_validation_error", fmt.Sprintf("providers.%s 无法保留已有 apiKey：磁盘上没有已存密钥", name))
				return
			}
			p.APIKey = oldProvider.APIKey
		}
		if p.UsesKeyList() {
			sentinelCount := 0
			for _, key := range p.APIKeys {
				if key.Value == config.APIKeyKeepSentinel {
					sentinelCount++
				}
			}
			if exists && oldProvider.UsesKeyList() {
				oldValues := make(map[string]string, len(oldProvider.APIKeys))
				for _, oldKey := range oldProvider.APIKeys {
					oldValues[oldKey.ID] = oldKey.Value
				}
				for index := range p.APIKeys {
					if p.APIKeys[index].Value != config.APIKeyKeepSentinel {
						continue
					}
					value, ok := oldValues[p.APIKeys[index].ID]
					if !ok || value == "" {
						writeJSONError(w, http.StatusBadRequest, "config_validation_error", fmt.Sprintf("providers.%s.apiKeys[%s] 无法保留已有密钥：磁盘上没有该身份的已存密钥", name, p.APIKeys[index].ID))
						return
					}
					p.APIKeys[index].Value = value
				}
			} else if sentinelCount > 0 {
				if sentinelCount > 1 {
					writeJSONError(w, http.StatusBadRequest, "config_validation_error", fmt.Sprintf("providers.%s.apiKeys 不能从单值 apiKey 同时回填多个密钥", name))
					return
				}
				if !exists || oldProvider.APIKey == "" {
					for _, key := range p.APIKeys {
						if key.Value == config.APIKeyKeepSentinel {
							writeJSONError(w, http.StatusBadRequest, "config_validation_error", fmt.Sprintf("providers.%s.apiKeys[%s] 无法保留已有密钥：磁盘上没有该身份的已存密钥", name, key.ID))
							return
						}
					}
				}
				for index := range p.APIKeys {
					if p.APIKeys[index].Value == config.APIKeyKeepSentinel {
						p.APIKeys[index].Value = oldProvider.APIKey
						break
					}
				}
			}
			if err := config.ValidateProviderKeyValues(name, p); err != nil {
				writeJSONError(w, http.StatusBadRequest, "config_validation_error", err.Error())
				return
			}
		}
		if proxyPasswordIsSentinel(p.Proxy) {
			password, ok := proxyPassword(oldProvider, exists)
			if !ok {
				writeJSONError(w, http.StatusBadRequest, "config_validation_error", fmt.Sprintf("providers.%s 无法保留已有代理密码：磁盘上没有已存密码", name))
				return
			}
			p.Proxy = replaceProxyPassword(p.Proxy, password)
		}
		if err := s.validateChatGPTAccountReference(name, p); err != nil {
			writeJSONError(w, err.status, err.errType, err.message)
			return
		}
	}

	// 设置路径并保存
	newCfg.Path = oldCfg.Path
	revision, err := s.issueConfigRevision()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "gateway_error", "生成配置 revision 失败: "+err.Error())
		return
	}
	if err := config.Save(newCfg); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "gateway_error", "保存配置失败: "+err.Error())
		return
	}
	restartRequired := s.applyRuntimeConfig(newCfg, revision)

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("ETag", strconv.Quote(revision))
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":          "success",
		"message":         "配置已保存，服务已热重载",
		"revision":        revision,
		"restartRequired": restartRequired,
	})
}

// handleReloadConfig 从磁盘重新加载配置
func (s *server) handleReloadConfig(w http.ResponseWriter, r *http.Request) {
	s.configOpMu.Lock()
	defer s.configOpMu.Unlock()

	s.cfgMu.RLock()
	oldCfg := s.cfg
	s.cfgMu.RUnlock()
	raw, err := config.ReadRaw(oldCfg)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "gateway_error", "重新加载配置失败: "+err.Error())
		return
	}
	newCfg, err := config.DecodeAndValidate(raw)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "gateway_error", "重新加载配置失败: "+err.Error())
		return
	}
	newCfg.Path = oldCfg.Path
	revision, err := s.issueConfigRevision()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "gateway_error", "生成配置 revision 失败: "+err.Error())
		return
	}

	restartRequired := s.applyRuntimeConfig(newCfg, revision)

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("ETag", strconv.Quote(revision))
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":          "success",
		"message":         "配置已从磁盘重新加载",
		"revision":        revision,
		"restartRequired": restartRequired,
	})
}

func (s *server) applyRuntimeConfig(newCfg *config.Config, revision string) []string {
	limits := make(map[string]queue.Limits, len(newCfg.Providers))
	activeProxies := make(map[string]struct{}, len(newCfg.Providers))
	for name, provider := range newCfg.Providers {
		// 三处 Reconcile 统一排除被禁用的 provider：
		//   - queue：retired/drain，新 Acquire 被拒（候选过滤的第二道闸）；
		//   - breaker：删除其状态，重新启用拿到干净计数与冷却；
		//   - httpclient.Pool：关闭其代理空闲连接（按规范化 URL 聚合，仅当没有
		//     其他启用 provider 共用该代理时才真正清掉）。
		if !provider.IsEnabled() {
			continue
		}
		limits[name] = queue.Limits{MaxConcurrent: provider.MaxConcurrent, MaxPerSecond: provider.MaxPerSecond}
		if provider.Proxy != "" {
			activeProxies[provider.Proxy] = struct{}{}
		}
	}
	// OAuth 客户端也通过 httpPool 缓存；热重载回收连接池时保留其专用代理。
	if oauthProxy := os.Getenv("AI_GATEWAY_OAUTH_PROXY"); oauthProxy != "" {
		activeProxies[oauthProxy] = struct{}{}
	}

	s.cfgMu.Lock()
	oldCfg := s.cfg
	oldHealthInterval := oldCfg.ProviderHealth.CheckIntervalSeconds
	if s.listenHost == "" {
		s.listenHost = oldCfg.Host
	}
	if s.listenPort == 0 {
		s.listenPort = oldCfg.Port
	}
	restartRequired := restartRequiredFields(newCfg, s.listenHost, s.listenPort)
	if s.qm != nil {
		s.qm.Reconcile(limits)
	}
	if s.httpPool != nil {
		s.httpPool.Reconcile(activeProxies)
	}
	if s.providerHealth != nil {
		s.providerHealth.InvalidateChanged(oldCfg, newCfg)
	}
	if s.translator != nil {
		s.translator.SetDirectMode(newCfg.DirectMode)
	}
	if s.breaker != nil {
		s.breaker.SetSettings(breakerSettingsWithCallback(newCfg, s.onBreakerStateChange))
		active := make(map[string]struct{}, len(newCfg.Providers))
		for name, provider := range newCfg.Providers {
			if !provider.IsEnabled() {
				continue
			}
			active[name] = struct{}{}
		}
		s.breaker.Reconcile(active)
	}
	if s.selector != nil {
		// 路由状态按 route.match 归属：热重载删掉或改名的路由，
		// 其轮转计数器与粘性映射都该跟着走，否则 rr 会随历史 match 单调增长。
		activeRoutes := make(map[string]struct{}, len(newCfg.Routes))
		for _, route := range newCfg.Routes {
			activeRoutes[route.Match] = struct{}{}
		}
		s.selector.Reconcile(activeRoutes)
	}
	if s.keyPool != nil {
		s.keyPool.Reconcile(newCfg)
	}
	if s.metrics != nil {
		// 窗口变了才重建桶；SetWindow 内部会保留仍落在新窗口内的历史桶
		s.metrics.SetWindow(newCfg.Metrics.WindowMinutes)
	}
	bindingChanges := chatGPTBindingChanges(oldCfg, newCfg)
	s.cfg = newCfg
	s.revision = revision
	s.reconcileProviderQueriesLocked(newCfg)
	s.cfgMu.Unlock()
	if mgr := s.ensureRedaction(newCfg); mgr != nil {
		// 热重载原子替换策略快照；Vault 实例与既有映射保持不变。
		if err := mgr.Reconcile(newCfg, s.httpPool); err != nil {
			logSystem("脱敏策略热重载失败，保留旧策略: %s", err)
		}
	}
	if s.chatgptAuth != nil {
		// 账户统计窗口与全局指标窗口一致；账户锁不与配置锁嵌套，放在释放 cfgMu 之后。
		s.chatgptAuth.SetStatsWindow(newCfg.Metrics.WindowMinutes)
	}
	// 账户共享约束只影响之后的准入；关闭 sharedCooldown 时清除全部冷却。
	s.applyChatGPTAccountLimits(newCfg)
	// 后台刷新热重载只更新设置并立即重算；全部关闭时等循环退出。
	s.applyChatGPTBackground(newCfg)
	s.emitChatGPTBindingEvents(bindingChanges)
	if oldHealthInterval != newCfg.ProviderHealth.CheckIntervalSeconds {
		s.restartProviderHealthLoop(newCfg.ProviderHealth.CheckIntervalSeconds)
	}

	if s.cache != nil {
		if _, err := s.cache.Cleanup(newCfg.Cache.MaxAgeDays, newCfg.Cache.MaxRecords); err != nil {
			logSystem("按新配置清理缓存失败: %s", err)
		}
	}
	return restartRequired
}

// breakerSettings 把配置里的 breaker 块映射成熔断器参数。
func breakerSettings(cfg *config.Config) breaker.Settings {
	return breaker.Settings{
		Enabled:             cfg.Breaker.Enabled,
		ConsecutiveFailures: cfg.Breaker.FailureThreshold(),
		OpenMs:              cfg.Breaker.CooldownMs(),
		HalfOpenProbes:      cfg.Breaker.ProbeLimit(),
	}
}

func breakerSettingsWithCallback(cfg *config.Config, callback func(provider, fromState, toState string)) breaker.Settings {
	settings := breakerSettings(cfg)
	settings.OnStateChange = callback
	return settings
}

func restartRequiredFields(cfg *config.Config, listenHost string, listenPort int) []string {
	fields := make([]string, 0, 2)
	if cfg.Host != listenHost {
		fields = append(fields, "host")
	}
	if cfg.Port != listenPort {
		fields = append(fields, "port")
	}
	return fields
}

func (s *server) issueConfigRevision() (string, error) {
	if s.revisionSource != nil {
		revision, err := s.revisionSource()
		if err != nil {
			return "", err
		}
		if revision == "" {
			return "", errors.New("revision 为空")
		}
		return revision, nil
	}
	return newConfigRevision()
}

func newConfigRevision() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(value[:]), nil
}

func normalizeETag(value string) string {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "W/") {
		value = strings.TrimSpace(strings.TrimPrefix(value, "W/"))
	}
	return strings.Trim(value, `"`)
}

package router

import (
	"net/http"
	"testing"

	"ai-gateway/internal/config"
)

func TestCandidateFormatOverrideIsolation(t *testing.T) {
	for _, format := range []string{"", "anthropic", "openai", "openai-responses", "gemini"} {
		t.Run(format, func(t *testing.T) {
			cfg := baseConfig()
			provider := cfg.Providers["alpha"]
			provider.APIKey = "fake-key"
			provider.Proxy = "http://proxy.invalid:8080"
			provider.UserAgent = "private-agent"
			provider.ExtraHeaders = map[string]string{"X-Private": "private"}
			provider.ExtraBody = map[string]any{"provider_only": true, "priority": "provider"}
			cfg.Routes = []config.Route{{Match: "*", ExtraBody: map[string]any{"route_only": true, "priority": "route"}, Targets: []config.Target{{Provider: "alpha", Model: "m", Format: format, ExtraBody: map[string]any{"priority": "target"}}}}}
			candidate := MatchRoute("client", cfg).Candidates[0]
			view := candidate.Provider
			cross := format != "" && format != provider.Format
			wantFormat := format
			if wantFormat == "" {
				wantFormat = provider.Format
			}
			if view == provider || view.Format != wantFormat || view.Name != provider.Name || view.BaseURL != provider.BaseURL || view.Proxy != provider.Proxy || view.APIKey != provider.APIKey || candidate.TargetModel != "m" {
				t.Fatalf("有效视图未保留连接、身份或覆盖协议：%#v", view)
			}
			if cross {
				if view.ExtraBody != nil || view.ExtraHeaders != nil || view.UserAgent != "" || candidate.ExtraBody["provider_only"] != nil {
					t.Fatalf("跨协议带入提供商私有扩展：%#v %#v", view, candidate.ExtraBody)
				}
			} else if view.ExtraBody["provider_only"] != true || view.ExtraHeaders["X-Private"] != "private" || view.UserAgent != "private-agent" || candidate.ExtraBody["provider_only"] != true {
				t.Fatal("继承或显式同协议丢失提供商扩展")
			}
			if candidate.ExtraBody["route_only"] != true || candidate.ExtraBody["priority"] != "target" {
				t.Fatalf("路由和候选扩展优先级错误：%#v", candidate.ExtraBody)
			}
			view.APIKey = "request-only"
			candidate.ExtraBody["priority"] = "request-only"
			if provider.Format != "anthropic" || provider.APIKey != "fake-key" || provider.UserAgent != "private-agent" || provider.ExtraHeaders["X-Private"] != "private" || provider.ExtraBody["priority"] != "provider" || cfg.Routes[0].ExtraBody["priority"] != "route" || cfg.Routes[0].Targets[0].ExtraBody["priority"] != "target" {
				t.Fatal("构造或修改请求级字段污染源配置")
			}
			isolated := CandidateForProvider(provider, "m")
			if isolated.Provider.Format != "anthropic" || isolated.Provider.UserAgent != "private-agent" || isolated.ExtraBody["provider_only"] != true {
				t.Fatal("候选协议影响提供商隔离调试")
			}
			if cross {
				provider.Format = format
				updated := MatchRoute("client", cfg).Candidates[0]
				if updated.Provider.UserAgent != "private-agent" || updated.Provider.ExtraHeaders["X-Private"] != "private" || updated.ExtraBody["provider_only"] != true {
					t.Fatal("提供商默认协议改变后未恢复同协议继承")
				}
			}
		})
	}
}

// baseConfig 构造带三个 provider 的最小配置，供候选顺序与隔离测试复用。
func baseConfig() *config.Config {
	return &config.Config{
		Providers: map[string]*config.Provider{
			"alpha": {Name: "alpha", BaseURL: "https://alpha.example.com", Format: "anthropic"},
			"beta":  {Name: "beta", BaseURL: "https://beta.example.com", Format: "openai"},
			"gamma": {Name: "gamma", BaseURL: "https://gamma.example.com", Format: "openai"},
		},
	}
}

func TestMatchRouteSingleTargetFallsBackToProviderModel(t *testing.T) {
	cfg := baseConfig()
	cfg.Routes = []config.Route{{Match: "claude-*", Provider: "alpha", Model: "upstream-a"}}

	m := MatchRoute("claude-opus-4", cfg)
	if m == nil {
		t.Fatal("期望命中路由，实际为 nil")
	}
	if len(m.Candidates) != 1 {
		t.Fatalf("候选数 = %d, 期望 1", len(m.Candidates))
	}
	if got := m.Candidates[0].Provider.Name; got != "alpha" {
		t.Errorf("候选 provider = %q, 期望 alpha", got)
	}
	if got := m.Candidates[0].TargetModel; got != "upstream-a" {
		t.Errorf("候选 model = %q, 期望 upstream-a", got)
	}
	if m.RouteMatch != "claude-*" {
		t.Errorf("RouteMatch = %q, 期望 claude-*", m.RouteMatch)
	}
}

func TestMatchRouteCandidateOrderFollowsTargets(t *testing.T) {
	cfg := baseConfig()
	cfg.Routes = []config.Route{{
		Match: "*",
		Targets: []config.Target{
			{Provider: "gamma", Model: "m-gamma"},
			{Provider: "alpha", Model: "m-alpha"},
			{Provider: "beta", Model: "m-beta"},
		},
	}}

	m := MatchRoute("any-model", cfg)
	if m == nil {
		t.Fatal("期望命中路由，实际为 nil")
	}
	wantProviders := []string{"gamma", "alpha", "beta"}
	wantModels := []string{"m-gamma", "m-alpha", "m-beta"}
	if len(m.Candidates) != len(wantProviders) {
		t.Fatalf("候选数 = %d, 期望 %d", len(m.Candidates), len(wantProviders))
	}
	for i, want := range wantProviders {
		if got := m.Candidates[i].Provider.Name; got != want {
			t.Errorf("候选[%d] provider = %q, 期望 %q（顺序必须与 targets 一致）", i, got, want)
		}
		if got := m.Candidates[i].TargetModel; got != wantModels[i] {
			t.Errorf("候选[%d] model = %q, 期望 %q", i, got, wantModels[i])
		}
	}
}

func TestMatchRouteSameProviderDifferentModelsAllowed(t *testing.T) {
	cfg := baseConfig()
	cfg.Routes = []config.Route{{
		Match: "*",
		Targets: []config.Target{
			{Provider: "alpha", Model: "expensive"},
			{Provider: "alpha", Model: "cheap"},
		},
	}}

	m := MatchRoute("x", cfg)
	if m == nil {
		t.Fatal("期望命中路由，实际为 nil")
	}
	if len(m.Candidates) != 2 {
		t.Fatalf("候选数 = %d, 期望 2（同 provider 不同 model 是降级场景）", len(m.Candidates))
	}
	if m.Candidates[0].Provider == m.Candidates[1].Provider {
		t.Error("同 provider 的两个候选必须各自持有独立拷贝，实际指向同一结构体")
	}
	if m.Candidates[0].TargetModel != "expensive" || m.Candidates[1].TargetModel != "cheap" {
		t.Errorf("候选 model 顺序错误: %q, %q", m.Candidates[0].TargetModel, m.Candidates[1].TargetModel)
	}
}

func TestMatchRouteProviderCopyIsolatesAPIKeyWrite(t *testing.T) {
	cfg := baseConfig()
	cfg.Routes = []config.Route{{
		Match: "*",
		Targets: []config.Target{
			{Provider: "alpha", Model: "m1"},
			{Provider: "beta", Model: "m2"},
		},
	}}

	first := MatchRoute("x", cfg)
	second := MatchRoute("x", cfg)
	if first == nil || second == nil {
		t.Fatal("期望两次都命中路由")
	}

	// 模拟 handle 里把请求头 key 写进候选 Provider 的行为
	first.Candidates[0].Provider.APIKey = "sk-from-request-1"

	if got := cfg.Providers["alpha"].APIKey; got != "" {
		t.Errorf("写候选后原始配置被污染: APIKey = %q, 期望空", got)
	}
	if got := second.Candidates[0].Provider.APIKey; got != "" {
		t.Errorf("写候选后另一次匹配结果被污染: APIKey = %q, 期望空", got)
	}
	if first.Candidates[0].Provider == cfg.Providers["alpha"] {
		t.Error("候选 Provider 必须是值拷贝，实际与配置共享指针")
	}
}

func TestCandidateForProviderUsesProviderOverridesAndOneMHandling(t *testing.T) {
	maxTokens := 321
	contextWindow := 32_000
	maxRetries := 7
	intervalMs := 15
	provider := &config.Provider{
		Name:          "isolated",
		Format:        "anthropic",
		OneMContext:   config.OneMContextPreserve,
		MaxTokens:     &maxTokens,
		ContextWindow: &contextWindow,
		LocalRetry:    &config.LocalRetry{MaxRetries: &maxRetries, IntervalMs: &intervalMs},
		ExtraBody:     map[string]any{"providerOnly": true},
	}

	candidate := CandidateForProvider(provider, "claude-sonnet-4-6 [1M]")
	if candidate.Provider == provider {
		t.Fatal("候选 Provider 必须是值拷贝")
	}
	if candidate.TargetModel != "claude-sonnet-4-6[1M]" {
		t.Errorf("TargetModel = %q，期望保留原始 [1M] 标记", candidate.TargetModel)
	}
	if candidate.MaxTokens == nil || *candidate.MaxTokens != maxTokens {
		t.Errorf("MaxTokens = %#v，期望 %d", candidate.MaxTokens, maxTokens)
	}
	if candidate.ContextWindow == nil || *candidate.ContextWindow != OneMContextWindow {
		t.Errorf("带 [1M] 的 ContextWindow = %#v，期望 %d", candidate.ContextWindow, OneMContextWindow)
	}
	if candidate.ExtraBody["providerOnly"] != true {
		t.Errorf("ExtraBody = %#v，未继承 Provider 覆盖", candidate.ExtraBody)
	}
	if candidate.LocalRetryMax != 0 {
		t.Errorf("Provider 隔离调试的 LocalRetryMax = %d，期望 0", candidate.LocalRetryMax)
	}

	candidate.Provider.APIKey = "request-key"
	candidate.ExtraBody["providerOnly"] = false
	if provider.APIKey != "" || provider.ExtraBody["providerOnly"] != true {
		t.Errorf("修改候选污染了配置: APIKey=%q ExtraBody=%#v", provider.APIKey, provider.ExtraBody)
	}
}

func TestMatchRouteEmptyTargetModelInheritsRequestModel(t *testing.T) {
	cfg := baseConfig()
	cfg.Routes = []config.Route{{Match: "*", Provider: "alpha"}}

	m := MatchRoute("requested-model", cfg)
	if m == nil {
		t.Fatal("期望命中路由，实际为 nil")
	}
	if got := m.Candidates[0].TargetModel; got != "requested-model" {
		t.Errorf("空 model 应沿用请求模型名，实际 = %q", got)
	}
}

func TestMatchRouteEmptyTargetModelStripsOneMSuffix(t *testing.T) {
	cfg := baseConfig()
	cfg.Routes = []config.Route{{Match: "claude-sonnet-4-5", Provider: "alpha"}}

	m := MatchRoute("claude-sonnet-4-5 [1M]", cfg)
	if m == nil {
		t.Fatal("带 [1M] 后缀的精确模型名应命中路由")
	}
	if got := m.Candidates[0].TargetModel; got != "claude-sonnet-4-5" {
		t.Fatalf("TargetModel = %q，期望剥离 [1M] 后缀", got)
	}
	if got := m.Candidates[0].ContextWindow; got == nil || *got != OneMContextWindow {
		t.Fatalf("ContextWindow = %#v，期望 %d", got, OneMContextWindow)
	}
}

func TestSplitOneMSuffixReturnsOriginalMarker(t *testing.T) {
	tests := []struct {
		name       string
		model      string
		want       string
		wantMarker string
		marked     bool
	}{
		{name: "大写原样返回", model: "claude-sonnet-4-6[1M]", want: "claude-sonnet-4-6", wantMarker: "[1M]", marked: true},
		{name: "小写原样返回", model: "claude-sonnet-4-6[1m]", want: "claude-sonnet-4-6", wantMarker: "[1m]", marked: true},
		{name: "混合大小写原样返回", model: "claude-sonnet-4-6[1M]", want: "claude-sonnet-4-6", wantMarker: "[1M]", marked: true},
		{name: "带空格时空格不入 marker", model: "claude-sonnet-4-6 [1m]", want: "claude-sonnet-4-6", wantMarker: "[1m]", marked: true},
		{name: "无标记 marker 为空", model: "claude-sonnet-4-6", want: "claude-sonnet-4-6", wantMarker: "", marked: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, marker, marked := SplitOneMSuffix(tt.model)
			if got != tt.want || marker != tt.wantMarker || marked != tt.marked {
				t.Errorf("SplitOneMSuffix(%q) = (%q, %q, %v)，期望 (%q, %q, %v)",
					tt.model, got, marker, marked, tt.want, tt.wantMarker, tt.marked)
			}
		})
	}
}

// TestMatchRouteOneMContextPreserve 覆盖决策：preserve 档一律把客户端原始标记
// 拼到上游 model 名尾部，无论 target.model 是空（透传剥后名）还是显式配置。
func TestMatchRouteOneMContextPreserve(t *testing.T) {
	tests := []struct {
		name        string
		oneMContext string
		targetModel string
		request     string
		want        string
	}{
		{name: "preserve + target 空 → 剥后名拼回原始大写", oneMContext: config.OneMContextPreserve,
			targetModel: "", request: "claude-sonnet-4-6[1M]", want: "claude-sonnet-4-6[1M]"},
		{name: "preserve + target 空 → 剥后名拼回原始小写", oneMContext: config.OneMContextPreserve,
			targetModel: "", request: "claude-sonnet-4-6[1m]", want: "claude-sonnet-4-6[1m]"},
		{name: "preserve + target 显式配置 → 配置名拼回", oneMContext: config.OneMContextPreserve,
			targetModel: "upstream-model", request: "claude-sonnet-4-6[1M]", want: "upstream-model[1M]"},
		{name: "preserve + 带空格请求 → 拼回时不带空格", oneMContext: config.OneMContextPreserve,
			targetModel: "", request: "claude-sonnet-4-6 [1m]", want: "claude-sonnet-4-6[1m]"},
		{name: "strip 显式 → 不拼", oneMContext: config.OneMContextStrip,
			targetModel: "upstream-model", request: "claude-sonnet-4-6[1M]", want: "upstream-model"},
		{name: "空值默认 → 不拼（向后兼容）", oneMContext: "",
			targetModel: "upstream-model", request: "claude-sonnet-4-6[1M]", want: "upstream-model"},
		{name: "preserve 但请求无标记 → 不拼", oneMContext: config.OneMContextPreserve,
			targetModel: "upstream-model", request: "claude-sonnet-4-6", want: "upstream-model"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := baseConfig()
			cfg.Providers["alpha"].OneMContext = tt.oneMContext
			cfg.Routes = []config.Route{{Match: "claude-sonnet-4-6", Provider: "alpha", Model: tt.targetModel}}

			m := MatchRoute(tt.request, cfg)
			if m == nil {
				t.Fatal("期望命中路由，实际为 nil")
			}
			if got := m.Candidates[0].TargetModel; got != tt.want {
				t.Errorf("TargetModel = %q，期望 %q", got, tt.want)
			}
		})
	}
}

// TestOneMContextPreserveStillOverridesWindow 锁住决策：窗口覆盖与 preserve 解耦——
// 本地预算按 1M 算，与后缀是否转发上游无关。
func TestOneMContextPreserveStillOverridesWindow(t *testing.T) {
	for _, mode := range []string{"", config.OneMContextStrip, config.OneMContextPreserve} {
		cfg := baseConfig()
		cfg.Providers["alpha"].OneMContext = mode
		window := 200000
		cfg.Providers["alpha"].ContextWindow = &window
		cfg.Routes = []config.Route{{Match: "claude-*", Provider: "alpha", Model: "upstream-model"}}

		m := MatchRoute("claude-sonnet-4-6[1m]", cfg)
		if m == nil {
			t.Fatalf("oneMContext=%q: 期望命中路由", mode)
		}
		got := m.Candidates[0].ContextWindow
		if got == nil || *got != OneMContextWindow {
			t.Errorf("oneMContext=%q: ContextWindow = %#v，期望 %d", mode, got, OneMContextWindow)
		}
	}
}

func TestStripOneMSuffix(t *testing.T) {
	tests := []struct {
		name   string
		model  string
		want   string
		marked bool
	}{
		{name: "大写", model: "deepseek-v4-pro[1M]", want: "deepseek-v4-pro", marked: true},
		{name: "带空格", model: "deepseek-v4-pro [1m]", want: "deepseek-v4-pro", marked: true},
		{name: "无标记", model: "deepseek-v4-pro", want: "deepseek-v4-pro"},
		{name: "标记不是尾部", model: "deepseek-v4-pro[1m]-x", want: "deepseek-v4-pro[1m]-x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, marked := StripOneMSuffix(tt.model)
			if got != tt.want || marked != tt.marked {
				t.Fatalf("StripOneMSuffix(%q) = %q, %v，期望 %q, %v", tt.model, got, marked, tt.want, tt.marked)
			}
		})
	}
}

func TestMatchRouteContextWindowPriority(t *testing.T) {
	providerWindow := 100000
	routeWindow := 200000
	targetWindow := 300000
	tests := []struct {
		name     string
		target   *int
		route    *int
		provider *int
		want     *int
	}{
		{name: "target 覆盖 route", target: &targetWindow, route: &routeWindow, provider: &providerWindow, want: &targetWindow},
		{name: "route 覆盖 provider", route: &routeWindow, provider: &providerWindow, want: &routeWindow},
		{name: "仅 provider", provider: &providerWindow, want: &providerWindow},
		{name: "全部未配置", want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := baseConfig()
			cfg.Providers["alpha"].ContextWindow = tt.provider
			cfg.Routes = []config.Route{{
				Match:         "*",
				Provider:      "alpha",
				Model:         "upstream",
				ContextWindow: tt.route,
				Targets:       nil,
			}}
			if tt.target != nil {
				cfg.Routes[0].Targets = []config.Target{{Provider: "alpha", Model: "upstream", ContextWindow: tt.target}}
				cfg.Routes[0].Provider = ""
				cfg.Routes[0].Model = ""
			}
			m := MatchRoute("requested", cfg)
			if m == nil {
				t.Fatal("期望命中路由")
			}
			got := m.Candidates[0].ContextWindow
			if tt.want == nil {
				if got != nil {
					t.Fatalf("ContextWindow = %d，期望 nil", *got)
				}
				return
			}
			if got == nil || *got != *tt.want {
				t.Fatalf("ContextWindow = %#v，期望 %d", got, *tt.want)
			}
		})
	}
}

func TestMatchRouteExtraBodyOverlay(t *testing.T) {
	cfg := baseConfig()
	cfg.Providers["alpha"].ExtraBody = map[string]any{"enable_thinking": true, "top_k": 20}
	cfg.Routes = []config.Route{{
		Match:     "*",
		ExtraBody: map[string]any{"top_k": 50, "service_tier": "flex"},
		Targets: []config.Target{
			{Provider: "alpha", Model: "upstream", ExtraBody: map[string]any{"service_tier": "default"}},
			{Provider: "alpha", Model: "upstream2"},
		},
	}}
	m := MatchRoute("requested", cfg)
	if m == nil || len(m.Candidates) != 2 {
		t.Fatalf("期望命中并得到 2 个候选，实际 %#v", m)
	}

	// 候选 0 带 target.extraBody：三层叠加，同名键 target > route > provider。
	c0 := m.Candidates[0].ExtraBody
	if c0["enable_thinking"] != true {
		t.Errorf("候选0 enable_thinking = %#v，期望 provider 层的 true", c0["enable_thinking"])
	}
	if c0["top_k"] != 50 {
		t.Errorf("候选0 top_k = %#v，期望 route 覆盖 provider 后的 50", c0["top_k"])
	}
	if c0["service_tier"] != "default" {
		t.Errorf("候选0 service_tier = %#v，期望 target 覆盖 route 后的 default", c0["service_tier"])
	}

	// 候选 1 无 target.extraBody：只叠 provider + route。
	c1 := m.Candidates[1].ExtraBody
	if c1["service_tier"] != "flex" {
		t.Errorf("候选1 service_tier = %#v，期望 route 层的 flex", c1["service_tier"])
	}

	// 合成的 map 必须是新副本：改候选 0 不能污染 provider 原始 map，也不能串到候选 1。
	c0["enable_thinking"] = false
	if got := cfg.Providers["alpha"].ExtraBody["enable_thinking"]; got != true {
		t.Errorf("候选写入污染了 provider 原始 extraBody: %#v", got)
	}
	if m.Candidates[1].ExtraBody["enable_thinking"] != true {
		t.Errorf("候选之间共享了同一个 extraBody map")
	}
}

func TestMatchRouteDisableStream(t *testing.T) {
	cfg := baseConfig()
	cfg.Routes = []config.Route{{Match: "*", Targets: []config.Target{
		{Provider: "alpha", Model: "a", DisableStream: true},
		{Provider: "alpha", Model: "b"},
	}}}
	matched := MatchRoute("requested", cfg)
	if matched == nil || !matched.Candidates[0].DisableStream || matched.Candidates[1].DisableStream {
		t.Fatalf("候选非流式开关未独立透传: %#v", matched)
	}
	if CandidateForProvider(cfg.Providers["alpha"], "a").DisableStream {
		t.Fatal("Provider 隔离调试不应套用路由候选的非流式策略")
	}
}

func TestMatchRouteMergeToolAdditions(t *testing.T) {
	cfg := baseConfig()
	cfg.Routes = []config.Route{{Match: "*", Targets: []config.Target{
		{Provider: "alpha", Model: "a", MergeToolAdditions: true},
		{Provider: "alpha", Model: "b"},
	}}}
	matched := MatchRoute("requested", cfg)
	if matched == nil || !matched.Candidates[0].MergeToolAdditions || matched.Candidates[1].MergeToolAdditions {
		t.Fatalf("候选工具合并开关未独立透传: %#v", matched)
	}
	if CandidateForProvider(cfg.Providers["alpha"], "a").MergeToolAdditions {
		t.Fatal("Provider 隔离调试不应默认启用工具合并")
	}
}

func TestMatchRouteEncryptedContentPolicy(t *testing.T) {
	cfg := baseConfig()
	on, off := true, false
	cfg.Providers["alpha"].StripEncryptedContent = true // 默认协议为 anthropic
	cfg.Providers["beta"].Format = "openai-responses"
	cfg.Providers["beta"].EncryptedContentPolicy = "smart"
	cfg.Routes = []config.Route{{Match: "*", Targets: []config.Target{
		{Provider: "alpha", Model: "a", Format: "openai-responses"},
		{Provider: "alpha", Model: "b", Format: "openai-responses", StripEncryptedContent: &off},
		{Provider: "alpha", Model: "c", StripEncryptedContent: &on},
		{Provider: "beta", Model: "d"},
		{Provider: "beta", Model: "e", StripEncryptedContent: &on},
		{Provider: "beta", Model: "f", StripEncryptedContent: &off},
		{Provider: "beta", Model: "g", EncryptedContentPolicy: "preserve"},
		{Provider: "beta", Model: "h", Format: "gemini", EncryptedContentPolicy: "strip"},
		{Provider: "alpha", Model: "i", Format: "openai-responses", EncryptedContentPolicy: "smart", StripEncryptedContent: &off},
	}}}
	candidates := MatchRoute("client", cfg).Candidates
	for i, want := range []string{"strip", "preserve", "preserve", "smart", "strip", "preserve", "preserve", "preserve", "smart"} {
		if got := candidates[i].EncryptedContentPolicy; got != want {
			t.Errorf("候选 %d 的历史推理密文策略为 %q，应为 %q", i, got, want)
		}
	}
	p := config.ProviderWithFormat(cfg.Providers["alpha"], "openai-responses")
	if CandidateForProvider(p, "m").EncryptedContentPolicy != "strip" || CandidateForProvider(cfg.Providers["alpha"], "m").EncryptedContentPolicy != "preserve" {
		t.Fatal("隔离调试应按最终上游协议判断是否启用")
	}
	p.EncryptedContentPolicy = "smart"
	if CandidateForProvider(p, "m").EncryptedContentPolicy != "smart" {
		t.Fatal("同层显式策略应优先于旧开关")
	}
	if CandidateForProvider(&config.Provider{Format: "openai-responses"}, "m").EncryptedContentPolicy != "preserve" {
		t.Fatal("默认保留密文")
	}
}

func TestMatchRouteMaxReasoningEffortPriority(t *testing.T) {
	cfg := baseConfig()
	cfg.Providers["alpha"].MaxReasoningEffort = "high"
	cfg.Routes = []config.Route{{Match: "*", Targets: []config.Target{
		{Provider: "alpha", Model: "a", MaxReasoningEffort: "medium"},
		{Provider: "alpha", Model: "b"},
	}}}
	matched := MatchRoute("requested", cfg)
	if matched == nil || len(matched.Candidates) != 2 {
		t.Fatalf("期望命中 2 个候选: %#v", matched)
	}
	if got := matched.Candidates[0].MaxReasoningEffort; got != "medium" {
		t.Fatalf("候选 0 应由 target 覆盖为 medium，实际 = %q", got)
	}
	if got := matched.Candidates[1].MaxReasoningEffort; got != "high" {
		t.Fatalf("候选 1 应继承 provider 的 high，实际 = %q", got)
	}
	if got := CandidateForProvider(cfg.Providers["alpha"], "a").MaxReasoningEffort; got != "high" {
		t.Fatalf("Provider 隔离调试应继承 provider 的 high，实际 = %q", got)
	}
}

func TestMatchRouteExtraBodyNilWhenUnset(t *testing.T) {
	cfg := baseConfig()
	cfg.Routes = []config.Route{{Match: "*", Provider: "alpha", Model: "upstream"}}
	m := MatchRoute("requested", cfg)
	if m == nil {
		t.Fatal("期望命中路由")
	}
	if m.Candidates[0].ExtraBody != nil {
		t.Fatalf("三层都未配置时 ExtraBody 应为 nil，实际 %#v", m.Candidates[0].ExtraBody)
	}
}

func TestOneMSuffixOverridesContextWindowButNotMaxTokens(t *testing.T) {
	window := 200000
	maxTokens := 8192
	cfg := baseConfig()
	cfg.Providers["alpha"].ContextWindow = &window
	cfg.Providers["alpha"].MaxTokens = &maxTokens
	cfg.Routes = []config.Route{{Match: "model", Provider: "alpha", Model: "upstream"}}

	m := MatchRoute("model[1m]", cfg)
	if m == nil {
		t.Fatal("带后缀的模型应命中精确路由")
	}
	if got := m.Candidates[0].ContextWindow; got == nil || *got != OneMContextWindow {
		t.Fatalf("ContextWindow = %#v，期望 %d", got, OneMContextWindow)
	}
	if got := m.Candidates[0].MaxTokens; got == nil || *got != maxTokens {
		t.Fatalf("MaxTokens = %#v，期望保持 %d", got, maxTokens)
	}
}

func TestMatchRouteSkipsUndefinedProviderAndFallsThrough(t *testing.T) {
	cfg := baseConfig()
	cfg.Routes = []config.Route{
		{Match: "*", Targets: []config.Target{{Provider: "missing", Model: "m"}}},
		{Match: "*", Provider: "beta", Model: "m-beta"},
	}

	m := MatchRoute("x", cfg)
	if m == nil {
		t.Fatal("首条路由候选全部无效时应继续匹配后续路由，实际为 nil")
	}
	if got := m.Candidates[0].Provider.Name; got != "beta" {
		t.Errorf("命中 provider = %q, 期望 beta", got)
	}
}

func TestMatchRouteVisionProviderIsCopied(t *testing.T) {
	cfg := baseConfig()
	cfg.Routes = []config.Route{{
		Match:    "*",
		Provider: "alpha",
		Model:    "m",
		Vision:   &config.Vision{Provider: "beta", Model: "vision-model"},
	}}

	m := MatchRoute("x", cfg)
	if m == nil {
		t.Fatal("期望命中路由，实际为 nil")
	}
	if m.VisionProvider == nil {
		t.Fatal("VisionProvider 为 nil，期望非 nil")
	}
	if m.VisionProvider == cfg.Providers["beta"] {
		t.Error("VisionProvider 必须是值拷贝，实际与配置共享指针")
	}
	if m.VisionModel != "vision-model" {
		t.Errorf("VisionModel = %q, 期望 vision-model", m.VisionModel)
	}
}

func TestMatchRouteNoMatchReturnsNil(t *testing.T) {
	cfg := baseConfig()
	cfg.Routes = []config.Route{{Match: "gpt-*", Provider: "alpha", Model: "m"}}

	if m := MatchRoute("claude-opus", cfg); m != nil {
		t.Errorf("未命中时应返回 nil，实际 = %+v", m)
	}
}

func TestMatchRouteCaseInsensitive(t *testing.T) {
	cfg := baseConfig()
	cfg.Routes = []config.Route{{Match: "Claude-*", Provider: "alpha", Model: "m"}}

	if m := MatchRoute("CLAUDE-opus-4", cfg); m == nil {
		t.Error("路由匹配应大小写不敏感，实际未命中")
	}
}

func TestResolveAPIKeyWithSource(t *testing.T) {
	tests := []struct {
		name       string
		provider   *config.Provider
		headers    map[string]string
		wantKey    string
		wantSource string
	}{
		{
			name:       "provider 配置优先",
			provider:   &config.Provider{APIKey: "sk-provider"},
			headers:    map[string]string{"x-api-key": "sk-header"},
			wantKey:    "sk-provider",
			wantSource: "provider",
		},
		{
			name:       "回落到 x-api-key",
			provider:   &config.Provider{},
			headers:    map[string]string{"x-api-key": "sk-header"},
			wantKey:    "sk-header",
			wantSource: "x-api-key",
		},
		{
			name:       "回落到 Bearer",
			provider:   &config.Provider{},
			headers:    map[string]string{"authorization": "Bearer sk-bearer"},
			wantKey:    "sk-bearer",
			wantSource: "authorization",
		},
		{
			name:       "Bearer 大小写不敏感",
			provider:   &config.Provider{},
			headers:    map[string]string{"authorization": "BEARER sk-upper"},
			wantKey:    "sk-upper",
			wantSource: "authorization",
		},
		{
			name:       "无前缀的 authorization 原样取用",
			provider:   &config.Provider{},
			headers:    map[string]string{"authorization": "sk-raw"},
			wantKey:    "sk-raw",
			wantSource: "authorization",
		},
		{
			name:       "全部缺失",
			provider:   &config.Provider{},
			headers:    nil,
			wantKey:    "",
			wantSource: "none",
		},
		{
			// 现有行为：先 TrimSpace 再判前缀，"Bearer " 会被收缩成 "Bearer"，
			// 不再匹配 "bearer " 前缀，于是整体当作不带前缀的 key 取用。
			name:       "只有 Bearer 前缀无内容时整体当作 key",
			provider:   &config.Provider{},
			headers:    map[string]string{"authorization": "Bearer "},
			wantKey:    "Bearer",
			wantSource: "authorization",
		},
		{
			name:       "Bearer 前缀后为空格填充",
			provider:   &config.Provider{},
			headers:    map[string]string{"authorization": "Bearer  "},
			wantKey:    "Bearer",
			wantSource: "authorization",
		},
		{
			name:       "authorization 仅空白视为缺失",
			provider:   &config.Provider{},
			headers:    map[string]string{"authorization": "   "},
			wantKey:    "",
			wantSource: "none",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := http.Header{}
			for k, v := range tt.headers {
				h.Set(k, v)
			}
			gotKey, gotSource := ResolveAPIKeyWithSource(tt.provider, h)
			if gotKey != tt.wantKey {
				t.Errorf("key = %q, 期望 %q", gotKey, tt.wantKey)
			}
			if gotSource != tt.wantSource {
				t.Errorf("source = %q, 期望 %q", gotSource, tt.wantSource)
			}
			if plain := ResolveAPIKey(tt.provider, h); plain != tt.wantKey {
				t.Errorf("ResolveAPIKey = %q, 期望 %q", plain, tt.wantKey)
			}
		})
	}
}

func TestGlobMatch(t *testing.T) {
	tests := []struct {
		pattern string
		input   string
		want    bool
	}{
		{"*", "anything", true},
		{"claude-*", "claude-opus-4", true},
		{"claude-*", "gpt-4", false},
		{"gpt-?", "gpt-4", true},
		{"gpt-?", "gpt-40", false},
		{"*-turbo", "gpt-4-turbo", true},
		{"a*b*c", "axxbyyc", true},
		{"a*b*c", "axxbyy", false},
		{"exact", "exact", true},
		{"exact", "exactly", false},
		{"**", "anything", true},
		{"", "", true},
		{"", "x", false},
	}

	for _, tt := range tests {
		if got := globMatch(tt.pattern, tt.input); got != tt.want {
			t.Errorf("globMatch(%q, %q) = %v, 期望 %v", tt.pattern, tt.input, got, tt.want)
		}
	}
}

// TestMatchRouteMaxTokensPrecedence 验证 maxTokens 三层优先级：target > route > provider。
func TestMatchRouteMaxTokensPrecedence(t *testing.T) {
	intp := func(v int) *int { return &v }

	tests := []struct {
		name         string
		providerMax  *int
		routeMax     *int
		targetMax    *int
		wantResolved *int
	}{
		{name: "三层都没配则不覆盖"},
		{name: "只有 provider", providerMax: intp(8192), wantResolved: intp(8192)},
		{name: "route 盖 provider", providerMax: intp(8192), routeMax: intp(16384), wantResolved: intp(16384)},
		{name: "target 盖 route 与 provider", providerMax: intp(8192), routeMax: intp(16384), targetMax: intp(32768), wantResolved: intp(32768)},
		{name: "target 盖 provider（无 route）", providerMax: intp(8192), targetMax: intp(65536), wantResolved: intp(65536)},
		{name: "只有 route", routeMax: intp(4096), wantResolved: intp(4096)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := baseConfig()
			cfg.Providers["alpha"].MaxTokens = tt.providerMax
			cfg.Routes = []config.Route{{
				Match:     "claude-*",
				MaxTokens: tt.routeMax,
				Targets: []config.Target{
					{Provider: "alpha", Model: "upstream-a", MaxTokens: tt.targetMax},
				},
			}}

			m := MatchRoute("claude-opus-4", cfg)
			if m == nil {
				t.Fatal("期望命中路由，实际为 nil")
			}
			got := m.Candidates[0].MaxTokens
			switch {
			case tt.wantResolved == nil && got != nil:
				t.Fatalf("MaxTokens = %d，期望 nil（不覆盖）", *got)
			case tt.wantResolved != nil && got == nil:
				t.Fatalf("MaxTokens = nil，期望 %d", *tt.wantResolved)
			case tt.wantResolved != nil && *got != *tt.wantResolved:
				t.Fatalf("MaxTokens = %d，期望 %d", *got, *tt.wantResolved)
			}
		})
	}
}

// 单目标写法（provider + model，无 targets）下 route 级 maxTokens 必须生效——
// 那是单目标路由唯一能设该值的地方。
func TestMatchRouteSingleTargetUsesRouteMaxTokens(t *testing.T) {
	value := 16384
	cfg := baseConfig()
	cfg.Routes = []config.Route{{Match: "claude-*", Provider: "alpha", Model: "upstream-a", MaxTokens: &value}}

	m := MatchRoute("claude-opus-4", cfg)
	if m == nil {
		t.Fatal("期望命中路由，实际为 nil")
	}
	got := m.Candidates[0].MaxTokens
	if got == nil || *got != 16384 {
		t.Fatalf("单目标路由 MaxTokens = %v，期望 16384", got)
	}
}

func routerBoolPtr(v bool) *bool { return &v }

// TestMatchRouteKeepsDisabledCandidates 锁住一条刻意的设计：router 不剔除被禁用的候选。
//
// 在这里剔除会让候选列表变空、静默 continue 到下一条路由，请求最终落到 catch-all 上
// 一个完全不相关的模型，且日志里看不出发生过什么。过滤必须留在 main.go 的候选循环，
// 那里能记 AttemptDetail(provider_disabled) 并给出 503 all_candidates_disabled 终态。
func TestMatchRouteKeepsDisabledCandidates(t *testing.T) {
	cfg := baseConfig()
	cfg.Providers["alpha"].Enabled = routerBoolPtr(false)
	cfg.Routes = []config.Route{
		{Match: "claude-*", Targets: []config.Target{
			{Provider: "alpha", Model: "m-alpha"},
			{Provider: "beta", Model: "m-beta"},
		}},
		{Match: "*", Provider: "gamma", Model: "m-gamma"},
	}

	m := MatchRoute("claude-opus-4", cfg)
	if m == nil {
		t.Fatal("期望命中首条路由，实际为 nil")
	}
	if len(m.Candidates) != 2 {
		t.Fatalf("候选数 = %d, 期望 2（禁用候选也要保留）", len(m.Candidates))
	}
	if got := m.Candidates[0].Provider.Name; got != "alpha" {
		t.Errorf("首个候选 = %q, 期望 alpha（顺序不因禁用改变）", got)
	}
	if m.Candidates[0].Provider.IsEnabled() {
		t.Error("首个候选应带着禁用状态传给 main.go")
	}
	if m.RouteMatch != "claude-*" {
		t.Errorf("RouteMatch = %q, 期望 claude-*（不得因禁用落到 catch-all）", m.RouteMatch)
	}
}

func TestMatchRouteIndexPreservesDisabledTargets(t *testing.T) {
	cfg := baseConfig()
	cfg.Routes = []config.Route{
		{Match: "claude-*", Targets: []config.Target{
			{Provider: "alpha", Model: "m1", Enabled: routerBoolPtr(false)},
			{Provider: "alpha", Model: "m2"},
		}},
		{Match: "*", Provider: "beta", Model: "fallback"},
	}
	for _, disabled := range []bool{false, true} {
		cfg.Routes[0].Targets[1].Enabled = routerBoolPtr(!disabled)
		m, index := MatchRouteIndex("claude-test", cfg)
		if index != 0 || m == nil || len(m.Candidates) != 2 {
			t.Fatalf("禁用候选改变了路由或下标：%d，%+v", index, m)
		}
		first, second := m.Candidates[0], m.Candidates[1]
		if !first.Disabled || !first.Provider.IsEnabled() || first.TargetModel != "m1" || second.Disabled != disabled || second.TargetModel != "m2" {
			t.Fatalf("候选状态或顺序错误：%+v", m.Candidates)
		}
	}
}

// TestMatchRouteAllCandidatesDisabledStillMatches 单目标路由的唯一目标被禁用时，
// 仍返回该路由而不是继续往下匹配：main.go 据此给出 503，而不是把请求打到别的模型。
func TestMatchRouteAllCandidatesDisabledStillMatches(t *testing.T) {
	cfg := baseConfig()
	cfg.Providers["alpha"].Enabled = routerBoolPtr(false)
	cfg.Routes = []config.Route{
		{Match: "claude-*", Provider: "alpha", Model: "m-alpha"},
		{Match: "*", Provider: "beta", Model: "m-beta"},
	}

	m := MatchRoute("claude-opus-4", cfg)
	if m == nil {
		t.Fatal("唯一候选被禁用时仍应命中该路由，实际为 nil")
	}
	if m.RouteMatch != "claude-*" {
		t.Fatalf("RouteMatch = %q, 期望 claude-*", m.RouteMatch)
	}
	if len(m.Candidates) != 1 || m.Candidates[0].Provider.IsEnabled() {
		t.Fatalf("期望保留 1 个禁用候选，实际 %d 个", len(m.Candidates))
	}
}

// TestMatchRouteDisabledVisionProviderSetsFlag vision 不走候选循环，禁用只能在
// router 处理：置空 VisionProvider 并标记 VisionDisabled，让 main.go 把图片记为
// 识别失败（软降级），而不是拿一个禁用的上游去发翻译请求。
func TestMatchRouteDisabledVisionProviderSetsFlag(t *testing.T) {
	cfg := baseConfig()
	cfg.Providers["beta"].Enabled = routerBoolPtr(false)
	cfg.Routes = []config.Route{{
		Match:    "*",
		Provider: "alpha",
		Model:    "m",
		Vision:   &config.Vision{Provider: "beta", Model: "vision-model"},
	}}

	m := MatchRoute("x", cfg)
	if m == nil {
		t.Fatal("期望命中路由，实际为 nil")
	}
	if m.VisionProvider != nil {
		t.Error("vision provider 被禁用时 VisionProvider 必须为 nil")
	}
	if !m.VisionDisabled {
		t.Error("VisionDisabled 应为 true")
	}
	// 模型名仍要带出来：软降级的日志与指标要能说清「本来该用哪个视觉模型」。
	if m.VisionModel != "vision-model" {
		t.Errorf("VisionModel = %q, 期望 vision-model", m.VisionModel)
	}
	// 主候选不受影响，请求照常转发（带原始图片块）。
	if len(m.Candidates) != 1 || m.Candidates[0].Provider.Name != "alpha" {
		t.Fatalf("主候选被 vision 禁用影响了: %+v", m.Candidates)
	}
}

// TestMatchRouteEnabledVisionProviderNotFlagged 反向锁：vision provider 启用时
// 不得误标 VisionDisabled，否则每个带图请求都会被记成识别失败。
func TestMatchRouteEnabledVisionProviderNotFlagged(t *testing.T) {
	cfg := baseConfig()
	cfg.Routes = []config.Route{{
		Match:    "*",
		Provider: "alpha",
		Model:    "m",
		Vision:   &config.Vision{Provider: "beta", Model: "vision-model"},
	}}

	m := MatchRoute("x", cfg)
	if m == nil {
		t.Fatal("期望命中路由，实际为 nil")
	}
	if m.VisionDisabled {
		t.Error("vision provider 启用时不应标记 VisionDisabled")
	}
	if m.VisionProvider == nil {
		t.Fatal("VisionProvider 应非 nil")
	}
}

func TestTokenEstimatorInheritance(t *testing.T) {
	cfg := baseConfig()
	p := cfg.Providers["alpha"]
	if CandidateForProvider(p, "m").TokenEstimator != config.TokenEstimatorHeuristic {
		t.Fatal("默认应为字符估算")
	}
	p.TokenEstimator = config.TokenEstimatorO200K
	if CandidateForProvider(p, "m").TokenEstimator != config.TokenEstimatorO200K {
		t.Fatal("隔离调试未使用提供商设置")
	}
	window := 256000
	cfg.Routes = []config.Route{{Match: "*", TokenEstimator: config.TokenEstimatorHeuristic, Targets: []config.Target{
		{Provider: "alpha", Model: "a", ContextWindow: &window},
		{Provider: "alpha", Model: "b", ContextWindow: &window, TokenEstimator: config.TokenEstimatorO200K},
	}}}
	m := MatchRoute("m[1M]", cfg)
	if a, b := m.Candidates[0], m.Candidates[1]; a.TokenEstimator != config.TokenEstimatorHeuristic || *a.ContextWindow != OneMContextWindow || b.TokenEstimator != config.TokenEstimatorO200K || *b.ContextWindow != window {
		t.Fatal("窗口或计数模式覆盖不正确")
	}
}

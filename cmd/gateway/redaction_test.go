package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"ai-gateway/internal/breaker"
	"ai-gateway/internal/config"
	"ai-gateway/internal/metrics"
	"ai-gateway/internal/providerhealth"
	"ai-gateway/internal/queue"
	"ai-gateway/internal/redaction"
)

var redactionPlaceholderRE = regexp.MustCompile(`__AIGW_[A-Z0-9_]+_[0-9a-f]{8}__`)

func redactionIntPtr(v int) *int { return &v }

func redactionBoolPtr(v bool) *bool { return &v }

func redactionStandardPolicy() *config.RedactionPolicy {
	return &config.RedactionPolicy{
		InjectPreserveHint: redactionBoolPtr(false),
		Categories: map[string]string{
			config.RedactionCategoryAPIKey: config.RedactionActionMask,
			config.RedactionCategoryIP:     config.RedactionActionMask,
			config.RedactionCategoryEmail:  config.RedactionActionMask,
		},
	}
}

func redactionBaseConfig(providers map[string]*config.Provider, targets []config.Target, policyName string, policy *config.RedactionPolicy) *config.Config {
	return &config.Config{
		Host:                      "127.0.0.1",
		Port:                      7789,
		Timeout:                   2000,
		StreamActivityTimeout:     2000,
		DirectMode:                true,
		DirectTimeoutNoStream:     2000,
		DirectTimeoutStreamHeader: 2000,
		DirectTimeoutStreamActive: 2000,
		Providers:                 providers,
		Routes: []config.Route{{
			Match:   "*",
			Targets: targets,
		}},
		Redaction: config.RedactionConfig{
			Enabled:       true,
			DefaultPolicy: policyName,
			Policies: map[string]*config.RedactionPolicy{
				policyName: policy,
			},
		},
	}
}

func newRedactionTestServer(t *testing.T, cfg *config.Config) *server {
	t.Helper()
	srv := &server{
		cfg:               cfg,
		qm:                queue.NewManager(),
		resolveHTTPClient: testClientResolver(http.DefaultClient),
		metrics:           metrics.NewCollector(50),
		providerHealth:    providerhealth.NewChecker(),
		breaker:           breaker.New(breakerSettings(cfg)),
	}
	srv.redaction = newRedactionManager(srv.metrics)
	if err := srv.redaction.Reconcile(cfg, nil); err != nil {
		t.Fatalf("Reconcile 失败: %v", err)
	}
	return srv
}

func redactionPostInference(srv *server, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.handle(rec, req)
	return rec
}

func openAIChatOKResponse(content string) string {
	payload, _ := json.Marshal(map[string]any{
		"id":      "chatcmpl-test",
		"object":  "chat.completion",
		"created": 1,
		"model":   "upstream",
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": content},
			"finish_reason": "stop",
		}},
	})
	return string(payload)
}

func TestRedactionDisabledAndTrustedProviderSkip(t *testing.T) {
	t.Run("全局关闭明文转发", func(t *testing.T) {
		var got atomic.Value
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			got.Store(string(body))
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, openAIChatOKResponse("ok"))
		}))
		defer upstream.Close()
		cfg := redactionBaseConfig(
			map[string]*config.Provider{"public": {Name: "public", BaseURL: upstream.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000}},
			[]config.Target{{Provider: "public", Model: "upstream"}},
			"standard", redactionStandardPolicy(),
		)
		cfg.Redaction.Enabled = false
		srv := newRedactionTestServer(t, cfg)
		rec := redactionPostInference(srv, "/v1/chat/completions",
			`{"model":"client-model","messages":[{"role":"user","content":"host 10.0.1.24 key sk-proj-1234567890abcdef"}]}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status/body = %d/%s", rec.Code, rec.Body.String())
		}
		if body, _ := got.Load().(string); !strings.Contains(body, "10.0.1.24") || !strings.Contains(body, "sk-proj-1234567890abcdef") {
			t.Fatalf("全局关闭时上游应收到明文，实际: %s", body)
		}
		if h := rec.Header().Get("x-ai-gateway-redaction"); h != "" {
			t.Fatalf("全局关闭不应设置脱敏头: %q", h)
		}
		logs := srv.metrics.Logs(metrics.LogFilter{Limit: 1})
		if len(logs) != 1 || logs[0].Redaction != nil {
			t.Fatalf("全局关闭不应记录脱敏摘要: %#v", logs)
		}
	})

	t.Run("可信Provider绑定off跳过脱敏", func(t *testing.T) {
		var got atomic.Value
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			got.Store(string(body))
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, openAIChatOKResponse("ok"))
		}))
		defer upstream.Close()
		provider := &config.Provider{
			Name: "trusted", BaseURL: upstream.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000,
			Redaction: &config.RedactionBinding{Mode: config.RedactionModeOff},
		}
		cfg := redactionBaseConfig(
			map[string]*config.Provider{"trusted": provider},
			[]config.Target{{Provider: "trusted", Model: "upstream"}},
			"standard", redactionStandardPolicy(),
		)
		srv := newRedactionTestServer(t, cfg)
		rec := redactionPostInference(srv, "/v1/chat/completions",
			`{"model":"client-model","messages":[{"role":"user","content":"host 10.0.1.24"}]}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status/body = %d/%s", rec.Code, rec.Body.String())
		}
		if body, _ := got.Load().(string); !strings.Contains(body, "10.0.1.24") {
			t.Fatalf("可信 Provider 应收到明文，实际: %s", body)
		}
		if h := rec.Header().Get("x-ai-gateway-redaction"); h != "" {
			t.Fatalf("跳过脱敏不应设置脱敏头: %q", h)
		}
		logs := srv.metrics.Logs(metrics.LogFilter{Limit: 1})
		if len(logs) != 1 || logs[0].Redaction != nil {
			t.Fatalf("跳过脱敏不应记录摘要: %#v", logs)
		}
	})
}

func TestRedactionMaskRestoreNonStreamAndVaultFallback(t *testing.T) {
	const secret = "sk-proj-1234567890abcdef"
	var mu sync.Mutex
	var lastRequest string
	var lastPlaceholder string
	var wantPrevious bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		lastRequest = string(body)
		placeholder := redactionPlaceholderRE.FindString(lastRequest)
		if placeholder != "" {
			lastPlaceholder = placeholder
		} else if wantPrevious {
			placeholder = lastPlaceholder
		}
		mu.Unlock()
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, openAIChatOKResponse("echo "+placeholder))
	}))
	defer upstream.Close()

	cfg := redactionBaseConfig(
		map[string]*config.Provider{"public": {Name: "public", BaseURL: upstream.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000}},
		[]config.Target{{Provider: "public", Model: "upstream"}},
		"standard", redactionStandardPolicy(),
	)
	srv := newRedactionTestServer(t, cfg)

	rec := redactionPostInference(srv, "/v1/chat/completions",
		`{"model":"client-model","messages":[{"role":"user","content":"my key `+secret+`"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("首次请求 status/body = %d/%s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	body1 := lastRequest
	mu.Unlock()
	if strings.Contains(body1, secret) {
		t.Fatalf("上游请求不应包含明文密钥: %s", body1)
	}
	if !redactionPlaceholderRE.MatchString(body1) {
		t.Fatalf("上游请求缺少占位符: %s", body1)
	}
	if !strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("非流式响应应还原明文密钥，实际: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "__AIGW_") {
		t.Fatalf("响应不应残留占位符: %s", rec.Body.String())
	}
	if h := rec.Header().Get("x-ai-gateway-redaction"); h != "applied" {
		t.Fatalf("x-ai-gateway-redaction = %q, 期望 applied", h)
	}
	if h := rec.Header().Get("x-ai-gateway-redaction-hits"); h == "" || h == "0" {
		t.Fatalf("x-ai-gateway-redaction-hits = %q, 期望正数", h)
	}
	if srv.redaction.VaultLen() == 0 {
		t.Fatal("脱敏后 Vault 应有条目")
	}
	logs := srv.metrics.Logs(metrics.LogFilter{Limit: 1})
	if len(logs) != 1 || logs[0].Redaction == nil {
		t.Fatalf("请求日志缺少脱敏摘要: %#v", logs)
	}
	summary := logs[0].Redaction
	if !summary.Applied || summary.HitCount < 1 || summary.KindCounts["API_KEY"] < 1 || summary.RestoredCount < 1 {
		t.Fatalf("脱敏摘要字段异常: %#v", summary)
	}
	encodedLog, _ := json.Marshal(logs[0])
	if strings.Contains(string(encodedLog), secret) {
		t.Fatalf("请求日志泄露明文: %s", encodedLog)
	}

	// 第二轮：请求不含敏感值，上游引用上一轮占位符应由进程级 Vault 兜底还原。
	mu.Lock()
	wantPrevious = true
	mu.Unlock()
	rec2 := redactionPostInference(srv, "/v1/chat/completions",
		`{"model":"client-model","messages":[{"role":"user","content":"repeat it"}]}`)
	if rec2.Code != http.StatusOK {
		t.Fatalf("第二轮 status/body = %d/%s", rec2.Code, rec2.Body.String())
	}
	if !strings.Contains(rec2.Body.String(), secret) {
		t.Fatalf("跨轮 Vault 兜底还原失败，响应: %s", rec2.Body.String())
	}
	logs2 := srv.metrics.Logs(metrics.LogFilter{Limit: 1})
	if len(logs2) != 1 || logs2[0].Redaction == nil || logs2[0].Redaction.RestoredCount < 1 {
		t.Fatalf("第二轮应记录 Vault 还原计数: %#v", logs2)
	}

	// 历史消息同时携带有效和无效占位符：只移除后者，不能还原明文发给上游。
	valid := redactionPlaceholderRE.FindString(body1)
	rec3 := redactionPostInference(srv, "/v1/chat/completions",
		`{"model":"client-model","messages":[{"role":"assistant","content":"`+valid+` __AIGW_API_KEY_deadbeef__"},{"role":"user","content":"password=__AIGW_REDACTED_PASSWORD__"}]}`)
	mu.Lock()
	body3 := lastRequest
	mu.Unlock()
	if !strings.Contains(body3, valid) || strings.Contains(body3, secret) || strings.Count(body3, "__AIGW_") != 1 || strings.Count(body3, "已移除无效脱敏占位符") != 2 {
		t.Fatalf("历史消息应只保留有效占位符: %s", body3)
	}
	if rec3.Code != http.StatusOK || !strings.Contains(rec3.Body.String(), secret) || rec3.Header().Get("x-ai-gateway-redaction-hits") != "" {
		t.Fatalf("清理历史标记不应计入新命中或影响还原: %d/%s", rec3.Code, rec3.Body.String())
	}
}

func TestRedactionMaskRestoreStream(t *testing.T) {
	const secret = "sk-proj-1234567890abcdef"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		placeholder := redactionPlaceholderRE.FindString(string(body))
		w.Header().Set("content-type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		events := []string{
			`data: {"id":"chunk-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"key "},"finish_reason":null}]}`,
			`data: {"id":"chunk-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"` + placeholder + `"},"finish_reason":null}]}`,
			`data: {"id":"chunk-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":" end"},"finish_reason":null}]}`,
			`data: {"id":"chunk-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		}
		for _, ev := range events {
			if _, err := io.WriteString(w, ev+"\n\n"); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer upstream.Close()

	cfg := redactionBaseConfig(
		map[string]*config.Provider{"public": {Name: "public", BaseURL: upstream.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000}},
		[]config.Target{{Provider: "public", Model: "upstream"}},
		"standard", redactionStandardPolicy(),
	)
	srv := newRedactionTestServer(t, cfg)
	rec := redactionPostInference(srv, "/v1/chat/completions",
		`{"model":"client-model","stream":true,"messages":[{"role":"user","content":"key `+secret+`"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status/body = %d/%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("流式响应应还原明文密钥，实际: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "__AIGW_") {
		t.Fatalf("流式响应不应残留占位符: %s", rec.Body.String())
	}
	logs := srv.metrics.Logs(metrics.LogFilter{Limit: 1})
	if len(logs) != 1 || logs[0].Redaction == nil || logs[0].Redaction.RestoredCount < 1 {
		t.Fatalf("流式请求应记录还原计数: %#v", logs)
	}
}

func TestRedactionOrphanToolPlaceholderBlocked(t *testing.T) {
	t.Run("普通回复只记录发现不阻断", func(t *testing.T) {
		const orphanPlaceholder = "__AIGW_PASSWORD_deadbeef__"
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, openAIChatOKResponse(orphanPlaceholder))
		}))
		defer upstream.Close()
		cfg := redactionBaseConfig(
			map[string]*config.Provider{"public": {Name: "public", BaseURL: upstream.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000}},
			[]config.Target{{Provider: "public", Model: "upstream"}},
			"standard", redactionStandardPolicy(),
		)
		srv := newRedactionTestServer(t, cfg)
		rec := redactionPostInference(srv, "/v1/chat/completions",
			`{"model":"client-model","messages":[{"role":"user","content":"key sk-proj-1234567890abcdef"}]}`)
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), orphanPlaceholder) || !strings.Contains(rec.Body.String(), "[无法还原的脱敏内容]") {
			t.Fatalf("普通文本孤儿应替换后放行，status/body = %d/%s", rec.Code, rec.Body.String())
		}
		logs := srv.metrics.Logs(metrics.LogFilter{Limit: 1})
		if len(logs) != 1 || logs[0].Redaction == nil {
			t.Fatalf("缺少请求日志: %#v", logs)
		}
		if logs[0].Redaction.OrphanCount != 1 || logs[0].Redaction.OrphanAction != "block" || logs[0].Redaction.OrphanBlocked {
			t.Fatalf("普通文本孤儿摘要应仅记录发现、不应标记阻断: %#v", logs[0].Redaction)
		}
	})

	const orphanResponse = `{"id":"chatcmpl-test","object":"chat.completion","created":1,"model":"upstream","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"write_file","arguments":"{\"content\":\"__AIGW_API_KEY_deadbeef__\"}"}}]},"finish_reason":"tool_calls"}]}`

	t.Run("非流式502", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, orphanResponse)
		}))
		defer upstream.Close()
		cfg := redactionBaseConfig(
			map[string]*config.Provider{"public": {Name: "public", BaseURL: upstream.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000}},
			[]config.Target{{Provider: "public", Model: "upstream"}},
			"standard", redactionStandardPolicy(),
		)
		cfg.Breaker = config.Breaker{Enabled: true, ConsecutiveFailures: redactionIntPtr(1), OpenMs: redactionIntPtr(60000)}
		srv := newRedactionTestServer(t, cfg)
		rec := redactionPostInference(srv, "/v1/chat/completions",
			`{"model":"client-model","messages":[{"role":"user","content":"key sk-proj-1234567890abcdef"}]}`)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status/body = %d/%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "redaction_orphan_placeholder") {
			t.Fatalf("响应缺少 redaction_orphan_placeholder: %s", rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "__AIGW_") {
			t.Fatalf("502 错误不应回显占位符: %s", rec.Body.String())
		}
		logs := srv.metrics.Logs(metrics.LogFilter{Limit: 1})
		if len(logs) != 1 || logs[0].Redaction == nil {
			t.Fatalf("缺少请求日志: %#v", logs)
		}
		if logs[0].Redaction.OrphanCount < 1 || logs[0].Redaction.OrphanAction != "block" || !logs[0].Redaction.OrphanBlocked {
			t.Fatalf("孤儿摘要异常: %#v", logs[0].Redaction)
		}
		if state, ok := srv.breaker.Snapshot()["public"]; ok && state.State == breaker.StateOpen {
			t.Fatalf("孤儿占位符阻断不应触发熔断: %#v", state)
		}
	})

	t.Run("流式SSE错误", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("content-type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			events := []string{
				`data: {"id":"chunk-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"run","arguments":""}}]},"finish_reason":null}]}`,
				`data: {"id":"chunk-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"a\":\"__AIGW_API_KEY_deadbeef__\"}"}}]},"finish_reason":null}]}`,
				`data: {"id":"chunk-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
				`data: [DONE]`,
			}
			for _, ev := range events {
				_, _ = io.WriteString(w, ev+"\n\n")
				if flusher != nil {
					flusher.Flush()
				}
			}
		}))
		defer upstream.Close()
		cfg := redactionBaseConfig(
			map[string]*config.Provider{"public": {Name: "public", BaseURL: upstream.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000}},
			[]config.Target{{Provider: "public", Model: "upstream"}},
			"standard", redactionStandardPolicy(),
		)
		srv := newRedactionTestServer(t, cfg)
		rec := redactionPostInference(srv, "/v1/chat/completions",
			`{"model":"client-model","stream":true,"messages":[{"role":"user","content":"key sk-proj-1234567890abcdef"}]}`)
		if !strings.Contains(rec.Body.String(), "redaction_orphan_placeholder") {
			t.Fatalf("流式响应应包含 redaction_orphan_placeholder，实际: %s", rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "__AIGW_") {
			t.Fatalf("SSE 错误不应回显占位符: %s", rec.Body.String())
		}
		logs := srv.metrics.Logs(metrics.LogFilter{Limit: 1})
		if len(logs) != 1 || logs[0].Redaction == nil || logs[0].Redaction.OrphanCount < 1 || !logs[0].Redaction.OrphanBlocked {
			t.Fatalf("流式孤儿摘要异常: %#v", logs)
		}
	})
}

func TestRedactionBlockActionReturns400WithoutUpstream(t *testing.T) {
	var firstCalls, secondCalls atomic.Int32
	handler := func(counter *atomic.Int32) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			counter.Add(1)
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, openAIChatOKResponse("should-not-happen"))
		}
	}
	upstream1 := httptest.NewServer(handler(&firstCalls))
	defer upstream1.Close()
	upstream2 := httptest.NewServer(handler(&secondCalls))
	defer upstream2.Close()

	policy := &config.RedactionPolicy{
		InjectPreserveHint: redactionBoolPtr(false),
		Categories: map[string]string{
			config.RedactionCategoryAPIKey: config.RedactionActionBlock,
		},
	}
	cfg := redactionBaseConfig(
		map[string]*config.Provider{
			"a": {Name: "a", BaseURL: upstream1.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000},
			"b": {Name: "b", BaseURL: upstream2.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000},
		},
		[]config.Target{{Provider: "a", Model: "m-a"}, {Provider: "b", Model: "m-b"}},
		"blocker", policy,
	)
	cfg.Failover = config.Failover{Enabled: true, MaxAttempts: redactionIntPtr(2)}
	srv := newRedactionTestServer(t, cfg)
	rec := redactionPostInference(srv, "/v1/chat/completions",
		`{"model":"client-model","messages":[{"role":"user","content":"key sk-proj-1234567890abcdef"}]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status/body = %d/%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "redaction_blocked") {
		t.Fatalf("响应缺少 redaction_blocked: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "sk-proj-1234567890abcdef") {
		t.Fatalf("阻断消息泄露明文: %s", rec.Body.String())
	}
	if firstCalls.Load() != 0 || secondCalls.Load() != 0 {
		t.Fatalf("阻断请求不应发往任何上游: first=%d second=%d", firstCalls.Load(), secondCalls.Load())
	}
	if h := rec.Header().Get("x-ai-gateway-redaction"); h != "blocked" {
		t.Fatalf("x-ai-gateway-redaction = %q, 期望 blocked", h)
	}
	logs := srv.metrics.Logs(metrics.LogFilter{Limit: 1})
	if len(logs) != 1 || logs[0].Redaction == nil || !logs[0].Redaction.Blocked {
		t.Fatalf("日志摘要应标记 Blocked: %#v", logs)
	}
	if logs[0].Attempts != 0 {
		t.Fatalf("阻断不应消耗 maxAttempts: Attempts=%d", logs[0].Attempts)
	}
}

func TestRedactionLayer2FailClosedAndFailOpen(t *testing.T) {
	ner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "ner down", http.StatusInternalServerError)
	}))
	defer ner.Close()
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, openAIChatOKResponse("ok"))
	}))
	defer upstream.Close()

	makePolicy := func(failMode string) *config.RedactionPolicy {
		return &config.RedactionPolicy{
			InjectPreserveHint: redactionBoolPtr(false),
			FailMode:           failMode,
			Semantic: &config.RedactionSemanticConfig{
				Enabled:         true,
				Mode:            config.RedactionSemanticModeNERHTTP,
				Endpoint:        ner.URL,
				TimeoutMs:       redactionIntPtr(1000),
				FallbackToRules: false,
			},
		}
	}

	t.Run("默认FailClosed返回503", func(t *testing.T) {
		cfg := redactionBaseConfig(
			map[string]*config.Provider{"public": {Name: "public", BaseURL: upstream.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000}},
			[]config.Target{{Provider: "public", Model: "upstream"}},
			"semantic-closed", makePolicy(config.RedactionFailModeClosed),
		)
		srv := newRedactionTestServer(t, cfg)
		rec := redactionPostInference(srv, "/v1/chat/completions",
			`{"model":"client-model","messages":[{"role":"user","content":"hello world"}]}`)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status/body = %d/%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "redaction_failed") {
			t.Fatalf("响应缺少 redaction_failed: %s", rec.Body.String())
		}
		if upstreamCalls.Load() != 0 {
			t.Fatalf("Fail-Closed 不应发送上游请求: calls=%d", upstreamCalls.Load())
		}
		logs := srv.metrics.Logs(metrics.LogFilter{Limit: 1})
		if len(logs) != 1 || logs[0].Redaction == nil || !logs[0].Redaction.FailClosed {
			t.Fatalf("日志应标记 FailClosed: %#v", logs)
		}
		if logs[0].Attempts != 0 {
			t.Fatalf("Fail-Closed 不应消耗 maxAttempts: Attempts=%d", logs[0].Attempts)
		}
	})

	t.Run("显式failMode=open放行原请求", func(t *testing.T) {
		cfg := redactionBaseConfig(
			map[string]*config.Provider{"public": {Name: "public", BaseURL: upstream.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000}},
			[]config.Target{{Provider: "public", Model: "upstream"}},
			"semantic-open", makePolicy(config.RedactionFailModeOpen),
		)
		srv := newRedactionTestServer(t, cfg)
		rec := redactionPostInference(srv, "/v1/chat/completions",
			`{"model":"client-model","messages":[{"role":"user","content":"hello world"}]}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status/body = %d/%s", rec.Code, rec.Body.String())
		}
		if upstreamCalls.Load() != 1 {
			t.Fatalf("fail-open 应放行原请求: calls=%d", upstreamCalls.Load())
		}
	})
}

func TestRedactionRerouteLocalPlaintextAndFailClosed(t *testing.T) {
	t.Run("命中敏感信息转向本地明文目标", func(t *testing.T) {
		var publicCalls, localCalls atomic.Int32
		publicUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			publicCalls.Add(1)
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, openAIChatOKResponse("public"))
		}))
		defer publicUpstream.Close()
		var localBody atomic.Value
		localUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			localCalls.Add(1)
			body, _ := io.ReadAll(r.Body)
			localBody.Store(string(body))
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, openAIChatOKResponse("local-ok"))
		}))
		defer localUpstream.Close()

		policy := redactionStandardPolicy()
		policy.Reroute = &config.RedactionRerouteConfig{Enabled: true, Provider: "local", Model: "local-model"}
		cfg := redactionBaseConfig(
			map[string]*config.Provider{
				"public": {Name: "public", BaseURL: publicUpstream.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000},
				"local":  {Name: "local", BaseURL: localUpstream.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000},
			},
			[]config.Target{{Provider: "public", Model: "upstream"}},
			"standard", policy,
		)
		srv := newRedactionTestServer(t, cfg)
		rec := redactionPostInference(srv, "/v1/chat/completions",
			`{"model":"client-model","messages":[{"role":"user","content":"host is 10.0.1.24, old __AIGW_IP_deadbeef__"}]}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status/body = %d/%s", rec.Code, rec.Body.String())
		}
		if publicCalls.Load() != 0 {
			t.Fatalf("敏感请求不应发往公网候选: calls=%d", publicCalls.Load())
		}
		if localCalls.Load() != 1 {
			t.Fatalf("本地目标应收到 1 次请求: calls=%d", localCalls.Load())
		}
		body, _ := localBody.Load().(string)
		if !strings.Contains(body, "10.0.1.24") || !strings.Contains(body, "local-model") {
			t.Fatalf("本地目标应收到原始明文与分流模型，实际: %s", body)
		}
		if strings.Contains(body, "__AIGW_") || !strings.Contains(body, "已移除无效脱敏占位符") {
			t.Fatalf("本地分流重建请求后仍应清理孤儿占位符: %s", body)
		}
		if h := rec.Header().Get("x-ai-gateway-redaction"); h != "rerouted" {
			t.Fatalf("x-ai-gateway-redaction = %q, 期望 rerouted", h)
		}
		if !strings.Contains(rec.Body.String(), "local-ok") {
			t.Fatalf("客户端应收到本地目标响应: %s", rec.Body.String())
		}
		logs := srv.metrics.Logs(metrics.LogFilter{Limit: 1})
		if len(logs) != 1 || logs[0].Redaction == nil || logs[0].Redaction.ReroutedTo != "local/local-model" {
			t.Fatalf("日志应标记本地分流目标: %#v", logs)
		}
		if logs[0].Redaction.HitCount < 1 {
			t.Fatalf("分流摘要应记录命中数: %#v", logs[0].Redaction)
		}
	})

	t.Run("分流目标失败严格FailClosed不回退公网", func(t *testing.T) {
		var publicCalls, backupCalls atomic.Int32
		publicUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			publicCalls.Add(1)
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, openAIChatOKResponse("public"))
		}))
		defer publicUpstream.Close()
		backupUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			backupCalls.Add(1)
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, openAIChatOKResponse("backup"))
		}))
		defer backupUpstream.Close()
		closedLocal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
		localURL := closedLocal.URL
		closedLocal.Close()

		policy := redactionStandardPolicy()
		policy.Reroute = &config.RedactionRerouteConfig{Enabled: true, Provider: "local", Model: "local-model"}
		cfg := redactionBaseConfig(
			map[string]*config.Provider{
				"public": {Name: "public", BaseURL: publicUpstream.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000},
				"backup": {Name: "backup", BaseURL: backupUpstream.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000},
				"local":  {Name: "local", BaseURL: localURL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000},
			},
			[]config.Target{{Provider: "public", Model: "upstream"}, {Provider: "backup", Model: "backup"}},
			"standard", policy,
		)
		cfg.Failover = config.Failover{Enabled: true, MaxAttempts: redactionIntPtr(2)}
		srv := newRedactionTestServer(t, cfg)
		rec := redactionPostInference(srv, "/v1/chat/completions",
			`{"model":"client-model","messages":[{"role":"user","content":"host is 10.0.1.24"}]}`)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status/body = %d/%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "redaction_reroute_failed") {
			t.Fatalf("响应缺少 redaction_reroute_failed: %s", rec.Body.String())
		}
		if publicCalls.Load() != 0 || backupCalls.Load() != 0 {
			t.Fatalf("分流失败绝不回退公网候选: public=%d backup=%d", publicCalls.Load(), backupCalls.Load())
		}
		logs := srv.metrics.Logs(metrics.LogFilter{Limit: 1})
		if len(logs) != 1 || logs[0].Redaction == nil || !logs[0].Redaction.FailClosed {
			t.Fatalf("日志应标记 FailClosed: %#v", logs)
		}
		if logs[0].Attempts != 0 {
			t.Fatalf("分流失败不应消耗 maxAttempts: Attempts=%d", logs[0].Attempts)
		}
	})
}

func TestRedactionHotReloadUpdatesPolicyAndKeepsVault(t *testing.T) {
	const secret = "sk-proj-1234567890abcdef"
	var mu sync.Mutex
	var lastBody string
	var firstPlaceholder string
	echoPrevious := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		lastBody = string(body)
		placeholder := redactionPlaceholderRE.FindString(lastBody)
		if placeholder != "" && firstPlaceholder == "" {
			firstPlaceholder = placeholder
		}
		if echoPrevious && firstPlaceholder != "" {
			placeholder = firstPlaceholder
		}
		mu.Unlock()
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, openAIChatOKResponse("echo "+placeholder))
	}))
	defer upstream.Close()

	oldPolicy := &config.RedactionPolicy{
		InjectPreserveHint: redactionBoolPtr(false),
		CustomWords: []config.RedactionCustomWord{
			{Value: "NIGHTJAR", Action: config.RedactionActionMask},
		},
	}
	cfg := redactionBaseConfig(
		map[string]*config.Provider{"public": {Name: "public", BaseURL: upstream.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000}},
		[]config.Target{{Provider: "public", Model: "upstream"}},
		"standard", oldPolicy,
	)
	srv := newRedactionTestServer(t, cfg)
	vaultBefore := srv.redaction.vaultRef()
	rec := redactionPostInference(srv, "/v1/chat/completions",
		`{"model":"client-model","messages":[{"role":"user","content":"key `+secret+`"}]}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("首轮脱敏还原失败: %d/%s", rec.Code, rec.Body.String())
	}
	if srv.redaction.VaultLen() == 0 {
		t.Fatal("首轮后 Vault 应有条目")
	}

	newPolicy := &config.RedactionPolicy{
		InjectPreserveHint: redactionBoolPtr(false),
		CustomWords: []config.RedactionCustomWord{
			{Value: "FALCON", Action: config.RedactionActionMask},
		},
	}
	newCfg := redactionBaseConfig(
		map[string]*config.Provider{"public": {Name: "public", BaseURL: upstream.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000}},
		[]config.Target{{Provider: "public", Model: "upstream"}},
		"standard", newPolicy,
	)
	srv.applyRuntimeConfig(newCfg, "revision-2")
	if srv.redaction == nil || srv.redaction.vaultRef() != vaultBefore {
		t.Fatal("热重载不应替换 Vault 实例")
	}
	if srv.redaction.VaultLen() == 0 {
		t.Fatal("热重载不应清空 Vault 映射")
	}

	mu.Lock()
	echoPrevious = true
	mu.Unlock()
	rec2 := redactionPostInference(srv, "/v1/chat/completions",
		`{"model":"client-model","messages":[{"role":"user","content":"NIGHTJAR and FALCON"}]}`)
	if rec2.Code != http.StatusOK {
		t.Fatalf("热重载后请求失败: %d/%s", rec2.Code, rec2.Body.String())
	}
	mu.Lock()
	body2 := lastBody
	mu.Unlock()
	if !strings.Contains(body2, "NIGHTJAR") {
		t.Fatalf("新策略不应再遮蔽旧词 NIGHTJAR: %s", body2)
	}
	if !strings.Contains(body2, "__AIGW_TERM_") || strings.Contains(body2, `"FALCON"`) {
		t.Fatalf("新策略应遮蔽新词 FALCON: %s", body2)
	}
	if !strings.Contains(rec2.Body.String(), secret) {
		t.Fatalf("热重载后仍应能通过 Vault 还原首轮占位符: %s", rec2.Body.String())
	}
}

func TestRedactionAdminAPITestAndVaultClear(t *testing.T) {
	var upstreamBodies []string
	var mu sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		upstreamBodies = append(upstreamBodies, string(body))
		mu.Unlock()
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, openAIChatOKResponse("ok"))
	}))
	defer upstream.Close()

	cfg := redactionBaseConfig(
		map[string]*config.Provider{"public": {Name: "public", BaseURL: upstream.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000}},
		[]config.Target{{Provider: "public", Model: "upstream"}},
		"standard", redactionStandardPolicy(),
	)
	srv := newRedactionTestServer(t, cfg)

	// 试跑：不污染全局 Vault、不写请求日志。
	call := func(body, contentType, origin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789/api/redaction/test", strings.NewReader(body))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		srv.handle(rec, req)
		return rec
	}
	input := "key sk-proj-1234567890abcdef host 10.0.1.24"
	reqBody := `{"policy":"standard","text":"` + input + `","runSemantic":false}`
	rec := call(reqBody, "application/json", "http://127.0.0.1:7789")
	if rec.Code != http.StatusOK {
		t.Fatalf("试跑 status/body = %d/%s", rec.Code, rec.Body.String())
	}
	var resp redactionTestResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析试跑响应失败: %v body=%s", err, rec.Body.String())
	}
	if strings.Contains(resp.RedactedText, "sk-proj-1234567890abcdef") || strings.Contains(resp.RedactedText, "10.0.1.24") {
		t.Fatalf("redactedText 仍含明文: %s", resp.RedactedText)
	}
	if !strings.Contains(resp.RedactedText, "__AIGW_") {
		t.Fatalf("redactedText 缺少占位符: %s", resp.RedactedText)
	}
	if resp.RestoredText != input || !resp.RestoreExactMatch {
		t.Fatalf("试跑还原结果异常: restored=%q exact=%v", resp.RestoredText, resp.RestoreExactMatch)
	}
	if resp.Blocked {
		t.Fatalf("试跑不应被阻断: %+v", resp)
	}
	if len(resp.Matches) < 2 {
		t.Fatalf("试跑 matches 数量不足: %+v", resp.Matches)
	}
	if srv.redaction.VaultLen() != 0 {
		t.Fatalf("试跑不应污染全局 Vault: len=%d", srv.redaction.VaultLen())
	}
	if logs := srv.metrics.Logs(metrics.LogFilter{Limit: 10}); len(logs) != 0 {
		t.Fatalf("试跑不应写入请求日志: %#v", logs)
	}

	// 内联草稿策略与编译校验。
	inline := `{"inlinePolicy":{"injectPreserveHint":false,"customWords":[{"value":"NIGHTJAR","action":"mask"}]},"text":"secret NIGHTJAR here"}`
	rec = call(inline, "application/json", "http://127.0.0.1:7789")
	if rec.Code != http.StatusOK {
		t.Fatalf("内联试跑 status/body = %d/%s", rec.Code, rec.Body.String())
	}
	var inlineResp redactionTestResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &inlineResp)
	if !strings.Contains(inlineResp.RedactedText, "__AIGW_TERM_") || !inlineResp.RestoreExactMatch {
		t.Fatalf("内联试跑结果异常: %+v", inlineResp)
	}
	invalidInline := `{"inlinePolicy":{"customRules":[{"name":"BAD_RULE","pattern":"("}]},"text":"x"}`
	if rec := call(invalidInline, "application/json", "http://127.0.0.1:7789"); rec.Code != http.StatusBadRequest {
		t.Fatalf("非法内联策略应返回 400，实际 %d/%s", rec.Code, rec.Body.String())
	}
	if rec := call(`{"policy":"missing","text":"x"}`, "application/json", "http://127.0.0.1:7789"); rec.Code != http.StatusBadRequest {
		t.Fatalf("不存在的策略应返回 400，实际 %d/%s", rec.Code, rec.Body.String())
	}

	// 同源与媒体类型校验。
	if rec := call(reqBody, "application/json", "https://evil.example"); rec.Code != http.StatusForbidden {
		t.Fatalf("跨站 Origin 应返回 403，实际 %d", rec.Code)
	}
	if rec := call(reqBody, "text/plain", "http://127.0.0.1:7789"); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("错误 Content-Type 应返回 415，实际 %d", rec.Code)
	}
	reqGet := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/api/redaction/test", nil)
	recGet := httptest.NewRecorder()
	srv.handle(recGet, reqGet)
	if recGet.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET 应返回 405，实际 %d", recGet.Code)
	}

	// 真实请求填充 Vault，再清空。
	recInfer := redactionPostInference(srv, "/v1/chat/completions",
		`{"model":"client-model","messages":[{"role":"user","content":"key sk-proj-1234567890abcdef"}]}`)
	if recInfer.Code != http.StatusOK {
		t.Fatalf("推理请求失败: %d/%s", recInfer.Code, recInfer.Body.String())
	}
	before := srv.redaction.VaultLen()
	if before == 0 {
		t.Fatal("推理后 Vault 应有条目")
	}
	clearReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789/api/redaction/vault/clear", nil)
	clearReq.Header.Set("Origin", "http://127.0.0.1:7789")
	clearRec := httptest.NewRecorder()
	srv.handle(clearRec, clearReq)
	if clearRec.Code != http.StatusOK {
		t.Fatalf("清空 Vault status/body = %d/%s", clearRec.Code, clearRec.Body.String())
	}
	var cleared struct {
		Cleared int `json:"cleared"`
	}
	_ = json.Unmarshal(clearRec.Body.Bytes(), &cleared)
	if cleared.Cleared != before || srv.redaction.VaultLen() != 0 {
		t.Fatalf("清空结果异常: cleared=%d before=%d after=%d", cleared.Cleared, before, srv.redaction.VaultLen())
	}
	clearReqCross := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789/api/redaction/vault/clear", nil)
	clearReqCross.Header.Set("Origin", "https://evil.example")
	clearRecCross := httptest.NewRecorder()
	srv.handle(clearRecCross, clearReqCross)
	if clearRecCross.Code != http.StatusForbidden {
		t.Fatalf("跨站清空应返回 403，实际 %d", clearRecCross.Code)
	}
	mu.Lock()
	logCount := len(upstreamBodies)
	mu.Unlock()
	if logCount != 1 {
		t.Fatalf("试跑与管理接口不应触发上游请求: count=%d", logCount)
	}
	if logs := srv.metrics.Logs(metrics.LogFilter{Limit: 10}); len(logs) != 1 {
		t.Fatalf("请求日志应只包含推理请求: %#v", logs)
	}
}

func TestRedactionDebugConsoleRouteModeCarriesSummary(t *testing.T) {
	var gotBody atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotBody.Store(string(body))
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, openAIChatOKResponse("debug-ok"))
	}))
	defer upstream.Close()
	cfg := redactionBaseConfig(
		map[string]*config.Provider{"public": {Name: "public", BaseURL: upstream.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000}},
		[]config.Target{{Provider: "public", Model: "upstream"}},
		"standard", redactionStandardPolicy(),
	)
	srv := newRedactionTestServer(t, cfg)
	rec := debugConsoleRun(srv, map[string]any{
		"mode":         "route",
		"clientFormat": "openai-chat",
		"routeIndex":   0,
		"routeMatch":   "*",
		"body": map[string]any{
			"model":    "client-model",
			"messages": []any{map[string]any{"role": "user", "content": "key sk-proj-1234567890abcdef"}},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("debug status/body = %d/%s", rec.Code, rec.Body.String())
	}
	events := debugConsoleReadEvents(t, rec.Body.String())
	done := debugConsoleDoneLog(t, events)
	if done.Redaction == nil || !done.Redaction.Applied || done.Redaction.HitCount < 1 {
		t.Fatalf("debug done 缺少脱敏摘要: %#v", done.Redaction)
	}
	if done.Log.Redaction == nil || !done.Log.Redaction.Applied {
		t.Fatalf("debug log 缺少脱敏摘要: %#v", done.Log.Redaction)
	}
	upstreamEvent, ok := debugConsoleEvent(events, debugUpstreamEvent, 0)
	if !ok {
		t.Fatal("缺少实际上游请求事件")
	}
	var upstreamRequest debugUpstreamRequest
	if err := json.Unmarshal(upstreamEvent.Data, &upstreamRequest); err != nil {
		t.Fatalf("解析上游请求事件失败: %v", err)
	}
	if upstreamRequest.ProviderFormat != "openai" || strings.Contains(upstreamRequest.Body, "__AIGW_API_KEY_e20500a7__") {
		t.Fatalf("调试事件应显示脱敏后的实际上游请求: %+v", upstreamRequest)
	}
	body, _ := gotBody.Load().(string)
	if strings.Contains(body, "sk-proj-1234567890abcdef") {
		t.Fatalf("debug 上游请求应已脱敏: %s", body)
	}
}

func TestMergeMaskResultLimitsRedactionHitDetails(t *testing.T) {
	summary := &metrics.RedactionSummary{}
	matches := make([]redaction.Match, 57)
	for i := range matches {
		matches[i] = redaction.Match{Kind: "API_KEY", Action: redaction.ActionMask, Preview: "old-preview", LogPreview: "safe-preview", Placeholder: "masked"}
	}
	matches[1].LogPreview = ""
	mergeMaskResult(summary, redaction.RequestMaskResult{HitCount: len(matches), Matches: matches})
	if len(summary.HitDetails) != 50 || summary.HitDetailsOmitted != 7 {
		t.Fatalf("明细上限/省略数错误: kept=%d omitted=%d", len(summary.HitDetails), summary.HitDetailsOmitted)
	}
	if summary.HitDetails[0].Kind != "API_KEY" || summary.HitDetails[0].Action != "mask" || summary.HitDetails[0].Preview != "safe-preview" || summary.HitDetails[0].Placeholder != "masked" {
		t.Fatalf("命中字段未正确保存: %#v", summary.HitDetails[0])
	}
	if summary.HitDetails[1].Preview != "****" {
		t.Fatalf("没有专用日志预览时必须完全遮蔽: %#v", summary.HitDetails[1])
	}
}

func TestRedactionBlocksOrphanInExplicitStructuredOutput(t *testing.T) {
	const orphan = "__AIGW_PASSWORD_deadbeef__"
	const chatRequest = `{"model":"client-model","messages":[{"role":"user","content":"Return JSON"}],"response_format":{"type":"json_object"}`
	const responsesRequest = `{"model":"client-model","input":"Return JSON","text":{"format":{"type":"json_schema","name":"result","schema":{"type":"object"}}}`
	content := `{"value":"` + orphan + `"}`
	for _, tc := range []struct {
		name, path, request, reply string
		stream, synth, extraFormat bool
	}{
		{name: "Chat JSON mode", path: "/v1/chat/completions", request: chatRequest + `}`, reply: openAIChatOKResponse(content)},
		{name: "Chat upstream with Responses schema", path: "/v1/responses", request: responsesRequest + `}`, reply: openAIChatOKResponse(content)},
		{name: "upstream ExtraBody only", path: "/v1/chat/completions", request: `{"model":"client-model","messages":[{"role":"user","content":"Return JSON"}]}`, reply: openAIChatOKResponse(content), extraFormat: true},
		{name: "Chat SSE", path: "/v1/chat/completions", request: chatRequest + `,"stream":true}`, stream: true},
		{name: "Chat SSE converted to Responses", path: "/v1/responses", request: responsesRequest + `,"stream":true}`, stream: true},
		{name: "from non-stream to SSE", path: "/v1/chat/completions", request: chatRequest + `,"stream":true}`, reply: openAIChatOKResponse(content), synth: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if !tc.stream {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, tc.reply)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				// 让占位符跨事件，完成前不得泄出半截 JSON 字段。
				cut := len(content) / 2
				for _, delta := range []string{content[:cut], content[cut:]} {
					quoted, _ := json.Marshal(delta)
					_, _ = io.WriteString(w, `data: {"id":"cmpl-test","object":"chat.completion.chunk","created":1,"model":"upstream","choices":[{"index":0,"delta":{"content":`+string(quoted)+`},"finish_reason":null}]}`+"\n\n")
					w.(http.Flusher).Flush()
				}
				_, _ = io.WriteString(w, "data: {\"id\":\"cmpl-test\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}))
			defer upstream.Close()
			target := config.Target{Provider: "public", Model: "upstream", DisableStream: tc.synth}
			if tc.extraFormat {
				target.ExtraBody = map[string]any{"response_format": map[string]any{"type": "json_object"}}
			}
			policy := redactionStandardPolicy()
			policy.OrphanToolAction = "warn" // 工具 warn 不得放宽结构化输出的阻断。
			srv := newRedactionTestServer(t, redactionBaseConfig(
				map[string]*config.Provider{"public": {Name: "public", BaseURL: upstream.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000}},
				[]config.Target{target}, "standard", policy,
			))
			rec := redactionPostInference(srv, tc.path, tc.request)
			body := rec.Body.String()
			if !tc.stream && !tc.synth && rec.Code != http.StatusBadGateway {
				t.Fatalf("非流式结构化响应应返回 502，实际 %d: %s", rec.Code, body)
			}
			if !strings.Contains(body, "redaction_orphan_placeholder") || !strings.Contains(body, "结构化输出") ||
				strings.Contains(body, "value") || strings.Contains(body, orphan) || strings.Contains(body, "[DONE]") || strings.Contains(body, "response.completed") {
				t.Fatalf("未正确阻断结构化输出: %s", body)
			}
			logs := srv.metrics.Logs(metrics.LogFilter{Limit: 1})
			if len(logs) != 1 || logs[0].Redaction == nil || !logs[0].Redaction.OrphanBlocked || logs[0].Redaction.OrphanCount != 1 {
				t.Fatalf("阻断未正确记日志: %#v", logs)
			}
		})
	}
}

func TestRequestLogRedactionDetailsAPI(t *testing.T) {
	srv := newRedactionTestServer(t, redactionBaseConfig(nil, nil, "standard", redactionStandardPolicy()))
	srv.metrics = metrics.NewCollector(2)
	const old = "2026-12-27T04:00:00.000000001Z"
	const recent = "2026-12-27T04:00:00.000000002Z"
	const id = "r00001"
	add := func(id, startedAt, preview string) {
		srv.metrics.Add(metrics.RequestLog{ID: id, StartedAt: startedAt, Status: 502, Redaction: &metrics.RedactionSummary{
			HitCount: 2, HitDetailsOmitted: 1,
			HitDetails: []metrics.RedactionHitDetail{{Kind: "API_KEY", Action: "mask", Preview: preview, Placeholder: "generated-placeholder"}},
		}})
	}
	add(id, old, "ab••••")
	add(id, recent, "cd••••")
	get := func(method, path, header, value string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "http://127.0.0.1:7789"+path, nil)
		if header == "Host" {
			req.Host = value
		} else if header != "" {
			req.Header.Set(header, value)
		}
		rec := httptest.NewRecorder()
		srv.handle(rec, req)
		return rec
	}
	for _, path := range []string{"/api/logs", "/api/metrics"} {
		rec := get(http.MethodGet, path, "", "")
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"hitDetails"`) || strings.Contains(rec.Body.String(), "generated-placeholder") {
			t.Fatalf("%s 应只返回摘要，实际 %d: %s", path, rec.Code, rec.Body)
		}
	}
	const path = "/api/logs/redaction-details"
	query := func(at string) string { return path + "?id=" + id + "&startedAt=" + at }
	for _, tc := range []struct{ at, preview string }{{old, "ab••••"}, {recent, "cd••••"}} {
		rec := get(http.MethodGet, query(tc.at), "Origin", "http://127.0.0.1:7789")
		var details metrics.RedactionLogDetails
		if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(rec.Body.Bytes(), &details) != nil ||
			details.HitDetailsOmitted != 1 || len(details.HitDetails) != 1 || details.HitDetails[0] != (metrics.RedactionHitDetail{Kind: "API_KEY", Action: "mask", Preview: tc.preview, Placeholder: "generated-placeholder"}) {
			t.Fatalf("查错日志明细或缺少禁止缓存: %d %v %s", rec.Code, rec.Header(), rec.Body)
		}
	}
	for _, tc := range []struct {
		method, path, header, value string
		status                      int
	}{
		{http.MethodGet, path + "?id=" + id, "", "", http.StatusBadRequest},
		{http.MethodGet, query("invalid"), "", "", http.StatusBadRequest},
		{http.MethodGet, query("2026-12-27T04:00:00Z"), "", "", http.StatusNotFound},
		{http.MethodGet, query(old), "Sec-Fetch-Site", "cross-site", http.StatusForbidden},
		{http.MethodGet, query(old), "Origin", "http://evil.example", http.StatusForbidden},
		{http.MethodGet, query(old), "Host", "evil.example", http.StatusForbidden},
		{http.MethodPost, query(old), "", "", http.StatusMethodNotAllowed},
	} {
		if rec := get(tc.method, tc.path, tc.header, tc.value); rec.Code != tc.status || strings.Contains(rec.Body.String(), "generated-placeholder") {
			t.Errorf("%s %s %s=%q: got %d %s; want %d", tc.method, tc.path, tc.header, tc.value, rec.Code, rec.Body, tc.status)
		}
	}
	add("r00002", old, "ef••••")
	if rec := get(http.MethodGet, query(old), "", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("已淘汰的旧记录不能匹配同 ID 的新记录: %d %s", rec.Code, rec.Body)
	}
}

func TestHasStructuredOutputUsesOnlyExplicitFormat(t *testing.T) {
	for _, tc := range []struct {
		format, body string
		want         bool
	}{
		{"openai-chat", `{"response_format":{"type":"json_object"}}`, true},
		{"openai", `{"response_format":{"type":"json_schema"}}`, true},
		{"openai-responses", `{"text":{"format":{"type":"json_schema"}}}`, true},
		{"anthropic", `{"output_config":{"effort":"high","format":{"type":"json_schema"}}}`, true},
		{"anthropic", `{"output_format":{"type":"json_schema"}}`, true},
		{"gemini", `{"generationConfig":{"responseMimeType":"application/json"}}`, true},
		{"gemini", `{"generationConfig":{"responseSchema":{"type":"OBJECT"}}}`, true},
		{"gemini", `{"generationConfig":{"responseJsonSchema":{"type":"object"}}}`, true},
		{"openai-chat", `{"messages":[{"role":"user","content":"Return JSON"}]}`, false},
		{"openai-responses", `{"text":{"format":{"type":"text"}}}`, false},
		{"anthropic", `{"output_config":{"effort":"high"}}`, false},
		{"gemini", `{"generationConfig":{"responseMimeType":"text/plain"}}`, false},
	} {
		var body map[string]any
		if err := json.Unmarshal([]byte(tc.body), &body); err != nil {
			t.Fatal(err)
		}
		if got := hasStructuredOutput(tc.format, body); got != tc.want {
			t.Errorf("%s / %s: got %t, want %t", tc.format, tc.body, got, tc.want)
		}
	}
}

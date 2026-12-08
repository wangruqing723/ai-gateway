package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"ai-gateway/internal/breaker"
	"ai-gateway/internal/cache"
	"ai-gateway/internal/config"
	"ai-gateway/internal/converter"
	"ai-gateway/internal/keypool"
	"ai-gateway/internal/metrics"
	"ai-gateway/internal/providerhealth"
	"ai-gateway/internal/queue"
	"ai-gateway/internal/vision"
)

// TestGeminiEndToEndAllClientsNonStreamingAndStreaming 端到端覆盖三大客户端入口
// （Anthropic / OpenAI Chat / OpenAI Responses）的非流式与流式请求转发到 Gemini 原生上游，
// 验证 URL 拼装、models/ 前缀归一化、x-goog-api-key 鉴权、全局 Gemini 扩展合并与响应转换。
func TestGeminiEndToEndAllClientsNonStreamingAndStreaming(t *testing.T) {
	type capturedRequest struct {
		path          string
		rawQuery      string
		googKey       string
		authorization string
		userAgent     string
		globalHeader  string
		body          map[string]any
	}

	var (
		mu       sync.Mutex
		captured []capturedRequest
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)

		mu.Lock()
		captured = append(captured, capturedRequest{
			path:          r.URL.Path,
			rawQuery:      r.URL.RawQuery,
			googKey:       r.Header.Get("x-goog-api-key"),
			authorization: r.Header.Get("Authorization"),
			userAgent:     r.Header.Get("User-Agent"),
			globalHeader:  r.Header.Get("x-global-gemini"),
			body:          body,
		})
		mu.Unlock()

		if strings.HasSuffix(r.URL.Path, ":streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			frames := []string{
				`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"你好，"}]}}],"modelVersion":"gemini-2.5-pro"}`,
				`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"世界"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":5,"totalTokenCount":17},"modelVersion":"gemini-2.5-pro"}`,
			}
			for _, frame := range frames {
				_, _ = io.WriteString(w, frame+"\n\n")
				if flusher != nil {
					flusher.Flush()
				}
			}
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"你好，世界"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":5,"totalTokenCount":17}}`)
	}))
	defer upstream.Close()

	maxTokens := 2048
	provider := &config.Provider{
		Name:          "gemini-main",
		BaseURL:       upstream.URL,
		Format:        "gemini",
		APIKey:        "fake-gemini-key",
		MaxConcurrent: 4,
		MaxQueueWait:  1000,
	}
	route := config.Route{
		Match:     "*",
		Provider:  "gemini-main",
		Model:     "models/gemini-2.5-pro",
		MaxTokens: &maxTokens,
	}
	srv := newFailoverTestServer(map[string]*config.Provider{"gemini-main": provider}, route, upstream.Client(), config.Failover{})
	srv.cfg.GlobalUserAgent = &config.GlobalUserAgents{Gemini: "global-gemini-agent/1.0"}
	srv.cfg.GlobalUpstreamExtras = &config.GlobalUpstreamExtras{
		Gemini: &config.UpstreamExtras{
			Headers: map[string]string{"x-global-gemini": "enabled"},
			Body: map[string]any{
				"generationConfig": map[string]any{
					"seed":            42,
					"maxOutputTokens": 999999, // 受保护子键，不得覆盖网关 maxTokens 裁决
				},
			},
		},
	}

	cases := []struct {
		name        string
		path        string
		streaming   bool
		requestBody string
		checkBody   func(t *testing.T, body string)
	}{
		{
			name:        "Anthropic 非流式",
			path:        "/v1/messages",
			streaming:   false,
			requestBody: `{"model":"claude-sonnet-4","max_tokens":512,"system":"你是助手","messages":[{"role":"user","content":"打个招呼"}]}`,
			checkBody: func(t *testing.T, body string) {
				var resp map[string]any
				if err := json.Unmarshal([]byte(body), &resp); err != nil {
					t.Fatalf("解析 Anthropic 响应失败: %v (%s)", err, body)
				}
				if resp["type"] != "message" || resp["stop_reason"] != "end_turn" {
					t.Fatalf("Anthropic 响应终态异常: %#v", resp)
				}
				if !strings.Contains(body, "你好，世界") {
					t.Fatalf("Anthropic 响应缺少预期正文: %s", body)
				}
			},
		},
		{
			name:        "Anthropic 流式",
			path:        "/v1/messages",
			streaming:   true,
			requestBody: `{"model":"claude-sonnet-4","max_tokens":512,"stream":true,"messages":[{"role":"user","content":"打个招呼"}]}`,
			checkBody: func(t *testing.T, body string) {
				// 上游分两帧返回正文，客户端应收到一个持续追加的文本块。
				if strings.Count(body, "event: content_block_start\n") != 1 || strings.Count(body, "event: content_block_stop\n") != 1 {
					t.Fatalf("连续正文被拆成多个内容块: %s", body)
				}
				if strings.Count(body, "event: content_block_delta\n") != 2 || strings.Contains(body, `"index":1`) {
					t.Fatalf("正文分片未追加到同一个块: %s", body)
				}
				if strings.Index(body, "event: content_block_stop\n") > strings.Index(body, "event: message_delta\n") {
					t.Fatalf("文本块应在消息终态前关闭: %s", body)
				}
				for _, want := range []string{"event: message_start", "你好，", "世界", "event: message_delta", "event: message_stop"} {
					if !strings.Contains(body, want) {
						t.Fatalf("Anthropic 流式响应缺少 %q: %s", want, body)
					}
				}
			},
		},
		{
			name:        "OpenAI Chat 非流式",
			path:        "/v1/chat/completions",
			streaming:   false,
			requestBody: `{"model":"gpt-4o","max_tokens":512,"messages":[{"role":"user","content":"打个招呼"}]}`,
			checkBody: func(t *testing.T, body string) {
				var resp map[string]any
				if err := json.Unmarshal([]byte(body), &resp); err != nil {
					t.Fatalf("解析 OpenAI Chat 响应失败: %v (%s)", err, body)
				}
				if resp["object"] != "chat.completion" || !strings.Contains(body, "你好，世界") {
					t.Fatalf("OpenAI Chat 响应异常: %s", body)
				}
			},
		},
		{
			name:        "OpenAI Chat 流式",
			path:        "/v1/chat/completions",
			streaming:   true,
			requestBody: `{"model":"gpt-4o","max_tokens":512,"stream":true,"messages":[{"role":"user","content":"打个招呼"}]}`,
			checkBody: func(t *testing.T, body string) {
				for _, want := range []string{"chat.completion.chunk", "你好，", "世界", "data: [DONE]"} {
					if !strings.Contains(body, want) {
						t.Fatalf("OpenAI Chat 流式响应缺少 %q: %s", want, body)
					}
				}
			},
		},
		{
			name:        "OpenAI Responses 非流式",
			path:        "/v1/responses",
			streaming:   false,
			requestBody: `{"model":"gpt-5","max_output_tokens":512,"input":"打个招呼"}`,
			checkBody: func(t *testing.T, body string) {
				var resp map[string]any
				if err := json.Unmarshal([]byte(body), &resp); err != nil {
					t.Fatalf("解析 Responses 响应失败: %v (%s)", err, body)
				}
				if resp["object"] != "response" || resp["status"] != "completed" || !strings.Contains(body, "你好，世界") {
					t.Fatalf("Responses 响应异常: %s", body)
				}
			},
		},
		{
			name:        "OpenAI Responses 流式",
			path:        "/v1/responses",
			streaming:   true,
			requestBody: `{"model":"gpt-5","max_output_tokens":512,"stream":true,"input":"打个招呼"}`,
			checkBody: func(t *testing.T, body string) {
				for _, want := range []string{"event: response.created", "response.output_text.delta", "你好，", "世界", "event: response.completed"} {
					if !strings.Contains(body, want) {
						t.Fatalf("Responses 流式响应缺少 %q: %s", want, body)
					}
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorder := postInference(srv, tc.path, tc.requestBody)
			if recorder.Code != http.StatusOK {
				t.Fatalf("status/body = %d/%s，期望 200", recorder.Code, recorder.Body.String())
			}
			tc.checkBody(t, recorder.Body.String())

			mu.Lock()
			if len(captured) == 0 {
				mu.Unlock()
				t.Fatalf("未捕获到发往 Gemini 上游的请求")
			}
			req := captured[len(captured)-1]
			mu.Unlock()

			wantPath := "/v1beta/models/gemini-2.5-pro:generateContent"
			wantQuery := ""
			if tc.streaming {
				wantPath = "/v1beta/models/gemini-2.5-pro:streamGenerateContent"
				wantQuery = "alt=sse"
			}
			if req.path != wantPath || req.rawQuery != wantQuery {
				t.Fatalf("上游路径/查询 = %q?%q，期望 %q?%q", req.path, req.rawQuery, wantPath, wantQuery)
			}
			if req.googKey != "fake-gemini-key" {
				t.Fatalf("x-goog-api-key = %q，期望 fake-gemini-key", req.googKey)
			}
			if req.authorization != "" {
				t.Fatalf("Gemini 上游不应携带 Authorization 头，实际 = %q", req.authorization)
			}
			if req.userAgent != "global-gemini-agent/1.0" || req.globalHeader != "enabled" {
				t.Fatalf("全局 UA/Header = %q/%q，期望 global-gemini-agent/1.0 / enabled", req.userAgent, req.globalHeader)
			}
			genCfg, _ := req.body["generationConfig"].(map[string]any)
			if genCfg == nil || genCfg["seed"] != float64(42) || genCfg["maxOutputTokens"] != float64(maxTokens) {
				t.Fatalf("generationConfig = %#v，期望保留 seed=42 且 maxOutputTokens=%d", genCfg, maxTokens)
			}
		})
	}
}

// TestGeminiMultiTurnToolCallThoughtSignatureAndFallback 验证多轮工具调用中：
// 第 1 轮响应中的 thoughtSignature 被缓存并在第 2 轮精准回传；未命中的跨厂商历史调用回退到官方哨兵值。
func TestGeminiMultiTurnToolCallThoughtSignatureAndFallback(t *testing.T) {
	var (
		mu         sync.Mutex
		round      int
		secondBody map[string]any
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)

		mu.Lock()
		round++
		curRound := round
		if curRound == 2 {
			secondBody = body
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if curRound == 1 {
			_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_round_1","name":"get_weather","args":{"city":"Beijing"}},"thoughtSignature":"sig-gemini-round-1"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":8,"totalTokenCount":18}}`)
			return
		}
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"北京今天晴朗"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":25,"candidatesTokenCount":6,"totalTokenCount":31}}`)
	}))
	defer upstream.Close()

	provider := &config.Provider{Name: "gemini-tools", BaseURL: upstream.URL, Format: "gemini", APIKey: "fake-key", MaxConcurrent: 2, MaxQueueWait: 1000}
	srv := newFailoverTestServer(map[string]*config.Provider{"gemini-tools": provider}, singleCandidateRoute("gemini-tools", "gemini-2.5-pro"), upstream.Client(), config.Failover{})

	// 第 1 轮：Anthropic 客户端请求工具调用
	round1Req := `{
		"model": "claude-sonnet-4",
		"max_tokens": 256,
		"tools": [{"name":"get_weather","description":"查天气","input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}],
		"messages": [{"role":"user","content":"查询北京天气"}]
	}`
	rec1 := postInference(srv, "/v1/messages", round1Req)
	if rec1.Code != http.StatusOK {
		t.Fatalf("第 1 轮 status/body = %d/%s", rec1.Code, rec1.Body.String())
	}
	var resp1 struct {
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type string `json:"type"`
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"content"`
	}
	if err := json.Unmarshal(rec1.Body.Bytes(), &resp1); err != nil {
		t.Fatalf("解析第 1 轮响应失败: %v", err)
	}
	if resp1.StopReason != "tool_use" || len(resp1.Content) != 1 || resp1.Content[0].ID != "call_round_1" {
		t.Fatalf("第 1 轮工具调用响应异常: %+v", resp1)
	}

	// 第 2 轮：带回缓存命中的 call_round_1 以及一条未缓存的跨厂商历史 call_external_legacy
	round2Req := `{
		"model": "claude-sonnet-4",
		"max_tokens": 256,
		"tools": [{"name":"get_weather","description":"查天气","input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}],
		"messages": [
			{"role":"user","content":"查询北京和上海天气"},
			{"role":"assistant","content":[
				{"type":"tool_use","id":"call_round_1","name":"get_weather","input":{"city":"Beijing"}},
				{"type":"tool_use","id":"call_external_legacy","name":"get_weather","input":{"city":"Shanghai"}}
			]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"call_round_1","content":"晴 22度"},
				{"type":"tool_result","tool_use_id":"call_external_legacy","content":"多云 20度"}
			]}
		]
	}`
	rec2 := postInference(srv, "/v1/messages", round2Req)
	if rec2.Code != http.StatusOK {
		t.Fatalf("第 2 轮 status/body = %d/%s", rec2.Code, rec2.Body.String())
	}

	mu.Lock()
	body2 := secondBody
	mu.Unlock()

	contents, _ := body2["contents"].([]any)
	foundCachedSig := false
	foundBypassSig := false
	foundFuncResp := 0
	for _, entry := range contents {
		msg, _ := entry.(map[string]any)
		parts, _ := msg["parts"].([]any)
		for _, p := range parts {
			part, _ := p.(map[string]any)
			if fc, ok := part["functionCall"].(map[string]any); ok {
				switch fc["id"] {
				case "call_round_1":
					if part["thoughtSignature"] != "sig-gemini-round-1" {
						t.Fatalf("命中缓存的 thoughtSignature = %v，期望 sig-gemini-round-1", part["thoughtSignature"])
					}
					foundCachedSig = true
				case "call_external_legacy":
					if part["thoughtSignature"] != converter.GeminiThoughtSignatureBypass {
						t.Fatalf("未命中的 thoughtSignature = %v，期望哨兵 %q", part["thoughtSignature"], converter.GeminiThoughtSignatureBypass)
					}
					foundBypassSig = true
				}
			}
			if fr, ok := part["functionResponse"].(map[string]any); ok {
				if fr["name"] == "get_weather" {
					foundFuncResp++
				}
			}
		}
	}
	if !foundCachedSig || !foundBypassSig || foundFuncResp != 2 {
		t.Fatalf("第 2 轮上游请求校验失败: cached=%v bypass=%v funcResp=%d body=%#v", foundCachedSig, foundBypassSig, foundFuncResp, body2)
	}
}

// TestGeminiInStreamRateLimitKeySwitchAndFailover 覆盖 Gemini 流内预读阶段的 RESOURCE_EXHAUSTED（429）：
// 1. 多密钥列表模式自动切到下一把密钥并进入冷却，不消耗候选额度；
// 2. 多候选故障转移模式放弃限流候选并切换到健康候选。
func TestGeminiInStreamRateLimitKeySwitchAndFailover(t *testing.T) {
	t.Run("多密钥流内 429 切 Key", func(t *testing.T) {
		var (
			mu   sync.Mutex
			keys []string
		)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := r.Header.Get("x-goog-api-key")
			mu.Lock()
			keys = append(keys, key)
			mu.Unlock()

			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			if key == "gem-key-1" {
				_, _ = io.WriteString(w, "data: {\"error\":{\"code\":429,\"status\":\"RESOURCE_EXHAUSTED\",\"message\":\"quota exceeded\"}}\n\n")
				if flusher != nil {
					flusher.Flush()
				}
				return
			}
			_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"switched-ok\"}]},\"finishReason\":\"STOP\"}]}\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		}))
		defer upstream.Close()

		provider := &config.Provider{
			Name: "gemini-pool", BaseURL: upstream.URL, Format: "gemini", MaxConcurrent: 2, MaxQueueWait: 1000,
			APIKeys: []config.ProviderKey{
				{ID: "k1", Name: "主密钥", Value: "gem-key-1"},
				{ID: "k2", Name: "备密钥", Value: "gem-key-2"},
			},
		}
		srv := newKeySwitchTestServer(map[string]*config.Provider{"gemini-pool": provider}, singleCandidateRoute("gemini-pool", "gemini-2.5-pro"), upstream.Client(), config.Failover{})

		rec := postInference(srv, "/v1/chat/completions", `{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "switched-ok") {
			t.Fatalf("status/body = %d/%s，期望切 Key 后 200 并含 switched-ok", rec.Code, rec.Body.String())
		}
		mu.Lock()
		gotKeys := append([]string(nil), keys...)
		mu.Unlock()
		if !reflect.DeepEqual(gotKeys, []string{"gem-key-1", "gem-key-2"}) {
			t.Fatalf("上游收到的密钥序列 = %v，期望 [gem-key-1 gem-key-2]", gotKeys)
		}
		entry := srv.metrics.Logs(metrics.LogFilter{Limit: 1})[0]
		if entry.Attempts != 1 || len(entry.AttemptDetails) != 2 || entry.AttemptDetails[0].Outcome != "key_switched" {
			t.Fatalf("尝试明细异常: attempts=%d details=%+v", entry.Attempts, entry.AttemptDetails)
		}
		if state := srv.keyPool.Snapshot(srv.cfg)["gemini-pool"][0].State; state != keypool.StateCooling {
			t.Fatalf("首把密钥状态 = %s，期望 cooling", state)
		}
	})

	t.Run("多候选流内 429 故障转移", func(t *testing.T) {
		var firstHits, secondHits atomic.Int32
		limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			firstHits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"error\":{\"status\":\"RESOURCE_EXHAUSTED\",\"message\":\"rate limited\"}}\n\n")
		}))
		defer limited.Close()

		healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			secondHits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"failover-ok\"}]},\"finishReason\":\"STOP\"}]}\n\n")
		}))
		defer healthy.Close()

		providers := map[string]*config.Provider{
			"gem-limited": {Name: "gem-limited", BaseURL: limited.URL, Format: "gemini", APIKey: "k1", MaxConcurrent: 2, MaxQueueWait: 1000},
			"gem-healthy": {Name: "gem-healthy", BaseURL: healthy.URL, Format: "gemini", APIKey: "k2", MaxConcurrent: 2, MaxQueueWait: 1000},
		}
		route := config.Route{
			Match: "*",
			Targets: []config.Target{
				{Provider: "gem-limited", Model: "gemini-2.5-pro"},
				{Provider: "gem-healthy", Model: "gemini-2.5-flash"},
			},
		}
		srv := newFailoverTestServer(providers, route, limited.Client(), defaultTestFailover())

		rec := postInference(srv, "/v1/messages", `{"model":"claude-sonnet-4","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "failover-ok") {
			t.Fatalf("status/body = %d/%s，期望转移后 200 并含 failover-ok", rec.Code, rec.Body.String())
		}
		if firstHits.Load() != 1 || secondHits.Load() != 1 {
			t.Fatalf("命中次数 = %d/%d，期望各 1 次", firstHits.Load(), secondHits.Load())
		}
		if rec.Header().Get("x-ai-gateway-provider") != "gem-healthy" || rec.Header().Get("x-ai-gateway-attempts") != "2" {
			t.Fatalf("响应头 provider=%q attempts=%q", rec.Header().Get("x-ai-gateway-provider"), rec.Header().Get("x-ai-gateway-attempts"))
		}
		entry := srv.metrics.Logs(metrics.LogFilter{Limit: 1})[0]
		if !strings.Contains(entry.AttemptTrail, "gem-limited:429/ratelimit") {
			t.Fatalf("AttemptTrail = %q，期望包含 gem-limited:429/ratelimit", entry.AttemptTrail)
		}
	})
}

// TestGeminiPromptBlockDoesNotTripBreaker 验证 Gemini 安全策略拦截（含非流式/流式的
// promptFeedback.blockReason 与候选 finishReason=SAFETY）均不计入熔断失败计数。
func TestGeminiPromptBlockDoesNotTripBreaker(t *testing.T) {
	var mode atomic.Value
	mode.Store("block")

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := mode.Load().(string)
		if strings.HasSuffix(r.URL.Path, ":streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			switch cur {
			case "block":
				_, _ = io.WriteString(w, "data: {\"promptFeedback\":{\"blockReason\":\"SAFETY\"}}\n\n")
			case "finish_safety":
				_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"\"}]},\"finishReason\":\"SAFETY\"}]}\n\n")
			default:
				_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"still-healthy\"}]},\"finishReason\":\"STOP\"}]}\n\n")
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch cur {
		case "block":
			_, _ = io.WriteString(w, `{"promptFeedback":{"blockReason":"SAFETY"}}`)
		case "finish_safety":
			_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"SAFETY"}]}`)
		default:
			_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"still-healthy"}]},"finishReason":"STOP"}]}`)
		}
	}))
	defer upstream.Close()

	provider := &config.Provider{Name: "gem-safe", BaseURL: upstream.URL, Format: "gemini", APIKey: "k1", MaxConcurrent: 2, MaxQueueWait: 1000}
	settings := breaker.Settings{Enabled: true, ConsecutiveFailures: 2, OpenMs: 30_000, HalfOpenProbes: 1}
	srv := newBreakerTestServer(map[string]*config.Provider{"gem-safe": provider}, singleCandidateRoute("gem-safe", "gemini-2.5-pro"), upstream.Client(), config.Failover{}, settings)

	// 连续 3 次非流式 prompt block（已超过 ConsecutiveFailures=2 阈值）
	for i := 0; i < 3; i++ {
		rec := postInference(srv, "/v1/chat/completions", `{"model":"gpt-4o","messages":[{"role":"user","content":"blocked"}]}`)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("第 %d 次非流式 prompt block 状态码 = %d，期望 502", i+1, rec.Code)
		}
	}
	// 连续 3 次流式 prompt block
	for i := 0; i < 3; i++ {
		rec := postInference(srv, "/v1/chat/completions", `{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"blocked"}]}`)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "blockReason") {
			t.Fatalf("第 %d 次流式 prompt block status/body = %d/%s", i+1, rec.Code, rec.Body.String())
		}
	}
	// 断言熔断器仍保持闭合且失败计数为 0
	state := srv.breaker.Snapshot()["gem-safe"]
	if state.State != breaker.StateClosed || state.ConsecutiveFailures != 0 {
		t.Fatalf("安全拦截后熔断状态 = %+v，期望 closed 且失败计数 0", state)
	}
	logs := srv.metrics.Logs(metrics.LogFilter{Limit: 10})
	if len(logs) == 0 || len(logs[0].AttemptDetails) == 0 || logs[0].AttemptDetails[0].Reason != "prompt_blocked" {
		t.Fatalf("最近尝试明细未标记 prompt_blocked: %+v", logs[0].AttemptDetails)
	}

	// 候选 finishReason=SAFETY：映射为客户端 content_filter 且不计熔断
	mode.Store("finish_safety")
	safetyRec := postInference(srv, "/v1/chat/completions", `{"model":"gpt-4o","messages":[{"role":"user","content":"edge"}]}`)
	if safetyRec.Code != http.StatusOK || !strings.Contains(safetyRec.Body.String(), `"content_filter"`) {
		t.Fatalf("finishReason=SAFETY status/body = %d/%s", safetyRec.Code, safetyRec.Body.String())
	}

	// 后续正常请求可直接通过，未被熔断拦截
	mode.Store("ok")
	okRec := postInference(srv, "/v1/chat/completions", `{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}]}`)
	if okRec.Code != http.StatusOK || !strings.Contains(okRec.Body.String(), "still-healthy") {
		t.Fatalf("正常请求被意外拦截: status/body = %d/%s", okRec.Code, okRec.Body.String())
	}
}

// TestFetchGeminiUpstreamModelsPaginationAndFiltering 验证 Gemini /models 查询的分页（上限 5 页）、
// 仅保留支持 generateContent 的模型、剥离 models/ 前缀、去重、鉴权头及多 Key 401 切换。
func TestFetchGeminiUpstreamModelsPaginationAndFiltering(t *testing.T) {
	var (
		mu       sync.Mutex
		requests []string
		headers  []http.Header
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.URL.RequestURI())
		headers = append(headers, r.Header.Clone())
		mu.Unlock()

		if r.Header.Get("x-goog-api-key") == "bad-key" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`)
			return
		}

		token := r.URL.Query().Get("pageToken")
		w.Header().Set("Content-Type", "application/json")
		switch token {
		case "":
			_, _ = io.WriteString(w, `{
				"models": [
					{"name":"models/gemini-2.5-pro","supportedGenerationMethods":["generateContent","countTokens"]},
					{"name":"models/text-embedding-004","supportedGenerationMethods":["embedContent"]}
				],
				"nextPageToken": "tok+2/="
			}`)
		case "tok+2/=":
			_, _ = io.WriteString(w, `{
				"models": [
					{"name":"models/gemini-2.5-pro","supportedGenerationMethods":["generateContent"]},
					{"name":"models/gemini-2.5-flash","supportedGenerationMethods":["generateContent"]}
				],
				"nextPageToken": "p3"
			}`)
		case "p3":
			_, _ = io.WriteString(w, `{"models":[{"name":"models/gemini-2.0-flash","supportedGenerationMethods":["generateContent"]}],"nextPageToken":"p4"}`)
		case "p4":
			_, _ = io.WriteString(w, `{"models":[{"name":"models/gemini-2.0-pro","supportedGenerationMethods":["generateContent"]}],"nextPageToken":"p5"}`)
		case "p5":
			// 即使第 5 页仍返回 nextPageToken，也不应继续请求第 6 页
			_, _ = io.WriteString(w, `{"models":[{"name":"models/gemini-1.5-pro","supportedGenerationMethods":["generateContent"]}],"nextPageToken":"p6"}`)
		default:
			t.Errorf("超出 5 页上限，意外请求 pageToken=%q", token)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer upstream.Close()

	provider := &config.Provider{
		Name:         "gem-models",
		BaseURL:      upstream.URL,
		Format:       "gemini",
		UserAgent:    "models-ua/1.0",
		ExtraHeaders: map[string]string{"x-custom-models": "yes"},
		APIKeys: []config.ProviderKey{
			{ID: "bad", Value: "bad-key"},
			{ID: "good", Value: "good-key"},
		},
	}
	pool := keypool.New(nil)
	pool.Reconcile(&config.Config{Providers: map[string]*config.Provider{"gem-models": provider}})

	models, err := fetchUpstreamModels(context.Background(), provider, upstream.Client(), pool)
	if err != nil {
		t.Fatalf("fetchUpstreamModels 失败: %v", err)
	}
	want := []string{"gemini-2.5-pro", "gemini-2.5-flash", "gemini-2.0-flash", "gemini-2.0-pro", "gemini-1.5-pro"}
	if !reflect.DeepEqual(models, want) {
		t.Fatalf("models = %v，期望 %v", models, want)
	}

	mu.Lock()
	defer mu.Unlock()
	// 1 次坏密钥 401 + 5 页好密钥成功 = 共 6 次请求
	if len(requests) != 6 {
		t.Fatalf("总请求次数 = %d (%v)，期望 6（1 次 401 切 Key + 5 页上限）", len(requests), requests)
	}
	if requests[1] != "/v1beta/models" || requests[2] != "/v1beta/models?pageToken=tok%2B2%2F%3D" {
		t.Fatalf("前两页请求 URI 异常: %v", requests[1:3])
	}
	for idx, h := range headers {
		if h.Get("Authorization") != "" {
			t.Fatalf("第 %d 次请求不应携带 Authorization 头: %q", idx+1, h.Get("Authorization"))
		}
		if h.Get("User-Agent") != "models-ua/1.0" || h.Get("x-custom-models") != "yes" {
			t.Fatalf("第 %d 次请求未透传 UA/extraHeaders: ua=%q extra=%q", idx+1, h.Get("User-Agent"), h.Get("x-custom-models"))
		}
	}
}

// TestGeminiDebugConsoleAndErrorProvenanceRedaction 验证调试控制台与错误溯源对 x-goog-api-key 的脱敏。
func TestGeminiDebugConsoleAndErrorProvenanceRedaction(t *testing.T) {
	const secretKey = "AIzaSySecretGeminiKeyForTest12345"
	var upstreamKey string
	var upstreamPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamKey = r.Header.Get("x-goog-api-key")
		upstreamPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"debug-ok"}]},"finishReason":"STOP"}]}`)
	}))
	defer upstream.Close()

	provider := &config.Provider{
		Name: "gem-debug", BaseURL: upstream.URL, Format: "gemini", APIKey: secretKey,
		MaxConcurrent: 2, MaxQueueWait: 1000,
	}
	srv := newFailoverTestServer(map[string]*config.Provider{"gem-debug": provider}, singleCandidateRoute("gem-debug", "gemini-2.5-pro"), upstream.Client(), config.Failover{})

	rec := debugConsoleRun(srv, map[string]any{
		"mode":         "provider",
		"clientFormat": "openai-chat",
		"provider":     "gem-debug",
		"body": map[string]any{
			"model":    "gemini-2.5-pro",
			"messages": []any{map[string]any{"role": "user", "content": "ping"}},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("debug run status/body = %d/%s", rec.Code, rec.Body.String())
	}
	if upstreamKey != secretKey || upstreamPath != "/v1beta/models/gemini-2.5-pro:generateContent" {
		t.Fatalf("上游收到 key/path = %q/%q", upstreamKey, upstreamPath)
	}
	if strings.Contains(rec.Body.String(), secretKey) {
		t.Fatalf("调试 SSE 响应泄露了 Gemini 密钥: %s", rec.Body.String())
	}
	events := debugConsoleReadEvents(t, rec.Body.String())
	upstreamEvent, ok := debugConsoleEvent(events, debugUpstreamEvent, 0)
	if !ok {
		t.Fatalf("缺少 upstream_request 事件: %+v", events)
	}
	var payload debugUpstreamRequest
	if err := json.Unmarshal(upstreamEvent.Data, &payload); err != nil {
		t.Fatalf("解析 upstream_request 失败: %v", err)
	}
	redactedKey := ""
	for k, v := range payload.Headers {
		if strings.EqualFold(k, "x-goog-api-key") {
			redactedKey, _ = v.(string)
		}
	}
	if redactedKey != debugRedactedValue {
		t.Fatalf("x-goog-api-key 脱敏值 = %q，期望 %q (headers=%#v)", redactedKey, debugRedactedValue, payload.Headers)
	}

	// 验证 error_provenance 同样脱敏客户端 x-goog-api-key
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789/v1/chat/completions", nil)
	req.Header.Set("x-goog-api-key", secretKey)
	logEntry := metrics.RequestLog{
		Status: http.StatusBadGateway,
		Error:  fmt.Sprintf("upstream rejected key %s", secretKey),
	}
	finalizeErrorProvenance(&logEntry, req)
	if strings.Contains(logEntry.Error, secretKey) || !strings.Contains(logEntry.Error, "[REDACTED]") {
		t.Fatalf("finalizeErrorProvenance 未脱敏 x-goog-api-key: %q", logEntry.Error)
	}
}

// TestGeminiVisionGlobalExtrasAndURLSoftDegrade 验证：
//  1. 视觉 Provider 为 gemini 时，vision.Translate 读取 GlobalUserAgent.Gemini 与 GlobalUpstreamExtras.Gemini；
//  2. 路由带 vision 且目标为 gemini 时，外部 URL 图片不会在视觉翻译前被目标兼容性校验拦截，
//     而是进入 Gemini 视觉识别触发 URL 软降级并将文本转发给目标模型。
func TestGeminiVisionGlobalExtrasAndURLSoftDegrade(t *testing.T) {
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("获取当前目录失败: %v", err)
	}
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatalf("切换临时目录失败: %v", err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	imgCache, err := cache.Open()
	if err != nil {
		t.Fatalf("打开临时图片缓存失败: %v", err)
	}
	defer func() { _ = imgCache.Close() }()

	var (
		mu             sync.Mutex
		visionUA       string
		visionExtraHdr string
		visionSeed     any
		chatBody       map[string]any
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)

		mu.Lock()
		if strings.Contains(r.URL.Path, "gemini-2.5-flash") {
			visionUA = r.Header.Get("User-Agent")
			visionExtraHdr = r.Header.Get("x-global-gemini-vision")
			if genCfg, ok := body["generationConfig"].(map[string]any); ok {
				visionSeed = genCfg["seed"]
			}
		} else {
			chatBody = body
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "gemini-2.5-flash") {
			_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"一张蓝色图标"}]},"finishReason":"STOP"}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"已收到图片描述"}]},"finishReason":"STOP"}]}`)
	}))
	defer upstream.Close()

	providers := map[string]*config.Provider{
		"gem-chat":   {Name: "gem-chat", BaseURL: upstream.URL, Format: "gemini", APIKey: "chat-key", MaxConcurrent: 2, MaxQueueWait: 1000},
		"gem-vision": {Name: "gem-vision", BaseURL: upstream.URL, Format: "gemini", APIKey: "vision-key", MaxConcurrent: 2, MaxQueueWait: 1000},
	}
	route := config.Route{
		Match:    "*",
		Provider: "gem-chat",
		Model:    "gemini-2.5-pro",
		Vision:   &config.Vision{Provider: "gem-vision", Model: "gemini-2.5-flash"},
	}
	qm := queue.NewManager()
	srv := &server{
		cfg: &config.Config{
			Host: "127.0.0.1", Port: 7789, Timeout: 2000, StreamActivityTimeout: 2000,
			DirectMode: true, DirectTimeoutNoStream: 2000, DirectTimeoutStreamHeader: 2000, DirectTimeoutStreamActive: 2000,
			Providers:       providers,
			Routes:          []config.Route{route},
			GlobalUserAgent: &config.GlobalUserAgents{Gemini: "gemini-vision-ua/1.0", OpenAI: "openai-wrong-ua/1.0"},
			GlobalUpstreamExtras: &config.GlobalUpstreamExtras{
				Gemini: &config.UpstreamExtras{
					Headers: map[string]string{"x-global-gemini-vision": "yes"},
					Body:    map[string]any{"generationConfig": map[string]any{"seed": 7}},
				},
				OpenAI: &config.UpstreamExtras{
					Headers: map[string]string{"x-global-gemini-vision": "wrong-openai"},
				},
			},
		},
		qm:                qm,
		resolveHTTPClient: testClientResolver(upstream.Client()),
		metrics:           metrics.NewCollector(10),
		providerHealth:    providerhealth.NewChecker(),
		translator:        vision.New(imgCache, qm, testClientResolver(upstream.Client()), true),
	}

	// 场景 A：base64 图片走 Gemini 视觉识别并透传 Gemini 全局扩展
	base64Req := `{"model":"claude-sonnet-4","max_tokens":128,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}},{"type":"text","text":"描述这张图"}]}]}`
	recA := postInference(srv, "/v1/messages", base64Req)
	if recA.Code != http.StatusOK {
		t.Fatalf("base64 识图请求 status/body = %d/%s", recA.Code, recA.Body.String())
	}
	mu.Lock()
	gotUA, gotHdr, gotSeed := visionUA, visionExtraHdr, visionSeed
	mu.Unlock()
	if gotUA != "gemini-vision-ua/1.0" || gotHdr != "yes" || gotSeed != float64(7) {
		t.Fatalf("Gemini 视觉全局扩展未生效: ua=%q hdr=%q seed=%v", gotUA, gotHdr, gotSeed)
	}

	// 场景 B：外部 URL 图片在 needVision=true 时不得被提前 400 拦截，而应走软降级继续完成对话
	urlReq := `{"model":"gpt-4o","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://images.example/demo.png"}},{"type":"text","text":"看看图"}]}]}`
	recB := postInference(srv, "/v1/chat/completions", urlReq)
	if recB.Code != http.StatusOK {
		t.Fatalf("URL 图片软降级请求 status/body = %d/%s，期望 200", recB.Code, recB.Body.String())
	}
	logs := srv.metrics.Logs(metrics.LogFilter{Limit: 1})
	if len(logs) != 1 || logs[0].VisionFailed != 1 {
		t.Fatalf("URL 图片软降级日志异常: %+v", logs)
	}
	mu.Lock()
	gotChatBody := chatBody
	mu.Unlock()
	rawChat, _ := json.Marshal(gotChatBody)
	if !strings.Contains(string(rawChat), "识别失败") {
		t.Fatalf("主 Gemini 请求未包含软降级后的文本占位: %s", string(rawChat))
	}
}

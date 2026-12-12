package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ai-gateway/internal/config"
)

func TestTargetDisableStreamGeminiSynthesizesAnthropicSSE(t *testing.T) {
	var gotPath string
	var gotBody map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.RequestURI()
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{
			"candidates": [{
				"content": {
					"role": "model",
					"parts": [
						{"text": "先看结果"},
						{"functionCall": {"id": "call_1", "name": "read_file", "args": {"path": "main.go"}}, "thoughtSignature": "sig_1"}
					]
				},
				"finishReason": "STOP"
			}],
			"usageMetadata": {"promptTokenCount": 50, "candidatesTokenCount": 12, "cachedContentTokenCount": 20}
		}`))
	}))
	defer upstream.Close()

	cfg := &config.Config{
		Host:                  "127.0.0.1",
		Port:                  7789,
		Timeout:               5000,
		StreamActivityTimeout: 5000,
		Providers: map[string]*config.Provider{
			"gem": {
				Name:          "gem",
				BaseURL:       upstream.URL,
				APIKey:        "test-key",
				Format:        "gemini",
				MaxConcurrent: 4,
				MaxQueueWait:  3000,
			},
		},
		Routes: []config.Route{{
			Match: "claude-*",
			Targets: []config.Target{{
				Provider:      "gem",
				Model:         "gemini-4-neon",
				DisableStream: true,
			}},
		}},
	}
	srv := newFailoverTestServer(cfg.Providers, cfg.Routes[0], upstream.Client(), cfg.Failover)

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{
		"model": "claude-opus-5-5",
		"max_tokens": 1024,
		"stream": true,
		"messages": [{"role": "user", "content": "hi"}]
	}`))
	req.Host = "127.0.0.1:7789"
	req.Header.Set("content-type", "application/json")
	rec := httptest.NewRecorder()
	srv.handle(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.HasSuffix(gotPath, "/v1beta/models/gemini-4-neon:generateContent") {
		t.Fatalf("上游应命中非流式 :generateContent，实际 = %q", gotPath)
	}
	if ct := rec.Header().Get("content-type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("客户端应收到 text/event-stream，实际 = %q", ct)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"event: message_start",
		"event: content_block_start",
		`"text_delta"`,
		`"先看结果"`,
		`"input_json_delta"`,
		`"read_file"`,
		"event: message_delta",
		`"tool_use"`,
		"event: message_stop",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("合成的 Anthropic SSE 缺少 %s:\n%s", want, body)
		}
	}
}

func TestTargetDisableStreamOpenAIRewritesStreamFalseAndStripsStreamOptions(t *testing.T) {
	var gotBody map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "chatcmpl-test",
			"object": "chat.completion",
			"created": 1700000000,
			"model": "gpt-6",
			"choices": [{"index": 0, "message": {"role": "assistant", "content": "hello"}, "finish_reason": "stop"}],
			"usage": {"prompt_tokens": 5, "completion_tokens": 2, "total_tokens": 7}
		}`))
	}))
	defer upstream.Close()

	cfg := &config.Config{
		Host:                  "127.0.0.1",
		Port:                  7789,
		Timeout:               5000,
		StreamActivityTimeout: 5000,
		Providers: map[string]*config.Provider{
			"oai": {
				Name:          "oai",
				BaseURL:       upstream.URL,
				APIKey:        "test-key",
				Format:        "openai",
				MaxConcurrent: 4,
				MaxQueueWait:  3000,
			},
		},
		Routes: []config.Route{{
			Match: "gpt-*",
			Targets: []config.Target{{
				Provider:      "oai",
				Model:         "gpt-6",
				DisableStream: true,
			}},
		}},
	}
	srv := newFailoverTestServer(cfg.Providers, cfg.Routes[0], upstream.Client(), cfg.Failover)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model": "gpt-6",
		"stream": true,
		"stream_options": {"include_usage": true},
		"messages": [{"role": "user", "content": "hi"}]
	}`))
	req.Host = "127.0.0.1:7789"
	req.Header.Set("content-type", "application/json")
	rec := httptest.NewRecorder()
	srv.handle(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if gotBody["stream"] != false {
		t.Fatalf("上游 stream 应被改写为 false，实际 = %#v", gotBody["stream"])
	}
	if _, exists := gotBody["stream_options"]; exists {
		t.Fatalf("非流式上游请求不应残留 stream_options: %#v", gotBody)
	}
	if ct := rec.Header().Get("content-type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("客户端应收到 text/event-stream，实际 = %q", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"hello"`) || !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("合成的 OpenAI Chat SSE 异常:\n%s", body)
	}
}

func TestTargetDisableStreamClientNonStreamReturnsJSON(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{
			"candidates": [{"content": {"role": "model", "parts": [{"text": "plain"}]}, "finishReason": "STOP"}],
			"usageMetadata": {"promptTokenCount": 3, "candidatesTokenCount": 1}
		}`))
	}))
	defer upstream.Close()

	cfg := &config.Config{
		Host:                  "127.0.0.1",
		Port:                  7789,
		Timeout:               5000,
		StreamActivityTimeout: 5000,
		Providers: map[string]*config.Provider{
			"gem": {
				Name:          "gem",
				BaseURL:       upstream.URL,
				APIKey:        "test-key",
				Format:        "gemini",
				MaxConcurrent: 4,
				MaxQueueWait:  3000,
			},
		},
		Routes: []config.Route{{
			Match: "claude-*",
			Targets: []config.Target{{
				Provider:      "gem",
				Model:         "gemini-4-neon",
				DisableStream: true,
			}},
		}},
	}
	srv := newFailoverTestServer(cfg.Providers, cfg.Routes[0], upstream.Client(), cfg.Failover)

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{
		"model": "claude-opus-5-5",
		"max_tokens": 128,
		"stream": false,
		"messages": [{"role": "user", "content": "hi"}]
	}`))
	req.Host = "127.0.0.1:7789"
	req.Header.Set("content-type", "application/json")
	rec := httptest.NewRecorder()
	srv.handle(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("content-type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("客户端非流式应收到 application/json，实际 = %q", ct)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("返回不是合法 JSON: %v", err)
	}
	if out["type"] != "message" {
		t.Fatalf("响应异常: %#v", out)
	}
}

func TestTargetDisableStreamFailoverToStreamingCandidate(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
	}))
	defer first.Close()

	var secondStream any
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		secondStream = body["stream"]
		w.Header().Set("content-type", "text/event-stream")
		_, _ = w.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_2\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"claude-opus-5-5\",\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"from-backup\"}}\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":2}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
	}))
	defer second.Close()

	boolTrue := true
	maxAttempts := 2
	cfg := &config.Config{
		Host:                  "127.0.0.1",
		Port:                  7789,
		Timeout:               5000,
		StreamActivityTimeout: 5000,
		Failover: config.Failover{
			Enabled:       true,
			MaxAttempts:   &maxAttempts,
			OnServerError: &boolTrue,
		},
		Providers: map[string]*config.Provider{
			"p1": {Name: "p1", BaseURL: first.URL, APIKey: "k1", Format: "gemini", MaxConcurrent: 4, MaxQueueWait: 3000},
			"p2": {Name: "p2", BaseURL: second.URL, APIKey: "k2", Format: "anthropic", MaxConcurrent: 4, MaxQueueWait: 3000},
		},
		Routes: []config.Route{{
			Match: "claude-*",
			Targets: []config.Target{
				{Provider: "p1", Model: "gemini-4-neon", DisableStream: true},
				{Provider: "p2", Model: "claude-opus-5-5", DisableStream: false},
			},
		}},
	}
	srv := newFailoverTestServer(cfg.Providers, cfg.Routes[0], http.DefaultClient, cfg.Failover)

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{
		"model": "claude-opus-5-5",
		"max_tokens": 128,
		"stream": true,
		"messages": [{"role": "user", "content": "hi"}]
	}`))
	req.Host = "127.0.0.1:7789"
	req.Header.Set("content-type", "application/json")
	rec := httptest.NewRecorder()
	srv.handle(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("failover 后 status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("x-ai-gateway-provider") != "p2" {
		t.Fatalf("应转移到 p2，实际 = %q", rec.Header().Get("x-ai-gateway-provider"))
	}
	if secondStream != true {
		t.Fatalf("第二个未禁用流式的候选仍应发 stream=true，实际 = %#v", secondStream)
	}
	if !strings.Contains(rec.Body.String(), "from-backup") {
		t.Fatalf("缺少备用候选的流式正文:\n%s", rec.Body.String())
	}
}

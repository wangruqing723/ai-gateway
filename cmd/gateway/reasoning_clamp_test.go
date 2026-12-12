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

func TestMaxReasoningEffortClampsCrossFormatAnthropicToResponses(t *testing.T) {
	var gotBody map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "resp_1",
			"object": "response",
			"status": "completed",
			"model": "gpt-6",
			"output": [{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "ok"}]}],
			"usage": {"input_tokens": 10, "output_tokens": 2}
		}`))
	}))
	defer upstream.Close()

	providers := map[string]*config.Provider{
		"relay": {
			Name:               "relay",
			BaseURL:            upstream.URL,
			APIKey:             "test-key",
			Format:             "openai-responses",
			MaxConcurrent:      4,
			MaxQueueWait:       3000,
			MaxReasoningEffort: "high",
		},
	}
	route := config.Route{
		Match: "claude-*",
		Targets: []config.Target{{
			Provider: "relay",
			Model:    "抗截断-gemini-4-neon",
		}},
	}
	srv := newFailoverTestServer(providers, route, upstream.Client(), config.Failover{})

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{
		"model": "claude-opus-5-5",
		"max_tokens": 1024,
		"thinking": {"type": "adaptive"},
		"output_config": {"effort": "xhigh"},
		"messages": [{"role": "user", "content": "hi"}]
	}`))
	req.Host = "127.0.0.1:7789"
	req.Header.Set("content-type", "application/json")
	rec := httptest.NewRecorder()
	srv.handle(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	reasoning, _ := gotBody["reasoning"].(map[string]any)
	if got := reasoning["effort"]; got != "high" {
		t.Fatalf("reasoning.effort 应被裁剪为 high，实际 = %#v (body=%#v)", got, gotBody)
	}
}

func TestMaxReasoningEffortPassthroughFailoverDoesNotPolluteNextCandidate(t *testing.T) {
	var firstEffort, secondEffort any
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		if reasoning, ok := body["reasoning"].(map[string]any); ok {
			firstEffort = reasoning["effort"]
		}
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"unavailable"}}`))
	}))
	defer first.Close()

	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		if reasoning, ok := body["reasoning"].(map[string]any); ok {
			secondEffort = reasoning["effort"]
		}
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "resp_2",
			"object": "response",
			"status": "completed",
			"model": "gpt-6",
			"output": [{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "ok"}]}],
			"usage": {"input_tokens": 10, "output_tokens": 2}
		}`))
	}))
	defer second.Close()

	providers := map[string]*config.Provider{
		"p1": {
			Name:               "p1",
			BaseURL:            first.URL,
			APIKey:             "k1",
			Format:             "openai-responses",
			MaxConcurrent:      4,
			MaxQueueWait:       3000,
			MaxReasoningEffort: "high",
		},
		"p2": {
			Name:          "p2",
			BaseURL:       second.URL,
			APIKey:        "k2",
			Format:        "openai-responses",
			MaxConcurrent: 4,
			MaxQueueWait:  3000,
		},
	}
	route := config.Route{
		Match: "gpt-*",
		Targets: []config.Target{
			{Provider: "p1", Model: "gpt-6", MaxReasoningEffort: "medium"},
			{Provider: "p2", Model: "gpt-6"},
		},
	}
	maxAttempts := 2
	onServer := true
	srv := newFailoverTestServer(providers, route, first.Client(), config.Failover{
		Enabled:       true,
		MaxAttempts:   &maxAttempts,
		OnServerError: &onServer,
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{
		"model": "gpt-6",
		"reasoning": {"effort": "xhigh"},
		"input": [{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "hi"}]}]
	}`))
	req.Host = "127.0.0.1:7789"
	req.Header.Set("content-type", "application/json")
	rec := httptest.NewRecorder()
	srv.handle(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if firstEffort != "medium" {
		t.Fatalf("候选 1 应使用 target 覆盖的 medium，实际 = %#v", firstEffort)
	}
	if secondEffort != "xhigh" {
		t.Fatalf("候选 2 不应被候选 1 的裁剪污染，应保持 xhigh，实际 = %#v", secondEffort)
	}
}

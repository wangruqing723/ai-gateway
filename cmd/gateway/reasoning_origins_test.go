package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"ai-gateway/internal/config"
)

// 两个 Provider 共用 URL，模拟同一历史中混合多个来源、相同 item id、未知来源和候选切换。
func TestSmartEncryptedContentMixedHistoryFailover(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var req struct {
			Model   string
			Input   []map[string]any
			Include []string
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		switch req.Model {
		case "seed-a":
			fmt.Fprint(w, `{"id":"ra","status":"completed","output":[{"type":"reasoning","id":"rs","encrypted_content":"own-a","summary":[]}]}`)
			return
		case "seed-b":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: response.output_item.done\r\ndata: {\"item\":{\"type\":\"reasoning\",\"encrypted_content\":\"own-b1\"}}\r\n\r\n")
			w.(http.Flusher).Flush()
			fmt.Fprint(w, `data: {"type":"response.completed","response":{"id":"rb","status":"completed","output":[{"type":"reasoning","encrypted_content":"own-b2"}]}}`+"\n\n")
			return
		}
		if len(req.Input) != 5 || len(req.Include) != 1 || req.Include[0] != "reasoning.encrypted_content" {
			t.Errorf("候选 %s 丢失历史或 include", req.Model)
			return
		}
		var kept []string
		for _, item := range req.Input[:4] {
			if item["type"] != "reasoning" || item["summary"] == nil || item["id"] != "rs" {
				t.Errorf("历史推理项被改写: %+v", item)
			}
			if v, ok := item["encrypted_content"].(string); ok {
				kept = append(kept, v)
			}
		}
		want := map[string]string{"first": "own-a", "second": "own-b1,own-b2", "strip": "", "preserve": "own-a,own-b1,own-b2,unknown"}
		if expected, ok := want[req.Model]; !ok || strings.Join(kept, ",") != expected {
			t.Errorf("候选 %s 保留 %v，期望 %s", req.Model, kept, expected)
		}
		if req.Model == "first" {
			w.WriteHeader(502)
			fmt.Fprint(w, `{"error":{"message":"try next"}}`)
			return
		}
		fmt.Fprint(w, responsesOKBody)
	}))
	defer upstream.Close()
	providers := map[string]*config.Provider{
		"a": {Name: "a", BaseURL: upstream.URL, Format: "openai-responses", EncryptedContentPolicy: "smart"},
		"b": {Name: "b", BaseURL: upstream.URL, Format: "openai-responses"},
	}
	route := config.Route{Match: "mixed", Targets: []config.Target{
		{Provider: "a", Model: "first"},
		{Provider: "b", Model: "second", EncryptedContentPolicy: "smart", ContextWindow: contextWindowPtr(8192), TokenEstimator: "o200k_base"},
	}}
	s := newFailoverTestServer(providers, route, upstream.Client(), defaultTestFailover())
	s.cfg.Routes = append(s.cfg.Routes,
		config.Route{Match: "seed-a", Provider: "a", Model: "seed-a"},
		config.Route{Match: "seed-b", Provider: "b", Model: "seed-b"},
		config.Route{Match: "strip", Targets: []config.Target{{Provider: "a", Model: "strip", EncryptedContentPolicy: "strip"}}},
		config.Route{Match: "preserve", Targets: []config.Target{{Provider: "a", Model: "preserve", EncryptedContentPolicy: "preserve"}}},
	)
	for _, seed := range []string{"seed-a", "seed-b"} {
		rec := postInference(s, "/v1/responses", fmt.Sprintf(`{"model":%q,"input":[{"role":"user","content":"hi"}],"stream":%t}`, seed, seed == "seed-b"))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"encrypted_content":"own-`) {
			t.Fatalf("原始响应丢失: %s", rec.Body.String())
		}
	}
	for _, model := range []string{"mixed", "strip", "preserve"} {
		rec := postInference(s, "/v1/responses", fmt.Sprintf(`{"model":%q,"include":["reasoning.encrypted_content"],"input":[
   {"type":"reasoning","id":"rs","summary":[],"encrypted_content":"own-a"},
   {"type":"reasoning","id":"rs","summary":[],"encrypted_content":"own-b1"},
   {"type":"reasoning","id":"rs","summary":[],"encrypted_content":"own-b2"},
   {"type":"reasoning","id":"rs","summary":[],"encrypted_content":"unknown"},
   {"role":"user","content":"continue"}]}`, model))
		if rec.Code != 200 {
			t.Fatalf("%s: status=%d body=%s", model, rec.Code, rec.Body.String())
		}
	}
	if hits.Load() != 6 {
		t.Fatalf("实际发送 %d 次", hits.Load())
	}
}

func TestSmartEncryptedContentBeforeTokenBudget(t *testing.T) {
	var hits atomic.Int32
	cipher := strings.Repeat("abc__def()", 1000)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), `"encrypted_content"`) {
			t.Error("未知密文不应发往上游")
		}
		fmt.Fprintf(w, `{"id":"r1","status":"completed","output":[{"type":"reasoning","encrypted_content":%q}]}`, cipher)
	}))
	defer upstream.Close()
	p := &config.Provider{Name: "p", BaseURL: upstream.URL, Format: "openai-responses", EncryptedContentPolicy: "smart", TokenEstimator: "o200k_base", ContextWindow: contextWindowPtr(1504)}
	s := newFailoverTestServer(map[string]*config.Provider{"p": p}, singleCandidateRoute("p", "m"), upstream.Client(), defaultTestFailover())
	contextMarginZero(s.cfg)
	body := map[string]any{"model": "m", "input": []any{map[string]any{"type": "reasoning", "encrypted_content": cipher}, map[string]any{"role": "user", "content": "test"}}}
	// 未知时应在计数前过滤；上游成功返回相同密文后，必须计入下一次预算。
	for _, want := range []int{200, 413} {
		rec := postInference(s, "/v1/responses", debugConsoleEncodeValue(body))
		if rec.Code != want {
			t.Fatalf("status=%d want=%d", rec.Code, want)
		}
	}
	dbg := debugConsoleRun(s, map[string]any{"mode": "provider", "provider": "p", "clientFormat": "openai-responses", "body": body})
	if !strings.Contains(dbg.Body.String(), "context_window_exceeded") || hits.Load() != 1 {
		t.Fatalf("普通与调试请求未共用来源预算，hits=%d", hits.Load())
	}
}

package proxy

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"ai-gateway/internal/config"
)

func keepsReasoning(c *ReasoningOrigins, p *config.Provider, value string) bool {
	body := map[string]any{"input": []any{map[string]any{"type": "reasoning", "encrypted_content": value}}}
	c.Filter(body, p, config.EncryptedContentSmart)
	return body["input"].([]any)[0].(map[string]any)["encrypted_content"] == value
}

func TestReasoningOriginsSuccessfulDeliveryOnly(t *testing.T) {
	const item = `{"type":"reasoning","encrypted_content":"sample","summary":[]}`
	const good = `{"id":"r","status":"completed","output":[` + item + `]}`
	const done = `data: {"type":"response.output_item.done","item":` + item + `}` + "\n\n"
	const end = `data: {"type":"response.completed","response":` + good + `}` + "\n\n"
	for _, tc := range []struct {
		name, body                  string
		stream, force, reject, want bool
	}{
		{"JSON", good, false, false, false, true},
		{"合成流", good, true, true, false, true},
		{"合成流终态写入失败", good, true, true, true, false},
		{"显式失败事件", `{"type":"response.failed","output":[` + item + `]}`, false, false, false, false},
		{"不完整JSON", `{"status":"incomplete","output":[` + item + `]}`, false, false, false, false},
		{"错误正文", `{"error":{"message":"failed"},"output":[` + item + `]}`, false, false, false, false},
		{"非推理项", `{"status":"completed","output":[{"type":"compaction","encrypted_content":"sample"}]}`, false, false, false, false},
		{"SSE重复事件", done + end, true, false, false, true},
		{"仅item无终态", done, true, false, false, false},
		{"终态写入失败", done + end, true, false, true, false},
		{"失败终态", done + `data: {"type":"response.failed","response":{"status":"failed","error":{"message":"no"}}}` + "\n\n", true, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.stream && !tc.force {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				io.WriteString(w, tc.body)
			}))
			defer up.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			writer := &completionTestWriter{ResponseRecorder: httptest.NewRecorder(), cancel: cancel, cancelAt: "never", rejectTerminal: tc.reject}
			opts := forwardTestOptions(up, writer, "openai-responses", "openai-responses", tc.stream, 1000, 1000)
			opts.ClientReq = opts.ClientReq.WithContext(ctx)
			opts.Provider.Name = "p"
			opts.ForceNonStream = tc.force
			opts.ReasoningOrigins = &ReasoningOrigins{}
			err := Forward(opts)
			if tc.want && err != nil {
				t.Fatal(err)
			}
			if got := keepsReasoning(opts.ReasoningOrigins, opts.Provider, "sample"); got != tc.want {
				t.Fatalf("来源已记录=%t want=%t, err=%v", got, tc.want, err)
			}
			if len(opts.ReasoningOrigins.entries) > 1 || len(opts.reasoningItems) != 0 {
				t.Error("重复记录或污染调用方 Options")
			}
		})
	}
}

func TestReasoningOriginsExpiryIsolationAndBounds(t *testing.T) {
	var c ReasoningOrigins
	a := &config.Provider{Name: "a", Format: "openai-responses", BaseURL: "https://example.invalid"}
	b := *a
	b.BaseURL += "/other"
	batch := reasoningBatch{sha256.Sum256([]byte("v")): {}}
	c.remember(reasoningSource(a), batch, time.Now().Add(-reasoningOriginTTL))
	if keepsReasoning(&c, a, "v") {
		t.Fatal("过期来源仍被信任")
	}
	c.remember(reasoningSource(a), batch, time.Now())
	if !keepsReasoning(&c, a, "v") || keepsReasoning(&c, &b, "v") || keepsReasoning(&ReasoningOrigins{}, a, "v") {
		t.Fatal("地址变更或实例切换后错误命中")
	}
	c.remember(reasoningSource(&b), batch, time.Now())
	if keepsReasoning(&c, a, "v") || keepsReasoning(&c, &b, "v") {
		t.Fatal("多来源冲突应视为未知")
	}
	var many reasoningBatch
	for i := 0; i < maxReasoningItemsPerResponse+2; i++ {
		many.add(map[string]any{"type": "reasoning", "encrypted_content": fmt.Sprint(i)})
	}
	if len(many) != maxReasoningItemsPerResponse {
		t.Fatalf("单次记录超限: %d", len(many))
	}
	for i := 0; i < reasoningOriginLimit; i++ {
		c.remember(reasoningSource(a), reasoningBatch{sha256.Sum256([]byte(fmt.Sprint(i))): {}}, time.Now())
	}
	if len(c.entries) != reasoningOriginLimit || c.order.Len() != reasoningOriginLimit || c.entries[sha256.Sum256([]byte("v"))] != nil {
		t.Fatal("容量或淘汰顺序不符")
	}
}

func TestReasoningOriginsConcurrentAccess(t *testing.T) {
	var c ReasoningOrigins
	p := &config.Provider{Name: "a", Format: "openai-responses"}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				v := fmt.Sprint(j)
				c.remember(reasoningSource(p), reasoningBatch{sha256.Sum256([]byte(v)): {}}, time.Now())
				if !keepsReasoning(&c, p, v) {
					t.Error("并发写入丢失来源")
					return
				}
			}
		}()
	}
	wg.Wait()
}

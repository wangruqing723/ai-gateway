package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ai-gateway/internal/config"
	"ai-gateway/internal/metrics"
)

// terminalCloseRecorder 模拟客户端在读到完整事件后关闭下游连接。
type terminalCloseRecorder struct {
	*httptest.ResponseRecorder
	cancel   context.CancelFunc
	terminal string
}

func (w *terminalCloseRecorder) Flush() {
	w.ResponseRecorder.Flush()
	if strings.HasSuffix(w.Body.String(), w.terminal) {
		w.cancel()
	}
}

func TestResponsesCompletedClientCloseRequestLog(t *testing.T) {
	const delta = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n"
	const completed = "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[]}}\n\n"
	for _, finished := range []bool{false, true} {
		name := "完成前取消"
		payload := delta
		if finished {
			name = "完成后关闭"
			payload += completed
		}
		t.Run(name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, payload)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer upstream.Close()
			srv := newBoundaryTestServer()
			srv.cfg.DirectMode = true
			srv.cfg.DirectTimeoutStreamHeader = 1000
			srv.cfg.DirectTimeoutStreamActive = 1000
			srv.cfg.Providers["local"] = &config.Provider{BaseURL: upstream.URL, Format: "openai-responses", APIKey: "fake"}
			srv.cfg.Routes = []config.Route{{Match: "test", Provider: "local", Model: "test"}}
			srv.resolveHTTPClient = testClientResolver(upstream.Client())
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req := httptest.NewRequest(http.MethodPost, "http://localhost/v1/responses", strings.NewReader(`{"model":"test","stream":true,"input":[{"role":"user","content":"你好"}],"tools":[{"type":"namespace","name":"local","tools":[{"type":"function","name":"read","parameters":{"type":"object","properties":{}}}]}]}`)).WithContext(ctx)
			req.Header.Set("Content-Type", "application/json")
			writer := &terminalCloseRecorder{ResponseRecorder: httptest.NewRecorder(), cancel: cancel, terminal: payload}
			srv.handle(writer, req)
			logs := srv.metrics.Logs(metrics.LogFilter{})
			if len(logs) != 1 {
				t.Fatalf("日志条数=%d", len(logs))
			}
			got := logs[0]
			if ctx.Err() == nil {
				t.Fatal("客户端并未关闭")
			}
			if finished {
				if got.Error != "" || got.ErrorSource != "" || got.Status != 200 {
					t.Fatalf("完成请求误报错误：%+v", got)
				}
				if len(got.AttemptDetails) != 1 || got.AttemptDetails[0].Error != "" || got.AttemptDetails[0].Outcome != "success" {
					t.Fatalf("完成尝试误报错误：%+v", got.AttemptDetails)
				}
			} else if got.ErrorCategory != "client_disconnected" || got.Error == "" {
				t.Fatalf("真正取消被忽略：%+v", got)
			}
		})
	}
}

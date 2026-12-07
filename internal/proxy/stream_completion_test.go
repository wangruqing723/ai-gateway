package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ai-gateway/internal/config"
	"ai-gateway/internal/converter"
)

// completionTestWriter 模拟客户端读完一个事件后立即关闭连接，或在终态写出时失败。
type completionTestWriter struct {
	*httptest.ResponseRecorder
	cancel          context.CancelFunc
	cancelAt        string
	rejectTerminal  bool
	rejectSeparator bool
}

func (w *completionTestWriter) Write(p []byte) (int, error) {
	if w.rejectSeparator && string(p) == "\n" && strings.Contains(w.Body.String(), `"type":"response.completed"`) {
		w.cancel()
		return 0, io.ErrClosedPipe
	}
	if w.rejectTerminal && strings.Contains(string(p), `"type":"response.completed"`) {
		w.cancel()
		return 0, io.ErrClosedPipe
	}
	return w.ResponseRecorder.Write(p)
}

func (w *completionTestWriter) Flush() {
	w.ResponseRecorder.Flush()
	if strings.HasSuffix(w.Body.String(), w.cancelAt) {
		w.cancel()
	}
}

func TestResponsesCompletionObserverBoundaries(t *testing.T) {
	const completed = `data: {"type":"response.completed","response":{"status":"completed","output":[]}}` + "\n\n"
	for _, tc := range []struct {
		name, payload string
		want          bool
	}{
		{"完整事件", completed, true},
		{"CRLF", strings.ReplaceAll(completed, "\n", "\r\n"), true},
		{"多行JSON", "event: response.completed\ndata: {\ndata: \"response\":{\"status\":\"completed\"}\ndata: }\n\n", true},
		{"只有事件名", "event: response.completed\n\n", false},
		{"非JSON", "event: response.completed\ndata: invalid\n\n", false},
		{"未完成状态", "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"in_progress\"}}\n\n", false},
		{"缺少状态", "data: {\"type\":\"response.completed\",\"response\":{}}\n\n", false},
		{"截断终态", strings.TrimSuffix(completed, "\n"), false},
		{"不是整个响应终态", "data: {\"type\":\"response.output_item.done\",\"item\":{\"status\":\"completed\"}}\n\n", false},
		{"终态含错误", "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"error\":{\"message\":\"失败\"}}}\n\n", false},
		{"错误后伪成功", "data: {\"type\":\"error\",\"message\":\"失败\"}\n\n" + completed, false},
		{"成功后错误", completed + "data: {\"type\":\"error\",\"message\":\"失败\"}\n\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for size := 1; size <= len(tc.payload); size++ {
				o := &streamErrorObserver{opts: &Options{Provider: &config.Provider{Format: "openai-responses"}}}
				for i := 0; i < len(tc.payload); i += size {
					o.feed([]byte(tc.payload[i:min(i+size, len(tc.payload))]))
				}
				if o.bytesRead != int64(len(tc.payload)) {
					t.Fatalf("分块=%d，原始字节数=%d", size, o.bytesRead)
				}
				if o.completedThrough(0) || o.completedThrough(int64(len(tc.payload))) != tc.want {
					t.Fatalf("分块=%d，交付终态判定错误：%+v", size, o)
				}
				if tc.want && o.completedThrough(o.completedAt-1) {
					t.Fatal("终态最后一个分隔字节未写出却记为成功")
				}
			}
		})
	}
}

func TestForwardResponsesCompletedDoesNotWaitForEOF(t *testing.T) {
	const completed = "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[]}}\n\n"
	for _, namespace := range []bool{false, true} {
		name := "纯透传"
		if namespace {
			name = "命名空间还原"
		}
		t.Run(name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, completed)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer upstream.Close()
			writer := httptest.NewRecorder()
			opts := forwardTestOptions(upstream, writer, "openai-responses", "openai-responses", true, 1000, 100)
			if namespace {
				opts.ToolNamespaces = map[string]converter.NamespacedName{"local__read": {Namespace: "local", Name: "read"}}
			}
			if err := Forward(opts); err != nil {
				t.Fatalf("已结束的流仍等 EOF 直到超时：%v", err)
			}
			if writer.Body.String() != completed {
				t.Fatal("完成事件未原样写出")
			}
			if opts.responseCompleted {
				t.Fatal("调用方 Options 被污染")
			}
		})
	}
}

func TestForwardResponsesCompletionSeparatorWriteFailure(t *testing.T) {
	const completed = "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, completed)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer := &completionTestWriter{ResponseRecorder: httptest.NewRecorder(), cancel: cancel, cancelAt: "不触发", rejectSeparator: true}
	opts := forwardTestOptions(upstream, writer, "openai-responses", "openai-responses", true, 1000, 1000)
	opts.ClientReq = opts.ClientReq.WithContext(ctx)
	opts.ToolNamespaces = map[string]converter.NamespacedName{"local__read": {Namespace: "local", Name: "read"}}
	var diagnostic ErrorDiagnostic
	opts.OnDiagnostic = func(d ErrorDiagnostic) { diagnostic = d }
	if err := Forward(opts); err != nil {
		t.Fatal(err)
	}
	if diagnostic.Category != "client_disconnected" {
		t.Fatalf("事件分隔写失败却记为成功：%+v", diagnostic)
	}
}

func TestForwardResponsesCompletionRestoredNamespace(t *testing.T) {
	// 还原工具名和 CRLF 归一化都会改变出站字节数，不能拿它与入站事件边界直接比较。
	const payload = "event: response.completed\r\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"function_call\",\"name\":\"local__read\",\"arguments\":\"{}\"}]}}\r\n\r\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, payload)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer := &completionTestWriter{ResponseRecorder: httptest.NewRecorder(), cancel: cancel, cancelAt: "\n\n"}
	opts := forwardTestOptions(upstream, writer, "openai-responses", "openai-responses", true, 1000, 1000)
	opts.ClientReq = opts.ClientReq.WithContext(ctx)
	opts.ToolNamespaces = map[string]converter.NamespacedName{"local__read": {Namespace: "local", Name: "read"}}
	var diagnostic ErrorDiagnostic
	opts.OnDiagnostic = func(d ErrorDiagnostic) { diagnostic = d }
	if err := Forward(opts); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() == nil || diagnostic.Source != "" {
		t.Fatalf("还原后正常关闭被误判：取消=%v，诊断=%+v", ctx.Err(), diagnostic)
	}
	if got := writer.Body.String(); !strings.Contains(got, `"namespace":"local"`) || strings.Contains(got, "local__read") || strings.Contains(got, "\r") {
		t.Fatalf("未按既有规则还原工具身份和行分隔：%q", got)
	}
}

func TestForwardResponsesCompletedBeforeClientClose(t *testing.T) {
	const delta = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n"
	const completed = "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[]}}\n\n"
	const failed = "data: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"upstream_error\",\"message\":\"失败\"}}}\n\n"
	for _, tc := range []struct {
		name           string
		payload        string
		wantCanceled   bool
		rejectTerminal bool
	}{
		{name: "完整终态后关闭", payload: delta + completed},
		{name: "内容后提前关闭", payload: delta, wantCanceled: true},
		{name: "终态缺少事件分隔", payload: delta + strings.TrimSuffix(completed, "\n"), wantCanceled: true},
		{name: "失败终态后关闭", payload: delta + failed, wantCanceled: true},
		{name: "终态写出失败", payload: delta + completed, rejectTerminal: true, wantCanceled: true},
	} {
		for _, namespace := range []bool{false, true} {
			name := tc.name + "/纯透传"
			if namespace {
				name = tc.name + "/命名空间还原"
			}
			t.Run(name, func(t *testing.T) {
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, tc.payload)
					w.(http.Flusher).Flush()
					// 故意不先发 EOF，确保测试由客户端关闭而不是上游关流结束。
					<-r.Context().Done()
				}))
				defer upstream.Close()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				writer := &completionTestWriter{ResponseRecorder: httptest.NewRecorder(), cancel: cancel, cancelAt: tc.payload, rejectTerminal: tc.rejectTerminal}
				opts := forwardTestOptions(upstream, writer, "openai-responses", "openai-responses", true, 1000, 1000)
				opts.ClientReq = opts.ClientReq.WithContext(ctx)
				if namespace {
					opts.ToolNamespaces = map[string]converter.NamespacedName{"local__read": {Namespace: "local", Name: "read"}}
				}
				var diagnostic ErrorDiagnostic
				opts.OnDiagnostic = func(d ErrorDiagnostic) { diagnostic = d }
				var logs []string
				opts.Log = func(format string, _ ...any) { logs = append(logs, format) }
				if err := Forward(opts); err != nil {
					t.Fatalf("Forward() = %v", err)
				}
				if !errors.Is(ctx.Err(), context.Canceled) {
					t.Fatal("没有实际触发客户端取消")
				}
				if tc.wantCanceled {
					if diagnostic.Source != "client" || diagnostic.Category != "client_disconnected" {
						t.Fatalf("提前关闭被误当作成功：%+v", diagnostic)
					}
				} else {
					if diagnostic.Source != "" {
						t.Fatalf("已完整转发成功终态却误报取消：%+v", diagnostic)
					}
					if strings.Contains(strings.Join(logs, "\n"), "客户端断开") {
						t.Fatal("成功结束仍输出客户端断开日志")
					}
					if writer.Body.String() != tc.payload {
						t.Fatal("成功终态或原始 SSE 分隔被改动")
					}
				}
			})
		}
	}
}

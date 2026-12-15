package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ai-gateway/internal/config"
)

func TestDiagnosticKnownCredentialBeforeTruncation(t *testing.T) {
	secret := "private-credential-abcdef"
	raw := strings.Repeat("x", maxObservedErrorBodyBytes-5) + secret
	_, observed, truncated, _ := readErrorBody(strings.NewReader(raw), maxErrorBodyBytes, secret)
	if !truncated || strings.Contains(observed, "priva") {
		t.Fatalf("截断泄露: %q", observed)
	}
}

func TestObserverEOFError(t *testing.T) {
	var got ErrorDiagnostic
	o := &streamErrorObserver{opts: &Options{Provider: &config.Provider{Format: "openai-responses"}, OnDiagnostic: func(d ErrorDiagnostic) { got = d }}}
	o.feed([]byte("data: {\"type\":\"error\",\"code\":\"broken\",\"message\":\"failed\"}"))
	o.finish()
	if got.Code != "broken" {
		t.Fatalf("未捕获EOF: %+v", got)
	}
}

func TestPassthroughErrorKeepsClientBytes(t *testing.T) {
	payload := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\ndata: {\"type\":\"error\",\"code\":\"upstream_http2_stream_error\",\"message\":\"Upstream HTTP/2 stream failed\"}\n\n"
	upstream := newStreamServer(nil, func(w http.ResponseWriter) { io.WriteString(w, payload) })
	defer upstream.Close()
	recorder := httptest.NewRecorder()
	opts := forwardTestOptions(upstream, recorder, "openai-responses", "openai-responses", true, 500, 500)
	var got ErrorDiagnostic
	opts.OnDiagnostic = func(d ErrorDiagnostic) { got = d }
	retries := 0
	opts.ShouldRetry = func(int, time.Duration, error) bool { retries++; return false }
	if err := Forward(opts); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != 200 || recorder.Body.String() != payload || retries != 0 || got.Source != "upstream" {
		t.Fatalf("状态=%d 重试=%d 诊断=%+v 正文=%s", recorder.Code, retries, got, recorder.Body.String())
	}
}

func TestErrorObserverChunkBoundaries(t *testing.T) {
	payload := "event: error\r\ndata: {\"type\":\"error\",\r\ndata: \"code\":\"upstream_http2_stream_error\",\"message\":\"Upstream HTTP/2 stream failed\"}\r\n\r\n"
	for size := 1; size < 30; size++ {
		var got []ErrorDiagnostic
		o := &streamErrorObserver{opts: &Options{Provider: &config.Provider{Format: "openai-responses"}, OnDiagnostic: func(d ErrorDiagnostic) { got = append(got, d) }}}
		for i := 0; i < len(payload); i += size {
			end := i + size
			if end > len(payload) {
				end = len(payload)
			}
			o.feed([]byte(payload[i:end]))
		}
		if len(got) != 1 || got[0].Code != "upstream_http2_stream_error" || got[0].BodyState != "available" {
			t.Fatalf("分块=%d: %+v", size, got)
		}
	}
}

func TestErrorObserverHugeOutputExcluded(t *testing.T) {
	var got ErrorDiagnostic
	o := &streamErrorObserver{opts: &Options{Provider: &config.Provider{Format: "openai-responses"}, OnDiagnostic: func(d ErrorDiagnostic) { got = d }}}
	o.feed([]byte("data: {\"type\":\"response.failed\",\"response\":{\"output\":[\"" + strings.Repeat("private", 20000) + "\"],\"error\":{\"code\":\"token_limit\",\"message\":\"denied\"}}}\n\n"))
	if got.Code != "token_limit" || strings.Contains(got.Body, "private") || len(got.Body) > 8192 {
		t.Fatalf("不应记录成功内容: %+v", got)
	}
}

func TestDiagnosticProtocolMatrix(t *testing.T) {
	for _, format := range []string{"anthropic", "openai", "openai-responses"} {
		for _, stream := range []bool{false, true} {
			t.Run(format+fmt.Sprint(stream), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(403)
					io.WriteString(w, `{"error":{"type":"permission_error","code":"denied","message":"Bearer private-token","details":{"password":"private"}}}`)
				}))
				defer server.Close()
				out := httptest.NewRecorder()
				client := format
				if format == "openai" {
					client = "openai-chat"
				}
				opts := forwardTestOptions(server, out, format, client, stream, 500, 500)
				var d ErrorDiagnostic
				opts.OnDiagnostic = func(v ErrorDiagnostic) { d = v }
				_ = Forward(opts)
				if d.Source != "upstream" || d.Code != "denied" || strings.Contains(d.Body, "private") || d.BodyState != "available" {
					t.Fatalf("诊断错误: %+v", d)
				}
			})
		}
	}
}

func TestDiagnosticCredentialEncodingAndCompleteMessage(t *testing.T) {
	if got := SanitizeDiagnostic("status", "secret-long"); got != "status" {
		t.Fatalf("误改完整消息: %s", got)
	}
	secret := "credential\"with\\escape"
	raw, _ := json.Marshal(map[string]any{"message": secret})
	opts := &Options{Provider: &config.Provider{APIKey: secret}}
	opts.OnDiagnostic = func(d ErrorDiagnostic) {
		if strings.Contains(d.Body, "credential") {
			t.Fatalf("转义凭据泄漏: %s", d.Body)
		}
	}
	reportDiagnostic(opts, ErrorDiagnostic{Body: string(raw)})
}

func TestDiagnosticTransportAndClient(t *testing.T) {
	req := httptest.NewRequest("POST", "http://localhost", nil)
	var d ErrorDiagnostic
	opts := &Options{Provider: &config.Provider{}, ClientReq: req, OnDiagnostic: func(v ErrorDiagnostic) { d = v }}
	classifyDiagnosticError(opts, context.DeadlineExceeded)
	if d.Source != "transport" {
		t.Fatalf("超时来源: %+v", d)
	}
	ctx, cancel := context.WithCancel(req.Context())
	cancel()
	opts.ClientReq = req.WithContext(ctx)
	classifyDiagnosticError(opts, nil)
	if d.Source != "client" {
		t.Fatalf("取消来源: %+v", d)
	}
}

// setObservedErrorBodyTimeout 临时缩短错误正文采集窗口，测试结束后恢复。
func setObservedErrorBodyTimeout(t *testing.T, timeout time.Duration) {
	t.Helper()
	old := observedErrorBodyTimeout
	observedErrorBodyTimeout = timeout
	t.Cleanup(func() { observedErrorBodyTimeout = old })
}

// TestObservedErrorBodyTimeoutMarksNotCaptured 覆盖空正文 + 读取超时：
// 必须标成 not_captured，而不是把「没读到」误标成「上游没给」。
func TestObservedErrorBodyTimeoutMarksNotCaptured(t *testing.T) {
	setObservedErrorBodyTimeout(t, 50*time.Millisecond)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()

	opts := forwardTestOptions(upstream, httptest.NewRecorder(), "openai", "openai-chat", true, 500, 2_000)
	opts.ShouldRetry = func(status int, _ time.Duration, err error) bool {
		return status == http.StatusTooManyRequests && err == nil
	}
	var got ErrorDiagnostic
	opts.OnDiagnostic = func(d ErrorDiagnostic) { got = d }

	started := time.Now()
	if err := Forward(opts); !errors.Is(err, ErrAttemptAbandoned) {
		t.Fatalf("Forward() error = %v, want ErrAttemptAbandoned", err)
	}
	if elapsed := time.Since(started); elapsed >= time.Second {
		t.Fatalf("Forward() 耗时 = %s，采集超时后应立即放弃", elapsed)
	}
	if got.BodyState != "not_captured" {
		t.Fatalf("BodyState = %q, want not_captured（diag=%+v）", got.BodyState, got)
	}
}

// TestObservedErrorBodyPartialTimeoutMarksTruncated 覆盖「读到一部分后超时」：
// 部分正文仍要保留并标 truncated，不能当完整正文。
func TestObservedErrorBodyPartialTimeoutMarksTruncated(t *testing.T) {
	setObservedErrorBodyTimeout(t, 150*time.Millisecond)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, `{"error":"partial`)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()

	opts := forwardTestOptions(upstream, httptest.NewRecorder(), "openai", "openai-chat", true, 500, 2_000)
	opts.ShouldRetry = func(status int, _ time.Duration, err error) bool {
		return status == http.StatusBadGateway && err == nil
	}
	var got ErrorDiagnostic
	opts.OnDiagnostic = func(d ErrorDiagnostic) { got = d }

	if err := Forward(opts); !errors.Is(err, ErrAttemptAbandoned) {
		t.Fatalf("Forward() error = %v, want ErrAttemptAbandoned", err)
	}
	if !got.Truncated || got.BodyState != "truncated" || !strings.Contains(got.Body, "partial") {
		t.Fatalf("部分正文诊断 = %+v, want truncated/truncated 且保留已读片段", got)
	}
}

// TestObservedErrorBodySlowInsideWindowIsAvailable 覆盖跨国链路常见的慢正文：
// 200ms 才到达的 400 正文仍在 1 秒窗口内，应完整采集并脱敏。
func TestObservedErrorBodySlowInsideWindowIsAvailable(t *testing.T) {
	const secret = "slow-body-secret"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.(http.Flusher).Flush()
		time.Sleep(200 * time.Millisecond)
		_, _ = io.WriteString(w, `{"error":{"message":"bad `+secret+`"}}`)
	}))
	defer upstream.Close()

	opts := forwardTestOptions(upstream, httptest.NewRecorder(), "openai", "openai-chat", true, 500, 2_000)
	opts.Provider.APIKey = secret
	opts.ShouldRetry = func(status int, _ time.Duration, err error) bool {
		return status == http.StatusBadRequest && err == nil
	}
	var got ErrorDiagnostic
	opts.OnDiagnostic = func(d ErrorDiagnostic) { got = d }

	if err := Forward(opts); !errors.Is(err, ErrAttemptAbandoned) {
		t.Fatalf("Forward() error = %v, want ErrAttemptAbandoned", err)
	}
	if got.BodyState != "available" || got.Truncated || strings.Contains(got.Body, secret) || !strings.Contains(got.Body, "[REDACTED]") {
		t.Fatalf("慢正文诊断 = %+v, want 完整采集且脱敏", got)
	}
}

// TestObservedErrorBodyZeroByteIsNotProvided 覆盖上游真实返回 0 字节 400：
// 正常 EOF 且没有正文时仍应是 not_provided，与读取失败区分。
func TestObservedErrorBodyZeroByteIsNotProvided(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer upstream.Close()

	opts := forwardTestOptions(upstream, httptest.NewRecorder(), "openai", "openai-chat", true, 500, 2_000)
	opts.ShouldRetry = func(status int, _ time.Duration, err error) bool {
		return status == http.StatusBadRequest && err == nil
	}
	var got ErrorDiagnostic
	opts.OnDiagnostic = func(d ErrorDiagnostic) { got = d }

	if err := Forward(opts); !errors.Is(err, ErrAttemptAbandoned) {
		t.Fatalf("Forward() error = %v, want ErrAttemptAbandoned", err)
	}
	if got.BodyState != "not_provided" || got.Body != "" || got.Truncated {
		t.Fatalf("空正文诊断 = %+v, want not_provided", got)
	}
}

// TestNonAbandonedErrorBodyReadFailureMarksNotCaptured 覆盖非放弃路径：
// 流式与非流式的错误正文读取超时/读错且为空时，同样标 not_captured。
func TestNonAbandonedErrorBodyReadFailureMarksNotCaptured(t *testing.T) {
	tests := []struct {
		name      string
		streaming bool
		activity  int
	}{
		{name: "流式", streaming: true, activity: 50},
		{name: "非流式", streaming: false, activity: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer upstream.Close()

			opts := forwardTestOptions(upstream, httptest.NewRecorder(), "openai", "openai-chat", tc.streaming, 500, tc.activity)
			if !tc.streaming {
				// 非流式整体超时给一个比活跃超时更快的窗口，尽快覆盖读取中断。
				opts.TimeoutMs = 50
			}
			var got ErrorDiagnostic
			opts.OnDiagnostic = func(d ErrorDiagnostic) { got = d }

			if err := Forward(opts); err == nil {
				t.Fatal("Forward() error = nil, want 错误正文读取超时")
			}
			if got.BodyState != "not_captured" || got.Body != "" || got.Truncated {
				t.Fatalf("诊断 = %+v, want not_captured", got)
			}
		})
	}
}

// TestClassifyDiagnosticErrorCategories 校验传输层错误分类与 cmd/gateway 的命名对齐。
func TestClassifyDiagnosticErrorCategories(t *testing.T) {
	tests := []struct {
		name         string
		err          error
		wantSource   string
		wantCategory string
	}{
		{name: "响应头超时", err: fmt.Errorf("%w: %w", ErrStreamHeaderTimeout, context.DeadlineExceeded), wantSource: "transport", wantCategory: "header_timeout"},
		{name: "整体超时", err: fmt.Errorf("%w: %w", ErrRequestTimeout, context.DeadlineExceeded), wantSource: "transport", wantCategory: "timeout"},
		{name: "裸截止时间", err: context.DeadlineExceeded, wantSource: "transport", wantCategory: "timeout"},
		{name: "普通连接错误", err: io.EOF, wantSource: "transport", wantCategory: "transport_error"},
		{name: "转换错误", err: fmt.Errorf("%w: bad", ErrConversion), wantSource: "unknown", wantCategory: "response_conversion_error"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://client.test/v1/messages", nil)
			var got ErrorDiagnostic
			opts := &Options{Provider: &config.Provider{}, ClientReq: req, OnDiagnostic: func(d ErrorDiagnostic) { got = d }}
			classifyDiagnosticError(opts, tc.err)
			if got.Source != tc.wantSource || got.Category != tc.wantCategory {
				t.Fatalf("分类 = %s/%s, want %s/%s", got.Source, got.Category, tc.wantSource, tc.wantCategory)
			}
		})
	}
}

// TestForwardTerminalTimeoutWrapsSentinels 覆盖终态（不转移）路径：
// 响应头超时与整体超时都必须返回包装错误，同时仍能被 context.DeadlineExceeded 命中。
func TestForwardTerminalTimeoutWrapsSentinels(t *testing.T) {
	t.Run("流式响应头超时", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(200 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
		}))
		defer upstream.Close()

		opts := forwardTestOptions(upstream, httptest.NewRecorder(), "openai", "openai-chat", true, 40, 500)
		var got ErrorDiagnostic
		opts.OnDiagnostic = func(d ErrorDiagnostic) { got = d }
		err := Forward(opts)
		if !errors.Is(err, ErrStreamHeaderTimeout) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Forward() error = %v, want 同时命中 ErrStreamHeaderTimeout 与 DeadlineExceeded", err)
		}
		if got.Category != "header_timeout" {
			t.Fatalf("诊断类别 = %q, want header_timeout", got.Category)
		}
	})

	t.Run("非流式整体超时", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(200 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
		}))
		defer upstream.Close()

		opts := forwardTestOptions(upstream, httptest.NewRecorder(), "openai", "openai-chat", false, 0, 0)
		opts.TimeoutMs = 40
		var got ErrorDiagnostic
		opts.OnDiagnostic = func(d ErrorDiagnostic) { got = d }
		err := Forward(opts)
		if !errors.Is(err, ErrRequestTimeout) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Forward() error = %v, want 同时命中 ErrRequestTimeout 与 DeadlineExceeded", err)
		}
		if got.Category != "timeout" {
			t.Fatalf("诊断类别 = %q, want timeout", got.Category)
		}
	})
}

package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"ai-gateway/internal/config"
	"ai-gateway/internal/converter"
)

const (
	testMaxResponseBodyBytes = 32 << 20
	testMaxErrorBodyBytes    = 1 << 20
	testMaxSSEEventBytes     = 8 << 20
)

func TestForwardStreamContinuesAfterHeaders(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()

		time.Sleep(20 * time.Millisecond)
		_, _ = io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(20 * time.Millisecond)
		_, _ = io.WriteString(w, "data: second\n\n")
		w.(http.Flusher).Flush()
	}))
	defer upstream.Close()

	recorder := httptest.NewRecorder()
	err := Forward(forwardTestOptions(upstream, recorder, "openai", "openai-chat", true, 500, 500))
	if err != nil {
		t.Fatalf("Forward() error = %v", err)
	}

	body := recorder.Body.String()
	if !strings.Contains(body, "data: first") || !strings.Contains(body, "data: second") {
		t.Fatalf("stream body = %q, want both SSE chunks", body)
	}
}

func TestForwardStreamHeaderTimeout(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(150 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	recorder := httptest.NewRecorder()
	started := time.Now()
	err := Forward(forwardTestOptions(upstream, recorder, "openai", "openai-chat", true, 40, 500))
	if err == nil {
		t.Fatal("Forward() error = nil, want header timeout")
	}
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("Forward() elapsed = %s, want prompt header timeout", elapsed)
	}
	if recorder.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusGatewayTimeout)
	}
	if !strings.Contains(recorder.Body.String(), "timeout_error") {
		t.Fatalf("body = %q, want timeout_error", recorder.Body.String())
	}
}

func TestForwardStreamErrorBodyTimeout(t *testing.T) {
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer upstream.Close()

	clientCtx, cancelClient := context.WithCancel(context.Background())
	defer cancelClient()
	recorder := httptest.NewRecorder()
	opts := forwardTestOptions(upstream, recorder, "openai", "openai-chat", true, 500, 40)
	opts.ClientReq = opts.ClientReq.WithContext(clientCtx)
	done := make(chan error, 1)
	go func() { done <- Forward(opts) }()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Forward() error = nil, want error-body timeout")
		}
		if recorder.Code != http.StatusGatewayTimeout || !strings.Contains(recorder.Body.String(), "timeout_error") {
			t.Fatalf("status/body = %d/%q, want 504 timeout_error", recorder.Code, recorder.Body.String())
		}
	case <-time.After(250 * time.Millisecond):
		cancelClient()
		close(release)
		<-done
		t.Fatal("streaming error response body held Forward past activity timeout")
	}
}

func TestForwardAbandonsStalledErrorBodyAfterShortObservation(t *testing.T) {
	// 采集窗口默认放宽到 1s，这里用短超时覆盖「不能等满上游活跃超时」这条断言。
	oldTimeout := observedErrorBodyTimeout
	observedErrorBodyTimeout = 50 * time.Millisecond
	t.Cleanup(func() { observedErrorBodyTimeout = oldTimeout })

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()

	var observed string
	recorder := httptest.NewRecorder()
	opts := forwardTestOptions(upstream, recorder, "openai", "openai-chat", true, 500, 2_000)
	opts.ShouldRetry = func(status int, _ time.Duration, err error) bool {
		return status == http.StatusTooManyRequests && err == nil
	}
	opts.OnErrorBody = func(body string, _ bool) { observed = body }
	started := time.Now()
	err := Forward(opts)
	if !errors.Is(err, ErrAttemptAbandoned) {
		t.Fatalf("Forward() error = %v，期望 ErrAttemptAbandoned", err)
	}
	if elapsed := time.Since(started); elapsed >= 500*time.Millisecond {
		t.Fatalf("Forward() 耗时 = %s，不能等待 %s 的活跃超时", elapsed, 2*time.Second)
	}
	if len(observed) > maxObservedErrorBodyBytes {
		t.Fatalf("观测错误正文长度 = %d，超过 %d", len(observed), maxObservedErrorBodyBytes)
	}
}

func TestForwardStreamWriteDeadlineReleasesBlockedClient(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, "data: blocked-client\n\n")
		w.(http.Flusher).Flush()
	}))
	defer upstream.Close()

	writer := newDeadlineBlockingWriter()
	done := make(chan error, 1)
	go func() {
		done <- Forward(forwardTestOptions(upstream, writer, "openai", "openai-chat", true, 500, 40))
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Forward() error = nil, want downstream write timeout")
		}
	case <-time.After(250 * time.Millisecond):
		writer.release()
		<-done
		t.Fatal("blocked downstream client held Forward without a write deadline")
	}
}

func TestForwardStreamHTTPErrorWriteDeadlineReleasesBlockedClient(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"bad request"}`)
	}))
	defer upstream.Close()

	writer := newDeadlineBlockingWriter()
	done := make(chan error, 1)
	go func() {
		done <- Forward(forwardTestOptions(upstream, writer, "openai", "openai-chat", true, 500, 40))
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Forward() error = nil, want downstream write timeout")
		}
	case <-time.After(250 * time.Millisecond):
		writer.release()
		<-done
		t.Fatal("stream HTTP error write blocked without a deadline")
	}
}

func TestForwardReturnsImmediatelyAfterTransformedSuccessTerminal(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `data: {"model":"gpt-upstream","choices":[{"delta":{"role":"assistant"},"finish_reason":null}]}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"model":"gpt-upstream","choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()

	started := time.Now()
	err := Forward(forwardTestOptions(upstream, httptest.NewRecorder(), "openai", "openai-responses", true, 500, 500))
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 200*time.Millisecond {
		t.Fatalf("Forward() waited %s after success terminal", elapsed)
	}
}

func TestForwardTransformedEOFUsesTransformerFailureState(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-upstream\"}}\n\n")
		w.(http.Flusher).Flush()
	}))
	defer upstream.Close()

	recorder := httptest.NewRecorder()
	err := Forward(forwardTestOptions(upstream, recorder, "anthropic", "openai-responses", true, 500, 500))
	if err == nil {
		t.Fatal("Forward() error = nil, want incomplete transformed stream error")
	}
	assertResponsesFailureContinuesCreatedState(t, recorder.Body.String())
}

func TestForwardTransformedTimeoutUsesTransformerFailureState(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-upstream\"}}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()

	recorder := httptest.NewRecorder()
	err := Forward(forwardTestOptions(upstream, recorder, "anthropic", "openai-responses", true, 500, 40))
	if err == nil {
		t.Fatal("Forward() error = nil, want transformed stream timeout")
	}
	assertResponsesFailureContinuesCreatedState(t, recorder.Body.String())
}

func TestForwardNonStreamBodyTimeoutReturns504(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("content-type", "application/json")
				w.WriteHeader(status)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer upstream.Close()

			recorder := httptest.NewRecorder()
			opts := forwardTestOptions(upstream, recorder, "openai", "openai-chat", false, 0, 0)
			opts.TimeoutMs = 40
			if err := Forward(opts); err == nil {
				t.Fatal("Forward() error = nil, want body timeout")
			}
			if recorder.Code != http.StatusGatewayTimeout || !strings.Contains(recorder.Body.String(), "timeout_error") {
				t.Fatalf("status/body = %d/%q, want 504 timeout_error", recorder.Code, recorder.Body.String())
			}
		})
	}
}

func TestForwardNonStreamWriteDeadlineReleasesBlockedClient(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusBadRequest} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("content-type", "application/json")
				w.WriteHeader(status)
				if status == http.StatusOK {
					_, _ = io.WriteString(w, `{"id":"chatcmpl-test","model":"test","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
				} else {
					_, _ = io.WriteString(w, `{"error":"bad request"}`)
				}
			}))
			defer upstream.Close()

			writer := newDeadlineBlockingWriter()
			opts := forwardTestOptions(upstream, writer, "openai", "openai-chat", false, 0, 0)
			opts.TimeoutMs = 40
			done := make(chan error, 1)
			go func() { done <- Forward(opts) }()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("Forward() error = nil, want downstream write timeout")
				}
			case <-time.After(250 * time.Millisecond):
				writer.release()
				<-done
				t.Fatal("blocked non-stream client held Forward without a write deadline")
			}
		})
	}
}

func TestForwardStreamActivityTimeoutResponses(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()

	recorder := httptest.NewRecorder()
	err := Forward(forwardTestOptions(upstream, recorder, "openai", "openai-responses", true, 500, 50))
	if err == nil || !strings.Contains(err.Error(), "流式传输活跃超时") {
		t.Fatalf("Forward() error = %v, want identifiable activity timeout", err)
	}

	body := recorder.Body.String()
	if !strings.Contains(body, "event: response.failed") || !strings.Contains(body, `"type":"response.failed"`) {
		t.Fatalf("stream body = %q, want response.failed event", body)
	}
	if !strings.Contains(body, `"error":{"code":"timeout_error"`) {
		t.Fatalf("stream body = %q, want Responses error code", body)
	}
	if strings.Contains(body, "[DONE]") {
		t.Fatalf("stream body = %q, Responses timeout must not use [DONE]", body)
	}
}

func TestForwardRejectsOversizedResponse(t *testing.T) {
	t.Run("success response", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, `{"id":"chatcmpl-test","model":"test","choices":[{"index":0,"message":{"role":"assistant","content":"`)
			writeRepeated(w, 'x', testMaxResponseBodyBytes+1)
			_, _ = io.WriteString(w, `"},"finish_reason":"stop"}]}`)
		}))
		defer upstream.Close()

		recorder := httptest.NewRecorder()
		err := Forward(forwardTestOptions(upstream, recorder, "openai", "openai-chat", false, 0, 0))
		if err == nil {
			t.Fatal("Forward() error = nil, want oversized response rejection")
		}
		if recorder.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want %d", recorder.Code, http.StatusBadGateway)
		}
	})

	t.Run("error response", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			writeRepeated(w, 'x', testMaxErrorBodyBytes+1)
		}))
		defer upstream.Close()

		recorder := httptest.NewRecorder()
		err := Forward(forwardTestOptions(upstream, recorder, "openai", "openai-chat", false, 0, 0))
		if err == nil {
			t.Fatal("Forward() error = nil, want oversized error response rejection")
		}
		if recorder.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want %d", recorder.Code, http.StatusBadGateway)
		}
	})
}

func TestForwardCapturesLimitedSanitizedErrorBody(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("x-openai-request-id", "resp-request-id")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":{"message":"bad","token":"secret-token"},"padding":"`+strings.Repeat("x", maxObservedErrorBodyBytes)+`"}`)
	}))
	defer upstream.Close()

	var observed string
	var truncated bool
	var requestID string
	opts := forwardTestOptions(upstream, httptest.NewRecorder(), "openai", "openai-chat", false, 0, 0)
	opts.OnErrorBody = func(body string, wasTruncated bool) { observed, truncated = body, wasTruncated }
	opts.OnUpstreamHeaders = func(_ int, id string, _ time.Duration) { requestID = id }
	if err := Forward(opts); err != nil {
		t.Fatalf("Forward() error = %v", err)
	}
	if !truncated || len(observed) > maxObservedErrorBodyBytes || !strings.Contains(observed, "[REDACTED]") || strings.Contains(observed, "secret-token") {
		t.Fatalf("observed body/truncated = %q/%v", observed, truncated)
	}
	if requestID != "resp-request-id" {
		t.Fatalf("request ID = %q", requestID)
	}
}

func TestForwardRejectsOversizedSSEEvent(t *testing.T) {
	tests := []struct {
		name         string
		clientFormat string
		wantEvent    string
	}{
		{name: "anthropic", clientFormat: "anthropic", wantEvent: "event: error"},
		{name: "responses", clientFormat: "openai-responses", wantEvent: "event: response.failed"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream := newSSEServer(openAISSELine(testMaxSSEEventBytes + 1))
			defer upstream.Close()

			recorder := httptest.NewRecorder()
			err := Forward(forwardTestOptions(upstream, recorder, "openai", tt.clientFormat, true, 500, 500))
			if err == nil {
				t.Fatal("Forward() error = nil, want oversized SSE event rejection")
			}
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want already-committed 200", recorder.Code)
			}
			body := recorder.Body.String()
			if !strings.Contains(body, tt.wantEvent) || !strings.Contains(body, "upstream_error") {
				t.Fatalf("stream body suffix missing protocol failure: %q", tail(body, 512))
			}
			if strings.Contains(body, "[DONE]") {
				t.Fatalf("stream body suffix = %q, failure must not use [DONE]", tail(body, 512))
			}
		})
	}
}

func TestForwardAcceptsSSEEventAtLimit(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, openAISSELine(testMaxSSEEventBytes)+"\n\ndata: [DONE]\n\n")
	}))
	defer upstream.Close()

	recorder := httptest.NewRecorder()
	err := Forward(forwardTestOptions(upstream, recorder, "openai", "anthropic", true, 500, 500))
	if err != nil {
		t.Fatalf("Forward() error = %v, want exactly 8 MiB SSE event accepted", err)
	}
	if !strings.Contains(recorder.Body.String(), "event: content_block_delta") {
		t.Fatalf("stream body missing transformed event, suffix = %q", tail(recorder.Body.String(), 512))
	}
}

func TestHandleStreamReadErrorWritesResponsesFailure(t *testing.T) {
	readErr := errors.New("upstream read failed")
	resp := &http.Response{Body: io.NopCloser(fixedErrorReader{err: readErr})}
	recorder := httptest.NewRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opts := &Options{
		ClientRes:             recorder,
		Provider:              &config.Provider{Format: "openai"},
		ClientFormat:          "openai-responses",
		StreamActivityTimeout: 500,
		Log:                   func(string, ...any) {},
	}

	err := handleStream(ctx, cancel, resp, opts)
	if !errors.Is(err, readErr) {
		t.Fatalf("handleStream() error = %v, want %v", err, readErr)
	}
	body := recorder.Body.String()
	if !strings.Contains(body, "event: response.failed") || !strings.Contains(body, "upstream_error") {
		t.Fatalf("stream body = %q, want Responses failure terminal", body)
	}
}

func TestHandleResponseCanRetryRecoverableReadErrorBeforeCommit(t *testing.T) {
	readErr := errors.New("upstream read failed")
	var retryCalls int
	recorder := httptest.NewRecorder()
	opts := &Options{
		ClientRes:                  recorder,
		RetryReadErrorBeforeCommit: true,
		Log:                        func(string, ...any) {},
		ShouldRetry: func(status int, _ time.Duration, err error) bool {
			retryCalls++
			return status == 0 && errors.Is(err, readErr)
		},
	}
	resp := &http.Response{Body: io.NopCloser(fixedErrorReader{err: readErr})}

	err := handleResponse(context.Background(), resp, opts)
	if !errors.Is(err, ErrAttemptAbandoned) {
		t.Fatalf("handleResponse() error = %v, want retryable read error to abandon before commit", err)
	}
	if retryCalls != 1 {
		t.Fatalf("ShouldRetry calls = %d, want 1 for an ordinary upstream read error", retryCalls)
	}
}

func TestForwardRejectsNonStreamConversionError(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-test","model":"upstream","choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"refusal","refusal":"no"}]},"finish_reason":"stop"}]}`)
	}))
	defer upstream.Close()

	recorder := httptest.NewRecorder()
	err := Forward(forwardTestOptions(upstream, recorder, "openai", "anthropic", false, 0, 0))
	if err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("Forward() error = %v, want explicit conversion error", err)
	}
	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusBadGateway)
	}
	if body := recorder.Body.String(); !strings.Contains(body, "conversion_error") || strings.Contains(body, `"type":"message"`) {
		t.Fatalf("body = %q, want conversion_error without converted success payload", body)
	}
}

func TestForwardRejectsStreamConversionError(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		flusher.Flush()
		_, _ = io.WriteString(w, "data: {\"model\":\"gpt-upstream\",\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_bad\",\"type\":\"function\",\"function\":{\"name\":\"bad\",\"arguments\":\"[]\"}}]},\"finish_reason\":null}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"model\":\"gpt-upstream\",\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	recorder := httptest.NewRecorder()
	err := Forward(forwardTestOptions(upstream, recorder, "openai", "anthropic", true, 500, 500))
	if err == nil || !strings.Contains(err.Error(), "arguments") {
		t.Fatalf("Forward() error = %v, want explicit stream conversion error", err)
	}
	body := recorder.Body.String()
	if !strings.Contains(body, "event: error") || !strings.Contains(body, `"type":"api_error"`) {
		t.Fatalf("stream body = %q, want Anthropic conversion failure terminal", body)
	}
	if strings.Contains(body, `"stop_reason":"tool_use"`) {
		t.Fatalf("stream body = %q, invalid tool call must not emit a success terminal", body)
	}
}

// 抓流回调必须拿到已收到的全部原始 SSE。这里用「完整但不是对象」的参数（[]）触发
// 真正的转换失败——被砍断的参数已改为容忍（只标 incomplete），不再进这条路径。
func TestForwardStreamConversionErrorReportsRawStream(t *testing.T) {
	const badArgs = "data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"[]\"}}\n\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		flusher.Flush()
		_, _ = io.WriteString(w, "data: {\"type\":\"message_start\",\"message\":{\"model\":\"glm-5.2\"}}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1f23\",\"name\":\"Write\"}}\n\n")
		_, _ = io.WriteString(w, badArgs)
		_, _ = io.WriteString(w, "data: {\"type\":\"content_block_stop\",\"index\":1}\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	var gotRaw []byte
	var gotTruncated bool
	var gotErr error
	calls := 0
	recorder := httptest.NewRecorder()
	opts := forwardTestOptions(upstream, recorder, "anthropic", "openai-responses", true, 500, 500)
	opts.OnStreamConversionError = func(raw []byte, truncatedFlag bool, convErr error) {
		calls++
		gotRaw = append([]byte(nil), raw...)
		gotTruncated = truncatedFlag
		gotErr = convErr
	}

	err := Forward(opts)
	if err == nil || !errors.Is(err, ErrConversion) {
		t.Fatalf("Forward() error = %v, want ErrConversion", err)
	}
	if calls != 1 {
		t.Fatalf("OnStreamConversionError 调用 %d 次，期望 1 次", calls)
	}
	if gotErr == nil || !strings.Contains(gotErr.Error(), "arguments must be a JSON object") {
		t.Fatalf("convErr = %v，期望包含 arguments must be a JSON object", gotErr)
	}
	if gotTruncated {
		t.Fatalf("truncated = true，小流不该被标记截断")
	}
	// 触发报错的那一行必须在原始流里，否则抓包对排查没用。
	if !strings.Contains(string(gotRaw), badArgs) {
		t.Fatalf("raw 未包含触发报错的行:\n%q", string(gotRaw))
	}
	if !strings.Contains(string(gotRaw), "message_start") || !strings.Contains(string(gotRaw), "content_block_start") {
		t.Fatalf("raw 应含报错前的全部事件:\n%q", string(gotRaw))
	}
}

// 回调为 nil（排查开关关闭）时不缓冲，也不能影响既有失败路径。
func TestForwardStreamConversionErrorWithoutHookStillFails(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		flusher.Flush()
		_, _ = io.WriteString(w, "data: {\"type\":\"message_start\",\"message\":{\"model\":\"glm-5.2\"}}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1f23\",\"name\":\"Write\"}}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"[]\"}}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"content_block_stop\",\"index\":1}\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	recorder := httptest.NewRecorder()
	opts := forwardTestOptions(upstream, recorder, "anthropic", "openai-responses", true, 500, 500)
	if err := Forward(opts); err == nil || !errors.Is(err, ErrConversion) {
		t.Fatalf("Forward() error = %v, want ErrConversion", err)
	}
	if body := recorder.Body.String(); !strings.Contains(body, "response.failed") {
		t.Fatalf("stream body = %q, want responses failure terminal", body)
	}
}

func TestForwardResponsesConversionFailureKeepsStreamIdentity(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-upstream\"}}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"call_bad\",\"name\":\"bad\",\"input\":[]}}\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	recorder := httptest.NewRecorder()
	err := Forward(forwardTestOptions(upstream, recorder, "anthropic", "openai-responses", true, 500, 500))
	if err == nil {
		t.Fatal("Forward() error = nil, want conversion failure")
	}
	events := proxyResponseEvents(t, recorder.Body.String())
	created := events["response.created"]
	failed := events["response.failed"]
	createdResponse, _ := created["response"].(map[string]any)
	failedResponse, _ := failed["response"].(map[string]any)
	if createdResponse["id"] == nil || failedResponse["id"] != createdResponse["id"] {
		t.Fatalf("stream response ids differ: created=%#v failed=%#v", createdResponse, failedResponse)
	}
	createdSeq, _ := created["sequence_number"].(float64)
	failedSeq, ok := failed["sequence_number"].(float64)
	if !ok || failedSeq != createdSeq+1 {
		t.Fatalf("sequence numbers = %v -> %v, want continuous", created["sequence_number"], failed["sequence_number"])
	}
}

func TestForwardClientCancelBeforeHeaders(t *testing.T) {
	started := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		time.Sleep(150 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	clientCtx, cancelClient := context.WithCancel(context.Background())
	defer cancelClient()
	writer := newTrackingStreamWriter()
	opts := forwardTestOptions(upstream, writer, "openai", "openai-chat", true, 500, 500)
	opts.ClientReq = opts.ClientReq.WithContext(clientCtx)
	go func() {
		<-started
		cancelClient()
	}()

	if err := Forward(opts); err != nil {
		t.Fatalf("Forward() error = %v, want normal client cancellation", err)
	}
	if writer.status != 0 || writer.body.Len() != 0 {
		t.Fatalf("client response status/body = %d/%q, want no 502 write", writer.status, writer.body.String())
	}
}

func TestForwardClientCancelAfterHeaders(t *testing.T) {
	upstream := newSSEServer("data: first")
	defer upstream.Close()

	clientCtx, cancelClient := context.WithCancel(context.Background())
	defer cancelClient()
	writer := newTrackingStreamWriter()
	writer.beforeWrite = cancelClient
	writer.writeErr = io.ErrClosedPipe
	opts := forwardTestOptions(upstream, writer, "openai", "openai-chat", true, 500, 500)
	opts.ClientReq = opts.ClientReq.WithContext(clientCtx)

	if err := Forward(opts); err != nil {
		t.Fatalf("Forward() error = %v, want normal client cancellation", err)
	}
	if writer.status != http.StatusOK || writer.body.Len() != 0 {
		t.Fatalf("client response status/body = %d/%q, want committed 200 with no further payload", writer.status, writer.body.String())
	}
}

func TestForwardSendsExpectedUserAgent(t *testing.T) {
	tests := []struct {
		name       string
		providerUA string
		globalUA   string
		clientUA   string
		wantUA     string
	}{
		{
			name:       "provider user agent overrides global and client user agent",
			providerUA: "provider-agent/1.0",
			globalUA:   "global-agent/1.0",
			clientUA:   "client-agent/2.0",
			wantUA:     "provider-agent/1.0",
		},
		{
			name:     "global user agent overrides client user agent when provider is not configured",
			globalUA: "global-agent/1.0",
			clientUA: "client-agent/2.0",
			wantUA:   "global-agent/1.0",
		},
		{
			name:     "client user agent is forwarded when provider and global are not configured",
			clientUA: "client-agent/2.0",
			wantUA:   "client-agent/2.0",
		},
		{
			name:   "go default is sent when neither source provides a user agent",
			wantUA: "Go-http-client/1.1",
		},
		{
			name:       "provider user agent is sent without a client user agent",
			providerUA: "provider-agent/1.0",
			wantUA:     "provider-agent/1.0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			receivedUA := make(chan string, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				receivedUA <- r.Header.Get("User-Agent")
				w.Header().Set("content-type", "application/json")
				_, _ = io.WriteString(w, `{"id":"chatcmpl-test","model":"test","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
			}))
			defer upstream.Close()

			recorder := httptest.NewRecorder()
			opts := forwardTestOptions(upstream, recorder, "openai", "openai-chat", false, 0, 0)
			opts.Provider.UserAgent = tt.providerUA
			opts.GlobalUserAgent = tt.globalUA
			if tt.clientUA != "" {
				opts.ClientReq.Header.Set("User-Agent", tt.clientUA)
			}

			if err := Forward(opts); err != nil {
				t.Fatalf("Forward() error = %v", err)
			}
			if got := <-receivedUA; got != tt.wantUA {
				t.Fatalf("upstream User-Agent = %q, want %q", got, tt.wantUA)
			}
		})
	}
}

func forwardTestOptions(upstream *httptest.Server, recorder http.ResponseWriter, providerFormat, clientFormat string, streaming bool, headerTimeoutMs, activityTimeoutMs int) *Options {
	return &Options{
		ClientReq:             httptest.NewRequest(http.MethodPost, "http://client.test/v1/messages", nil),
		ClientRes:             recorder,
		UpstreamBody:          []byte(`{}`),
		Provider:              &config.Provider{BaseURL: upstream.URL, APIKey: "test-key", Format: providerFormat},
		ClientFormat:          clientFormat,
		OriginalModel:         "test-model",
		IsStreaming:           streaming,
		Log:                   func(string, ...any) {},
		StartTime:             time.Now(),
		TimeoutMs:             2_000,
		HeaderTimeoutMs:       headerTimeoutMs,
		StreamActivityTimeout: activityTimeoutMs,
		HTTPClient:            upstream.Client(),
	}
}

func writeRepeated(w io.Writer, value byte, count int) {
	chunk := strings.Repeat(string(value), 32<<10)
	for count > 0 {
		n := min(count, len(chunk))
		if _, err := io.WriteString(w, chunk[:n]); err != nil {
			return
		}
		count -= n
	}
}

func newSSEServer(line string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, line+"\n\n")
		w.(http.Flusher).Flush()
	}))
}

func openAISSELine(size int) string {
	const prefix = `data: {"id":"chatcmpl-test","model":"test","choices":[{"index":0,"delta":{"content":"`
	const suffix = `"},"finish_reason":null}]}`
	if size < len(prefix)+len(suffix) {
		panic("SSE fixture size too small")
	}
	return prefix + strings.Repeat("x", size-len(prefix)-len(suffix)) + suffix
}

func tail(value string, size int) string {
	if len(value) <= size {
		return value
	}
	return value[len(value)-size:]
}

func proxyResponseEvents(t *testing.T, body string) map[string]map[string]any {
	t.Helper()
	events := make(map[string]map[string]any)
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event); err != nil {
			continue
		}
		if eventType, _ := event["type"].(string); eventType != "" {
			events[eventType] = event
		}
	}
	return events
}

func assertResponsesFailureContinuesCreatedState(t *testing.T, body string) {
	t.Helper()
	events := proxyResponseEvents(t, body)
	created := events["response.created"]
	failed := events["response.failed"]
	createdResponse, _ := created["response"].(map[string]any)
	failedResponse, _ := failed["response"].(map[string]any)
	if createdResponse["id"] == nil || failedResponse["id"] != createdResponse["id"] {
		t.Fatalf("stream response ids differ: created=%#v failed=%#v; body=%q", createdResponse, failedResponse, body)
	}
	createdSeq, _ := created["sequence_number"].(float64)
	failedSeq, ok := failed["sequence_number"].(float64)
	if !ok || failedSeq <= createdSeq {
		t.Fatalf("sequence numbers = %v -> %v, want increasing; body=%q", created["sequence_number"], failed["sequence_number"], body)
	}
}

type fixedErrorReader struct{ err error }

func (r fixedErrorReader) Read([]byte) (int, error) { return 0, r.err }

type trackingStreamWriter struct {
	header      http.Header
	body        bytes.Buffer
	status      int
	beforeWrite func()
	writeErr    error
}

type deadlineBlockingWriter struct {
	header      http.Header
	mu          sync.Mutex
	deadline    time.Time
	releaseOnce sync.Once
	releaseCh   chan struct{}
}

func newDeadlineBlockingWriter() *deadlineBlockingWriter {
	return &deadlineBlockingWriter{header: make(http.Header), releaseCh: make(chan struct{})}
}

func (w *deadlineBlockingWriter) Header() http.Header { return w.header }
func (w *deadlineBlockingWriter) WriteHeader(int)     {}
func (w *deadlineBlockingWriter) Flush()              {}

func (w *deadlineBlockingWriter) SetWriteDeadline(deadline time.Time) error {
	w.mu.Lock()
	w.deadline = deadline
	w.mu.Unlock()
	return nil
}

func (w *deadlineBlockingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	deadline := w.deadline
	w.mu.Unlock()
	if deadline.IsZero() {
		<-w.releaseCh
		return len(p), nil
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-w.releaseCh:
		return len(p), nil
	case <-timer.C:
		return 0, context.DeadlineExceeded
	}
}

func (w *deadlineBlockingWriter) release() {
	w.releaseOnce.Do(func() { close(w.releaseCh) })
}

func newTrackingStreamWriter() *trackingStreamWriter {
	return &trackingStreamWriter{header: make(http.Header)}
}

func (w *trackingStreamWriter) Header() http.Header { return w.header }

func (w *trackingStreamWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *trackingStreamWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.beforeWrite != nil {
		beforeWrite := w.beforeWrite
		w.beforeWrite = nil
		beforeWrite()
	}
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	return w.body.Write(p)
}

func (w *trackingStreamWriter) Flush() {
	if w.status == 0 {
		w.status = http.StatusOK
	}
}

// passthrough 路径不追踪源协议终态，上游 EOF 即正常结束，不应误报 unexpected EOF。
// 这条路径覆盖 ChatGPT Codex 的 openai-responses 同格式透传：上游 SSE 未带
// response.completed 直接断流时，StreamCompleted 恒为 false，旧逻辑会把它当作
// 提前截断并写失败终态给客户端，Codex 收到后认为响应出错而报错。
func TestForwardStreamPassthroughEOFIsNormal(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		flusher.Flush()
		// 故意只发增量事件、不发 response.completed 就关流，模拟 ChatGPT Codex 端点
		// 在某些情况下直接断流的真实行为。
		_, _ = io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"hello"}`+"\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	recorder := httptest.NewRecorder()
	err := Forward(forwardTestOptions(upstream, recorder, "openai-responses", "openai-responses", true, 500, 500))
	if err != nil {
		t.Fatalf("Forward() error = %v, want nil for passthrough EOF", err)
	}
	body := recorder.Body.String()
	if !strings.Contains(body, "hello") {
		t.Fatalf("stream body = %q, want upstream delta forwarded", body)
	}
	// 不应写失败终态：passthrough 下 EOF 是上游关流的正常结束。
	if strings.Contains(body, "response.failed") || strings.Contains(body, "unexpected EOF") {
		t.Fatalf("stream body = %q, passthrough EOF must not produce failure terminal", body)
	}
}

// passthrough 路径下真正的活跃超时仍须写超时失败终态，不能因「不追踪终态」就吞掉。
func TestForwardStreamPassthroughTimeoutWritesFailure(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()

	recorder := httptest.NewRecorder()
	err := Forward(forwardTestOptions(upstream, recorder, "openai-responses", "openai-responses", true, 500, 50))
	if err == nil || !strings.Contains(err.Error(), "流式传输活跃超时") {
		t.Fatalf("Forward() error = %v, want activity timeout", err)
	}
	body := recorder.Body.String()
	if !strings.Contains(body, "response.failed") || !strings.Contains(body, "timeout_error") {
		t.Fatalf("stream body = %q, want timeout failure terminal", body)
	}
}

// passthrough 被命名空间还原装饰器包装时，收尾判定同样不能误报 unexpected EOF。
// ChatGPT Codex 带 namespace 工具时走的就是这条路径。
func TestForwardStreamPassthroughWithNamespaceEOFIsNormal(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		flusher.Flush()
		_, _ = io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"hi"}`+"\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	recorder := httptest.NewRecorder()
	opts := forwardTestOptions(upstream, recorder, "openai-responses", "openai-responses", true, 500, 500)
	// 非空映射触发 namespaceRestorer 包装（isPassthrough 为 false，走逐行转换路径），
	// 但事件里不含工具名，确保还原逻辑不改动事件、只验证收尾判定。
	opts.ToolNamespaces = map[string]converter.NamespacedName{
		"multi_agent_v1__close_agent": {Namespace: "multi_agent_v1", Name: "close_agent"},
	}
	if err := Forward(opts); err != nil {
		t.Fatalf("Forward() error = %v, want nil for passthrough EOF with namespace", err)
	}
	body := recorder.Body.String()
	if strings.Contains(body, "response.failed") || strings.Contains(body, "unexpected EOF") {
		t.Fatalf("stream body = %q, passthrough+namespace EOF must not produce failure", body)
	}
	want := `data: {"type":"response.output_text.delta","delta":"hi"}` + "\n\n"
	if body != want {
		t.Fatalf("SSE 行分隔被改动：实际=%q，期望=%q", body, want)
	}
}

func TestForwardStreamPassthroughWithNamespacePreservesFraming(t *testing.T) {
	const delta = `data: {"type":"response.output_text.delta","delta":"测试成功"}`
	const completed = `data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[]}}`
	tests := []struct {
		name string
		body string
	}{
		{"data_only", delta + "\n\n" + completed + "\n\n"},
		{"event_and_data", "event: response.output_text.delta\n" + delta + "\n\nevent: response.completed\n" + completed + "\n\n"},
		{"crlf", "event: response.output_text.delta\r\n" + delta + "\r\n\r\nevent: response.completed\r\n" + completed + "\r\n\r\n"},
		{"multiline_data", "data: {\n" + `data: "type":"response.completed","response":{"status":"completed","output":[]}` + "\ndata: }\n\n"},
		{"other_fields", ": ping\n\nid: 1\nretry: 1000\nevent: response.output_text.delta\n" + delta + "\n\n" + completed + "\n\n"},
		{"extra_empty_lines", "\n\n" + delta + "\n\n\n" + completed + "\n\n"},
		{"unterminated_tail", delta + "\n\n" + completed},
	}
	modes := []struct {
		name      string
		namespace bool
	}{
		{"without_namespace", false},
		{"with_namespace", true},
	}
	chunks := []struct {
		name string
		size int
	}{
		{"whole", 0},
		{"one_byte", 1},
		{"split_lines", 7},
	}
	for _, tt := range tests {
		for _, mode := range modes {
			for _, chunk := range chunks {
				t.Run(tt.name+"/"+mode.name+"/"+chunk.name, func(t *testing.T) {
					upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						w.Header().Set("content-type", "text/event-stream")
						size := chunk.size
						if size == 0 {
							size = len(tt.body)
						}
						for offset := 0; offset < len(tt.body); offset += size {
							_, _ = io.WriteString(w, tt.body[offset:min(offset+size, len(tt.body))])
							w.(http.Flusher).Flush()
						}
					}))
					defer upstream.Close()

					recorder := httptest.NewRecorder()
					opts := forwardTestOptions(upstream, recorder, "openai-responses", "openai-responses", true, 2000, 2000)
					want := tt.body
					if mode.namespace {
						opts.ToolNamespaces = map[string]converter.NamespacedName{
							"multi_agent_v1__close_agent": {Namespace: "multi_agent_v1", Name: "close_agent"},
						}
						// 逐行路径沿用既有 CRLF 归一化，但不能丢失行分隔或补全未结束的末行。
						want = strings.ReplaceAll(want, "\r\n", "\n")
					}
					if err := Forward(opts); err != nil {
						t.Fatalf("Forward() 失败：%v", err)
					}
					if got := recorder.Body.String(); got != want {
						t.Fatalf("SSE 帧被改动：\n实际=%q\n期望=%q", got, want)
					}
				})
			}
		}
	}
}

func TestForwardStreamPassthroughWithNamespaceRestoresCalls(t *testing.T) {
	stream := func(namespace bool) string {
		item := map[string]any{
			"type": "function_call", "id": "fc_1", "call_id": "call_1",
			"name": "multi_agent_v1__close_agent", "arguments": "{}",
		}
		if namespace {
			item["name"] = "close_agent"
			item["namespace"] = "multi_agent_v1"
		}
		events := []map[string]any{
			{"type": "response.output_item.added", "item": item},
			{"type": "response.output_item.done", "item": item},
			{"type": "response.completed", "response": map[string]any{
				"id": "resp_1", "status": "completed", "output": []any{item},
			}},
		}
		var body strings.Builder
		for _, event := range events {
			data, err := json.Marshal(event)
			if err != nil {
				t.Fatalf("构造 SSE 失败：%v", err)
			}
			body.WriteString("event: " + event["type"].(string) + "\ndata: " + string(data) + "\n\n")
		}
		return body.String()
	}
	upstreamBody := stream(false)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, upstreamBody)
		w.(http.Flusher).Flush()
	}))
	defer upstream.Close()

	recorder := httptest.NewRecorder()
	opts := forwardTestOptions(upstream, recorder, "openai-responses", "openai-responses", true, 2000, 2000)
	opts.ToolNamespaces = map[string]converter.NamespacedName{
		"multi_agent_v1__close_agent": {Namespace: "multi_agent_v1", Name: "close_agent"},
	}
	if err := Forward(opts); err != nil {
		t.Fatalf("Forward() 失败：%v", err)
	}
	if got, want := recorder.Body.String(), stream(true); got != want {
		t.Fatalf("工具名还原或 SSE 帧错误：\n实际=%q\n期望=%q", got, want)
	}
}

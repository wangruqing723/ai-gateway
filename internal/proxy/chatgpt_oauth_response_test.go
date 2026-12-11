package proxy

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func chatGPTOAuthTestOptions(server *httptest.Server, recorder *httptest.ResponseRecorder, clientFormat string) *Options {
	opts := forwardTestOptions(server, recorder, "openai-responses", clientFormat, false, 5000, 5000)
	opts.Provider.AuthType = "chatgptOAuth"
	opts.OAuthAccessToken = "test-oauth-secret-token"
	opts.ChatGPTAccountID = "acc_test"
	return opts
}

func TestChatGPTOAuthNonStreamSSEErrors(t *testing.T) {
	cases := []struct {
		name            string
		payload         string
		wantStatus      int
		wantCode        string
		wantMsgContains string
	}{
		{
			name: "SSE error rate_limit_exceeded",
			payload: "event: response.created\n" +
				"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\"}}\n\n" +
				"event: error\n" +
				"data: {\"type\":\"error\",\"error\":{\"type\":\"too_many_requests\",\"code\":\"rate_limit_exceeded\",\"message\":\"Token rate limit exceeded\"}}\n\n",
			wantStatus:      http.StatusTooManyRequests,
			wantCode:        "rate_limit_exceeded",
			wantMsgContains: "Token rate limit exceeded",
		},
		{
			name: "SSE error usage_limit_reached",
			payload: "event: error\n" +
				"data: {\"type\":\"error\",\"error\":{\"type\":\"usage_limit_reached\",\"code\":\"usage_limit_reached\",\"message\":\"Usage limit reached\"}}\n\n",
			wantStatus:      http.StatusTooManyRequests,
			wantCode:        "usage_limit_reached",
			wantMsgContains: "Usage limit reached",
		},
		{
			name: "SSE response.failed server_error",
			payload: "event: response.failed\n" +
				"data: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_1\",\"status\":\"failed\",\"error\":{\"code\":\"server_error\",\"message\":\"Upstream overloaded\"}}}\n\n",
			wantStatus:      http.StatusInternalServerError,
			wantCode:        "server_error",
			wantMsgContains: "Upstream overloaded",
		},
		{
			name:            "Plain JSON error body on HTTP 200",
			payload:         `{"error":{"type":"usage_limit_reached","message":"Plan quota exhausted","resets_in_seconds":300}}`,
			wantStatus:      http.StatusTooManyRequests,
			wantMsgContains: "Plan quota exhausted",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/abandon", func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("content-type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tc.payload)
			}))
			defer upstream.Close()

			recorder := httptest.NewRecorder()
			opts := chatGPTOAuthTestOptions(upstream, recorder, "openai-chat")
			var calls []hookCall
			opts.ShouldRetry = recordingHook(true, &calls)
			var diag ErrorDiagnostic
			opts.OnDiagnostic = func(d ErrorDiagnostic) { diag = d }

			err := Forward(opts)
			if !errors.Is(err, ErrAttemptAbandoned) {
				t.Fatalf("Forward() error = %v, want ErrAttemptAbandoned", err)
			}
			if len(calls) != 1 || calls[0].upstreamCode != tc.wantStatus {
				t.Fatalf("ShouldRetry calls = %+v, want 1 call with status %d", calls, tc.wantStatus)
			}
			var streamErr *UpstreamStreamError
			if !errors.As(calls[0].err, &streamErr) {
				t.Fatalf("ShouldRetry err = %v, want *UpstreamStreamError", calls[0].err)
			}
			if !strings.Contains(streamErr.Message, tc.wantMsgContains) {
				t.Fatalf("streamErr.Message = %q, want contains %q", streamErr.Message, tc.wantMsgContains)
			}
			if recorder.Body.Len() != 0 {
				t.Fatalf("放弃时不应向客户端写入正文，实际写入 %d 字节", recorder.Body.Len())
			}
			if diag.Source != "upstream" || diag.Category != "upstream_error" || diag.BodyState != "available" {
				t.Fatalf("诊断 = %+v, want source=upstream category=upstream_error bodyState=available", diag)
			}
			if tc.wantCode != "" && diag.Code != tc.wantCode {
				t.Fatalf("诊断 code = %q, want %q", diag.Code, tc.wantCode)
			}
		})

		t.Run(tc.name+"/final", func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("content-type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tc.payload)
			}))
			defer upstream.Close()

			recorder := httptest.NewRecorder()
			opts := chatGPTOAuthTestOptions(upstream, recorder, "openai-chat")
			opts.ShouldRetry = func(int, time.Duration, error) bool { return false }
			var diag ErrorDiagnostic
			opts.OnDiagnostic = func(d ErrorDiagnostic) { diag = d }

			err := Forward(opts)
			var streamErr *UpstreamStreamError
			if !errors.As(err, &streamErr) {
				t.Fatalf("Forward() error = %v, want *UpstreamStreamError", err)
			}
			if recorder.Code != tc.wantStatus {
				t.Fatalf("HTTP status = %d, want %d, body = %s", recorder.Code, tc.wantStatus, recorder.Body.String())
			}
			if !strings.Contains(recorder.Body.String(), tc.wantMsgContains) {
				t.Fatalf("response body = %s, want contains %q", recorder.Body.String(), tc.wantMsgContains)
			}
			if diag.Source != "upstream" || diag.Category != "upstream_error" {
				t.Fatalf("诊断 = %+v, want source=upstream category=upstream_error", diag)
			}
		})
	}
}

func TestChatGPTOAuthNonStreamIncompleteOrInvalidBody(t *testing.T) {
	cases := []struct {
		name             string
		payload          string
		wantBodyState    string
		wantMsgContains  string
		forbidInDiagBody string
		wantInDiagBody   string
	}{
		{
			name:            "Empty 200 body",
			payload:         "",
			wantBodyState:   "not_provided",
			wantMsgContains: "上游响应体为空",
		},
		{
			name: "Incomplete SSE without response.completed hides partial output",
			payload: "event: response.created\n" +
				"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\"}}\n\n" +
				"event: response.output_text.delta\n" +
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"secret-partial-answer\"}\n\n",
			wantBodyState:    "not_captured",
			wantMsgContains:  "response.created",
			forbidInDiagBody: "secret-partial-answer",
		},
		{
			name:             "Non-SSE HTML page captures sanitized body",
			payload:          "<html><body>Cloudflare challenge test-oauth-secret-token</body></html>",
			wantBodyState:    "available",
			wantMsgContains:  "未收到 response.completed 事件",
			forbidInDiagBody: "test-oauth-secret-token",
			wantInDiagBody:   "Cloudflare challenge",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/abandon", func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tc.payload)
			}))
			defer upstream.Close()

			recorder := httptest.NewRecorder()
			opts := chatGPTOAuthTestOptions(upstream, recorder, "openai-chat")
			var calls []hookCall
			opts.ShouldRetry = recordingHook(true, &calls)
			var diag ErrorDiagnostic
			opts.OnDiagnostic = func(d ErrorDiagnostic) { diag = d }

			err := Forward(opts)
			if !errors.Is(err, ErrAttemptAbandoned) {
				t.Fatalf("Forward() error = %v, want ErrAttemptAbandoned", err)
			}
			if len(calls) != 1 || calls[0].upstreamCode != http.StatusBadGateway {
				t.Fatalf("ShouldRetry calls = %+v, want 1 call with 502", calls)
			}
			if recorder.Body.Len() != 0 {
				t.Fatalf("放弃时不应向客户端写入正文，实际写入 %d 字节", recorder.Body.Len())
			}
			if diag.Source != "upstream" || diag.Category != "upstream_invalid_response" {
				t.Fatalf("诊断 = %+v, want source=upstream category=upstream_invalid_response", diag)
			}
			if diag.BodyState != tc.wantBodyState {
				t.Fatalf("diag.BodyState = %q, want %q (diag=%+v)", diag.BodyState, tc.wantBodyState, diag)
			}
			if !strings.Contains(diag.Message, tc.wantMsgContains) {
				t.Fatalf("diag.Message = %q, want contains %q", diag.Message, tc.wantMsgContains)
			}
			if tc.forbidInDiagBody != "" && strings.Contains(diag.Body, tc.forbidInDiagBody) {
				t.Fatalf("diag.Body 不应包含 %q: %q", tc.forbidInDiagBody, diag.Body)
			}
			if tc.wantInDiagBody != "" && !strings.Contains(diag.Body, tc.wantInDiagBody) {
				t.Fatalf("diag.Body = %q, want contains %q", diag.Body, tc.wantInDiagBody)
			}
		})

		t.Run(tc.name+"/final_502", func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tc.payload)
			}))
			defer upstream.Close()

			recorder := httptest.NewRecorder()
			opts := chatGPTOAuthTestOptions(upstream, recorder, "openai-chat")
			opts.ShouldRetry = func(int, time.Duration, error) bool { return false }
			var diag ErrorDiagnostic
			opts.OnDiagnostic = func(d ErrorDiagnostic) { diag = d }

			err := Forward(opts)
			if err == nil {
				t.Fatal("Forward() error = nil, want non-nil")
			}
			if recorder.Code != http.StatusBadGateway {
				t.Fatalf("HTTP status = %d, want 502, body = %s", recorder.Code, recorder.Body.String())
			}
			if diag.Source != "upstream" || diag.Category != "upstream_invalid_response" {
				t.Fatalf("诊断 = %+v, want source=upstream category=upstream_invalid_response", diag)
			}
		})
	}
}

func TestChatGPTOAuthNonStreamMultilineCompleted(t *testing.T) {
	payload := "event: response.completed\r\n" +
		"data: {\"type\":\"response.completed\",\r\n" +
		"data: \"response\":{\"id\":\"resp_ok\",\"model\":\"gpt-6-luna\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"OK\"}]}]}}\r\n\r\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, payload)
	}))
	defer upstream.Close()

	recorder := httptest.NewRecorder()
	opts := chatGPTOAuthTestOptions(upstream, recorder, "openai-chat")
	if err := Forward(opts); err != nil {
		t.Fatalf("Forward() error = %v", err)
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("HTTP status = %d, want 200, body = %s", recorder.Code, recorder.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &got); err != nil {
		t.Fatalf("invalid JSON response: %v", err)
	}
	choices, _ := got["choices"].([]any)
	if len(choices) != 1 {
		t.Fatalf("choices = %#v, want 1 item", choices)
	}
}

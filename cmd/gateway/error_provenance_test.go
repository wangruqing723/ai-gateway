package main

import (
	"ai-gateway/internal/config"
	"ai-gateway/internal/metrics"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestErrorProvenanceDoesNotInheritEarlierFailureOnSuccess(t *testing.T) {
	r := metrics.RequestLog{Status: 200, AttemptDetails: []metrics.AttemptDetail{{Kind: "request", Outcome: "transferred", ErrorSource: "upstream", ErrorCategory: "upstream_http_error"}, {Kind: "request", Outcome: "success"}}}
	finalizeErrorProvenance(&r, nil)
	if r.ErrorSource != "" || r.Error != "" {
		t.Fatalf("成功请求继承失败: %+v", r)
	}
}

func TestErrorProvenanceSkipDoesNotHideRequestFailure(t *testing.T) {
	r := metrics.RequestLog{Status: 502, Error: "全部候选不可用", AttemptDetails: []metrics.AttemptDetail{{Kind: "request", Outcome: "transferred", ErrorSource: "upstream", ErrorCategory: "upstream_http_error"}, {Kind: "context_skip", Outcome: "skipped"}}}
	finalizeErrorProvenance(&r, nil)
	if r.ErrorSource != "upstream" {
		t.Fatalf("来源=%s", r.ErrorSource)
	}
}

func TestLocalErrorProvenanceAtHTTPBoundary(t *testing.T) {
	for _, body := range []string{`{`, `{"model":"missing","messages":[]}`} {
		srv := newBoundaryTestServer()
		req := httptest.NewRequest("POST", "http://127.0.0.1:7789/v1/messages", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		srv.handle(httptest.NewRecorder(), req)
		logs := srv.metrics.Logs(metrics.LogFilter{})
		if len(logs) != 1 || logs[0].ErrorSource != "gateway" {
			t.Fatalf("本地来源错误: %+v", logs)
		}
	}
}

func TestAggregateTerminalKeepsItsSource(t *testing.T) {
	r := metrics.RequestLog{Status: 503, Error: "无可用密钥", ErrorSource: "gateway", ErrorCategory: "gateway_admission_error", AttemptDetails: []metrics.AttemptDetail{{Kind: "request", Outcome: "transferred", ErrorSource: "upstream", Error: "上游拒绝"}}}
	finalizeErrorProvenance(&r, nil)
	if r.ErrorSource != "gateway" || r.Error != "无可用密钥" {
		t.Fatalf("聚合终态被覆盖: %+v", r)
	}
}

// anthropicStreamOKBody 是第二个候选成功时返回的最小 Anthropic SSE 流。
const anthropicStreamOKBody = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"upstream\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n" +
	"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
	"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
	"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":1}}\n\n" +
	"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

// TestTransferredAttemptKeepsSanitizedTransportError 覆盖被转移的传输错误：
// AttemptDetail.Error 必须保留脱敏后的底层错误，且不能污染最终成功请求的顶层 Error。
func TestTransferredAttemptKeepsSanitizedTransportError(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// 收到请求后直接断开，制造 EOF 一类的传输层失败。
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, anthropicOKBody)
	}))
	defer second.Close()

	providers := map[string]*config.Provider{
		"cut":   {Name: "cut", BaseURL: first.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
		"spare": {Name: "spare", BaseURL: second.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
	}
	route := config.Route{Match: "*", Targets: []config.Target{{Provider: "cut", Model: "m"}, {Provider: "spare", Model: "m"}}}
	srv := newFailoverTestServer(providers, route, second.Client(), defaultTestFailover())

	recorder := postInference(srv, "/v1/messages", `{"model":"client-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status/body = %d/%s, 期望转移后 200", recorder.Code, recorder.Body.String())
	}
	entry := srv.metrics.Logs(metrics.LogFilter{Limit: 1})[0]
	detail := entry.AttemptDetails[0]
	if detail.ErrorSource != "transport" || detail.ErrorCategory != "transport_error" {
		t.Fatalf("来源/类别 = %s/%s, want transport/transport_error", detail.ErrorSource, detail.ErrorCategory)
	}
	if detail.Error == "" || !strings.Contains(detail.Error, "EOF") {
		t.Fatalf("AttemptDetail.Error = %q, 应保留底层 EOF 摘要", detail.Error)
	}
	if detail.UpstreamErrorMessage != "" {
		t.Fatalf("UpstreamErrorMessage = %q, 本地传输错误不得写入上游消息字段", detail.UpstreamErrorMessage)
	}
	if entry.Error != "" || entry.ErrorSource != "" {
		t.Fatalf("最终成功请求继承中间失败：error=%q source=%q", entry.Error, entry.ErrorSource)
	}
}

// TestTransferredAttemptKeepsHeaderTimeoutError 覆盖被转移的响应头超时：
// 类别必须是 header_timeout，摘要里保留超时原因，而不是笼统的 transport_error。
func TestTransferredAttemptKeepsHeaderTimeoutError(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(300 * time.Millisecond):
		}
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, anthropicStreamOKBody)
	}))
	defer second.Close()

	providers := map[string]*config.Provider{
		"slow":  {Name: "slow", BaseURL: first.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
		"spare": {Name: "spare", BaseURL: second.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
	}
	route := config.Route{Match: "*", Targets: []config.Target{{Provider: "slow", Model: "m"}, {Provider: "spare", Model: "m"}}}
	srv := newFailoverTestServer(providers, route, second.Client(), defaultTestFailover())
	srv.cfg.DirectTimeoutStreamHeader = 50

	recorder := postInference(srv, "/v1/messages", `{"model":"client-model","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status/body = %d/%s, 期望转移后 200", recorder.Code, recorder.Body.String())
	}
	entry := srv.metrics.Logs(metrics.LogFilter{Limit: 1})[0]
	detail := entry.AttemptDetails[0]
	if detail.ErrorSource != "transport" || detail.ErrorCategory != "header_timeout" {
		t.Fatalf("来源/类别 = %s/%s, want transport/header_timeout", detail.ErrorSource, detail.ErrorCategory)
	}
	if detail.Error == "" || !strings.Contains(detail.Error, "响应头超时") {
		t.Fatalf("AttemptDetail.Error = %q, 应保留响应头超时摘要", detail.Error)
	}
	if detail.UpstreamErrorMessage != "" {
		t.Fatalf("UpstreamErrorMessage = %q, 超时不得写入上游消息字段", detail.UpstreamErrorMessage)
	}
	if entry.Error != "" || entry.ErrorSource != "" {
		t.Fatalf("最终成功请求继承中间失败：error=%q source=%q", entry.Error, entry.ErrorSource)
	}
}

// TestTransferredStreamErrorDoesNotPolluteAttemptError 覆盖被转移的流内上游错误：
// 消息与正文由 UpstreamErrorMessage / ErrorBody 承载，不能重复写进 AttemptDetail.Error。
func TestTransferredStreamErrorDoesNotPolluteAttemptError(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"upstream\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n")
		_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"limited\"}}\n\n")
		w.(http.Flusher).Flush()
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, anthropicStreamOKBody)
	}))
	defer second.Close()

	providers := map[string]*config.Provider{
		"limited": {Name: "limited", BaseURL: first.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
		"spare":   {Name: "spare", BaseURL: second.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
	}
	route := config.Route{Match: "*", Targets: []config.Target{{Provider: "limited", Model: "m"}, {Provider: "spare", Model: "m"}}}
	srv := newFailoverTestServer(providers, route, second.Client(), defaultTestFailover())

	recorder := postInference(srv, "/v1/messages", `{"model":"client-model","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status/body = %d/%s, 期望转移后 200", recorder.Code, recorder.Body.String())
	}
	detail := srv.metrics.Logs(metrics.LogFilter{Limit: 1})[0].AttemptDetails[0]
	if detail.UpstreamErrorMessage != "limited" || detail.ErrorBody == "" || detail.ErrorBodyState != "available" {
		t.Fatalf("流内错误观测 = %#v, want UpstreamErrorMessage/ErrorBody 保留", detail)
	}
	if strings.Contains(detail.Error, "上游在 200 之后于流内报错") {
		t.Fatalf("AttemptDetail.Error = %q, 不应重复写入流内错误的格式化文本", detail.Error)
	}
}

// TestAbandonedErrorBodyTimeoutMarksNotCaptured 覆盖放弃候选时错误体采集超时：
// 空正文必须标 not_captured，而不是「上游未提供正文」。
func TestAbandonedErrorBodyTimeoutMarksNotCaptured(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, anthropicStreamOKBody)
	}))
	defer second.Close()

	providers := map[string]*config.Provider{
		"limited": {Name: "limited", BaseURL: first.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
		"spare":   {Name: "spare", BaseURL: second.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
	}
	route := config.Route{Match: "*", Targets: []config.Target{{Provider: "limited", Model: "m"}, {Provider: "spare", Model: "m"}}}
	srv := newFailoverTestServer(providers, route, second.Client(), defaultTestFailover())

	recorder := postInference(srv, "/v1/messages", `{"model":"client-model","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status/body = %d/%s, 期望转移后 200", recorder.Code, recorder.Body.String())
	}
	detail := srv.metrics.Logs(metrics.LogFilter{Limit: 1})[0].AttemptDetails[0]
	if detail.ErrorBodyState != "not_captured" {
		t.Fatalf("ErrorBodyState = %q, want not_captured（detail=%#v）", detail.ErrorBodyState, detail)
	}
}

// TestTruncateDiagnosticTextKeepsUTF8 校验尝试明细的错误摘要按字节上限截断，
// 且不会留下半个多字节字符。
func TestTruncateDiagnosticTextKeepsUTF8(t *testing.T) {
	value := strings.Repeat("x", maxAttemptErrorBytes-1) + "你后续内容"
	got := truncateDiagnosticText(value, maxAttemptErrorBytes)
	if len(got) > maxAttemptErrorBytes {
		t.Fatalf("截断后长度 = %d, want <= %d", len(got), maxAttemptErrorBytes)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("截断后不是合法 UTF-8: %q", got)
	}
}

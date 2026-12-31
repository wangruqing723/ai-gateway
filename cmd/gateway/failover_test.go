package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"ai-gateway/internal/breaker"
	"ai-gateway/internal/config"
	"ai-gateway/internal/metrics"
	"ai-gateway/internal/providerhealth"
	"ai-gateway/internal/queue"
)

const (
	anthropicOKBody = `{"id":"msg_test","type":"message","role":"assistant","model":"upstream","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
	openaiOKBody    = `{"id":"chatcmpl-test","model":"upstream","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`
	responsesOKBody = `{"id":"resp_test","object":"response","status":"completed","model":"upstream","output":[{"type":"message","id":"msg_test","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1}}`
)

// newFailoverTestServer 组装一台开启 failover 的直通模式网关，候选顺序即 targets 顺序。
func newFailoverTestServer(providers map[string]*config.Provider, route config.Route, client *http.Client, failover config.Failover) *server {
	return &server{
		cfg: &config.Config{
			Host: "127.0.0.1", Port: 7789, Timeout: 1000, StreamActivityTimeout: 1000,
			DirectMode: true, DirectTimeoutNoStream: 1000, DirectTimeoutStreamHeader: 1000, DirectTimeoutStreamActive: 1000,
			Providers: providers,
			Routes:    []config.Route{route},
			Failover:  failover,
		},
		qm: queue.NewManager(), resolveHTTPClient: testClientResolver(client), metrics: metrics.NewCollector(10),
		providerHealth: providerhealth.NewChecker(),
	}
}

func defaultTestFailover() config.Failover {
	on := true
	off := false
	attempts := 2
	retryAfterCap := 5000
	return config.Failover{
		Enabled: true, MaxAttempts: &attempts, MaxRetryAfterMs: &retryAfterCap,
		OnTransportError: &on, OnServerError: &on, OnClientError: &on, OnRateLimit: &on,
		OnQueueTimeout: &on, OnStreamHeaderTimeout: &on, OnAuthError: &off,
		// 非流式整体超时默认不转移，与 config.applyDefaults 一致
		OnRequestTimeout: &off,
	}
}

func postInference(srv *server, path, body string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789"+path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	srv.handle(recorder, request)
	return recorder
}

// TestFailoverTransfersToSecondCandidateOn502 是本阶段的核心断言：
// 首个候选 502，客户端仍拿到 200，且 trail 记录了两次尝试。
func TestFailoverTransfersToSecondCandidateOn502(t *testing.T) {
	var firstHits, secondHits atomic.Int32
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		firstHits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, `{"error":"upstream down"}`)
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secondHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, anthropicOKBody)
	}))
	defer second.Close()

	providers := map[string]*config.Provider{
		"bad":  {Name: "bad", BaseURL: first.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 1000},
		"good": {Name: "good", BaseURL: second.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 1000},
	}
	route := config.Route{Match: "*", Targets: []config.Target{
		{Provider: "bad", Model: "bad-model"},
		{Provider: "good", Model: "good-model"},
	}}
	srv := newFailoverTestServer(providers, route, first.Client(), defaultTestFailover())

	recorder := postInference(srv, "/v1/messages", `{"model":"client-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status/body = %d/%s, 期望转移后 200", recorder.Code, recorder.Body.String())
	}
	if firstHits.Load() != 1 || secondHits.Load() != 1 {
		t.Fatalf("命中次数 first=%d second=%d, 期望各 1 次", firstHits.Load(), secondHits.Load())
	}
	if got := recorder.Header().Get("x-ai-gateway-provider"); got != "good" {
		t.Errorf("x-ai-gateway-provider = %q, 期望 good", got)
	}
	if got := recorder.Header().Get("x-ai-gateway-attempts"); got != "2" {
		t.Errorf("x-ai-gateway-attempts = %q, 期望 2", got)
	}

	logs := srv.metrics.Logs(metrics.LogFilter{Limit: 10})
	if len(logs) != 1 {
		t.Fatalf("请求日志 = %d 条, 期望 1 条（一个 HTTP 请求一条）", len(logs))
	}
	entry := logs[0]
	if entry.Attempts != 2 {
		t.Errorf("Attempts = %d, 期望 2", entry.Attempts)
	}
	if !strings.Contains(entry.AttemptTrail, "bad:502/server") {
		t.Errorf("AttemptTrail = %q, 期望含 bad:502/server", entry.AttemptTrail)
	}
	if !strings.Contains(entry.AttemptTrail, "good:200") {
		t.Errorf("AttemptTrail = %q, 期望含 good:200", entry.AttemptTrail)
	}
	if entry.Provider != "good" {
		t.Errorf("Provider = %q, 期望记最终成功的 good", entry.Provider)
	}
	if len(entry.AttemptDetails) != 2 {
		t.Fatalf("AttemptDetails = %#v, 期望两条", entry.AttemptDetails)
	}
	failed, succeeded := entry.AttemptDetails[0], entry.AttemptDetails[1]
	if failed.AttemptNumber != 1 || failed.Kind != "request" || failed.Outcome != "transferred" || failed.Reason != "502/server" || failed.UpstreamStatus != 502 {
		t.Errorf("失败 detail = %#v", failed)
	}
	if succeeded.AttemptNumber != 2 || succeeded.Outcome != "success" || succeeded.UpstreamStatus != 200 || succeeded.Provider != "good" {
		t.Errorf("成功 detail = %#v", succeeded)
	}
}

func TestFailoverAttemptsEightTargets(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		n := hits.Add(1)
		if body.Model != fmt.Sprintf("m%d", n) {
			t.Errorf("第 %d 次请求的模型错误：%s", n, body.Model)
		}
		w.Header().Set("Content-Type", "application/json")
		if n < 8 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, `{"error":"上游不可用"}`)
			return
		}
		_, _ = io.WriteString(w, openaiOKBody)
	}))
	defer upstream.Close()
	providers := map[string]*config.Provider{"p": {Name: "p", BaseURL: upstream.URL, Format: "openai"}}
	route := config.Route{Match: "*"}
	for i := 1; i <= 8; i++ {
		route.Targets = append(route.Targets, config.Target{Provider: "p", Model: fmt.Sprintf("m%d", i)})
	}
	failover := defaultTestFailover()
	*failover.MaxAttempts = 8
	srv := newFailoverTestServer(providers, route, upstream.Client(), failover)
	rec := postInference(srv, "/v1/chat/completions", `{"model":"client","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK || hits.Load() != 8 || rec.Header().Get("x-ai-gateway-attempts") != "8" {
		t.Fatalf("应在第八次转发成功：响应码 %d，调用 %d 次，响应头 %v", rec.Code, hits.Load(), rec.Header())
	}
}

func TestFailoverPreservesLastResponseBeforeDisabledTarget(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":"上游维护"}`)
	}))
	defer upstream.Close()
	providers := map[string]*config.Provider{"p": {Name: "p", BaseURL: upstream.URL, Format: "openai"}}
	route := config.Route{Match: "*", Targets: []config.Target{
		{Provider: "p", Model: "m1"},
		{Provider: "p", Model: "m2", Enabled: testBoolPtr(false)},
	}}
	srv := newFailoverTestServer(providers, route, upstream.Client(), defaultTestFailover())
	rec := postInference(srv, "/v1/chat/completions", `{"model":"client","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "上游维护") {
		t.Fatalf("后续仅有禁用候选时应保留上游响应：%d，%s", rec.Code, rec.Body)
	}
}

func TestFailoverAttemptDetailCapturesErrorBodyAndRequestID(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("x-request-id", "upstream-500")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":{"message":"bad","api_key":"must-not-leak"}}`)
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, anthropicOKBody)
	}))
	defer second.Close()
	providers := map[string]*config.Provider{
		"bad":  {Name: "bad", BaseURL: first.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 1000},
		"good": {Name: "good", BaseURL: second.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 1000},
	}
	srv := newFailoverTestServer(providers, config.Route{Match: "*", Targets: []config.Target{{Provider: "bad", Model: "m"}, {Provider: "good", Model: "m"}}}, first.Client(), defaultTestFailover())
	recorder := postInference(srv, "/v1/messages", `{"model":"client-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	entry := srv.metrics.Logs(metrics.LogFilter{Limit: 1})[0]
	detail := entry.AttemptDetails[0]
	if detail.UpstreamRequestID != "upstream-500" || detail.ErrorBody == "" || !strings.Contains(detail.ErrorBody, "[REDACTED]") || strings.Contains(detail.ErrorBody, "must-not-leak") {
		t.Fatalf("error observability detail = %#v", detail)
	}
}

func TestFailoverAttemptDetailErrorBodyKeepsUTF8Boundary(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		// 第 8192 字节落在“你”的中间，覆盖观测片段按字节截断的边界。
		_, _ = io.WriteString(w, strings.Repeat("x", 8191)+"你后续错误正文")
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, anthropicOKBody)
	}))
	defer second.Close()

	providers := map[string]*config.Provider{
		"bad":  {Name: "bad", BaseURL: first.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 1000},
		"good": {Name: "good", BaseURL: second.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 1000},
	}
	srv := newFailoverTestServer(providers, config.Route{Match: "*", Targets: []config.Target{{Provider: "bad", Model: "m"}, {Provider: "good", Model: "m"}}}, first.Client(), defaultTestFailover())
	if recorder := postInference(srv, "/v1/messages", `{"model":"client-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`); recorder.Code != http.StatusOK {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	detail := srv.metrics.Logs(metrics.LogFilter{Limit: 1})[0].AttemptDetails[0]
	if !utf8.ValidString(detail.ErrorBody) {
		t.Fatalf("错误正文不是合法 UTF-8：%q", detail.ErrorBody)
	}
}

func TestFailoverCanTransferBetweenChatAndResponsesProviders(t *testing.T) {
	var chatPath, responsesPath string
	chat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chatPath = r.URL.Path
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, `{"error":"chat unavailable"}`)
	}))
	defer chat.Close()
	responses := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		responsesPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, responsesOKBody)
	}))
	defer responses.Close()
	providers := map[string]*config.Provider{
		"chat":      {Name: "chat", BaseURL: chat.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000},
		"responses": {Name: "responses", BaseURL: responses.URL, Format: "openai-responses", MaxConcurrent: 1, MaxQueueWait: 1000},
	}
	srv := newFailoverTestServer(providers, config.Route{Match: "*", Targets: []config.Target{{Provider: "chat", Model: "gpt-chat"}, {Provider: "responses", Model: "gpt-responses"}}}, chat.Client(), defaultTestFailover())
	recorder := postInference(srv, "/v1/responses", `{"model":"client-model","input":"hi"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	if chatPath != "/v1/chat/completions" || responsesPath != "/v1/responses" {
		t.Fatalf("upstream paths chat/responses = %q/%q", chatPath, responsesPath)
	}
	entry := srv.metrics.Logs(metrics.LogFilter{Limit: 1})[0]
	if len(entry.AttemptDetails) != 2 || entry.AttemptDetails[0].ProviderFormat != "openai" || entry.AttemptDetails[1].ProviderFormat != "openai-responses" {
		t.Fatalf("attempt details = %#v", entry.AttemptDetails)
	}
	// 顶层 UpstreamFormat 必须跟着实际成功的候选走，而不是停在首候选的 openai，
	// 否则详情面板的 Provider 与「上游格式」会来自不同候选。
	if entry.Provider != "responses" || entry.UpstreamFormat != "openai-responses" {
		t.Fatalf("顶层归属 = %q/%q，期望 responses/openai-responses", entry.Provider, entry.UpstreamFormat)
	}
}

func TestCompatibilityPreflightSkipsIncompatibleFormatAndUsesPassthrough(t *testing.T) {
	var responsesHits, chatHits atomic.Int32
	responses := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		responsesHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, responsesOKBody)
	}))
	defer responses.Close()
	chat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		chatHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, openaiOKBody)
	}))
	defer chat.Close()

	providers := map[string]*config.Provider{
		"responses": {Name: "responses", BaseURL: responses.URL, Format: "openai-responses", MaxConcurrent: 1, MaxQueueWait: 1000},
		"chat":      {Name: "chat", BaseURL: chat.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000},
	}
	srv := newFailoverTestServer(providers, config.Route{Match: "*", Targets: []config.Target{
		{Provider: "responses", Model: "gpt-responses"},
		{Provider: "chat", Model: "gpt-chat"},
	}}, chat.Client(), defaultTestFailover())

	recorder := postInference(srv, "/v1/chat/completions",
		`{"model":"client-model","n":2,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	if responsesHits.Load() != 0 || chatHits.Load() != 1 {
		t.Fatalf("上游命中 responses/chat = %d/%d，期望只调用可透传的 Chat 候选", responsesHits.Load(), chatHits.Load())
	}
	entry := srv.metrics.Logs(metrics.LogFilter{Limit: 1})[0]
	if entry.Attempts != 1 || len(entry.AttemptDetails) != 2 {
		t.Fatalf("Attempts/AttemptDetails = %d/%#v，格式跳过不应消耗额度", entry.Attempts, entry.AttemptDetails)
	}
	if first := entry.AttemptDetails[0]; first.Provider != "responses" || first.Kind != "build_skip" || first.Outcome != "build_error" || first.Reason != "conversion_error" {
		t.Fatalf("不兼容候选明细 = %#v", first)
	}
	if second := entry.AttemptDetails[1]; second.Provider != "chat" || second.Outcome != "success" {
		t.Fatalf("透传候选明细 = %#v", second)
	}
}

func TestIncompatibleLaterCandidateDoesNotTriggerFailoverFromLastCompatible429(t *testing.T) {
	var chatHits, responsesHits atomic.Int32
	chat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		chatHits.Add(1)
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":"rate limited"}`)
	}))
	defer chat.Close()
	responses := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		responsesHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, responsesOKBody)
	}))
	defer responses.Close()
	providers := map[string]*config.Provider{
		"chat":      {Name: "chat", BaseURL: chat.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000},
		"responses": {Name: "responses", BaseURL: responses.URL, Format: "openai-responses", MaxConcurrent: 1, MaxQueueWait: 1000},
	}
	route := config.Route{Match: "*", Targets: []config.Target{
		{Provider: "chat", Model: "gpt-chat"},
		{Provider: "responses", Model: "gpt-responses"},
	}}
	srv := newFailoverTestServer(providers, route, chat.Client(), defaultTestFailover())

	recorder := postInference(srv, "/v1/chat/completions",
		`{"model":"client-model","n":2,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("status/body = %d/%s，最后一个兼容候选的 429 应保持上游语义", recorder.Code, recorder.Body.String())
	}
	if chatHits.Load() != 1 || responsesHits.Load() != 0 {
		t.Fatalf("上游命中 chat/responses = %d/%d，期望不转移到不兼容候选", chatHits.Load(), responsesHits.Load())
	}
	entry := srv.metrics.Logs(metrics.LogFilter{Limit: 1})[0]
	if entry.Attempts != 1 || len(entry.AttemptDetails) != 1 {
		t.Fatalf("Attempts/AttemptDetails = %d/%#v", entry.Attempts, entry.AttemptDetails)
	}
}

func TestCompatibilityPreflightReturnsOneConversionErrorWhenAllFormatsFail(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, responsesOKBody)
	}))
	defer upstream.Close()
	providers := map[string]*config.Provider{
		"responses-a": {Name: "responses-a", BaseURL: upstream.URL, Format: "openai-responses", MaxConcurrent: 1, MaxQueueWait: 1000},
		"responses-b": {Name: "responses-b", BaseURL: upstream.URL, Format: "openai-responses", MaxConcurrent: 1, MaxQueueWait: 1000},
	}
	route := config.Route{Match: "*", Targets: []config.Target{
		{Provider: "responses-a", Model: "gpt-a"},
		{Provider: "responses-b", Model: "gpt-b"},
	}}
	srv := newFailoverTestServer(providers, route, upstream.Client(), defaultTestFailover())

	recorder := postInference(srv, "/v1/chat/completions",
		`{"model":"client-model","n":2,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusBadRequest || strings.Count(recorder.Body.String(), "conversion_error") != 1 {
		t.Fatalf("status/body = %d/%s，期望一次请求级 conversion_error", recorder.Code, recorder.Body.String())
	}
	if hits.Load() != 0 {
		t.Fatalf("不兼容请求调用上游 %d 次，期望 0", hits.Load())
	}
	entry := srv.metrics.Logs(metrics.LogFilter{Limit: 1})[0]
	if entry.Attempts != 0 || len(entry.AttemptDetails) != 2 {
		t.Fatalf("Attempts/AttemptDetails = %d/%#v，期望 0 次真实尝试并记录两个候选跳过", entry.Attempts, entry.AttemptDetails)
	}
	if entry.Provider != "" || entry.UpstreamFormat != "" || entry.UpstreamStatus != 0 {
		t.Fatalf("无上游请求却记录了上游归属/状态：provider=%q format=%q status=%d", entry.Provider, entry.UpstreamFormat, entry.UpstreamStatus)
	}
	for _, detail := range entry.AttemptDetails {
		if detail.Kind != "build_skip" || detail.Outcome != "build_error" || detail.Reason != "conversion_error" {
			t.Errorf("候选明细 = %#v，期望本地 conversion_error 跳过", detail)
		}
	}
}

func TestToolAdditionSameFormatPassthroughKeepsNativeRequest(t *testing.T) {
	captured := make(chan map[string]any, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode upstream request: %v", err)
		} else {
			captured <- body
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, anthropicOKBody)
	}))
	defer upstream.Close()
	providers := map[string]*config.Provider{
		"anthropic": {Name: "anthropic", BaseURL: upstream.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 1000},
	}
	srv := newFailoverTestServer(providers, config.Route{Match: "*", Provider: "anthropic", Model: "claude-upstream"}, upstream.Client(), defaultTestFailover())
	requestBody := `{"model":"client-model","max_tokens":16,"messages":[{"role":"assistant","content":[{"type":"tool_addition","tool":{"type":"tool_reference","name":"tool_one"}},{"type":"text","text":"ready"}]}],"tools":[{"name":"tool_one","input_schema":{"type":"object"}}]}`

	recorder := postInference(srv, "/v1/messages", requestBody)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	body := <-captured
	messages, _ := body["messages"].([]any)
	message, _ := messages[0].(map[string]any)
	blocks, _ := message["content"].([]any)
	addition, _ := blocks[0].(map[string]any)
	if addition["type"] != "tool_addition" {
		t.Fatalf("同格式透传改变了 tool_addition：%#v", body["messages"])
	}
	tools, _ := body["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("同格式透传改变了顶层 tools：%#v", body["tools"])
	}
}

func TestStripEncryptedContentFailoverIsolation(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model   string
			Input   []map[string]any
			Include []string
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		attempt := hits.Add(1)
		if r.URL.Path != "/v1/responses" || len(body.Input) != 2 || len(body.Include) != 1 || body.Include[0] != "reasoning.encrypted_content" {
			t.Errorf("第 %d 次转发协议或请求内容异常: %s %+v", attempt, r.URL.Path, body)
			return
		}
		item := body.Input[0]
		cipher, exists := item["encrypted_content"]
		if item["id"] != "rs_1" || item["type"] != "reasoning" || item["summary"] == nil {
			t.Errorf("历史推理项被意外改写: %+v", item)
		}
		w.Header().Set("Content-Type", "application/json")
		if attempt == 1 {
			if body.Model != "first" || exists {
				t.Errorf("首候选应继承提供商的过滤开关: %+v", body)
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"try next"}}`)
			return
		}
		if body.Model != "second" || cipher != "original" {
			t.Errorf("显式关闭的备用候选应收到原始密文: %+v", body)
		}
		_, _ = io.WriteString(w, responsesOKBody)
	}))
	defer upstream.Close()
	off := false
	providers := map[string]*config.Provider{
		"p": {Name: "p", BaseURL: upstream.URL, Format: "anthropic", StripEncryptedContent: true},
	}
	route := config.Route{Match: "*", Targets: []config.Target{
		{Provider: "p", Model: "first", Format: "openai-responses"},
		{Provider: "p", Model: "second", Format: "openai-responses", StripEncryptedContent: &off},
	}}
	srv := newFailoverTestServer(providers, route, upstream.Client(), defaultTestFailover())
	rec := postInference(srv, "/v1/responses", `{"model":"client","include":["reasoning.encrypted_content"],"input":[{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"original"},{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK || hits.Load() != 2 {
		t.Fatalf("故障转移失败：status=%d hits=%d body=%s", rec.Code, hits.Load(), rec.Body.String())
	}
}

func TestTargetMergeToolAdditionsPassthroughAndFailoverIsolation(t *testing.T) {
	t.Run("启用开关时合并激活顶层工具并保留同消息文本", func(t *testing.T) {
		captured := make(chan map[string]any, 1)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode upstream request: %v", err)
			} else {
				captured <- body
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, anthropicOKBody)
		}))
		defer upstream.Close()
		providers := map[string]*config.Provider{
			"znrx": {Name: "znrx", BaseURL: upstream.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 1000},
		}
		route := config.Route{
			Match: "*",
			Targets: []config.Target{
				{Provider: "znrx", Model: "glm-5.4", MergeToolAdditions: true},
			},
		}
		srv := newFailoverTestServer(providers, route, upstream.Client(), defaultTestFailover())
		requestBody := `{"model":"claude-opus-5-5","max_tokens":16,"messages":[{"role":"user","content":"hi"},{"role":"system","content":[{"type":"text","text":"MCP instructions"},{"type":"tool_addition","tool":{"type":"tool_reference","name":"tool_one"}}]},{"role":"system","content":[{"type":"tool_addition","tool":{"type":"tool_reference","name":"tool_two"}}]}],"tools":[{"name":"tool_one","input_schema":{"type":"object"},"defer_loading":true},{"name":"tool_two","input_schema":{"type":"object"},"defer_loading":true},{"name":"placeholder","input_schema":{"type":"object"},"defer_loading":true}]}`

		recorder := postInference(srv, "/v1/messages", requestBody)
		if recorder.Code != http.StatusOK {
			t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
		}
		body := <-captured
		messages, _ := body["messages"].([]any)
		if len(messages) != 2 {
			t.Fatalf("messages len = %d，期望 2（仅移除空消息并保留含 text 的 system 消息）：%#v", len(messages), messages)
		}
		sysMsg, _ := messages[1].(map[string]any)
		if sysMsg["role"] != "system" {
			t.Fatalf("messages[1].role = %#v，期望 system", sysMsg["role"])
		}
		blocks, _ := sysMsg["content"].([]any)
		if len(blocks) != 1 {
			t.Fatalf("messages[1].content = %#v，期望仅剩 text 块", blocks)
		}
		if blk, _ := blocks[0].(map[string]any); blk["type"] != "text" || blk["text"] != "MCP instructions" {
			t.Fatalf("messages[1].content[0] = %#v，期望保留 MCP instructions", blk)
		}
		tools, _ := body["tools"].([]any)
		if len(tools) != 3 {
			t.Fatalf("tools len = %d，期望 3：%#v", len(tools), tools)
		}
		for _, raw := range tools {
			tool, _ := raw.(map[string]any)
			name, _ := tool["name"].(string)
			_, hasDefer := tool["defer_loading"]
			if (name == "tool_one" || name == "tool_two") && hasDefer {
				t.Fatalf("已引用工具 %s 不应再保留 defer_loading：%#v", name, tool)
			}
			if name == "placeholder" && !hasDefer {
				t.Fatalf("未引用延迟工具 placeholder 应保留 defer_loading：%#v", tool)
			}
		}
	})

	t.Run("多候选 failover 隔离：候选1合并后失败不污染候选2原始请求体", func(t *testing.T) {
		var capturedPrimary, capturedBackup map[string]any
		primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&capturedPrimary)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"api_error","message":"boom"}}`)
		}))
		defer primary.Close()
		backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&capturedBackup)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, anthropicOKBody)
		}))
		defer backup.Close()
		providers := map[string]*config.Provider{
			"p1": {Name: "p1", BaseURL: primary.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 1000},
			"p2": {Name: "p2", BaseURL: backup.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 1000},
		}
		route := config.Route{
			Match: "*",
			Targets: []config.Target{
				{Provider: "p1", Model: "m1", MergeToolAdditions: true},
				{Provider: "p2", Model: "m2", MergeToolAdditions: false},
			},
		}
		srv := newFailoverTestServer(providers, route, primary.Client(), defaultTestFailover())
		requestBody := `{"model":"claude-opus-5-5","max_tokens":16,"messages":[{"role":"system","content":[{"type":"text","text":"note"},{"type":"tool_addition","tool":{"type":"tool_reference","name":"tool_one"}}]}],"tools":[{"name":"tool_one","input_schema":{"type":"object"},"defer_loading":true}]}`

		recorder := postInference(srv, "/v1/messages", requestBody)
		if recorder.Code != http.StatusOK {
			t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
		}
		// 候选 1 收到合并后的请求体
		p1Msgs, _ := capturedPrimary["messages"].([]any)
		p1Blocks, _ := p1Msgs[0].(map[string]any)["content"].([]any)
		if len(p1Blocks) != 1 || p1Blocks[0].(map[string]any)["type"] != "text" {
			t.Fatalf("候选 1 应已移除 tool_addition：%#v", p1Msgs)
		}
		p1Tool := capturedPrimary["tools"].([]any)[0].(map[string]any)
		if _, exists := p1Tool["defer_loading"]; exists {
			t.Fatalf("候选 1 应已移除 tool_one 的 defer_loading：%#v", p1Tool)
		}
		// 候选 2 必须仍收到未经修改的原始 tool_addition 与 defer_loading
		p2Msgs, _ := capturedBackup["messages"].([]any)
		p2Blocks, _ := p2Msgs[0].(map[string]any)["content"].([]any)
		if len(p2Blocks) != 2 || p2Blocks[1].(map[string]any)["type"] != "tool_addition" {
			t.Fatalf("候选 2 原始 tool_addition 被污染：%#v", p2Msgs)
		}
		p2Tool := capturedBackup["tools"].([]any)[0].(map[string]any)
		if p2Tool["defer_loading"] != true {
			t.Fatalf("候选 2 原始 defer_loading 被污染：%#v", p2Tool)
		}
	})
}

func TestRequestLogFormatKeepsClientFormat(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, openaiOKBody)
	}))
	defer upstream.Close()
	providers := map[string]*config.Provider{
		"openai": {Name: "openai", BaseURL: upstream.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000},
	}
	srv := newFailoverTestServer(providers, config.Route{Match: "*", Provider: "openai", Model: "gpt-upstream"}, upstream.Client(), defaultTestFailover())
	if recorder := postInference(srv, "/v1/messages", `{"model":"client-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`); recorder.Code != http.StatusOK {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	entry := srv.metrics.Logs(metrics.LogFilter{Limit: 1})[0]
	if entry.Format != "anthropic" || entry.ClientFormat != "anthropic" {
		t.Fatalf("日志格式 = %q/%q，期望客户端格式 anthropic", entry.Format, entry.ClientFormat)
	}
	// UpstreamFormat 必须是 provider 的格式，不能跟着 Format 一起变成客户端格式：
	// 前端详情面板的「上游格式」读它，曾误读 Format 导致 openai 上游显示成 anthropic。
	if entry.UpstreamFormat != "openai" {
		t.Fatalf("上游格式 = %q，期望 provider 格式 openai", entry.UpstreamFormat)
	}
}

// TestFailoverStopsAfterMaxAttempts 候选比 maxAttempts 多时，只试 maxAttempts 次并透传最后一个错误。
func TestFailoverStopsAfterMaxAttempts(t *testing.T) {
	var hits atomic.Int32
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":"down"}`)
	}))
	defer down.Close()

	providers := map[string]*config.Provider{
		"a": {Name: "a", BaseURL: down.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
		"b": {Name: "b", BaseURL: down.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
		"c": {Name: "c", BaseURL: down.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
	}
	route := config.Route{Match: "*", Targets: []config.Target{
		{Provider: "a", Model: "m"}, {Provider: "b", Model: "m"}, {Provider: "c", Model: "m"},
	}}
	srv := newFailoverTestServer(providers, route, down.Client(), defaultTestFailover())

	recorder := postInference(srv, "/v1/messages", `{"model":"client-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, 期望透传最后一次的 503", recorder.Code)
	}
	if hits.Load() != 2 {
		t.Fatalf("上游命中 %d 次, maxAttempts=2 期望 2 次", hits.Load())
	}
}

// TestFailoverDisabledKeepsSingleAttempt 关闭开关后必须回到「失败即终态」。
func TestFailoverDisabledKeepsSingleAttempt(t *testing.T) {
	var firstHits, secondHits atomic.Int32
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		firstHits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secondHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, anthropicOKBody)
	}))
	defer second.Close()

	providers := map[string]*config.Provider{
		"bad":  {Name: "bad", BaseURL: first.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
		"good": {Name: "good", BaseURL: second.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
	}
	route := config.Route{Match: "*", Targets: []config.Target{
		{Provider: "bad", Model: "m"}, {Provider: "good", Model: "m"},
	}}
	failover := defaultTestFailover()
	failover.Enabled = false
	srv := newFailoverTestServer(providers, route, first.Client(), failover)

	recorder := postInference(srv, "/v1/messages", `{"model":"client-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, 期望 502 终态", recorder.Code)
	}
	if firstHits.Load() != 1 || secondHits.Load() != 0 {
		t.Fatalf("命中次数 first=%d second=%d, 期望 1/0", firstHits.Load(), secondHits.Load())
	}
}

// TestFailoverTransfersOnPlain4xx 确认 400 等普通 4xx 也受全局故障转移配置控制。
func TestFailoverTransfersOnPlain4xx(t *testing.T) {
	var firstHits, secondHits atomic.Int32
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		firstHits.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"bad request"}`)
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secondHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, anthropicOKBody)
	}))
	defer second.Close()

	providers := map[string]*config.Provider{
		"bad":  {Name: "bad", BaseURL: first.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
		"good": {Name: "good", BaseURL: second.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
	}
	route := config.Route{Match: "*", Targets: []config.Target{
		{Provider: "bad", Model: "m"}, {Provider: "good", Model: "m"},
	}}
	srv := newFailoverTestServer(providers, route, first.Client(), defaultTestFailover())

	recorder := postInference(srv, "/v1/messages", `{"model":"client-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, 期望转移后返回 200", recorder.Code)
	}
	if firstHits.Load() != 1 || secondHits.Load() != 1 {
		t.Fatalf("命中次数 first=%d second=%d, 期望各尝试一次", firstHits.Load(), secondHits.Load())
	}
}

// TestFailoverAuthErrorRespectsSwitch 401/403 的转移仍可用专属开关控制。
func TestFailoverAuthErrorRespectsSwitch(t *testing.T) {
	tests := []struct {
		name           string
		onAuthError    bool
		wantStatus     int
		wantSecondHits int32
	}{
		{name: "显式关闭时 401 终态", onAuthError: false, wantStatus: http.StatusUnauthorized, wantSecondHits: 0},
		{name: "开启时 401 转移", onAuthError: true, wantStatus: http.StatusOK, wantSecondHits: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var secondHits atomic.Int32
			first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":"unauthorized"}`)
			}))
			defer first.Close()
			second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				secondHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, anthropicOKBody)
			}))
			defer second.Close()

			providers := map[string]*config.Provider{
				"bad":  {Name: "bad", BaseURL: first.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
				"good": {Name: "good", BaseURL: second.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
			}
			route := config.Route{Match: "*", Targets: []config.Target{
				{Provider: "bad", Model: "m"}, {Provider: "good", Model: "m"},
			}}
			failover := defaultTestFailover()
			failover.OnAuthError = &tt.onAuthError
			srv := newFailoverTestServer(providers, route, first.Client(), failover)

			recorder := postInference(srv, "/v1/messages", `{"model":"client-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
			if recorder.Code != tt.wantStatus {
				t.Fatalf("status/body = %d/%s, 期望 %d", recorder.Code, recorder.Body.String(), tt.wantStatus)
			}
			if secondHits.Load() != tt.wantSecondHits {
				t.Fatalf("second 命中 %d 次, 期望 %d", secondHits.Load(), tt.wantSecondHits)
			}
		})
	}
}

// TestFailoverRateLimitTransfersOnRetryAfter 429 且 Retry-After 在 maxRetryAfterMs 之内：
// 正常转移，并且**消耗**一次尝试额度。
//
// 这里的 Retry-After: 1（1 秒，低于默认 5000ms 上限）就是「阈值之内」那一档；
// 超阈值的不计额度路径由 TestFailoverRateLimitOverCapDoesNotConsumeAttempt 覆盖。
func TestFailoverRateLimitTransfersOnRetryAfter(t *testing.T) {
	var secondHits atomic.Int32
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":"rate limited"}`)
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secondHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, anthropicOKBody)
	}))
	defer second.Close()

	providers := map[string]*config.Provider{
		"limited": {Name: "limited", BaseURL: first.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
		"spare":   {Name: "spare", BaseURL: second.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
	}
	route := config.Route{Match: "*", Targets: []config.Target{
		{Provider: "limited", Model: "m"}, {Provider: "spare", Model: "m"},
	}}
	srv := newFailoverTestServer(providers, route, first.Client(), defaultTestFailover())

	recorder := postInference(srv, "/v1/messages", `{"model":"client-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status/body = %d/%s, 期望 429 转移后 200", recorder.Code, recorder.Body.String())
	}
	if secondHits.Load() != 1 {
		t.Fatalf("second 命中 %d 次, 期望 1", secondHits.Load())
	}
	logs := srv.metrics.Logs(metrics.LogFilter{Limit: 10})
	if len(logs) == 0 || !strings.Contains(logs[0].AttemptTrail, "limited:429/ratelimit") {
		t.Fatalf("AttemptTrail 未记录 429 分类: %#v", logs)
	}
	// 阈值之内：这次 429 要计入额度，attempts 为 2
	if logs[0].Attempts != 2 {
		t.Errorf("Attempts = %d, 期望 2（阈值内的 429 消耗额度）", logs[0].Attempts)
	}
}

// TestFailoverRateLimitOverCapDoesNotConsumeAttempt 429 的 Retry-After 超过
// maxRetryAfterMs 时，该候选不消耗尝试额度。
//
// 回归点：maxRetryAfterMs 原先完全没有运行时读取点，配了等于没配。
// 语义与熔断跳过一致 —— 上游明确说了这段时间不可用，那这次失败不该占掉
// maxAttempts 里的一格，否则一个自曝限流的上游会挤掉本来还能试的健康候选。
func TestFailoverRateLimitOverCapDoesNotConsumeAttempt(t *testing.T) {
	var secondHits, thirdHits atomic.Int32
	// Retry-After: 45 秒，远超默认 5000ms 上限
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "45")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":"rate limited"}`)
	}))
	defer limited.Close()
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secondHits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, `{"error":"bad gateway"}`)
	}))
	defer broken.Close()
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		thirdHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, anthropicOKBody)
	}))
	defer healthy.Close()

	providers := map[string]*config.Provider{
		"limited": {Name: "limited", BaseURL: limited.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
		"broken":  {Name: "broken", BaseURL: broken.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
		"healthy": {Name: "healthy", BaseURL: healthy.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
	}
	route := config.Route{Match: "*", Targets: []config.Target{
		{Provider: "limited", Model: "m"}, {Provider: "broken", Model: "m"}, {Provider: "healthy", Model: "m"},
	}}
	// maxAttempts = 2：若 limited 消耗额度，broken 失败后就没机会试 healthy
	failover := defaultTestFailover()
	attempts := 2
	failover.MaxAttempts = &attempts
	srv := newFailoverTestServer(providers, route, limited.Client(), failover)

	recorder := postInference(srv, "/v1/messages", `{"model":"client-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status/body = %d/%s, 期望 200（limited 不占额度，broken 之后还能试 healthy）", recorder.Code, recorder.Body.String())
	}
	if secondHits.Load() != 1 || thirdHits.Load() != 1 {
		t.Fatalf("broken 命中 %d 次 / healthy 命中 %d 次, 期望各 1 次", secondHits.Load(), thirdHits.Load())
	}
	logs := srv.metrics.Logs(metrics.LogFilter{Limit: 10})
	if len(logs) == 0 {
		t.Fatal("没有请求日志")
	}
	if !strings.Contains(logs[0].AttemptTrail, "limited:429/retry_after_too_long") {
		t.Errorf("AttemptTrail 未记录超阈值分类: %q", logs[0].AttemptTrail)
	}
	// limited 不计入，broken 与 healthy 各算一次
	if logs[0].Attempts != 2 {
		t.Errorf("Attempts = %d, 期望 2（limited 不消耗额度）", logs[0].Attempts)
	}
	if logs[0].Provider != "healthy" {
		t.Errorf("Provider = %q, 期望 healthy", logs[0].Provider)
	}
}

// TestFailoverRateLimitCapZeroMeansNoCap maxRetryAfterMs 显式写 0 表示不设上限，
// 此时所有 429 照常消耗额度。
//
// 回归点：applyDefaults 原先用 `== 0` 判「未设置」，会把用户显式写的 0 改成 5000。
func TestFailoverRateLimitCapZeroMeansNoCap(t *testing.T) {
	var spareHits atomic.Int32
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "45")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":"rate limited"}`)
	}))
	defer limited.Close()
	spare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		spareHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, anthropicOKBody)
	}))
	defer spare.Close()

	providers := map[string]*config.Provider{
		"limited": {Name: "limited", BaseURL: limited.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
		"spare":   {Name: "spare", BaseURL: spare.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
	}
	route := config.Route{Match: "*", Targets: []config.Target{
		{Provider: "limited", Model: "m"}, {Provider: "spare", Model: "m"},
	}}
	failover := defaultTestFailover()
	noCap := 0
	failover.MaxRetryAfterMs = &noCap
	srv := newFailoverTestServer(providers, route, limited.Client(), failover)

	recorder := postInference(srv, "/v1/messages", `{"model":"client-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status/body = %d/%s, 期望 200", recorder.Code, recorder.Body.String())
	}
	if spareHits.Load() != 1 {
		t.Fatalf("spare 命中 %d 次, 期望 1", spareHits.Load())
	}
	logs := srv.metrics.Logs(metrics.LogFilter{Limit: 10})
	if len(logs) == 0 {
		t.Fatal("没有请求日志")
	}
	// 不设上限：45 秒的 Retry-After 也走普通 429 分类并消耗额度
	if !strings.Contains(logs[0].AttemptTrail, "limited:429/ratelimit") {
		t.Errorf("AttemptTrail = %q, 期望普通 429 分类", logs[0].AttemptTrail)
	}
	if logs[0].Attempts != 2 {
		t.Errorf("Attempts = %d, 期望 2", logs[0].Attempts)
	}
}

// TestFailoverAllCandidatesRateLimitedReturns429 全部候选都自报超阈值限流时，
// 客户端必须收到 429 而不是被误报成协议错误 400。
//
// 实际走的是「最后一个候选原样透传」这条路径：最后一个候选 allowFailoverTransfer=false，
// ShouldRetry 不会触发，proxy 直接把上游的 429 连同 Retry-After 写给客户端 ——
// 比网关自己合成一个终态更准确。main.go 里的 all_candidates_rate_limited 分支
// 只是防御性兜底。
func TestFailoverAllCandidatesRateLimitedReturns429(t *testing.T) {
	handler := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "45")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":"rate limited"}`)
	}
	a := httptest.NewServer(http.HandlerFunc(handler))
	defer a.Close()
	b := httptest.NewServer(http.HandlerFunc(handler))
	defer b.Close()

	providers := map[string]*config.Provider{
		"a": {Name: "a", BaseURL: a.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
		"b": {Name: "b", BaseURL: b.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
	}
	route := config.Route{Match: "*", Targets: []config.Target{
		{Provider: "a", Model: "m"}, {Provider: "b", Model: "m"},
	}}
	srv := newFailoverTestServer(providers, route, a.Client(), defaultTestFailover())

	recorder := postInference(srv, "/v1/messages", `{"model":"client-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("status/body = %d/%s, 期望 429", recorder.Code, recorder.Body.String())
	}
	// 注：proxy.handleError 只回传状态码与响应体，不复制上游响应头，
	// 因此上游的 Retry-After 目前不会到客户端手上。这是既有行为，与本次改动无关。
	logs := srv.metrics.Logs(metrics.LogFilter{Limit: 10})
	if len(logs) == 0 {
		t.Fatal("没有请求日志")
	}
	// 第一个候选不计额度，第二个候选真实尝试一次
	if logs[0].Attempts != 1 {
		t.Errorf("Attempts = %d, 期望 1", logs[0].Attempts)
	}
	if !strings.Contains(logs[0].AttemptTrail, "a:429/retry_after_too_long") {
		t.Errorf("AttemptTrail 未记录首个候选的超阈值跳过: %q", logs[0].AttemptTrail)
	}
}

// TestFailoverRequestTimeoutHonorsOwnSwitch 非流式整体超时由独立的 onRequestTimeout
// 控制，默认不转移。
//
// 回归点：原先它走 onTransportError（默认 true），与 config.go 里「非流式整体超时
// 不可配置转移：会让总耗时翻倍」的注释直接矛盾，且想关掉就只能连带关掉真正的
// 连接失败转移 —— 后者几乎不耗时，恰恰是 failover 最该覆盖的场景。
func TestFailoverRequestTimeoutHonorsOwnSwitch(t *testing.T) {
	cases := []struct {
		name             string
		onRequestTimeout bool
		wantStatus       int
		wantSpareHits    int32
	}{
		{"默认不转移：客户端拿到超时终态", false, http.StatusGatewayTimeout, 0},
		{"显式开启后转移到下一个候选", true, http.StatusOK, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var spareHits atomic.Int32
			release := make(chan struct{})
			slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// 挂住直到测试结束或客户端超时断开，制造非流式整体超时
				select {
				case <-release:
				case <-r.Context().Done():
				}
			}))
			defer slow.Close()
			defer close(release)
			spare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				spareHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, anthropicOKBody)
			}))
			defer spare.Close()

			providers := map[string]*config.Provider{
				"slow":  {Name: "slow", BaseURL: slow.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
				"spare": {Name: "spare", BaseURL: spare.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
			}
			route := config.Route{Match: "*", Targets: []config.Target{
				{Provider: "slow", Model: "m"}, {Provider: "spare", Model: "m"},
			}}
			failover := defaultTestFailover()
			failover.OnRequestTimeout = &tc.onRequestTimeout
			srv := newFailoverTestServer(providers, route, slow.Client(), failover)
			// 缩短超时，避免测试等满 1 秒
			srv.cfg.DirectTimeoutNoStream = 150

			recorder := postInference(srv, "/v1/messages", `{"model":"client-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
			if recorder.Code != tc.wantStatus {
				t.Fatalf("status/body = %d/%s, 期望 %d", recorder.Code, recorder.Body.String(), tc.wantStatus)
			}
			if spareHits.Load() != tc.wantSpareHits {
				t.Fatalf("spare 命中 %d 次, 期望 %d", spareHits.Load(), tc.wantSpareHits)
			}
		})
	}
}

// TestFailoverTransportErrorStillTransfersWithTimeoutOff 关掉超时转移不影响
// 真正的连接失败转移 —— 这正是两者拆成独立开关的理由。
func TestFailoverTransportErrorStillTransfersWithTimeoutOff(t *testing.T) {
	var spareHits atomic.Int32
	spare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		spareHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, anthropicOKBody)
	}))
	defer spare.Close()
	// 起一个立刻关掉的服务拿到必然连不上的地址
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close()

	providers := map[string]*config.Provider{
		"dead":  {Name: "dead", BaseURL: deadURL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
		"spare": {Name: "spare", BaseURL: spare.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
	}
	route := config.Route{Match: "*", Targets: []config.Target{
		{Provider: "dead", Model: "m"}, {Provider: "spare", Model: "m"},
	}}
	failover := defaultTestFailover()
	off := false
	failover.OnRequestTimeout = &off
	srv := newFailoverTestServer(providers, route, spare.Client(), failover)

	recorder := postInference(srv, "/v1/messages", `{"model":"client-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status/body = %d/%s, 期望 200（连接失败仍应转移）", recorder.Code, recorder.Body.String())
	}
	if spareHits.Load() != 1 {
		t.Fatalf("spare 命中 %d 次, 期望 1", spareHits.Load())
	}
}

// TestFailoverTransportErrorTransfers 连不上的候选应转移到下一个。
func TestFailoverTransportErrorTransfers(t *testing.T) {
	var secondHits atomic.Int32
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secondHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, anthropicOKBody)
	}))
	defer second.Close()

	providers := map[string]*config.Provider{
		// 127.0.0.1:1 上没有监听者，必然连接失败
		"dead": {Name: "dead", BaseURL: "http://127.0.0.1:1", Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
		"live": {Name: "live", BaseURL: second.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
	}
	route := config.Route{Match: "*", Targets: []config.Target{
		{Provider: "dead", Model: "m"}, {Provider: "live", Model: "m"},
	}}
	srv := newFailoverTestServer(providers, route, second.Client(), defaultTestFailover())

	recorder := postInference(srv, "/v1/messages", `{"model":"client-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status/body = %d/%s, 期望传输错误转移后 200", recorder.Code, recorder.Body.String())
	}
	if secondHits.Load() != 1 {
		t.Fatalf("live 命中 %d 次, 期望 1", secondHits.Load())
	}
	logs := srv.metrics.Logs(metrics.LogFilter{Limit: 10})
	if len(logs) == 0 || !strings.Contains(logs[0].AttemptTrail, "dead:transport_error") {
		t.Fatalf("AttemptTrail 未记录传输错误: %#v", logs)
	}
}

// TestFailoverNoRetryAfterStreamStarted 是硬边界断言：
// 流式已写出字节后即便后续失败也不得换上游重放。
func TestFailoverNoRetryAfterStreamStarted(t *testing.T) {
	var secondHits atomic.Int32
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"upstream\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		// 中途断开：客户端已收到字节，网关只能补收尾事件，不能重放到第二个候选
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secondHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, anthropicOKBody)
	}))
	defer second.Close()

	providers := map[string]*config.Provider{
		"cut":   {Name: "cut", BaseURL: first.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
		"spare": {Name: "spare", BaseURL: second.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
	}
	route := config.Route{Match: "*", Targets: []config.Target{
		{Provider: "cut", Model: "m"}, {Provider: "spare", Model: "m"},
	}}
	srv := newFailoverTestServer(providers, route, first.Client(), defaultTestFailover())

	recorder := postInference(srv, "/v1/messages", `{"model":"client-model","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if secondHits.Load() != 0 {
		t.Fatalf("second 命中 %d 次, 已开写的流式不得转移", secondHits.Load())
	}
	if !strings.Contains(recorder.Body.String(), "message_start") {
		t.Fatalf("body = %q, 期望保留已写出的 SSE 字节", recorder.Body.String())
	}
}

// TestThinkingStreamSurvivesFullFailoverChain 端到端复现线上那条失败链路：
// openai-chat 客户端 → 502 → 503 → 第三个候选返回带 thinking 的 anthropic 流。
//
// 回归点：thinking 块曾让 Anthropic→Chat 流式转换 addError，而此时 200 响应头已经
// 写给客户端、不能再转移候选，于是三个候选全部烧掉、客户端只拿到一条
// conversion_error SSE（截图里 342 B 的响应就是它）。上游 sota3 本身完全正常。
func TestThinkingStreamSurvivesFullFailoverChain(t *testing.T) {
	var thirdHits atomic.Int32
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, `{"error":"bad gateway"}`)
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"message":"No available accounts","type":"api_error"},"type":"error"}`)
	}))
	defer second.Close()
	third := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		thirdHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for _, line := range []string{
			`data: {"type":"message_start","message":{"id":"msg_1","model":"claude-opus-5-max","role":"assistant","content":[],"usage":{"input_tokens":1,"output_tokens":0}}}`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"先拆解问题。"}}`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"EqQBCgIYAhIk"}}`,
			`data: {"type":"content_block_stop","index":0}`,
			`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
			`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"答案是 42"}}`,
			`data: {"type":"content_block_stop","index":1}`,
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}`,
			`data: {"type":"message_stop"}`,
		} {
			_, _ = io.WriteString(w, line+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer third.Close()

	providers := map[string]*config.Provider{
		"x-free": {Name: "x-free", BaseURL: first.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
		"y-free": {Name: "y-free", BaseURL: second.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
		"z-paid": {Name: "z-paid", BaseURL: third.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
	}
	route := config.Route{Match: "*", Targets: []config.Target{
		{Provider: "x-free", Model: "claude-opus-5"},
		{Provider: "y-free", Model: "claude-opus-5"},
		{Provider: "z-paid", Model: "claude-opus-5-max"},
	}}
	failover := defaultTestFailover()
	attempts := 3
	failover.MaxAttempts = &attempts
	srv := newFailoverTestServer(providers, route, first.Client(), failover)

	// 客户端用 openai-chat 协议，且从不请求 thinking——上游自己给的（中转常给
	// -max 模型强开）。
	recorder := postInference(srv, "/v1/chat/completions",
		`{"model":"client-model","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)

	if thirdHits.Load() != 1 {
		t.Fatalf("第三候选命中 %d 次, 期望 1 次", thirdHits.Load())
	}
	body := recorder.Body.String()
	if strings.Contains(body, "conversion_error") {
		t.Fatalf("客户端仍收到 conversion_error: %s", body)
	}
	if !strings.Contains(body, "答案是 42") {
		t.Fatalf("正文丢失: %s", body)
	}
	if !strings.Contains(body, "reasoning_content") {
		t.Fatalf("思考内容未映射成 reasoning_content: %s", body)
	}
	if !strings.Contains(body, "先拆解问题。") {
		t.Fatalf("思考正文丢失: %s", body)
	}
	// signature 是 Anthropic 的验签串，混进 reasoning_content 就是一串乱码。
	if strings.Contains(body, "EqQBCgIYAhIk") {
		t.Fatalf("signature 泄漏给了客户端: %s", body)
	}
	if !strings.Contains(body, "[DONE]") {
		t.Fatalf("缺少 Chat 流的收尾 [DONE]: %s", body)
	}

	logs := srv.metrics.Logs(metrics.LogFilter{Limit: 10})
	if len(logs) != 1 {
		t.Fatalf("请求日志 = %d 条, 期望 1 条", len(logs))
	}
	entry := logs[0]
	if entry.Error != "" {
		t.Errorf("Error = %q, 期望为空（本次已是成功请求）", entry.Error)
	}
	if entry.Provider != "z-paid" {
		t.Errorf("Provider = %q, 期望 z-paid", entry.Provider)
	}
	if len(entry.AttemptDetails) != 3 {
		t.Fatalf("AttemptDetails = %d 条, 期望 3 条（与 trail 三跳同源）", len(entry.AttemptDetails))
	}
	if last := entry.AttemptDetails[2]; last.Outcome != "success" {
		t.Errorf("末次 detail = %#v, 期望 success", last)
	}
}

// TestResponsesReasoningStreamSurvivesFailoverChain 端到端复现 r00178：
// openai-chat 客户端 → 500 → 500 → responses 上游返回带 reasoning item 的流。
//
// 与 thinking 那条是同一类缺口的另一条路径：上游给了 200 干净流，网关自己转不了
// reasoning item，于是三个候选全烧掉、客户端只拿到 conversion_error。
func TestResponsesReasoningStreamSurvivesFailoverChain(t *testing.T) {
	var thirdHits atomic.Int32
	fail := func() *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":"boom"}`)
		}))
	}
	first, second := fail(), fail()
	defer first.Close()
	defer second.Close()
	third := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		thirdHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for _, line := range []string{
			`data: {"type":"response.created","response":{"model":"deepseek-v4-flash","status":"in_progress","output":[]}}`,
			`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[]}}`,
			`data: {"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":0,"delta":"先拆解问题。"}`,
			`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"先拆解问题。"}]}}`,
			`data: {"type":"response.output_item.added","output_index":1,"item":{"type":"message","id":"msg_1","role":"assistant","status":"in_progress","content":[]}}`,
			`data: {"type":"response.output_text.delta","output_index":1,"delta":"答案是 42"}`,
			`data: {"type":"response.completed","response":{"model":"deepseek-v4-flash","status":"completed","output":[]}}`,
		} {
			_, _ = io.WriteString(w, line+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer third.Close()

	providers := map[string]*config.Provider{
		"ar-a": {Name: "ar-a", BaseURL: first.URL, Format: "openai-responses", MaxConcurrent: 1, MaxQueueWait: 500},
		"ar-b": {Name: "ar-b", BaseURL: second.URL, Format: "openai-responses", MaxConcurrent: 1, MaxQueueWait: 500},
		"ar-c": {Name: "ar-c", BaseURL: third.URL, Format: "openai-responses", MaxConcurrent: 1, MaxQueueWait: 500},
	}
	route := config.Route{Match: "*", Targets: []config.Target{
		{Provider: "ar-a", Model: "deepseek-v4-flash"},
		{Provider: "ar-b", Model: "deepseek-v4-flash"},
		{Provider: "ar-c", Model: "deepseek-v4-flash"},
	}}
	failover := defaultTestFailover()
	attempts := 3
	failover.MaxAttempts = &attempts
	srv := newFailoverTestServer(providers, route, first.Client(), failover)

	recorder := postInference(srv, "/v1/chat/completions",
		`{"model":"client-model","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)

	if thirdHits.Load() != 1 {
		t.Fatalf("第三候选命中 %d 次, 期望 1 次", thirdHits.Load())
	}
	body := recorder.Body.String()
	if strings.Contains(body, "conversion_error") {
		t.Fatalf("客户端仍收到 conversion_error: %s", body)
	}
	if !strings.Contains(body, "reasoning_content") || !strings.Contains(body, "先拆解问题。") {
		t.Fatalf("推理内容未映射: %s", body)
	}
	if !strings.Contains(body, "答案是 42") {
		t.Fatalf("正文丢失: %s", body)
	}

	logs := srv.metrics.Logs(metrics.LogFilter{Limit: 10})
	if len(logs) != 1 {
		t.Fatalf("请求日志 = %d 条, 期望 1 条", len(logs))
	}
	if entry := logs[0]; entry.Error != "" {
		t.Errorf("Error = %q, 期望为空", entry.Error)
	}
}

// TestResponsesClientCanEchoReasoningHistory 锁定 Codex 那条往返链路。
//
// 网关自己会向 Responses 客户端产出 reasoning item，透传场景下上游的 reasoning
// item 也会原样到达客户端。客户端按协议回传完整对话历史，所以入站必须接受
// reasoning item。此前会 400（实测 r00030：unsupported responses input item
// "reasoning"），等于任何带推理的多轮会话在第二轮必然中断。
func TestResponsesClientCanEchoReasoningHistory(t *testing.T) {
	var captured atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured.Store(string(body))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, anthropicOKBody)
	}))
	defer upstream.Close()

	providers := map[string]*config.Provider{
		"up": {Name: "up", BaseURL: upstream.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
	}
	route := config.Route{Match: "*", Targets: []config.Target{{Provider: "up", Model: "m"}}}
	srv := newFailoverTestServer(providers, route, upstream.Client(), defaultTestFailover())

	recorder := postInference(srv, "/v1/responses", `{"model":"client-model","max_output_tokens":64,"input":[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"1+1 等于几"}]},
		{"type":"reasoning","id":"rs_abc","summary":[{"type":"summary_text","text":"这是上一轮的思考"}]},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"2"}]},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"再加一"}]}
	]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status/body = %d/%s, 期望 200", recorder.Code, recorder.Body.String())
	}

	sent, _ := captured.Load().(string)
	if sent == "" {
		t.Fatal("上游未收到请求")
	}
	// 推理历史不转发给上游：signature 无法跨厂商验签，且本轮是否思考由
	// reasoning_effort 决定，与历史推理无关。
	if strings.Contains(sent, "这是上一轮的思考") {
		t.Errorf("推理历史被转发给了上游: %s", sent)
	}
	// 真正承载语义的部分必须完整保留。
	for _, want := range []string{"1+1 等于几", "再加一", "2"} {
		if !strings.Contains(sent, want) {
			t.Errorf("上游请求缺少 %q: %s", want, sent)
		}
	}
}

// TestRealCodexRequestReachesAnthropicUpstream 用抓包得到的真实 Codex CLI 请求体
// 跑完整链路：Responses 客户端 → Anthropic 上游。
//
// 固件 testdata/codex-responses-request.json 来自 codex exec 的实际请求，含 8 个
// function、1 个 namespace（内嵌 5 个子工具）、1 个 web_search。此前网关对
// namespace 与 web_search 都报错，Codex 每一轮都 400（实测 r00274：
// `unsupported responses tool type "namespace"`），完全不可用。
func TestRealCodexRequestReachesAnthropicUpstream(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("testdata", "codex-responses-request.json"))
	if err != nil {
		t.Fatalf("读取固件失败: %v", err)
	}

	var captured atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured.Store(string(body))
		w.Header().Set("Content-Type", "application/json")
		// 上游按展平名回一个工具调用，验证响应侧能还原
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant",`+
			`"model":"upstream","content":[{"type":"tool_use","id":"toolu_1",`+
			`"name":"multi_agent_v1__spawn_agent","input":{"prompt":"go"}}],`+
			`"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	defer upstream.Close()

	providers := map[string]*config.Provider{
		"up": {Name: "up", BaseURL: upstream.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
	}
	route := config.Route{Match: "*", Targets: []config.Target{{Provider: "up", Model: "claude-opus-4-8"}}}
	srv := newFailoverTestServer(providers, route, upstream.Client(), defaultTestFailover())

	// 固件里 stream=true，这里改成非流式以便直接断言 JSON 结构；
	// 流式路径由 converter 的 TestNamespaceRestoreWrapsStreamTransformer 覆盖。
	var body map[string]any
	if err := json.Unmarshal(fixture, &body); err != nil {
		t.Fatalf("解析固件失败: %v", err)
	}
	body["stream"] = false
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}

	recorder := postInference(srv, "/v1/responses", string(payload))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status/body = %d/%s, 期望 200", recorder.Code, recorder.Body.String())
	}

	sent, _ := captured.Load().(string)
	if sent == "" {
		t.Fatal("上游未收到请求")
	}
	// namespace 子工具已展平到顶层，且带上命名空间前缀
	for _, want := range []string{
		"multi_agent_v1__spawn_agent",
		"multi_agent_v1__close_agent",
		"exec_command", // 顶层 function 原样保留
	} {
		if !strings.Contains(sent, want) {
			t.Errorf("上游请求缺少工具 %q", want)
		}
	}
	// web_search 是 OpenAI 服务端内置工具，上游无法代为执行，必须丢弃
	if strings.Contains(sent, "web_search") {
		t.Errorf("web_search 未被丢弃: %s", sent[:min(len(sent), 400)])
	}
	// namespace 容器本身不该出现在上游请求里
	if strings.Contains(sent, `"namespace"`) {
		t.Errorf("namespace 容器未被展平")
	}

	// Codex 的首个 input item 是 role: developer。Anthropic 的 messages 只认
	// user / assistant，混进第三种角色时整个请求体被判非法（实测 GLM 兼容入口
	// 返回 400 "Request body format invalid"，正文不指向字段，很难反查）。
	var sentBody map[string]any
	if err := json.Unmarshal([]byte(sent), &sentBody); err != nil {
		t.Fatalf("解析上游请求失败: %v", err)
	}
	sentMessages, _ := sentBody["messages"].([]any)
	if len(sentMessages) == 0 {
		t.Fatal("上游请求没有 messages")
	}
	for i, value := range sentMessages {
		message, ok := value.(map[string]any)
		if !ok {
			t.Fatalf("messages[%d] 不是对象", i)
		}
		if role := message["role"]; role != "user" && role != "assistant" {
			t.Errorf("messages[%d].role = %v, Anthropic 只认 user / assistant", i, role)
		}
	}
	// developer item 的正文要落到顶层 system，而不是被丢掉
	system, _ := sentBody["system"].(string)
	if !strings.Contains(system, "developer instructions placeholder") {
		t.Errorf("developer 指令未合并进 system, system=%q", system)
	}
	// 顶层 instructions 在前、input 里的 developer 指令在后，与客户端原始顺序一致
	if instructions := "You are Codex"; strings.Index(system, instructions) > strings.Index(system, "developer instructions placeholder") {
		t.Errorf("system 拼接顺序颠倒: %q", system)
	}

	// 响应侧：上游的扁平名要还原成 Codex 认识的 {name, namespace}
	var response map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("解析响应失败: %v, body=%s", err, recorder.Body.String())
	}
	output, _ := response["output"].([]any)
	var call map[string]any
	for _, item := range output {
		if m, ok := item.(map[string]any); ok && m["type"] == "function_call" {
			call = m
			break
		}
	}
	if call == nil {
		t.Fatalf("响应里没有 function_call: %s", recorder.Body.String())
	}
	if call["name"] != "spawn_agent" {
		t.Errorf("name = %v, 期望还原成裸名 spawn_agent", call["name"])
	}
	if call["namespace"] != "multi_agent_v1" {
		t.Errorf("namespace = %v, 期望 multi_agent_v1", call["namespace"])
	}
}

// TestConversionErrorDoesNotTripBreaker 锁定「转换失败不算上游的错」。
//
// 用一个真正没有映射的块类型（server_tool_use）逼出 conversion_error：上游给的是
// 干净的 200 流，网关自己转不了。此时熔断失败计数必须保持 0——记成失败会让健康
// provider 被连着几个同类请求熔断掉，而熔断它并不能让转换变得可行。
func TestConversionErrorDoesNotTripBreaker(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for _, line := range []string{
			`data: {"type":"message_start","message":{"id":"msg_1","model":"upstream","role":"assistant","content":[],"usage":{"input_tokens":1,"output_tokens":0}}}`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search"}}`,
		} {
			_, _ = io.WriteString(w, line+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer upstream.Close()

	providers := map[string]*config.Provider{
		"only": {Name: "only", BaseURL: upstream.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
	}
	route := config.Route{Match: "*", Targets: []config.Target{{Provider: "only", Model: "m"}}}
	settings := breaker.Settings{Enabled: true, ConsecutiveFailures: 3, OpenMs: 1000, HalfOpenProbes: 1}
	srv := newBreakerTestServer(providers, route, upstream.Client(), defaultTestFailover(), settings)

	recorder := postInference(srv, "/v1/chat/completions",
		`{"model":"client-model","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if !strings.Contains(recorder.Body.String(), "conversion_error") {
		t.Fatalf("body = %q, 期望这次确实是转换失败", recorder.Body.String())
	}

	state := srv.breaker.Snapshot()["only"]
	if state.ConsecutiveFailures != 0 {
		t.Errorf("ConsecutiveFailures = %d, 期望 0：转换失败是网关自己的缺口，不该记到上游头上", state.ConsecutiveFailures)
	}
	if state.State != breaker.StateClosed {
		t.Errorf("State = %q, 期望保持 closed", state.State)
	}
}

// TestFailoverPassthroughSecondAttemptSeesCleanBody
// passthrough 分支每次尝试都要浅拷贝 body，否则第二次会读到被首次改写的 model。
func TestFailoverPassthroughSecondAttemptSeesCleanBody(t *testing.T) {
	captured := make(chan map[string]any, 2)
	record := func(r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
			captured <- body
		}
	}
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, openaiOKBody)
	}))
	defer second.Close()

	// 客户端 openai-chat + provider openai ⇒ 走 passthrough
	providers := map[string]*config.Provider{
		"bad":  {Name: "bad", BaseURL: first.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 500},
		"good": {Name: "good", BaseURL: second.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 500},
	}
	route := config.Route{Match: "*", Targets: []config.Target{
		{Provider: "bad", Model: "bad-model"},
		{Provider: "good", Model: "good-model"},
	}}
	srv := newFailoverTestServer(providers, route, first.Client(), defaultTestFailover())

	recorder := postInference(srv, "/v1/chat/completions", `{"model":"client-model","messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	close(captured)
	var models []string
	for body := range captured {
		model, _ := body["model"].(string)
		models = append(models, model)
	}
	if len(models) != 2 {
		t.Fatalf("上游收到 %d 个请求, 期望 2", len(models))
	}
	// 关键：第二次必须是 good-model，而不是被首次污染的 bad-model
	if models[0] != "bad-model" || models[1] != "good-model" {
		t.Fatalf("上游收到的 model 序列 = %v, 期望 [bad-model good-model]", models)
	}
}

// TestFailoverSkipsUnbuildableCandidate 候选构建失败（目标格式不支持该请求）应跳过而不是直接 400。
func TestFailoverSingleCandidateSetsAttemptHeaders(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, anthropicOKBody)
	}))
	defer upstream.Close()

	providers := map[string]*config.Provider{
		"only": {Name: "only", BaseURL: upstream.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
	}
	route := config.Route{Match: "*", Provider: "only", Model: "m"}
	srv := newFailoverTestServer(providers, route, upstream.Client(), defaultTestFailover())

	recorder := postInference(srv, "/v1/messages", `{"model":"client-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	if got := recorder.Header().Get("x-ai-gateway-provider"); got != "only" {
		t.Errorf("x-ai-gateway-provider = %q, 期望 only", got)
	}
	if got := recorder.Header().Get("x-ai-gateway-attempts"); got != "1" {
		t.Errorf("x-ai-gateway-attempts = %q, 期望 1", got)
	}
	logs := srv.metrics.Logs(metrics.LogFilter{Limit: 10})
	if len(logs) == 0 {
		t.Fatal("缺少请求日志")
	}
	// 单次成功不产生 trail，避免噪声
	if logs[0].AttemptTrail != "" {
		t.Errorf("AttemptTrail = %q, 单次成功期望为空", logs[0].AttemptTrail)
	}
}

// TestFailoverResponsesCustomToolCallToAnthropic 复现 r00293–r00298：Responses
// 客户端声明 type=custom 工具并携带 custom_tool_call 历史，候选 1（同格式）503 后
// 故障转移到 Anthropic 候选。请求侧 custom 工具需补齐合法 input_schema 并把历史
// 转成 tool_use/tool_result，响应侧需把上游 function_call 还原回 custom_tool_call。
func TestFailoverResponsesCustomToolCallToAnthropic(t *testing.T) {
	const patchText = "*** Begin Patch\n*** End Patch"

	// 与 Codex apply_patch 场景一致的最小请求体；stream 由子用例控制。
	buildRequest := func(stream bool) string {
		request := map[string]any{
			"model":             "client-model",
			"max_output_tokens": 256,
			"stream":            stream,
			"tools": []any{
				map[string]any{"type": "custom", "name": "apply_patch", "description": "Apply a patch to files"},
			},
			"input": []any{
				map[string]any{"type": "message", "role": "user", "content": []any{
					map[string]any{"type": "input_text", "text": "fix it"},
				}},
				map[string]any{"type": "custom_tool_call", "call_id": "call_1", "name": "apply_patch", "input": patchText},
				map[string]any{"type": "custom_tool_call_output", "call_id": "call_1", "output": "Success"},
			},
		}
		payload, err := json.Marshal(request)
		if err != nil {
			t.Fatalf("序列化请求失败: %v", err)
		}
		return string(payload)
	}

	// 断言 Anthropic 上游收到的请求体：custom 工具被包装成带 input 字符串属性的
	// schema，历史 custom_tool_call 转为 tool_use（input 包装为 {"input": ...}），
	// custom_tool_call_output 转为 tool_result。
	checkAnthropicRequest := func(t *testing.T, sent string) {
		t.Helper()
		var body map[string]any
		if err := json.Unmarshal([]byte(sent), &body); err != nil {
			t.Fatalf("解析上游请求失败: %v, body=%s", err, sent)
		}
		tools, _ := body["tools"].([]any)
		var applyPatchTool map[string]any
		for _, raw := range tools {
			tool, ok := raw.(map[string]any)
			if ok && tool["name"] == "apply_patch" {
				applyPatchTool = tool
				break
			}
		}
		if applyPatchTool == nil {
			t.Fatalf("上游请求缺少 apply_patch 工具: %s", sent)
		}
		schema, _ := applyPatchTool["input_schema"].(map[string]any)
		properties, _ := schema["properties"].(map[string]any)
		inputProp, _ := properties["input"].(map[string]any)
		if inputProp["type"] != "string" {
			t.Errorf("apply_patch input_schema.properties.input.type = %v, 期望 string; schema=%v", inputProp["type"], schema)
		}

		messages, _ := body["messages"].([]any)
		var sawToolUse, sawToolResult bool
		for _, raw := range messages {
			message, _ := raw.(map[string]any)
			blocks, _ := message["content"].([]any)
			for _, rawBlock := range blocks {
				block, _ := rawBlock.(map[string]any)
				switch block["type"] {
				case "tool_use":
					if block["name"] != "apply_patch" || block["id"] != "call_1" {
						continue
					}
					input, _ := block["input"].(map[string]any)
					if input["input"] != patchText {
						t.Errorf("tool_use.input = %#v, 期望 {\"input\": %q}", block["input"], patchText)
					}
					sawToolUse = true
				case "tool_result":
					if block["tool_use_id"] == "call_1" && block["content"] == "Success" {
						sawToolResult = true
					}
				}
			}
		}
		if !sawToolUse {
			t.Errorf("上游请求 messages 缺少 call_1 的 tool_use: %s", sent)
		}
		if !sawToolResult {
			t.Errorf("上游请求 messages 缺少 call_1 的 tool_result: %s", sent)
		}
	}

	t.Run("stream", func(t *testing.T) {
		var captured atomic.Value
		failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"message":"No available accounts","type":"api_error"}}`)
		}))
		defer failing.Close()
		anthropic := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			captured.Store(string(body))
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			for _, line := range []string{
				`data: {"type":"message_start","message":{"id":"msg_1","model":"upstream","role":"assistant","content":[],"usage":{"input_tokens":1,"output_tokens":0}}}`,
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"apply_patch","input":{}}}`,
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"input\":\"*** Begin Patch\\n"}}`,
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"*** End Patch\"}"}}`,
				`data: {"type":"content_block_stop","index":0}`,
				`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":1}}`,
				`data: {"type":"message_stop"}`,
			} {
				_, _ = io.WriteString(w, line+"\n\n")
				if flusher != nil {
					flusher.Flush()
				}
			}
		}))
		defer anthropic.Close()

		providers := map[string]*config.Provider{
			"resp":  {Name: "resp", BaseURL: failing.URL, Format: "openai-responses", MaxConcurrent: 1, MaxQueueWait: 500},
			"anthr": {Name: "anthr", BaseURL: anthropic.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
		}
		route := config.Route{Match: "*", Targets: []config.Target{
			{Provider: "resp", Model: "gpt-5"},
			{Provider: "anthr", Model: "claude-opus-4-8"},
		}}
		srv := newFailoverTestServer(providers, route, failing.Client(), defaultTestFailover())

		recorder := postInference(srv, "/v1/responses", buildRequest(true))
		if recorder.Code != http.StatusOK {
			t.Fatalf("status/body = %d/%s, 期望 200", recorder.Code, recorder.Body.String())
		}
		if got := recorder.Header().Get("x-ai-gateway-provider"); got != "anthr" {
			t.Errorf("x-ai-gateway-provider = %q, 期望 anthr", got)
		}
		sent, _ := captured.Load().(string)
		if sent == "" {
			t.Fatal("Anthropic 上游未收到请求")
		}
		checkAnthropicRequest(t, sent)

		// 解析 Responses SSE 事件并逐项校验 custom_tool_call 还原。
		events := map[string]map[string]any{}
		var addedItem, doneItem map[string]any
		var inputDone string
		for _, line := range strings.Split(recorder.Body.String(), "\n") {
			data, ok := strings.CutPrefix(strings.TrimSpace(line), "data: ")
			if !ok {
				continue
			}
			var event map[string]any
			if err := json.Unmarshal([]byte(data), &event); err != nil {
				continue
			}
			eventType, _ := event["type"].(string)
			events[eventType] = event
			switch eventType {
			case "response.output_item.added":
				item, _ := event["item"].(map[string]any)
				if item != nil && item["type"] == "custom_tool_call" {
					addedItem = item
				}
			case "response.output_item.done":
				item, _ := event["item"].(map[string]any)
				if item != nil && item["type"] == "custom_tool_call" {
					doneItem = item
				}
			case "response.custom_tool_call_input.done":
				inputDone, _ = event["input"].(string)
			}
		}
		if strings.Contains(recorder.Body.String(), "function_call_arguments") {
			t.Errorf("流中仍出现 function_call_arguments 事件: %s", recorder.Body.String())
		}
		if addedItem == nil {
			t.Fatalf("缺少 custom_tool_call 的 output_item.added: %s", recorder.Body.String())
		}
		if addedItem["name"] != "apply_patch" {
			t.Errorf("output_item.added item.name = %v, 期望 apply_patch", addedItem["name"])
		}
		if _, hasArgs := addedItem["arguments"]; hasArgs {
			t.Errorf("custom_tool_call item 仍带 arguments 字段: %#v", addedItem)
		}
		deltaEvent := events["response.custom_tool_call_input.delta"]
		deltaText, _ := deltaEvent["delta"].(string)
		if deltaEvent == nil || !strings.Contains(deltaText, "*** Begin Patch") {
			t.Errorf("缺少 custom_tool_call_input.delta 或内容错误: %#v", deltaEvent)
		}
		if inputDone != patchText {
			t.Errorf("custom_tool_call_input.done input = %q, 期望 %q", inputDone, patchText)
		}
		if doneItem == nil || doneItem["input"] != patchText {
			t.Errorf("output_item.done item = %#v, 期望 custom_tool_call input=%q", doneItem, patchText)
		}
		if events["response.completed"] == nil {
			t.Errorf("缺少 response.completed 事件: %s", recorder.Body.String())
		}
	})

	t.Run("non-stream", func(t *testing.T) {
		var captured atomic.Value
		failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"message":"No available accounts","type":"api_error"}}`)
		}))
		defer failing.Close()
		anthropic := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			captured.Store(string(body))
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant",`+
				`"model":"upstream","content":[{"type":"tool_use","id":"toolu_1",`+
				`"name":"apply_patch","input":{"input":"*** Begin Patch\n*** End Patch"}}],`+
				`"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":1}}`)
		}))
		defer anthropic.Close()

		providers := map[string]*config.Provider{
			"resp":  {Name: "resp", BaseURL: failing.URL, Format: "openai-responses", MaxConcurrent: 1, MaxQueueWait: 500},
			"anthr": {Name: "anthr", BaseURL: anthropic.URL, Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 500},
		}
		route := config.Route{Match: "*", Targets: []config.Target{
			{Provider: "resp", Model: "gpt-5"},
			{Provider: "anthr", Model: "claude-opus-4-8"},
		}}
		srv := newFailoverTestServer(providers, route, failing.Client(), defaultTestFailover())

		recorder := postInference(srv, "/v1/responses", buildRequest(false))
		if recorder.Code != http.StatusOK {
			t.Fatalf("status/body = %d/%s, 期望 200", recorder.Code, recorder.Body.String())
		}
		if got := recorder.Header().Get("x-ai-gateway-provider"); got != "anthr" {
			t.Errorf("x-ai-gateway-provider = %q, 期望 anthr", got)
		}
		sent, _ := captured.Load().(string)
		if sent == "" {
			t.Fatal("Anthropic 上游未收到请求")
		}
		checkAnthropicRequest(t, sent)

		var response map[string]any
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatalf("解析响应失败: %v, body=%s", err, recorder.Body.String())
		}
		output, _ := response["output"].([]any)
		var call map[string]any
		for _, raw := range output {
			item, _ := raw.(map[string]any)
			if item != nil && item["type"] == "custom_tool_call" {
				call = item
				break
			}
		}
		if call == nil {
			t.Fatalf("响应 output 缺少 custom_tool_call: %s", recorder.Body.String())
		}
		if call["name"] != "apply_patch" {
			t.Errorf("custom_tool_call name = %v, 期望 apply_patch", call["name"])
		}
		if call["input"] != patchText {
			t.Errorf("custom_tool_call input = %#v, 期望 %q", call["input"], patchText)
		}
		if _, hasArgs := call["arguments"]; hasArgs {
			t.Errorf("custom_tool_call 仍带 arguments 字段: %#v", call)
		}
	})
}

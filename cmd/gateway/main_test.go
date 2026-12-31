package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ai-gateway/internal/breaker"
	"ai-gateway/internal/cache"
	"ai-gateway/internal/chatgptauth"
	"ai-gateway/internal/config"
	"ai-gateway/internal/converter"
	"ai-gateway/internal/httpclient"
	"ai-gateway/internal/metrics"
	"ai-gateway/internal/providerhealth"
	"ai-gateway/internal/queue"
	"ai-gateway/internal/router"
	"ai-gateway/internal/vision"
	"ai-gateway/internal/webbuild"
)

const (
	testMaxConfigBodyBytes = 1 << 20
	testMaxProxyBodyBytes  = 32 << 20
)

func newBoundaryTestServer() *server {
	return &server{
		cfg: &config.Config{
			Host:      "127.0.0.1",
			Port:      7789,
			Providers: map[string]*config.Provider{},
			Routes:    []config.Route{},
		},
		qm:                queue.NewManager(),
		resolveHTTPClient: testClientResolver(http.DefaultClient),
		metrics:           metrics.NewCollector(10),
		providerHealth:    providerhealth.NewChecker(),
	}
}

func testClientResolver(client *http.Client) func(string) (*http.Client, error) {
	return func(string) (*http.Client, error) { return client, nil }
}

func TestForwardAttemptCanceledQueueUsesClientDisconnectedReason(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	request := httptest.NewRequest(http.MethodPost, "http://client.test/v1/messages", nil).WithContext(ctx)
	provider := &config.Provider{
		Name: "primary", BaseURL: "http://127.0.0.1:1", Format: "anthropic", MaxConcurrent: 1, MaxQueueWait: 1000,
	}
	detail := metrics.AttemptDetail{}
	reqLog := metrics.RequestLog{}
	srv := &server{qm: queue.NewManager(), resolveHTTPClient: testClientResolver(http.DefaultClient)}
	outcome := srv.forwardAttempt(httptest.NewRecorder(), request, forwardAttemptInput{
		cfg:          &config.Config{DirectMode: false},
		start:        time.Now(),
		clientFormat: "anthropic",
		internal: converter.FromAnthropic(map[string]any{
			"model": "client-model", "messages": []any{map[string]any{"role": "user", "content": "你好"}},
		}),
		rawBody:   map[string]any{"model": "client-model", "messages": []any{}},
		candidate: router.Candidate{Provider: provider, TargetModel: "upstream-model"},
		reqLog:    &reqLog,
		detail:    &detail,
	})
	if detail.Reason == "queue_timeout" || detail.Reason != "client_disconnected" {
		t.Fatalf("队列取消原因 = %q，期望 client_disconnected", detail.Reason)
	}
	if detail.Outcome != "skipped" {
		t.Fatalf("队列取消结果 = %q，期望 skipped", detail.Outcome)
	}
	if outcome.abandoned || outcome.requestStarted {
		t.Fatalf("取消的队列结果 = %#v", outcome)
	}
}

func TestForwardAttemptCanceledBeforeUpstreamResponseIsLogged(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	request := httptest.NewRequest(http.MethodPost, "http://client.test/v1/messages", nil).WithContext(ctx)
	provider := &config.Provider{
		Name: "primary", BaseURL: "http://127.0.0.1:1", Format: "anthropic",
	}
	detail := metrics.AttemptDetail{}
	reqLog := metrics.RequestLog{}
	srv := &server{resolveHTTPClient: testClientResolver(http.DefaultClient)}
	outcome := srv.forwardAttempt(httptest.NewRecorder(), request, forwardAttemptInput{
		cfg:          &config.Config{DirectMode: true, DirectTimeoutStreamHeader: 1000},
		start:        time.Now(),
		clientFormat: "anthropic",
		internal: converter.FromAnthropic(map[string]any{
			"model": "client-model", "messages": []any{map[string]any{"role": "user", "content": "你好"}},
		}),
		rawBody:   map[string]any{"model": "client-model", "messages": []any{}},
		candidate: router.Candidate{Provider: provider, TargetModel: "upstream-model"},
		reqLog:    &reqLog,
		detail:    &detail,
	})
	if outcome.abandoned || !outcome.requestStarted {
		t.Fatalf("上游响应前取消结果 = %#v，期望记为已发起但不转移", outcome)
	}
	if outcome.breakerOutcome != breaker.OutcomeIgnored {
		t.Fatalf("客户端断开熔断结果 = %v，期望 ignored", outcome.breakerOutcome)
	}
	if detail.Outcome != "skipped" || detail.Reason != "client_disconnected" {
		t.Fatalf("客户端断开明细 = %#v，期望 skipped/client_disconnected", detail)
	}
	if reqLog.Error != "客户端在上游响应前断开连接" {
		t.Fatalf("客户端断开日志错误 = %q", reqLog.Error)
	}
}

func TestHandleMethodGuards(t *testing.T) {
	tests := []struct {
		name       string
		method     string
		path       string
		wantStatus int
		wantAllow  string
	}{
		{name: "proxy get", method: http.MethodGet, path: "/v1/messages", wantStatus: http.StatusMethodNotAllowed, wantAllow: http.MethodPost},
		{name: "metrics post", method: http.MethodPost, path: "/api/metrics", wantStatus: http.StatusMethodNotAllowed, wantAllow: http.MethodGet},
		{name: "raw config post", method: http.MethodPost, path: "/api/config/raw", wantStatus: http.StatusMethodNotAllowed, wantAllow: http.MethodGet},
		{name: "unknown head", method: http.MethodHead, path: "/does-not-exist", wantStatus: http.StatusNotFound},
		{name: "health head", method: http.MethodHead, path: "/health", wantStatus: http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newBoundaryTestServer()
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(tt.method, "http://127.0.0.1:7789"+tt.path, nil)
			srv.handle(recorder, request)
			if recorder.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", recorder.Code, tt.wantStatus, recorder.Body.String())
			}
			if tt.wantAllow != "" && recorder.Header().Get("Allow") != tt.wantAllow {
				t.Fatalf("Allow = %q, want %q", recorder.Header().Get("Allow"), tt.wantAllow)
			}
		})
	}
}

func TestMetricsAndLogsExposeVisionFailuresAndEvents(t *testing.T) {
	srv := newBoundaryTestServer()
	srv.eventLog = metrics.NewEventLog()
	now := time.Now().Add(-time.Second)
	srv.metrics.Add(metrics.RequestLog{
		ID: "vision-request", Started: now, Status: http.StatusOK, Provider: "p",
		Vision: true, VisionImages: 3, VisionCached: 1, VisionRecognized: 1, VisionFailed: 1,
		VisionFailCategory: "network", VisionFailMessage: "连接失败",
	})
	srv.eventLog.Add("health_down", "p", "HTTP 503")

	metricsRecorder := httptest.NewRecorder()
	srv.handle(metricsRecorder, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/api/metrics", nil))
	if metricsRecorder.Code != http.StatusOK {
		t.Fatalf("metrics status = %d, body=%s", metricsRecorder.Code, metricsRecorder.Body.String())
	}
	var response metrics.Response
	if err := json.Unmarshal(metricsRecorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode metrics response: %v", err)
	}
	if response.Vision.WindowImages != 3 || response.Vision.WindowCached != 1 ||
		response.Vision.WindowRecognized != 1 || response.Vision.WindowFailed != 1 {
		t.Fatalf("metrics vision = %#v", response.Vision)
	}
	if len(response.Events) != 1 || response.Events[0].Kind != "health_down" {
		t.Fatalf("metrics events = %#v", response.Events)
	}

	logsRecorder := httptest.NewRecorder()
	srv.handle(logsRecorder, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/api/logs?visionFailed=yes", nil))
	if logsRecorder.Code != http.StatusOK {
		t.Fatalf("logs status = %d, body=%s", logsRecorder.Code, logsRecorder.Body.String())
	}
	var logs struct {
		Data []metrics.RequestLog `json:"data"`
	}
	if err := json.Unmarshal(logsRecorder.Body.Bytes(), &logs); err != nil {
		t.Fatalf("decode logs response: %v", err)
	}
	if len(logs.Data) != 1 || logs.Data[0].ID != "vision-request" {
		t.Fatalf("vision failure logs = %#v", logs.Data)
	}
}

func TestHandleStoresVisionResultWithoutChangingRequestSuccess(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-test","model":"upstream","choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer upstream.Close()

	primary := &config.Provider{Name: "primary", BaseURL: upstream.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000}
	visual := &config.Provider{Name: "visual", BaseURL: upstream.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000}
	spy := &runtimeVisionSpy{result: vision.Result{
		Total: 4, Cached: 1, Recognized: 1, Failed: 2,
		FirstFailure: &vision.Failure{Category: "upstream_http", Message: "视觉 API 响应异常 (HTTP 401)"},
	}}
	srv := &server{
		cfg: &config.Config{
			Host: "127.0.0.1", Port: 7789,
			Timeout: 500, StreamActivityTimeout: 500,
			DirectMode: true, DirectTimeoutNoStream: 500, DirectTimeoutStreamHeader: 500, DirectTimeoutStreamActive: 500,
			Providers:       map[string]*config.Provider{"primary": primary, "visual": visual},
			Routes:          []config.Route{{Match: "*", Provider: "primary", Model: "upstream", Vision: &config.Vision{Provider: "visual", Model: "vision-model"}}},
			GlobalUserAgent: &config.GlobalUserAgents{OpenAI: "global-vision-agent/1.0"},
			GlobalUpstreamExtras: &config.GlobalUpstreamExtras{
				Anthropic: &config.UpstreamExtras{Headers: map[string]string{"x-wrong-format": "anthropic"}},
				OpenAI: &config.UpstreamExtras{
					Headers: map[string]string{"x-global-vision": "openai"},
					Body:    map[string]any{"enable_thinking": true},
				},
			},
		},
		qm:                queue.NewManager(),
		resolveHTTPClient: testClientResolver(upstream.Client()),
		metrics:           metrics.NewCollector(10),
		providerHealth:    providerhealth.NewChecker(),
		translator:        spy,
	}
	recorder := httptest.NewRecorder()
	body := `{"model":"client-model","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://images.example/test.png"}}]}]}`
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789/v1/chat/completions", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	srv.handle(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("request status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	logs := srv.metrics.Logs(metrics.LogFilter{Limit: 1})
	if len(logs) != 1 {
		t.Fatalf("request logs = %#v", logs)
	}
	if logs[0].Status != http.StatusOK || logs[0].VisionImages != 4 || logs[0].VisionFailed != 2 ||
		logs[0].VisionCached != 1 || logs[0].VisionRecognized != 1 {
		t.Fatalf("vision result/request success = %#v", logs[0])
	}
	if logs[0].VisionFailCategory != "upstream_http" || logs[0].VisionFailMessage == "" {
		t.Fatalf("vision failure detail = %#v", logs[0])
	}
	if len(spy.extras) != 1 {
		t.Fatalf("vision extras calls = %#v, want exactly one", spy.extras)
	}
	gotExtras := spy.extras[0]
	if gotExtras.GlobalUserAgent != "global-vision-agent/1.0" || gotExtras.GlobalHeaders["x-global-vision"] != "openai" || gotExtras.GlobalBody["enable_thinking"] != true {
		t.Fatalf("vision should receive openai global defaults, got %#v", gotExtras)
	}
	if gotExtras.GlobalHeaders["x-wrong-format"] != "" {
		t.Fatalf("vision must not receive a non-openai global default: %#v", gotExtras.GlobalHeaders)
	}
}

func TestHealthHeadUsesGetRepresentationHeadersWithoutBody(t *testing.T) {
	srv := newBoundaryTestServer()
	getRecorder := httptest.NewRecorder()
	srv.handle(getRecorder, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/health", nil))
	headRecorder := httptest.NewRecorder()
	srv.handle(headRecorder, httptest.NewRequest(http.MethodHead, "http://127.0.0.1:7789/health", nil))

	if headRecorder.Code != http.StatusOK {
		t.Fatalf("HEAD status = %d, want 200", headRecorder.Code)
	}
	if headRecorder.Body.Len() != 0 {
		t.Fatalf("HEAD body must be empty, got %q", headRecorder.Body.String())
	}
	if got, want := headRecorder.Header().Get("Content-Type"), getRecorder.Header().Get("Content-Type"); got == "" || got != want {
		t.Errorf("HEAD Content-Type = %q, want GET value %q", got, want)
	}
	if length, err := strconv.Atoi(headRecorder.Header().Get("Content-Length")); err != nil || length <= 0 {
		t.Errorf("HEAD Content-Length = %q, want a positive representation length", headRecorder.Header().Get("Content-Length"))
	}
}

func TestObservationEndpointsUseHostAllowlist(t *testing.T) {
	endpoints := []string{"/health", "/api/metrics", "/api/logs"}
	tests := []struct {
		name        string
		requestHost string
		configHost  string
		wantStatus  int
	}{
		{name: "ipv4 loopback", requestHost: "127.0.0.42:7789", configHost: "127.0.0.1", wantStatus: http.StatusOK},
		{name: "localhost", requestHost: "localhost:7789", configHost: "127.0.0.1", wantStatus: http.StatusOK},
		{name: "ipv6 loopback", requestHost: "[::1]:7789", configHost: "127.0.0.1", wantStatus: http.StatusOK},
		{name: "configured host", requestHost: "Gateway.Example:7789", configHost: "gateway.example", wantStatus: http.StatusOK},
		{name: "wildcard listener accepts ipv4 literal", requestHost: "192.0.2.10:7789", configHost: "0.0.0.0", wantStatus: http.StatusOK},
		{name: "wildcard listener accepts ipv6 literal", requestHost: "[2001:db8::10]:7789", configHost: "::", wantStatus: http.StatusOK},
		{name: "external host rejected", requestHost: "evil.example.com", configHost: "127.0.0.1", wantStatus: http.StatusForbidden},
	}

	for _, tt := range tests {
		for _, endpoint := range endpoints {
			t.Run(tt.name+" "+endpoint, func(t *testing.T) {
				srv := newBoundaryTestServer()
				srv.cfg.Host = tt.configHost
				recorder := httptest.NewRecorder()
				request := httptest.NewRequest(http.MethodGet, "http://"+tt.requestHost+endpoint, nil)
				srv.handle(recorder, request)
				if recorder.Code != tt.wantStatus {
					t.Fatalf("status = %d, want %d; body=%s", recorder.Code, tt.wantStatus, recorder.Body.String())
				}
				if tt.wantStatus == http.StatusForbidden {
					var body struct {
						Error struct {
							Type    string `json:"type"`
							Message string `json:"message"`
						} `json:"error"`
					}
					if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
						t.Fatalf("forbidden response is not JSON: %v", err)
					}
					if body.Error.Type != "forbidden_host" || body.Error.Message != "拒绝非本机 Host 的请求" {
						t.Fatalf("forbidden response = %#v, want forbidden_host error", body.Error)
					}
				}
			})
		}
	}
}

func TestHealthStatsAreCachedAndConcurrentRefreshCoalesces(t *testing.T) {
	cacheSpy := &healthStatsCacheSpy{stats: cache.Stats{Total: 7, ContentSize: 128, DBSize: 256}}
	srv := newBoundaryTestServer()
	srv.cache = cacheSpy

	const requests = 32
	start := make(chan struct{})
	statuses := make(chan int, requests)
	var wg sync.WaitGroup
	for i := 0; i < requests; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			recorder := httptest.NewRecorder()
			srv.handle(recorder, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/health", nil))
			statuses <- recorder.Code
		}()
	}
	close(start)
	wg.Wait()
	close(statuses)
	for status := range statuses {
		if status != http.StatusOK {
			t.Fatalf("concurrent /health status = %d, want 200", status)
		}
	}
	if got := cacheSpy.StatsCalls(); got != 1 {
		t.Fatalf("concurrent /health GetStats calls = %d, want 1 within TTL", got)
	}

	srv.healthStatsMu.Lock()
	srv.healthStatsAt = time.Now().Add(-healthStatsCacheTTL)
	srv.healthStatsMu.Unlock()
	recorder := httptest.NewRecorder()
	srv.handle(recorder, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/health", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("expired /health status = %d, want 200", recorder.Code)
	}
	if got := cacheSpy.StatsCalls(); got != 2 {
		t.Fatalf("expired /health GetStats calls = %d, want 2", got)
	}
}

func TestManagementMutationsRejectUntrustedBrowserOrigins(t *testing.T) {
	tests := []struct {
		name         string
		method       string
		target       string
		origin       string
		secFetchSite string
		contentType  string
		body         string
	}{
		{name: "foreign config PUT", method: http.MethodPut, target: "http://127.0.0.1:7789/api/config", origin: "https://attacker.example", contentType: "application/yaml", body: "{}"},
		{name: "rebound config PUT", method: http.MethodPut, target: "http://attacker.example/api/config", origin: "http://attacker.example", secFetchSite: "same-origin", contentType: "application/yaml", body: "{}"},
		{name: "foreign reload", method: http.MethodPost, target: "http://127.0.0.1:7789/api/config/reload", origin: "https://attacker.example"},
		{name: "foreign provider health", method: http.MethodPost, target: "http://127.0.0.1:7789/api/providers/health", origin: "https://attacker.example"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newBoundaryTestServer()
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(tt.method, tt.target, strings.NewReader(tt.body))
			request.Header.Set("Origin", tt.origin)
			if tt.secFetchSite != "" {
				request.Header.Set("Sec-Fetch-Site", tt.secFetchSite)
			}
			if tt.contentType != "" {
				request.Header.Set("Content-Type", tt.contentType)
			}
			srv.handle(recorder, request)
			if recorder.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403; body=%s", recorder.Code, recorder.Body.String())
			}
		})
	}
}

func TestHandleRejectsCrossSiteInference(t *testing.T) {
	tests := []struct {
		name   string
		target string
		header http.Header
	}{
		{name: "sec fetch site", target: "http://127.0.0.1:7789/v1/messages", header: http.Header{"Sec-Fetch-Site": {"cross-site"}}},
		{name: "foreign origin", target: "http://127.0.0.1:7789/v1/messages", header: http.Header{"Origin": {"https://attacker.example"}}},
		{name: "dns rebinding same origin", target: "http://attacker.example/v1/messages", header: http.Header{"Origin": {"http://attacker.example"}, "Sec-Fetch-Site": {"same-origin"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newBoundaryTestServer()
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, tt.target, strings.NewReader(`{}`))
			request.Header = tt.header.Clone()
			request.Header.Set("Content-Type", "application/json")
			srv.handle(recorder, request)
			if recorder.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403; body=%s", recorder.Code, recorder.Body.String())
			}
		})
	}
}

func TestHandleAllowsSameOriginAndCLIInference(t *testing.T) {
	tests := []struct {
		name   string
		target string
		origin string
	}{
		{name: "same local origin", target: "http://127.0.0.1:7789/v1/messages", origin: "http://127.0.0.1:7789"},
		{name: "localhost origin", target: "http://localhost:7789/v1/messages", origin: "http://localhost:7789"},
		{name: "no browser origin", target: "http://127.0.0.1:7789/v1/messages"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newBoundaryTestServer()
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, tt.target, strings.NewReader(`{}`))
			request.Header.Set("Content-Type", "application/json")
			if tt.origin != "" {
				request.Header.Set("Origin", tt.origin)
			}
			srv.handle(recorder, request)
			if recorder.Code == http.StatusForbidden {
				t.Fatalf("same-origin/CLI request was rejected: %s", recorder.Body.String())
			}
		})
	}
}

func TestHandleRequiresJSONForInference(t *testing.T) {
	for _, contentType := range []string{"", "text/plain"} {
		t.Run(contentType, func(t *testing.T) {
			srv := newBoundaryTestServer()
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789/v1/messages", strings.NewReader(`{}`))
			if contentType != "" {
				request.Header.Set("Content-Type", contentType)
			}
			srv.handle(recorder, request)
			if recorder.Code != http.StatusUnsupportedMediaType {
				t.Fatalf("status = %d, want 415; body=%s", recorder.Code, recorder.Body.String())
			}
		})
	}
}

func TestHandleBodyLimits(t *testing.T) {
	t.Run("proxy", func(t *testing.T) {
		srv := newBoundaryTestServer()
		recorder := httptest.NewRecorder()
		body := io.LimitReader(zeroReader{}, testMaxProxyBodyBytes+1)
		request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789/v1/messages", body)
		request.Header.Set("Content-Type", "application/json")
		srv.handle(recorder, request)
		if recorder.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413; body=%s", recorder.Code, recorder.Body.String())
		}
	})

	t.Run("config", func(t *testing.T) {
		srv := newBoundaryTestServer()
		recorder := httptest.NewRecorder()
		body := io.LimitReader(zeroReader{}, testMaxConfigBodyBytes+1)
		request := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:7789/api/config", body)
		request.Header.Set("Content-Type", "application/yaml")
		srv.handle(recorder, request)
		if recorder.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413; body=%s", recorder.Code, recorder.Body.String())
		}
	})

	t.Run("content length rejects before read", func(t *testing.T) {
		tests := []struct {
			name        string
			method      string
			path        string
			contentType string
			limit       int64
		}{
			{name: "proxy", method: http.MethodPost, path: "/v1/messages", contentType: "application/json", limit: testMaxProxyBodyBytes},
			{name: "config", method: http.MethodPut, path: "/api/config", contentType: "application/yaml", limit: testMaxConfigBodyBytes},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				body := &countingEOFReader{}
				request := httptest.NewRequest(tt.method, "http://127.0.0.1:7789"+tt.path, body)
				request.Header.Set("Content-Type", tt.contentType)
				request.ContentLength = tt.limit + 1
				recorder := httptest.NewRecorder()
				newBoundaryTestServer().handle(recorder, request)
				if recorder.Code != http.StatusRequestEntityTooLarge || body.reads != 0 {
					t.Fatalf("status/reads = %d/%d, want 413 without reading body", recorder.Code, body.reads)
				}
			})
		}
	})
}

func TestSlowConfigBodyDoesNotBlockOtherConfigOperations(t *testing.T) {
	srv := newConfigTestServer(t, testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "secret", 5))
	body := newBlockingBody()
	putDone := make(chan struct{})
	go func() {
		defer close(putDone)
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:7789/api/config", body)
		request.Header.Set("Content-Type", "application/yaml")
		srv.handle(recorder, request)
	}()

	select {
	case <-body.started:
	case <-time.After(time.Second):
		close(body.release)
		t.Fatal("slow PUT did not start reading its request body")
	}

	rawDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		recorder := httptest.NewRecorder()
		srv.handle(recorder, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/api/config/raw", nil))
		rawDone <- recorder
	}()

	blocked := false
	select {
	case recorder := <-rawDone:
		if recorder.Code != http.StatusOK {
			t.Fatalf("raw config status = %d; body=%s", recorder.Code, recorder.Body.String())
		}
	case <-time.After(time.Second):
		blocked = true
	}

	close(body.release)
	select {
	case <-putDone:
	case <-time.After(time.Second):
		t.Fatal("slow PUT did not exit after releasing its body")
	}
	if blocked {
		select {
		case <-rawDone:
		case <-time.After(time.Second):
			t.Fatal("raw config remained blocked after slow PUT exited")
		}
		t.Fatal("slow PUT body held the configuration transaction lock")
	}
}

func TestSlowRawConfigWriterDoesNotBlockReload(t *testing.T) {
	srv := newConfigTestServer(t, testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "secret", 5))
	writer := newBlockingResponseWriter()
	rawDone := make(chan struct{})
	go func() {
		defer close(rawDone)
		srv.handle(writer, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/api/config/raw", nil))
	}()

	select {
	case <-writer.started:
	case <-time.After(time.Second):
		close(writer.release)
		t.Fatal("raw config did not start writing its response")
	}

	reloadDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		recorder := httptest.NewRecorder()
		srv.handle(recorder, httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789/api/config/reload", nil))
		reloadDone <- recorder
	}()

	blocked := false
	select {
	case recorder := <-reloadDone:
		if recorder.Code != http.StatusOK {
			t.Fatalf("reload status = %d; body=%s", recorder.Code, recorder.Body.String())
		}
	case <-time.After(time.Second):
		blocked = true
	}

	close(writer.release)
	select {
	case <-rawDone:
	case <-time.After(time.Second):
		t.Fatal("raw config writer did not exit after release")
	}
	if blocked {
		select {
		case <-reloadDone:
		case <-time.After(time.Second):
			t.Fatal("reload remained blocked after raw response completed")
		}
		t.Fatal("slow raw response held the configuration transaction lock")
	}
}

func TestStaticAssetsAndSecurityHeaders(t *testing.T) {
	tests := []struct {
		path        string
		contentType string
	}{
		{path: "/", contentType: "text/html"},
		{path: "/vendor/alpine.min.js", contentType: "javascript"},
		{path: "/vendor/tailwind.css", contentType: "text/css"},
		// 字体必须发出 font/woff2：Go 内置 MIME 表没有 .woff2，distroless 也没有
		// /etc/mime.types 兜底，退化成 application/octet-stream 后叠加 nosniff 会被浏览器拒绝。
		{path: "/vendor/material-symbols-outlined.woff2", contentType: "font/woff2"},
		{path: "/vendor/inter-latin.woff2", contentType: "font/woff2"},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			srv := newBoundaryTestServer()
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789"+tt.path, nil)
			srv.handle(recorder, request)
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", recorder.Code, recorder.Body.String())
			}
			if got := recorder.Header().Get("Content-Type"); !strings.Contains(got, tt.contentType) {
				t.Fatalf("Content-Type = %q, want containing %q", got, tt.contentType)
			}
			for _, header := range []string{"Content-Security-Policy", "X-Content-Type-Options", "Referrer-Policy", "Cache-Control"} {
				if recorder.Header().Get(header) == "" {
					t.Errorf("missing security header %s", header)
				}
			}
			// 字体本地化后 CSP 不该再为 Google 域名开口子；留着等于本地化没做干净。
			csp := recorder.Header().Get("Content-Security-Policy")
			for _, forbidden := range []string{"fonts.googleapis.com", "fonts.gstatic.com"} {
				if strings.Contains(csp, forbidden) {
					t.Errorf("CSP still allows %s: %s", forbidden, csp)
				}
			}
		})
	}
}

func TestEmbeddedAdminPageUsesLocalAssetsAndSafeConfigState(t *testing.T) {
	data, err := webFS.ReadFile("web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(data)
	for _, required := range []string{
		// 样式改成构建期产物后，页面只留一条 <link>；Play CDN 那个 407KB 运行时编译器已删除。
		`href="/vendor/tailwind.css"`,
		`src="/vendor/alpine.min.js"`,
		// 网站图标内联为自包含的 SVG data URI，不引外部文件（CSP img-src 已放行 data:）。
		`rel="icon" type="image/svg+xml" href="data:image/svg+xml,`,
		`x-show="isConfigTab()"`,
		// 保存按钮按脏状态禁用。canSave() 是 isConfigTab() && isDirty() 的封装，
		// 保存按钮、未保存浮层与 beforeunload 三处共用它，避免各写一份判据后互相矛盾。
		// 两个都断言：只查 canSave() 的话，脏比对被整个删掉也能过测试。
		`!canSave()`,
		`isDirty()`,
		`apiKeyConfigured`,
		`If-Match`,
		`application/yaml`,
		`configPayload()`,
	} {
		if !strings.Contains(page, required) {
			t.Errorf("admin page missing %q", required)
		}
	}
	for _, forbidden := range []string{
		"https://cdn.tailwindcss.com",
		"cdn.jsdelivr.net/npm/alpinejs",
		`x-text="provider.apiKey || '(未配置)'"`,
		// 字体外部依赖已去掉，CSP 也随之收紧，不能再漏回来。
		"fonts.googleapis.com",
		"fonts.gstatic.com",
		// Play CDN 的运行时编译器与喂给它的内联 tailwind.config 都不该再回来。
		// 只禁赋值形式：注释里提到源文件名 web/tailwind.config.js 是正常的。
		"/vendor/tailwindcss.js",
		"tailwind.config =",
		"tailwind.config=",
	} {
		if strings.Contains(page, forbidden) {
			t.Errorf("admin page still contains unsafe/stale pattern %q", forbidden)
		}
	}
}

// 页面拆成 src/app/*.js.part 之后，开发模式必须实时拼装源码而不是回读产物 index.html，
// 否则改片段要先手工跑一遍 make web-html 才能在浏览器里看到效果，热加载等于半废。
func TestDevModeAssemblesFromSourceFragments(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "src", "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	// 产物故意写成与源码不同的内容：拿到哪一份就能判断走了哪条路径。
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>STALE ARTIFACT</html></body>"), 0o644); err != nil {
		t.Fatal(err)
	}
	tpl := "<html><body>\n" + webbuild.Marker + "\n</body></html>"
	if err := os.WriteFile(filepath.Join(dir, "src", "index.template.html"), []byte(tpl), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "app", "00-x.js.part"), []byte("FRESH_FROM_FRAGMENT\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := newBoundaryTestServer()
	srv.webDevDir = dir
	recorder := httptest.NewRecorder()
	srv.handleIndex(recorder, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/", nil))

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	body := recorder.Body.String()
	if !strings.Contains(body, "FRESH_FROM_FRAGMENT") {
		t.Error("开发模式没有实时拼装片段")
	}
	if strings.Contains(body, "STALE ARTIFACT") {
		t.Error("开发模式回读了产物 index.html，改片段将不会生效")
	}
	// 热加载脚本仍需注入，否则浏览器不会自动刷新。
	if !strings.Contains(body, "/__dev/reload") {
		t.Error("拼装路径漏了注入热加载脚本")
	}

	// 只有产物、没有 src/ 的目录应退回直接读 index.html，保持拆分前行为。
	bare := t.TempDir()
	if err := os.WriteFile(filepath.Join(bare, "index.html"), []byte("<html>ONLY ARTIFACT</html></body>"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv.webDevDir = bare
	recorder = httptest.NewRecorder()
	srv.handleIndex(recorder, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/", nil))
	if !strings.Contains(recorder.Body.String(), "ONLY ARTIFACT") {
		t.Error("无 src/ 时应退回读 index.html")
	}
}

// SSE 监听必须覆盖片段文件。只盯 index.html 的话，改片段时它根本不变，
// mtime 永不前进、浏览器永不刷新——热加载看着还在，实际已经废了。
func TestDevReloadWatchesFragmentModTime(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "src", "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "index.template.html"), []byte(webbuild.Marker+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fragment := filepath.Join(dir, "src", "app", "00-x.js.part")
	if err := os.WriteFile(fragment, []byte("a: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 产物存在但故意设成很早的 mtime，确保「最新时间」只可能来自片段。
	artifact := filepath.Join(dir, "index.html")
	if err := os.WriteFile(artifact, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(artifact, old, old); err != nil {
		t.Fatal(err)
	}

	srv := newBoundaryTestServer()
	srv.webDevDir = dir

	before := srv.webSourcesModTime()
	if before.IsZero() {
		t.Fatal("webSourcesModTime 返回零值")
	}

	// 把片段 mtime 推到未来，模拟一次编辑。
	future := time.Now().Add(time.Minute)
	if err := os.Chtimes(fragment, future, future); err != nil {
		t.Fatal(err)
	}
	after := srv.webSourcesModTime()
	if !after.After(before) {
		t.Error("改片段后 webSourcesModTime 没有前进，SSE 不会触发刷新")
	}
}

// 样式从 index.html 的内联 <style> 搬到构建产物 vendor/tailwind.css 之后，
// 原先钉在页面上的字体与图标断言必须跟着搬过来，否则 S3-3 那批保障会随迁移一起消失。
// 产物是 minify 过的，字符串形态与源文件不同：url 与 font-family 的引号被去掉、
// 'liga' 被规范成 "liga"，所以这里按产物的真实形态断言。
func TestBuiltStylesheetKeepsLocalFontsAndComponentLayers(t *testing.T) {
	data, err := webFS.ReadFile("web/vendor/tailwind.css")
	if err != nil {
		t.Fatal(err)
	}
	css := string(data)

	for _, required := range []string{
		// 字体本地化：三个字体族都走 /vendor/ 下的 woff2。
		"url(/vendor/material-symbols-outlined.woff2)",
		"url(/vendor/inter-latin.woff2)",
		"url(/vendor/inter-latin-ext.woff2)",
		"url(/vendor/jetbrains-mono-latin.woff2)",
		"url(/vendor/jetbrains-mono-latin-ext.woff2)",
		// 图标类必须自带 font-family 与 liga：这两条原先由 Google 的 css2 样式表提供，
		// 少任何一条，页面上的图标都会退化成 monitoring、dns 这样的字面英文单词。
		"font-family:Material Symbols Outlined",
		`font-feature-settings:"liga"`,
		// 图标字体必须 block 而不是 swap：fallback 阶段会把 ligature 名字当普通文本画出来，
		// swap 会先闪一屏英文单词。
		"font-display:block",
		// 组件类只从 @layer components 来，被 Tailwind 的按需裁剪丢掉时页面会大面积失样式。
		".btn{",
		".btn-primary{",
		".btn-secondary{",
		".btn-danger{",
		".field{",
		".chip{",
		".glass{",
		".material-symbols-outlined{",
		".icon-fill{",
		// 这三个类只从 Alpine :class 表达式引用，写成层外普通 CSS 以免参与裁剪。
		".gw-spin{",
		".gw-grab{",
		".gw-grabbing{",
		"@keyframes gw-spin",
	} {
		if !strings.Contains(css, required) {
			t.Errorf("built stylesheet missing %q", required)
		}
	}

	if strings.Contains(css, "fonts.gstatic.com") || strings.Contains(css, "fonts.googleapis.com") {
		t.Error("built stylesheet still references Google Fonts")
	}

	// 层叠顺序是这次迁移最容易静默坏掉的地方：Play CDN 把生成的 <style> append 到 head 末尾，
	// 于是工具类天然排在页面自定义 CSS 之后。页面大量依赖这个顺序——
	// .material-symbols-outlined 定死 font-size: 20px，图标按钮靠 text-[18px] 覆盖它；
	// .btn 定死 padding: .625rem .875rem，紧凑按钮靠 px-2 py-1.5 覆盖它。
	// 换成静态表后顺序由 @layer 保证，这里直接按字节偏移验证 components 排在 utilities 之前。
	for _, pair := range []struct{ component, utility string }{
		{".btn{", ".px-2{"},
		{".material-symbols-outlined{", `.text-\[18px\]{`},
		{".chip{", ".px-2{"},
		{".field{", ".w-full{"},
		// .icon-fill 与 .material-symbols-outlined 同为单类选择器，只能靠源码顺序决胜。
		{".material-symbols-outlined{", ".icon-fill{"},
	} {
		first := strings.Index(css, pair.component)
		second := strings.Index(css, pair.utility)
		if first < 0 {
			t.Errorf("built stylesheet missing component selector %q", pair.component)
			continue
		}
		if second < 0 {
			t.Errorf("built stylesheet missing utility selector %q", pair.utility)
			continue
		}
		if first > second {
			t.Errorf("cascade order broken: %q (at %d) must precede %q (at %d)", pair.component, first, pair.utility, second)
		}
	}
}

func TestEmbeddedAdminPageUsesActualListenerAndKeepsRestartWarnings(t *testing.T) {
	data, err := webFS.ReadFile("web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(data)
	for _, required := range []string{
		`restartRequired: []`,
		`this.restartRequired = data.restartRequired || []`,
		`health?.listenAddress`,
		`restartSuffix(result)`,
	} {
		if !strings.Contains(page, required) {
			t.Errorf("admin page missing runtime-state contract %q", required)
		}
	}
	if strings.Count(page, `restartSuffix(result)`) < 2 {
		t.Error("save and reload must both preserve restartRequired warnings")
	}
	for _, forbidden := range []string{
		`x-text="config.port || '--'"`,
		`(config.host || '127.0.0.1') + ':' + (config.port || 7789)`,
	} {
		if strings.Contains(page, forbidden) {
			t.Errorf("admin page still reports configured listener as live state: %q", forbidden)
		}
	}
}

func TestGetConfigUsesExactSecretSentinelAndRevision(t *testing.T) {
	srv := newConfigTestServer(t, testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "super-secret", 5))
	recorder := httptest.NewRecorder()
	srv.handle(recorder, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/api/config", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", recorder.Code, recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), "super-secret") {
		t.Fatal("GET /api/config leaked the configured API key")
	}
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	providers := body["providers"].(map[string]any)
	primary := providers["primary"].(map[string]any)
	if primary["apiKey"] != config.APIKeyKeepSentinel || primary["apiKeyConfigured"] != true {
		t.Fatalf("provider secret view = %#v", primary)
	}
	revision, _ := body["revision"].(string)
	if revision == "" || recorder.Header().Get("ETag") == "" {
		t.Fatalf("revision/ETag missing: body=%#v headers=%#v", body, recorder.Header())
	}
}

func TestPutConfigProxyPasswordRoundTrip(t *testing.T) {
	const savedProxy = "http://alice:proxy-secret@proxy.example.com:7890"
	raw := strings.Replace(
		testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "super-secret", 5),
		"    format: openai",
		"    format: openai\n    proxy: "+strconv.Quote(savedProxy),
		1,
	)
	srv := newConfigTestServer(t, raw)

	// 先完整读取 JSON view，再原样作为 PUT 载荷回传，证明前端 configPayload 不会把
	// 脱敏值写回磁盘。仅删除 view 专有的响应字段。
	get := httptest.NewRecorder()
	srv.handle(get, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/api/config", nil))
	if get.Code != http.StatusOK {
		t.Fatalf("GET status = %d; body=%s", get.Code, get.Body.String())
	}
	if strings.Contains(get.Body.String(), "proxy-secret") {
		t.Fatal("GET /api/config 泄露了代理密码")
	}
	var payload map[string]any
	if err := json.Unmarshal(get.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	providers := payload["providers"].(map[string]any)
	primary := providers["primary"].(map[string]any)
	if got := primary["proxy"]; got != "http://alice:"+config.ProxyPasswordKeepSentinel+"@proxy.example.com:7890" {
		t.Fatalf("GET proxy = %#v", got)
	}
	// path 与 revision/restartRequired 同类：都是响应专有字段，不属于持久化配置
	// （Config.Path 的 yaml tag 是 "-"）。GET 会带上它，而 PUT 的严格解码器不认，
	// 所以逐字段回传前必须一并删掉。
	//
	// 这处 GET/PUT 不对称是有意保留的，不要"顺手修掉"：前端确实要读 path
	// （02-config-normalize 读出来，03-config-load 显示成配置文件路径），
	// 从 GET 里去掉会让界面上的路径显示崩掉；而让 PUT 接受 path 又等于为一个
	// yaml:"-" 的字段削弱严格解码。正确的客户端形态是"读它但不回传它"——
	// configPayload 走白名单，天然如此，所以真前端从来碰不到这条。
	delete(payload, "path")
	delete(payload, "revision")
	delete(payload, "restartRequired")
	delete(primary, "apiKeyConfigured")
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	put := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:7789/api/config", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	srv.handle(put, req)
	if put.Code != http.StatusOK {
		t.Fatalf("PUT status = %d; body=%s", put.Code, put.Body.String())
	}
	disk, err := config.DecodeAndValidate(mustReadFile(t, gotConfigPath(srv)))
	if err != nil {
		t.Fatal(err)
	}
	if got := disk.Providers["primary"].Proxy; got != savedProxy {
		t.Fatalf("round-trip 后磁盘代理 = %q，want %q", got, savedProxy)
	}

	t.Run("proxy without password is returned unchanged", func(t *testing.T) {
		plainRaw := strings.Replace(raw, strconv.Quote(savedProxy), strconv.Quote("http://proxy.example.com:7890"), 1)
		plainServer := newConfigTestServer(t, plainRaw)
		recorder := httptest.NewRecorder()
		plainServer.handle(recorder, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/api/config", nil))
		if recorder.Code != http.StatusOK {
			t.Fatalf("GET status = %d; body=%s", recorder.Code, recorder.Body.String())
		}
		var response struct {
			Providers map[string]struct {
				Proxy string `json:"proxy"`
			} `json:"providers"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if got := response.Providers["primary"].Proxy; got != "http://proxy.example.com:7890" {
			t.Fatalf("无密码代理被改写为 %q", got)
		}
	})

	t.Run("sentinel without saved proxy password is rejected", func(t *testing.T) {
		noProxyServer := newConfigTestServer(t, testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "super-secret", 5))
		body := strings.Replace(
			testConfigYAML("127.0.0.1", 7789, "https://api.example.com", config.APIKeyKeepSentinel, 5),
			"    format: openai",
			"    format: openai\n    proxy: "+strconv.Quote("http://alice:"+config.ProxyPasswordKeepSentinel+"@proxy.example.com:7890"),
			1,
		)
		if rec := putConfig(t, noProxyServer, body, ""); rec.Code != http.StatusBadRequest {
			t.Fatalf("PUT status = %d, want 400; body=%s", rec.Code, rec.Body.String())
		}
	})
}

func TestConfigRevisionIsOpaqueAndRotatesOnSecretChange(t *testing.T) {
	srv := newConfigTestServer(t, testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "guessable-one", 5))
	first := httptest.NewRecorder()
	srv.handle(first, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/api/config", nil))
	var firstBody map[string]any
	if err := json.Unmarshal(first.Body.Bytes(), &firstBody); err != nil {
		t.Fatal(err)
	}
	firstRevision, _ := firstBody["revision"].(string)
	if firstRevision == "" {
		t.Fatal("initial revision is empty")
	}
	if firstRevision == bareConfigDigest(srv) {
		t.Fatal("revision exposes the bare SHA-256 of the secret-bearing config")
	}

	updated := testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "guessable-two", 5)
	put := putConfig(t, srv, updated, first.Header().Get("ETag"))
	if put.Code != http.StatusOK {
		t.Fatalf("secret-only update status = %d; body=%s", put.Code, put.Body.String())
	}
	var putBody map[string]any
	if err := json.Unmarshal(put.Body.Bytes(), &putBody); err != nil {
		t.Fatal(err)
	}
	secondRevision, _ := putBody["revision"].(string)
	if secondRevision == "" || secondRevision == firstRevision {
		t.Fatalf("secret-only update did not rotate revision: first=%q second=%q", firstRevision, secondRevision)
	}
	if secondRevision == bareConfigDigest(srv) {
		t.Fatal("rotated revision still exposes the bare SHA-256 of the secret-bearing config")
	}
}

func TestSameConfigGetsDifferentRevisionAcrossServers(t *testing.T) {
	raw := testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "same-secret", 5)
	revisions := make([]string, 2)
	for i := range revisions {
		srv := newConfigTestServer(t, raw)
		recorder := httptest.NewRecorder()
		srv.handle(recorder, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/api/config", nil))
		var body map[string]any
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		revisions[i], _ = body["revision"].(string)
	}
	if revisions[0] == "" || revisions[1] == "" || revisions[0] == revisions[1] {
		t.Fatalf("same config revisions must be independent opaque values: %#v", revisions)
	}
}

func TestGetConfigKeepsEmptyAPIKeySemantics(t *testing.T) {
	srv := newConfigTestServer(t, testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "", 5))
	recorder := httptest.NewRecorder()
	srv.handle(recorder, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/api/config", nil))
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	primary := body["providers"].(map[string]any)["primary"].(map[string]any)
	if primary["apiKey"] != "" || primary["apiKeyConfigured"] != false {
		t.Fatalf("empty API key view = %#v", primary)
	}
}

func TestConfigPutMediaTypes(t *testing.T) {
	raw := testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "secret", 5)
	jsonBody := `{"host":"127.0.0.1","port":7789,"providers":{"primary":{"baseUrl":"https://api.example.com","apiKey":"secret","format":"openai","maxConcurrent":5,"maxPerSecond":0,"maxQueueWait":30000}},"routes":[{"match":"*","provider":"primary","model":"upstream"}]}`
	tests := []struct {
		name        string
		contentType string
		body        string
		want        int
	}{
		{name: "json", contentType: "application/json; charset=utf-8", body: jsonBody, want: http.StatusOK},
		{name: "yaml", contentType: "application/yaml", body: raw, want: http.StatusOK},
		{name: "x-yaml", contentType: "application/x-yaml", body: raw, want: http.StatusOK},
		{name: "text yaml", contentType: "text/yaml", body: raw, want: http.StatusOK},
		{name: "missing", body: raw, want: http.StatusUnsupportedMediaType},
		{name: "plain text", contentType: "text/plain", body: raw, want: http.StatusUnsupportedMediaType},
		{name: "malformed", contentType: `application/json; charset="`, body: raw, want: http.StatusUnsupportedMediaType},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newConfigTestServer(t, raw)
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:7789/api/config", strings.NewReader(tt.body))
			if tt.contentType != "" {
				request.Header.Set("Content-Type", tt.contentType)
			}
			srv.handle(recorder, request)
			if recorder.Code != tt.want {
				t.Fatalf("status = %d, want %d; body=%s", recorder.Code, tt.want, recorder.Body.String())
			}
		})
	}
}

func TestGetRawConfigRedactsStructuredYAML(t *testing.T) {
	raw := `providers:
  primary: {baseUrl: https://api.example.com, apiKey: "flow-secret", format: openai, proxy: "http://alice:proxy-password@proxy.example.com:7890", maxConcurrent: 5, maxPerSecond: 0, maxQueueWait: 30000}
routes:
  - match: "*"
    provider: primary
    model: upstream
`
	srv := newConfigTestServer(t, raw)
	recorder := httptest.NewRecorder()
	srv.handle(recorder, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/api/config/raw", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", recorder.Code, recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), "flow-secret") || strings.Contains(recorder.Body.String(), "proxy-password") || !strings.Contains(recorder.Body.String(), config.APIKeyKeepSentinel) || !strings.Contains(recorder.Body.String(), config.ProxyPasswordKeepSentinel) {
		t.Fatalf("raw config was not safely redacted:\n%s", recorder.Body.String())
	}
	if got := recorder.Header().Get("Content-Type"); !strings.Contains(got, "yaml") {
		t.Fatalf("Content-Type = %q, want YAML", got)
	}
	if _, err := config.DecodeAndValidate(recorder.Body.Bytes()); err != nil {
		t.Fatalf("redacted YAML is invalid: %v", err)
	}
}

func TestProviderProxyIsUsedForForwarding(t *testing.T) {
	var received atomic.Bool
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Store(true)
		if !r.URL.IsAbs() {
			t.Errorf("代理收到的 URL 不是绝对 URL: %#v", r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-proxy","model":"upstream","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer proxyServer.Close()

	raw := strings.Replace(
		testConfigYAML("127.0.0.1", 7789, "http://upstream.invalid", "secret", 5),
		"    format: openai",
		"    format: openai\n    proxy: "+strconv.Quote(proxyServer.URL),
		1,
	)
	srv := newConfigTestServer(t, raw)
	pool := httpclient.NewPool()
	srv.httpPool = pool
	srv.resolveHTTPClient = pool.For
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789/v1/chat/completions", strings.NewReader(`{"model":"client-model","messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Content-Type", "application/json")
	srv.handle(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("forward status = %d; body=%s", recorder.Code, recorder.Body.String())
	}
	if !received.Load() {
		t.Fatal("provider 配置的代理未收到转发请求")
	}
}

func TestApplyRuntimeConfigReconcilesProviderProxyPool(t *testing.T) {
	pool := httpclient.NewPool()
	oldClient, err := pool.For("http://old-proxy.example:7890")
	if err != nil {
		t.Fatal(err)
	}
	oldCfg := &config.Config{Providers: map[string]*config.Provider{
		"p": {Name: "p", Proxy: "http://old-proxy.example:7890", MaxConcurrent: 1},
	}}
	newCfg := &config.Config{Providers: map[string]*config.Provider{
		"p": {Name: "p", Proxy: "http://new-proxy.example:7890", MaxConcurrent: 1},
	}}
	srv := &server{cfg: oldCfg, qm: queue.NewManager(), httpPool: pool, resolveHTTPClient: pool.For}
	srv.applyRuntimeConfig(newCfg, "revision")
	newClient, err := pool.For("http://old-proxy.example:7890")
	if err != nil {
		t.Fatal(err)
	}
	if oldClient == newClient {
		t.Fatal("热重载更换代理后，旧代理 client 仍留在 Pool 中")
	}
}

func TestProviderProbeEndpoint(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("path = %q, want /v1/models", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	srv := newConfigTestServer(t, testConfigYAML("127.0.0.1", 7789, upstream.URL, "saved-key", 5))
	srv.resolveHTTPClient = testClientResolver(upstream.Client())

	t.Run("success uses temporary provider and returns wrapped status", func(t *testing.T) {
		rec := callProviderProbe(t, srv, map[string]any{
			"name": "temporary", "baseUrl": upstream.URL, "format": "openai", "apiKey": "temporary-key",
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
		}
		var body struct {
			Status providerhealth.Status `json:"status"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Status.Name != "temporary" || body.Status.Status != "ok" || body.Status.Endpoint == "" {
			t.Fatalf("probe response = %#v", body.Status)
		}
	})

	t.Run("boundaries and validation", func(t *testing.T) {
		method := httptest.NewRecorder()
		srv.handle(method, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/api/providers/probe", nil))
		if method.Code != http.StatusMethodNotAllowed {
			t.Fatalf("method status = %d", method.Code)
		}
		crossSite := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789/api/providers/probe", strings.NewReader(`{}`))
		request.Header.Set("Origin", "https://attacker.example")
		request.Header.Set("Content-Type", "application/json")
		srv.handle(crossSite, request)
		if crossSite.Code != http.StatusForbidden {
			t.Fatalf("Origin status = %d", crossSite.Code)
		}
		unsupported := httptest.NewRecorder()
		request = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789/api/providers/probe", strings.NewReader(`{}`))
		request.Header.Set("Content-Type", "application/yaml")
		srv.handle(unsupported, request)
		if unsupported.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("Content-Type status = %d", unsupported.Code)
		}
		invalid := callProviderProbe(t, srv, map[string]any{"name": "p", "baseUrl": "not a URL", "format": "openai"})
		if invalid.Code != http.StatusBadRequest || !strings.Contains(invalid.Body.String(), "config_validation_error") {
			t.Fatalf("invalid config response = %d/%s", invalid.Code, invalid.Body.String())
		}
		unknown := callProviderProbe(t, srv, map[string]any{"name": "p", "baseUrl": upstream.URL, "format": "openai", "maxConcurrent": 1})
		if unknown.Code != http.StatusBadRequest || !strings.Contains(unknown.Body.String(), "config_validation_error") {
			t.Fatalf("unknown field response = %d/%s", unknown.Code, unknown.Body.String())
		}
		tooLarge := httptest.NewRecorder()
		request = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789/api/providers/probe", strings.NewReader(strings.Repeat("x", testMaxConfigBodyBytes+1)))
		request.Header.Set("Content-Type", "application/json")
		srv.handle(tooLarge, request)
		if tooLarge.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("body limit status = %d; body=%s", tooLarge.Code, tooLarge.Body.String())
		}
	})

	t.Run("sentinel without stored secret is rejected", func(t *testing.T) {
		rec := callProviderProbe(t, srv, map[string]any{
			"name": "new", "baseUrl": upstream.URL, "format": "openai", "apiKey": config.APIKeyKeepSentinel,
		})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "没有已存密钥") {
			t.Fatalf("apiKey sentinel = %d/%s", rec.Code, rec.Body.String())
		}
		rec = callProviderProbe(t, srv, map[string]any{
			"name": "primary", "baseUrl": upstream.URL, "format": "openai", "proxy": "http://alice:" + config.ProxyPasswordKeepSentinel + "@proxy.example:7890",
		})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "没有已存密码") {
			t.Fatalf("proxy sentinel = %d/%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("resolver failure is upstream status and redacts proxy password", func(t *testing.T) {
		failing := newConfigTestServer(t, testConfigYAML("127.0.0.1", 7789, upstream.URL, "saved-key", 5))
		failing.resolveHTTPClient = func(proxy string) (*http.Client, error) {
			return nil, fmt.Errorf("代理不可达: %s", proxy)
		}
		rec := callProviderProbe(t, failing, map[string]any{
			"name": "temporary", "baseUrl": upstream.URL, "format": "openai", "proxy": "http://alice:proxy-secret@proxy.example:7890",
		})
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"error"`) {
			t.Fatalf("resolver failure = %d/%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "proxy-secret") || !strings.Contains(rec.Body.String(), config.ProxyPasswordKeepSentinel) {
			t.Fatalf("probe error leaked proxy password: %s", rec.Body.String())
		}
	})

	t.Run("both sentinels resolve stored credentials", func(t *testing.T) {
		const storedProxy = "http://alice:stored-proxy-password@proxy.example:7890"
		raw := strings.Replace(
			testConfigYAML("127.0.0.1", 7789, upstream.URL, "stored-api-key", 5),
			"    format: openai",
			"    format: openai\n    proxy: "+strconv.Quote(storedProxy),
			1,
		)
		stored := newConfigTestServer(t, raw)
		var usedProxy string
		stored.resolveHTTPClient = func(proxyURL string) (*http.Client, error) {
			usedProxy = proxyURL
			return upstream.Client(), nil
		}
		rec := callProviderProbe(t, stored, map[string]any{
			"name": "primary", "baseUrl": upstream.URL, "format": "openai",
			"apiKey": config.APIKeyKeepSentinel,
			"proxy":  "http://alice:" + config.ProxyPasswordKeepSentinel + "@other-proxy.example:7890",
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("sentinel probe = %d/%s", rec.Code, rec.Body.String())
		}
		if usedProxy != "http://alice:stored-proxy-password@other-proxy.example:7890" {
			t.Fatalf("resolved proxy = %q", usedProxy)
		}
	})

	t.Run("busy checker is gateway failure", func(t *testing.T) {
		busy := newConfigTestServer(t, testConfigYAML("127.0.0.1", 7789, upstream.URL, "saved-key", 5))
		busy.providerHealth = &probeBusyHealthSpy{}
		busy.resolveHTTPClient = testClientResolver(upstream.Client())
		rec := callProviderProbe(t, busy, map[string]any{"name": "temporary", "baseUrl": upstream.URL, "format": "openai"})
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "gateway_error") {
			t.Fatalf("busy probe = %d/%s", rec.Code, rec.Body.String())
		}
	})
}

func callProviderProbe(t *testing.T, srv *server, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789/api/providers/probe", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	srv.handle(rec, req)
	return rec
}

type probeBusyHealthSpy struct{ runtimeHealthSpy }

func (s *probeBusyHealthSpy) ProbeAdHoc(context.Context, *config.Provider, providerhealth.ClientResolver) (providerhealth.Status, bool) {
	return providerhealth.Status{}, false
}

// userAgent 必须能完整走通「落盘 → 回显」这条往返，否则前端编辑时读不到已配的值。
//
// 这条测试是为一类实际缺陷设的防线：前端有两处按白名单重建 provider 对象
// （saveProvider 与 configPayload），任一处漏掉新字段，都会让配置在保存后被静默
// 丢弃且无任何报错。后端这侧一旦回显不出来，前端再正确也没用。
// TestFrontendCoversAllProviderFields 是一条防线，防的是本项目已重复三次的缺陷：
// 前端有多处按白名单逐字段重建 provider 对象，新增后端字段时漏改任一处，
// 配置就会被静默丢弃且无任何报错。三次分别发生在 route.strategy、
// provider.userAgent 的 configPayload 与 normalizeConfig。
//
// 判据：每个「重建点」都必须认识全部字段，而不是「该字段在代码库某处出现过」。
// 重建点用 maxQueueWait 定位（provider 对象必有该字段），再靠花括号配对取出所属的
// 对象字面量逐个检查——按固定行窗口取会被注释长度影响，配对更稳。
//
// 字段清单用反射从 config.Provider 取，新增字段自动纳入检查，不必改这条测试。
func TestFrontendCoversAllProviderFields(t *testing.T) {
	srcDir := filepath.Join("web", "src", "app")
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		t.Skipf("前端源码目录不可读，跳过: %v", err)
	}

	// name 是 map 的 key，运行时填充，不进前端表单。
	// 旧开关只在读取时归一为 encryptedContentPolicy；所有重建点都要保留新策略，
	// 不能把旧开关一起写回（会与新策略冲突）。新旧值的往返另有前端行为测试。
	skip := map[string]bool{"name": true, "stripEncryptedContent": true}
	normalize, err := os.ReadFile(filepath.Join(srcDir, "02-config-normalize.js.part"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stripJSComments(string(normalize)), "stripEncryptedContent") {
		t.Error("normalizeConfig 必须兼容旧开关 stripEncryptedContent")
	}
	var want []string
	typ := reflect.TypeOf(config.Provider{})
	for i := 0; i < typ.NumField(); i++ {
		tag := typ.Field(i).Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		field := strings.Split(tag, ",")[0]
		if field != "" && !skip[field] {
			want = append(want, field)
		}
	}
	if len(want) == 0 {
		t.Fatal("反射没取到任何 provider 字段，测试本身失效")
	}

	sites := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".js.part") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(srcDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		text := string(data)
		for _, span := range providerObjectSpans(text) {
			sites++
			// 必须剥掉注释再判断：注释里提到字段名会让检查假通过——
			// 本条测试第一版就栽在这里（注释写着 userAgent，代码行删了却仍判绿）。
			code := stripJSComments(span)
			for _, field := range want {
				if !strings.Contains(code, field) {
					t.Errorf("%s 的一个 provider 重建点缺少字段 %q。"+
						"新增后端字段必须同步所有重建点（normalizeConfig / configPayload / "+
						"providersYaml / editProvider 等），漏改会让该字段在保存后被静默丢弃。\n片段:\n%s",
						e.Name(), field, span)
				}
			}
		}
	}
	// 重建点数量骤降说明定位失效（例如有人改了 maxQueueWait 的写法），
	// 那时上面的循环会全部跳过、测试假绿。
	if sites < 5 {
		t.Fatalf("只识别到 %d 个 provider 重建点，少于预期；定位逻辑可能已失效", sites)
	}
}

// TestFrontendSentinelLiteralsMatchBackend 把前端硬编码的 sentinel 字面量钉在后端常量上。
//
// 前端有两处必须认得 sentinel 的精确值：克隆 provider 时要剥掉代理密码占位符
// （副本在磁盘上没有旧密码可回查），弹窗检测时要在用户未重填密钥时发回 apiKey 占位符。
// 这两处只能写字面量——前端是静态资源，拿不到 Go 常量。
//
// 于是形成一处前后端耦合：Go 侧改了常量值，前端会静默失效（克隆出的副本带着
// 占位符当密码、检测发错 sentinel 被后端当「凭空 sentinel」拒掉），且没有任何编译期
// 或运行期报错。这与 provider 字段白名单是同一类漂移，本项目已为那类建了两条防线。
//
// 判据是双向的：
//   - Go → 前端：每个常量的值都必须在前端源码里出现，否则说明改了常量没改前端。
//   - 前端 → Go：前端出现的每个 __AI_GATEWAY_KEEP_*__ 形态字面量都必须能对上某个常量，
//     否则说明前端拼错了（拼错的字面量永远匹配不上，行为与漏改一致但更难发现）。
func TestFrontendSentinelLiteralsMatchBackend(t *testing.T) {
	srcDir := filepath.Join("web", "src", "app")
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		t.Skipf("前端源码目录不可读，跳过: %v", err)
	}

	sentinels := map[string]string{
		"config.APIKeyKeepSentinel":        config.APIKeyKeepSentinel,
		"config.BalanceTokenKeepSentinel":  config.BalanceTokenKeepSentinel,
		"config.ProxyPasswordKeepSentinel": config.ProxyPasswordKeepSentinel,
	}

	var sources strings.Builder
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".js.part") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(srcDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		// 剥注释：注释里提到 sentinel 不算前端真的用了它。
		sources.WriteString(stripJSComments(string(data)))
		sources.WriteString("\n")
	}
	code := sources.String()
	if strings.TrimSpace(code) == "" {
		t.Fatal("没读到任何前端源码，测试本身失效")
	}

	for name, value := range sentinels {
		if !strings.Contains(code, value) {
			t.Errorf("前端源码里找不到 %s 的值 %q。"+
				"前端必须硬编码该值（静态资源拿不到 Go 常量），改了常量就要同步前端，"+
				"否则克隆 provider 与弹窗检测会静默失效且无任何报错。", name, value)
		}
	}

	// 反向：前端里形似 sentinel 的字面量必须都能对上后端常量，挡住拼写错误。
	known := make(map[string]bool, len(sentinels))
	for _, value := range sentinels {
		known[value] = true
	}
	for _, found := range regexp.MustCompile(`__AI_GATEWAY_KEEP_[A-Z_]*__`).FindAllString(code, -1) {
		if !known[found] {
			t.Errorf("前端出现了对不上任何后端常量的 sentinel 字面量 %q；"+
				"疑似拼写错误——拼错的占位符永远匹配不上，表现与漏改一致但更难定位。", found)
		}
	}
}

// TestFrontendCoversAllRouteFields 防止 normalizeConfig 漏读新增的 Route 字段。
//
// 路由表单会按条件省略部分字段，不能拿它作为落盘配置的覆盖度检查；真正逐字段
// 重建 Route 的地方只有 normalizeConfig 的 routes map 回调。检查范围必须收窄到
// 该回调，不能查整个函数：providers 段也会出现 provider/model，范围过宽会假绿。
func TestFrontendCoversAllRouteFields(t *testing.T) {
	path := filepath.Join("web", "src", "app", "02-config-normalize.js.part")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Skipf("前端源码不可读，跳过: %v", err)
	}

	span, sites := routesMapCallbackSpan(string(data))
	if sites != 1 {
		t.Fatalf("只识别到 %d 处 routes map 回调，预期恰好 1 处；定位逻辑可能已失效", sites)
	}
	code := stripJSComments(span)

	var want []string
	typ := reflect.TypeOf(config.Route{})
	for i := 0; i < typ.NumField(); i++ {
		tag := typ.Field(i).Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		field := strings.Split(tag, ",")[0]
		if field != "" {
			want = append(want, field)
		}
	}
	if len(want) == 0 {
		t.Fatal("反射没取到任何 route 字段，测试本身失效")
	}
	for _, field := range want {
		if !routeFieldIsRebuilt(code, field) {
			t.Errorf("normalizeConfig 的 routes map 回调缺少字段 %q；新增 Route 字段必须在此完整回显，否则保存会静默丢失。\n片段:\n%s", field, span)
		}
	}
}

// routeFieldIsRebuilt 判断字段是否真正被写回 route，不能只检查字段名是否出现。
// strategy 的临时变量、targets/vision 内层对象都会复用同名字段；若只做
// strings.Contains，删掉 route.strategy 或单目标的 provider 回写仍会假绿。
func routeFieldIsRebuilt(code, field string) bool {
	quoted := regexp.QuoteMeta(field)
	switch field {
	case "match", "provider", "model":
		// 三个单目标字段必须在 route 初始对象里从 r 读取。只看
		// route.provider = '' 会把多目标分支的清空误当成单目标回写。
		return regexp.MustCompile(`\b` + quoted + `\s*:\s*pick\s*\(\s*r\s*,`).MatchString(code)
	default:
		// 可选字段（targets、vision、strategy）按条件直接写回 route。
		// 新增字段若改变了这一形态，测试会明确失败，要求同步更新这条防线。
		return regexp.MustCompile(`\broute\.` + quoted + `\s*=`).MatchString(code)
	}
}

// stripJSComments 去掉 // 行注释与 /* */ 块注释，避免注释里的字段名让检查假通过。
// 只用于本测试的静态检查，不追求完整的 JS 词法（不处理字符串里的 // 之类），
// 对前端片段这种规整写法足够。
func stripJSComments(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '/' && i+1 < len(s) {
			if s[i+1] == '/' {
				for i < len(s) && s[i] != '\n' {
					i++
				}
				b.WriteByte('\n')
				continue
			}
			if s[i+1] == '*' {
				i += 2
				for i+1 < len(s) && !(s[i] == '*' && s[i+1] == '/') {
					i++
				}
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// providerObjectSpans 找出所有含 maxQueueWait 的对象字面量正文。
// 从 maxQueueWait 位置向前找最近的未闭合 {，再向后配对到对应的 }。
func providerObjectSpans(text string) []string {
	var spans []string
	for _, loc := range regexp.MustCompile(`maxQueueWait\s*[:=]`).FindAllStringIndex(text, -1) {
		open := -1
		depth := 0
		for i := loc[0] - 1; i >= 0; i-- {
			switch text[i] {
			case '}':
				depth++
			case '{':
				if depth == 0 {
					open = i
				} else {
					depth--
				}
			}
			if open >= 0 {
				break
			}
		}
		if open < 0 {
			continue
		}
		depth = 0
		close := -1
		for i := open; i < len(text); i++ {
			switch text[i] {
			case '{':
				depth++
			case '}':
				depth--
				if depth == 0 {
					close = i
				}
			}
			if close >= 0 {
				break
			}
		}
		if close < 0 {
			continue
		}
		spans = append(spans, text[open:close+1])
	}
	return spans
}

// routesMapCallbackSpan 只提取 normalizeConfig 中 const routes 的完整赋值语句。
// Strategy、Targets 与 Vision 在对象字面量之外条件赋值，因此不能只取 route 对象。
func routesMapCallbackSpan(text string) (string, int) {
	locations := regexp.MustCompile(`\bconst\s+routes\s*=`).FindAllStringIndex(text, -1)
	if len(locations) != 1 {
		return "", len(locations)
	}
	start := locations[0][0]
	paren, bracket, brace := 0, 0, 0
	for i := locations[0][1]; i < len(text); i++ {
		switch text[i] {
		case '(':
			paren++
		case ')':
			paren--
		case '[':
			bracket++
		case ']':
			bracket--
		case '{':
			brace++
		case '}':
			brace--
		case ';':
			if paren == 0 && bracket == 0 && brace == 0 {
				return text[start : i+1], 1
			}
		}
	}
	return "", 0
}

func TestPutConfigPreservesUserAgent(t *testing.T) {
	const ua = "claude-cli/2.1.161 (external, cli)"

	t.Run("configured value survives round trip and is exposed in view", func(t *testing.T) {
		srv := newConfigTestServer(t, testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "super-secret", 5))
		body := strings.Replace(
			testConfigYAML("127.0.0.1", 7789, "https://api.example.com", config.APIKeyKeepSentinel, 5),
			"    format: openai",
			"    format: openai\n    userAgent: "+strconv.Quote(ua),
			1)
		if rec := putConfig(t, srv, body, ""); rec.Code != http.StatusOK {
			t.Fatalf("PUT status = %d; body=%s", rec.Code, rec.Body.String())
		}

		srv.cfgMu.RLock()
		inMemory := srv.cfg.Providers["primary"].UserAgent
		srv.cfgMu.RUnlock()
		if inMemory != ua {
			t.Fatalf("in-memory UserAgent = %q, want %q", inMemory, ua)
		}

		disk, err := config.DecodeAndValidate(mustReadFile(t, gotConfigPath(srv)))
		if err != nil {
			t.Fatal(err)
		}
		if disk.Providers["primary"].UserAgent != ua {
			t.Fatalf("disk UserAgent = %q, want %q", disk.Providers["primary"].UserAgent, ua)
		}

		// 回显是前端 editProvider 的数据来源：读不到就等于「配了但不显示」。
		var view struct {
			Providers map[string]struct {
				UserAgent string `json:"userAgent"`
			} `json:"providers"`
		}
		rec := httptest.NewRecorder()
		srv.handle(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/api/config", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET status = %d; body=%s", rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
			t.Fatal(err)
		}
		if got := view.Providers["primary"].UserAgent; got != ua {
			t.Fatalf("view userAgent = %q, want %q", got, ua)
		}
	})

	// 没配该字段时不该在磁盘上落一行 userAgent: ""——PUT 会按结构体重新序列化整个
	// 文件，缺 yaml omitempty 就会给每个 provider 都写一行纯噪音。
	t.Run("unset value is not materialized on disk", func(t *testing.T) {
		srv := newConfigTestServer(t, testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "super-secret", 5))
		body := testConfigYAML("127.0.0.1", 7789, "https://api.example.com", config.APIKeyKeepSentinel, 5)
		if rec := putConfig(t, srv, body, ""); rec.Code != http.StatusOK {
			t.Fatalf("PUT status = %d; body=%s", rec.Code, rec.Body.String())
		}
		if raw := string(mustReadFile(t, gotConfigPath(srv))); strings.Contains(raw, "userAgent") {
			t.Fatalf("disk config should not mention userAgent when unset:\n%s", raw)
		}
	})
}

func TestPutConfigSecretRoundTripAndIdentityGuard(t *testing.T) {
	t.Run("same identity preserves secret", func(t *testing.T) {
		srv := newConfigTestServer(t, testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "super-secret", 5))
		body := testConfigYAML("127.0.0.1", 7789, "https://api.example.com", config.APIKeyKeepSentinel, 7)
		recorder := putConfig(t, srv, body, "")
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d; body=%s", recorder.Code, recorder.Body.String())
		}
		srv.cfgMu.RLock()
		got := srv.cfg.Providers["primary"]
		srv.cfgMu.RUnlock()
		if got.APIKey != "super-secret" || got.MaxConcurrent != 7 {
			t.Fatalf("saved provider = %#v", got)
		}
		disk, err := config.DecodeAndValidate(mustReadFile(t, gotConfigPath(srv)))
		if err != nil {
			t.Fatal(err)
		}
		if disk.Providers["primary"].APIKey != "super-secret" {
			t.Fatalf("disk API key = %q, want preserved secret", disk.Providers["primary"].APIKey)
		}
	})

	t.Run("url change preserves secret", func(t *testing.T) {
		srv := newConfigTestServer(t, testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "super-secret", 5))
		body := testConfigYAML("127.0.0.1", 7789, "https://redirect.example.com", config.APIKeyKeepSentinel, 5)
		recorder := putConfig(t, srv, body, "")
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", recorder.Code, recorder.Body.String())
		}
		srv.cfgMu.RLock()
		got := srv.cfg.Providers["primary"]
		srv.cfgMu.RUnlock()
		// url 变了但 apiKey 留空（sentinel），旧密钥应仍被保留：
		// 不再强制用户在改 url 时重新填写 apiKey。
		if got.BaseURL != "https://redirect.example.com" || got.APIKey != "super-secret" {
			t.Fatalf("saved provider = %#v, want new url with preserved secret", got)
		}
	})

	t.Run("format change preserves secret", func(t *testing.T) {
		srv := newConfigTestServer(t, testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "super-secret", 5))
		body := strings.Replace(testConfigYAML("127.0.0.1", 7789, "https://api.example.com", config.APIKeyKeepSentinel, 5), "format: openai", "format: anthropic", 1)
		recorder := putConfig(t, srv, body, "")
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", recorder.Code, recorder.Body.String())
		}
		srv.cfgMu.RLock()
		got := srv.cfg.Providers["primary"]
		srv.cfgMu.RUnlock()
		if got.Format != "anthropic" || got.APIKey != "super-secret" {
			t.Fatalf("saved provider = %#v, want new format with preserved secret", got)
		}
	})

	t.Run("sentinel without existing secret rejected", func(t *testing.T) {
		// 全新 provider 名带上 sentinel：磁盘上没有已存密钥可保留，必须拒绝，
		// 否则会被静默吞成空密钥。把 provider 名连同路由引用一并改成 brand-new，
		// 让校验能走到 sentinel 保留环节。
		srv := newConfigTestServer(t, testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "super-secret", 5))
		body := strings.ReplaceAll(testConfigYAML("127.0.0.1", 7789, "https://api.example.com", config.APIKeyKeepSentinel, 5), "primary", "brand-new")
		recorder := putConfig(t, srv, body, "")
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body=%s", recorder.Code, recorder.Body.String())
		}
	})
}

func TestPutConfigRevisionConflict(t *testing.T) {
	srv := newConfigTestServer(t, testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "secret", 5))
	body := testConfigYAML("127.0.0.1", 7789, "https://api.example.com", config.APIKeyKeepSentinel, 6)
	recorder := putConfig(t, srv, body, `"stale-revision"`)
	if recorder.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", recorder.Code, recorder.Body.String())
	}
	srv.cfgMu.RLock()
	maxConcurrent := srv.cfg.Providers["primary"].MaxConcurrent
	srv.cfgMu.RUnlock()
	if maxConcurrent != 5 {
		t.Fatalf("revision conflict changed config: maxConcurrent=%d", maxConcurrent)
	}
}

func TestConcurrentPutWithSameRevisionOnlyOneWins(t *testing.T) {
	srv := newConfigTestServer(t, testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "secret", 5))
	getRecorder := httptest.NewRecorder()
	srv.handle(getRecorder, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/api/config", nil))
	etag := getRecorder.Header().Get("ETag")
	if etag == "" {
		t.Fatal("GET config did not return ETag")
	}

	start := make(chan struct{})
	statuses := make(chan int, 2)
	var wg sync.WaitGroup
	for _, maxConcurrent := range []int{6, 7} {
		wg.Add(1)
		go func(value int) {
			defer wg.Done()
			<-start
			body := testConfigYAML("127.0.0.1", 7789, "https://api.example.com", config.APIKeyKeepSentinel, value)
			statuses <- putConfig(t, srv, body, etag).Code
		}(maxConcurrent)
	}
	close(start)
	wg.Wait()
	close(statuses)

	counts := map[int]int{}
	for status := range statuses {
		counts[status]++
	}
	if counts[http.StatusOK] != 1 || counts[http.StatusConflict] != 1 {
		t.Fatalf("concurrent PUT statuses = %#v, want one 200 and one 409", counts)
	}
	srv.cfgMu.RLock()
	value := srv.cfg.Providers["primary"].MaxConcurrent
	srv.cfgMu.RUnlock()
	if value != 6 && value != 7 {
		t.Fatalf("runtime config is not one complete winner: %d", value)
	}
}

func TestPutConfigReportsRestartRequired(t *testing.T) {
	srv := newConfigTestServer(t, testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "secret", 5))
	body := testConfigYAML("0.0.0.0", 7790, "https://api.example.com", config.APIKeyKeepSentinel, 5)
	recorder := putConfig(t, srv, body, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", recorder.Code, recorder.Body.String())
	}
	var response struct {
		RestartRequired []string `json:"restartRequired"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(response.RestartRequired, ",")
	if !strings.Contains(joined, "host") || !strings.Contains(joined, "port") {
		t.Fatalf("restartRequired = %#v, want host and port", response.RestartRequired)
	}
	healthRecorder := httptest.NewRecorder()
	srv.handle(healthRecorder, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/health", nil))
	var health map[string]any
	if err := json.Unmarshal(healthRecorder.Body.Bytes(), &health); err != nil {
		t.Fatal(err)
	}
	if health["listenAddress"] != "127.0.0.1:7789" {
		t.Fatalf("actual listen address = %#v, want old listener", health["listenAddress"])
	}
}

func TestReloadUsesSamePathAndRollsBackInvalidConfig(t *testing.T) {
	initial := testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "secret", 5)
	srv := newConfigTestServer(t, initial)
	path := gotConfigPath(srv)
	updated := testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "secret", 7)
	if err := os.WriteFile(path, []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}
	reload := httptest.NewRecorder()
	srv.handle(reload, httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789/api/config/reload", nil))
	if reload.Code != http.StatusOK {
		t.Fatalf("valid reload status = %d; body=%s", reload.Code, reload.Body.String())
	}
	srv.cfgMu.RLock()
	maxConcurrent := srv.cfg.Providers["primary"].MaxConcurrent
	loadedPath := srv.cfg.Path
	stableRevision := srv.revision
	srv.cfgMu.RUnlock()
	if maxConcurrent != 7 || loadedPath != path {
		t.Fatalf("reloaded config = maxConcurrent %d path %q, want 7 and %q", maxConcurrent, loadedPath, path)
	}

	if err := os.WriteFile(path, []byte("providers: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	invalid := httptest.NewRecorder()
	srv.handle(invalid, httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789/api/config/reload", nil))
	if invalid.Code != http.StatusInternalServerError {
		t.Fatalf("invalid reload status = %d, want 500; body=%s", invalid.Code, invalid.Body.String())
	}
	srv.cfgMu.RLock()
	maxConcurrent = srv.cfg.Providers["primary"].MaxConcurrent
	gotRevision := srv.revision
	srv.cfgMu.RUnlock()
	if maxConcurrent != 7 || gotRevision != stableRevision {
		t.Fatalf("invalid reload mutated runtime config/revision: maxConcurrent=%d revision=%q want=%q", maxConcurrent, gotRevision, stableRevision)
	}
}

func TestPutConfigReconcilesDeletedProviderQueue(t *testing.T) {
	raw := strings.Replace(testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "secret", 5), "providers:\n", `providers:
  removed:
    baseUrl: https://removed.example.com
    apiKey: old
    format: openai
    maxConcurrent: 9
    maxPerSecond: 4
    maxQueueWait: 30000
`, 1)
	srv := newConfigTestServer(t, raw)
	release, _, err := srv.qm.Acquire(context.Background(), "removed", 9, 4, 1000)
	if err != nil {
		t.Fatal(err)
	}
	release()

	body := testConfigYAML("127.0.0.1", 7789, "https://api.example.com", config.APIKeyKeepSentinel, 5)
	recorder := putConfig(t, srv, body, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", recorder.Code, recorder.Body.String())
	}
	if status := srv.qm.StatusOf("removed", 0, 0); status.MaxConcurrent != 0 || status.MaxPerSecond != 0 {
		t.Fatalf("deleted provider queue still exists: %#v", status)
	}
}

func TestApplyRuntimeConfigPropagatesEveryDynamicComponent(t *testing.T) {
	oldCfg, err := config.DecodeAndValidate([]byte(testConfigYAML("127.0.0.1", 7789, "https://old.example.com", "old", 5)))
	if err != nil {
		t.Fatal(err)
	}
	newCfg, err := config.DecodeAndValidate([]byte(testConfigYAML("127.0.0.1", 7789, "https://new.example.com", "new", 7)))
	if err != nil {
		t.Fatal(err)
	}
	newCfg.DirectMode = true
	newCfg.Cache.MaxAgeDays = 3
	newCfg.Cache.MaxRecords = 44
	qm := queue.NewManager()
	qm.Reconcile(map[string]queue.Limits{"removed": {MaxConcurrent: 9, MaxPerSecond: 4}})
	cacheSpy := &runtimeCacheSpy{}
	visionSpy := &runtimeVisionSpy{}
	healthSpy := &runtimeHealthSpy{}
	srv := &server{
		cfg:            oldCfg,
		revision:       "old-revision",
		listenHost:     oldCfg.Host,
		listenPort:     oldCfg.Port,
		qm:             qm,
		cache:          cacheSpy,
		translator:     visionSpy,
		providerHealth: healthSpy,
	}

	restartRequired := srv.applyRuntimeConfig(newCfg, "next-revision")
	if len(restartRequired) != 0 {
		t.Fatalf("unexpected restartRequired: %#v", restartRequired)
	}
	if len(visionSpy.modes) != 1 || !visionSpy.modes[0] {
		t.Fatalf("vision direct-mode updates = %#v", visionSpy.modes)
	}
	if cacheSpy.calls != 1 || cacheSpy.maxAgeDays != 3 || cacheSpy.maxRecords != 44 {
		t.Fatalf("cache cleanup propagation = %#v", cacheSpy)
	}
	if healthSpy.calls != 1 || healthSpy.oldCfg != oldCfg || healthSpy.newCfg != newCfg {
		t.Fatalf("provider health invalidation = %#v", healthSpy)
	}
	release, _, err := qm.Acquire(context.Background(), "primary", 99, 99, 1000)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if status := qm.StatusOf("primary", 0, 0); status.MaxConcurrent != 7 || status.MaxPerSecond != 0 {
		t.Fatalf("new provider authoritative queue limits = %#v", status)
	}
	if status := qm.StatusOf("removed", 0, 0); status.MaxConcurrent != 0 || status.MaxPerSecond != 0 {
		t.Fatalf("removed provider queue still active = %#v", status)
	}
	srv.cfgMu.RLock()
	gotCfg, gotRevision := srv.cfg, srv.revision
	srv.cfgMu.RUnlock()
	if gotCfg != newCfg || gotRevision != "next-revision" {
		t.Fatalf("runtime config/revision = %p/%q, want %p/next-revision", gotCfg, gotRevision, newCfg)
	}
}

func TestInferenceRejectsRequestConversionError(t *testing.T) {
	srv := newBoundaryTestServer()
	srv.cfg.Providers["primary"] = &config.Provider{
		Name: "primary", BaseURL: "http://127.0.0.1:1", Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000,
	}
	srv.cfg.Routes = []config.Route{{Match: "*", Provider: "primary", Model: "upstream"}}
	recorder := httptest.NewRecorder()
	body := `{"model":"client-model","messages":[],"tools":[{"type":"computer_20241022","name":"computer"}]}`
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789/v1/messages", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	srv.handle(recorder, request)
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "conversion_error") {
		t.Fatalf("status/body = %d/%s, want explicit request conversion error", recorder.Code, recorder.Body.String())
	}
}

func TestInferenceRejectsTargetSpecificToolOutput(t *testing.T) {
	srv := newConfigTestServer(t, testConfigYAML("127.0.0.1", 7789, "http://127.0.0.1:1", "secret", 5))
	recorder := httptest.NewRecorder()
	body := `{"model":"client-model","input":[{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_image","image_url":"https://images.example/test.png"}]}]}`
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789/v1/responses", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	srv.handle(recorder, request)
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "conversion_error") {
		t.Fatalf("status/body = %d/%s, want target-aware conversion error", recorder.Code, recorder.Body.String())
	}
}

func TestSameFormatRequestPreservesNativeExtensions(t *testing.T) {
	tests := []struct {
		name           string
		path           string
		providerFormat string
		requestBody    string
		responseBody   string
		withVision     bool
		assert         func(*testing.T, map[string]any)
	}{
		{
			name: "anthropic cache control", path: "/v1/messages", providerFormat: "anthropic",
			requestBody:  `{"model":"client-model","max_tokens":32,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}]}],"system":[{"type":"text","text":"cached system","cache_control":{"type":"ephemeral"}}],"tools":[{"type":"computer_20241022","name":"computer","display_width_px":1024,"display_height_px":768,"cache_control":{"type":"ephemeral"}}]}`,
			responseBody: `{"id":"msg_test","type":"message","role":"assistant","model":"upstream","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
			withVision:   true,
			assert: func(t *testing.T, body map[string]any) {
				system, _ := body["system"].([]any)
				if len(system) != 1 {
					t.Fatalf("native Anthropic system blocks were dropped: %#v", body)
				}
				block, _ := system[0].(map[string]any)
				tools, _ := body["tools"].([]any)
				if len(tools) != 1 {
					t.Fatalf("native Anthropic tools were dropped: %#v", body)
				}
				tool, _ := tools[0].(map[string]any)
				if block["cache_control"] == nil || tool["cache_control"] == nil || tool["type"] != "computer_20241022" {
					t.Fatalf("native Anthropic extensions were dropped: %#v", body)
				}
			},
		},
		{
			name: "openai strict function", path: "/v1/chat/completions", providerFormat: "openai",
			requestBody:  `{"model":"client-model","messages":[{"role":"system","content":"keep me"},{"role":"user","name":"alice","content":[{"type":"text","text":"hi"},{"type":"image_url","image_url":{"url":"data:image/png;base64,aGVsbG8="}}]}],"tools":[{"type":"function","function":{"name":"lookup","description":"test","strict":true,"parameters":{"type":"object"}}}]}`,
			responseBody: `{"id":"chatcmpl-test","model":"upstream","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
			withVision:   true,
			assert: func(t *testing.T, body map[string]any) {
				tools, _ := body["tools"].([]any)
				if len(tools) != 1 {
					t.Fatalf("native OpenAI tools were dropped: %#v", body)
				}
				tool, _ := tools[0].(map[string]any)
				function, _ := tool["function"].(map[string]any)
				if function["strict"] != true {
					t.Fatalf("native OpenAI strict flag was dropped: %#v", body)
				}
				messages, _ := body["messages"].([]any)
				if len(messages) != 2 {
					t.Fatalf("native OpenAI messages were rebuilt unexpectedly: %#v", body)
				}
				user, _ := messages[1].(map[string]any)
				if user["name"] != "alice" {
					t.Fatalf("native OpenAI message fields were dropped: %#v", body)
				}
			},
		},
		{
			name: "普通 Responses 保留字符串 input", path: "/v1/responses", providerFormat: "openai-responses",
			requestBody:  `{"model":"client-model","input":" 你好 "}`,
			responseBody: `{"id":"resp-test","object":"response","status":"completed","model":"upstream","output":[]}`,
			assert: func(t *testing.T, body map[string]any) {
				if body["input"] != " 你好 " {
					t.Fatalf("普通 Responses 应原样透传字符串，实际 %#v", body["input"])
				}
			},
		},
		{
			name: "openai responses native fields", path: "/v1/responses", providerFormat: "openai-responses",
			requestBody:  `{"model":"client-model","input":[{"type":"message","role":"user","name":"alice","content":[{"type":"input_text","text":"hi"},{"type":"input_image","image_url":"https://images.example/test.png"}]}],"store":true,"tools":[{"type":"function","name":"lookup","strict":true,"parameters":{"type":"object"}}]}`,
			responseBody: `{"id":"resp-test","object":"response","status":"completed","model":"upstream","output":[{"type":"message","id":"msg-test","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1}}`,
			withVision:   true,
			assert: func(t *testing.T, body map[string]any) {
				if body["store"] != true {
					t.Fatalf("native Responses store was dropped: %#v", body)
				}
				tools, _ := body["tools"].([]any)
				tool, _ := tools[0].(map[string]any)
				if tool["strict"] != true || tool["name"] != "lookup" {
					t.Fatalf("native Responses tool was dropped: %#v", body)
				}
				input, _ := body["input"].([]any)
				message, _ := input[0].(map[string]any)
				if message["name"] != "alice" {
					t.Fatalf("native Responses message fields were dropped: %#v", body)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			captured := make(chan map[string]any, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode upstream request: %v", err)
				}
				captured <- body
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tt.responseBody)
			}))
			defer upstream.Close()

			provider := &config.Provider{Name: "primary", BaseURL: upstream.URL, Format: tt.providerFormat, MaxConcurrent: 1, MaxQueueWait: 1000}
			providers := map[string]*config.Provider{"primary": provider}
			route := config.Route{Match: "*", Provider: "primary", Model: "upstream"}
			if tt.withVision {
				providers["vision"] = &config.Provider{Name: "vision", BaseURL: upstream.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000}
				route.Vision = &config.Vision{Provider: "vision", Model: "vision-model"}
			}
			srv := &server{
				cfg: &config.Config{
					Host: "127.0.0.1", Port: 7789, Timeout: 500, StreamActivityTimeout: 500,
					DirectMode: true, DirectTimeoutNoStream: 500, DirectTimeoutStreamHeader: 500, DirectTimeoutStreamActive: 500,
					Providers: providers,
					Routes:    []config.Route{route},
				},
				qm: queue.NewManager(), resolveHTTPClient: testClientResolver(upstream.Client()), metrics: metrics.NewCollector(10),
				providerHealth: providerhealth.NewChecker(), translator: &runtimeVisionSpy{},
			}
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789"+tt.path, strings.NewReader(tt.requestBody))
			request.Header.Set("Content-Type", "application/json")
			srv.handle(recorder, request)
			if recorder.Code != http.StatusOK {
				t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
			}
			upstreamBody := <-captured
			if upstreamBody["model"] != "upstream" {
				t.Fatalf("upstream model = %#v", upstreamBody["model"])
			}
			tt.assert(t, upstreamBody)
		})
	}
}

func TestNewGatewayHTTPServerTimeouts(t *testing.T) {
	handler := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	httpServer := newGatewayHTTPServer("127.0.0.1:7789", handler)
	if httpServer.ReadHeaderTimeout != 10*time.Second {
		t.Fatalf("ReadHeaderTimeout = %s", httpServer.ReadHeaderTimeout)
	}
	if httpServer.ReadTimeout != 60*time.Second {
		t.Fatalf("ReadTimeout = %s", httpServer.ReadTimeout)
	}
	if httpServer.IdleTimeout != 120*time.Second {
		t.Fatalf("IdleTimeout = %s", httpServer.IdleTimeout)
	}
	if httpServer.MaxHeaderBytes != 1<<20 {
		t.Fatalf("MaxHeaderBytes = %d", httpServer.MaxHeaderBytes)
	}
	if httpServer.WriteTimeout != 0 {
		t.Fatalf("WriteTimeout = %s, long SSE must remain unlimited", httpServer.WriteTimeout)
	}
}

func TestStatusRecorderUnwrapsResponseController(t *testing.T) {
	underlying := &deadlineWriterSpy{ResponseWriter: httptest.NewRecorder()}
	recorder := &statusRecorder{ResponseWriter: underlying}
	deadline := time.Now().Add(time.Second)
	if err := http.NewResponseController(recorder).SetWriteDeadline(deadline); err != nil {
		t.Fatalf("SetWriteDeadline() error = %v", err)
	}
	if !underlying.deadline.Equal(deadline) {
		t.Fatalf("underlying deadline = %v, want %v", underlying.deadline, deadline)
	}
}

func TestShutdownThenCloseOrdersResources(t *testing.T) {
	events := make([]string, 0, 2)
	shutdown := shutdownFunc(func(ctx context.Context) error {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > time.Second || time.Until(deadline) <= 0 {
			t.Fatalf("shutdown context deadline = %v, want within one second", deadline)
		}
		events = append(events, "shutdown")
		return nil
	})
	closeResource := func() error {
		events = append(events, "close")
		return nil
	}
	if err := shutdownThenClose(shutdown, time.Second, closeResource); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(events, ","); got != "shutdown,close" {
		t.Fatalf("shutdown order = %s", got)
	}
}

type deadlineWriterSpy struct {
	http.ResponseWriter
	deadline time.Time
}

type countingEOFReader struct {
	reads int
}

func (r *countingEOFReader) Read([]byte) (int, error) {
	r.reads++
	return 0, io.EOF
}

func (w *deadlineWriterSpy) SetWriteDeadline(deadline time.Time) error {
	w.deadline = deadline
	return nil
}

func newConfigTestServer(t *testing.T, raw string) *server {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.DecodeAndValidate([]byte(raw))
	if err != nil {
		t.Fatalf("invalid test config: %v", err)
	}
	cfg.Path = path
	return &server{
		cfg:               cfg,
		qm:                queue.NewManager(),
		resolveHTTPClient: testClientResolver(http.DefaultClient),
		metrics:           metrics.NewCollector(10),
		providerHealth:    providerhealth.NewChecker(),
	}
}

func testConfigYAML(host string, port int, baseURL, apiKey string, maxConcurrent int) string {
	return fmt.Sprintf(`host: %q
port: %d
providers:
  primary:
    baseUrl: %q
    apiKey: %q
    format: openai
    maxConcurrent: %d
    maxPerSecond: 0
    maxQueueWait: 30000
routes:
  - match: "*"
    provider: primary
    model: upstream
`, host, port, baseURL, apiKey, maxConcurrent)
}

// TestModelsListDescribesMultiTargetRoutes 锁定 /v1/models 不再直接读 route.Provider。
//
// 多候选写法下校验强制 route.Provider / route.Model 为空，直接读会让每条 targets 路由
// 输出 owned_by: ""、target_model: ""。
func TestModelsListDescribesMultiTargetRoutes(t *testing.T) {
	yaml := `host: "127.0.0.1"
port: 7789
providers:
  primary:
    baseUrl: "https://a.example.com"
    apiKey: "k1"
    format: openai
    maxConcurrent: 5
    maxPerSecond: 0
    maxQueueWait: 30000
  backup:
    baseUrl: "https://b.example.com"
    apiKey: "k2"
    format: anthropic
    maxConcurrent: 5
    maxPerSecond: 0
    maxQueueWait: 30000
routes:
  - match: "multi-*"
    targets:
      - provider: primary
        model: model-a
      - provider: backup
        model: model-b
    strategy: round-robin
  - match: "single-*"
    provider: primary
    model: model-c
`
	srv := newConfigTestServer(t, yaml)
	recorder := httptest.NewRecorder()
	srv.handle(recorder, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/v1/models", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", recorder.Code, recorder.Body.String())
	}
	var body struct {
		Data []struct {
			ID          string `json:"id"`
			OwnedBy     string `json:"owned_by"`
			TargetModel string `json:"target_model"`
			Strategy    string `json:"strategy"`
			Targets     []struct {
				Provider string `json:"provider"`
				Model    string `json:"model"`
			} `json:"targets"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	byID := map[string]int{}
	for i, entry := range body.Data {
		byID[entry.ID] = i
	}
	multi, ok := byID["multi-*"]
	if !ok {
		t.Fatalf("缺少 multi-* 条目: body=%s", recorder.Body.String())
	}
	m := body.Data[multi]
	if m.OwnedBy != "primary" || m.TargetModel != "model-a" {
		t.Errorf("multi-* owned_by/target_model = %q/%q, 期望 primary/model-a", m.OwnedBy, m.TargetModel)
	}
	if len(m.Targets) != 2 || m.Targets[1].Provider != "backup" || m.Targets[1].Model != "model-b" {
		t.Errorf("multi-* targets = %#v, 期望 2 个候选且第二个是 backup/model-b", m.Targets)
	}
	if m.Strategy != "round-robin" {
		t.Errorf("multi-* strategy = %q, 期望 round-robin", m.Strategy)
	}

	single, ok := byID["single-*"]
	if !ok {
		t.Fatalf("缺少 single-* 条目: body=%s", recorder.Body.String())
	}
	s := body.Data[single]
	if s.OwnedBy != "primary" || s.TargetModel != "model-c" {
		t.Errorf("single-* owned_by/target_model = %q/%q, 期望 primary/model-c", s.OwnedBy, s.TargetModel)
	}
	if len(s.Targets) != 0 || s.Strategy != "" {
		t.Errorf("单候选不应输出 targets/strategy，实际 targets=%#v strategy=%q", s.Targets, s.Strategy)
	}
}

// TestGetConfigExposesFailoverAndBreaker 锁定「GET 必须吐出 failover / breaker」这半边契约。
//
// PUT /api/config 是全量替换、不与旧配置合并，所以前端只能靠 GET 读到这两块再原样回传。
// 一旦 GET 不再返回它们，任何一次表单保存都会把用户手写的配置抹成零值
// （applyDefaults 填出 enabled: false），且界面仍提示保存成功。
func TestGetConfigExposesFailoverAndBreaker(t *testing.T) {
	yaml := testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "secret", 5) + `failover:
  enabled: true
  maxAttempts: 3
breaker:
  enabled: true
  consecutiveFailures: 4
`
	srv := newConfigTestServer(t, yaml)
	recorder := httptest.NewRecorder()
	srv.handle(recorder, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/api/config", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", recorder.Code, recorder.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	failover, ok := body["failover"].(map[string]any)
	if !ok {
		t.Fatalf("响应缺少 failover 块: body=%s", recorder.Body.String())
	}
	if failover["enabled"] != true {
		t.Errorf("failover.enabled = %#v, 期望 true", failover["enabled"])
	}
	if failover["maxAttempts"] != float64(3) {
		t.Errorf("failover.maxAttempts = %#v, 期望 3", failover["maxAttempts"])
	}
	brk, ok := body["breaker"].(map[string]any)
	if !ok {
		t.Fatalf("响应缺少 breaker 块: body=%s", recorder.Body.String())
	}
	if brk["enabled"] != true {
		t.Errorf("breaker.enabled = %#v, 期望 true", brk["enabled"])
	}
	if brk["consecutiveFailures"] != float64(4) {
		t.Errorf("breaker.consecutiveFailures = %#v, 期望 4", brk["consecutiveFailures"])
	}
}

// TestPutConfigWithoutFailoverBlockDisablesIt 把「全量替换」的后果固化成测试。
//
// 这不是缺陷而是 PUT 的既定语义（严格解码 + 全量替换，便于用 API 关掉功能）：
// 省略 failover 就等于关掉它。前端因此必须原样回传，见 configPayload()。
func TestPutConfigWithoutFailoverBlockDisablesIt(t *testing.T) {
	yaml := testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "secret", 5) + `failover:
  enabled: true
  maxAttempts: 3
`
	srv := newConfigTestServer(t, yaml)
	srv.cfgMu.RLock()
	before := srv.cfg.Failover.Enabled
	srv.cfgMu.RUnlock()
	if !before {
		t.Fatal("前置条件不成立：failover 应处于启用状态")
	}

	// 不带 failover 块的完整配置
	recorder := putConfig(t, srv, testConfigYAML("127.0.0.1", 7789, "https://api.example.com", config.APIKeyKeepSentinel, 5), "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("PUT status = %d; body=%s", recorder.Code, recorder.Body.String())
	}
	srv.cfgMu.RLock()
	after := srv.cfg.Failover.Enabled
	srv.cfgMu.RUnlock()
	if after {
		t.Error("failover.enabled 仍为 true；PUT 应是全量替换")
	}
}

func putConfig(t *testing.T, srv *server, body, ifMatch string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:7789/api/config", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/yaml")
	if ifMatch != "" {
		request.Header.Set("If-Match", ifMatch)
	}
	srv.handle(recorder, request)
	return recorder
}

func gotConfigPath(srv *server) string {
	srv.cfgMu.RLock()
	defer srv.cfgMu.RUnlock()
	return srv.cfg.Path
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

type blockingBody struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func newBlockingBody() *blockingBody {
	return &blockingBody{started: make(chan struct{}), release: make(chan struct{})}
}

func (b *blockingBody) Read(_ []byte) (int, error) {
	b.once.Do(func() { close(b.started) })
	<-b.release
	return 0, io.EOF
}

func (b *blockingBody) Close() error { return nil }

type blockingResponseWriter struct {
	header  http.Header
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

type runtimeCacheSpy struct {
	calls      int
	maxAgeDays int
	maxRecords int
}

func (s *runtimeCacheSpy) GetStats() cache.Stats { return cache.Stats{} }
func (s *runtimeCacheSpy) Cleanup(maxAgeDays, maxRecords int) (cache.CleanupResult, error) {
	s.calls++
	s.maxAgeDays = maxAgeDays
	s.maxRecords = maxRecords
	return cache.CleanupResult{}, nil
}

type healthStatsCacheSpy struct {
	mu    sync.Mutex
	calls int
	stats cache.Stats
}

func (s *healthStatsCacheSpy) GetStats() cache.Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return s.stats
}

func (s *healthStatsCacheSpy) StatsCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *healthStatsCacheSpy) Cleanup(int, int) (cache.CleanupResult, error) {
	return cache.CleanupResult{}, nil
}

type runtimeVisionSpy struct {
	modes  []bool
	result vision.Result
	// translateCalls 记录翻译器被调用的次数，供「vision provider 已禁用时
	// 一次上游翻译都不该发生」这类断言使用。
	translateCalls int
	extras         []vision.RequestExtras
}

func (s *runtimeVisionSpy) Translate(_ context.Context, messages []any, _ *config.Provider, _ string, _ vision.LogFunc, extras ...vision.RequestExtras) ([]any, vision.Result) {
	s.translateCalls++
	if len(extras) > 0 {
		s.extras = append(s.extras, extras[0])
	}
	return messages, s.result
}
func (s *runtimeVisionSpy) SetDirectMode(enabled bool) { s.modes = append(s.modes, enabled) }

type runtimeHealthSpy struct {
	calls  int
	oldCfg *config.Config
	newCfg *config.Config
}

func (s *runtimeHealthSpy) Snapshot(*config.Config) map[string]providerhealth.Status {
	return map[string]providerhealth.Status{}
}
func (s *runtimeHealthSpy) CheckAll(context.Context, *config.Config, providerhealth.ClientResolver) map[string]providerhealth.Status {
	return map[string]providerhealth.Status{}
}
func (s *runtimeHealthSpy) CheckProvider(_ context.Context, _ *config.Config, _ providerhealth.ClientResolver, name string) (providerhealth.Status, bool) {
	return providerhealth.Status{Name: name}, true
}
func (s *runtimeHealthSpy) ProbeAdHoc(context.Context, *config.Provider, providerhealth.ClientResolver) (providerhealth.Status, bool) {
	return providerhealth.Status{}, true
}
func (s *runtimeHealthSpy) InvalidateChanged(oldCfg, newCfg *config.Config) {
	s.calls++
	s.oldCfg = oldCfg
	s.newCfg = newCfg
}

func newBlockingResponseWriter() *blockingResponseWriter {
	return &blockingResponseWriter{
		header:  make(http.Header),
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (w *blockingResponseWriter) Header() http.Header { return w.header }
func (w *blockingResponseWriter) WriteHeader(_ int)   {}
func (w *blockingResponseWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.release
	return len(p), nil
}

func bareConfigDigest(srv *server) string {
	srv.cfgMu.RLock()
	copyCfg := *srv.cfg
	copyCfg.Path = ""
	copyCfg.Providers = make(map[string]*config.Provider, len(srv.cfg.Providers))
	for name, provider := range srv.cfg.Providers {
		providerCopy := *provider
		providerCopy.Name = ""
		copyCfg.Providers[name] = &providerCopy
	}
	srv.cfgMu.RUnlock()
	data, _ := json.Marshal(copyCfg)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

type shutdownFunc func(context.Context) error

func (fn shutdownFunc) Shutdown(ctx context.Context) error { return fn(ctx) }

// TestHandleProviderModels 覆盖前端「查询远程模型列表」依赖的后端端点：
// 成功解析上游 /v1/models 的 data[].id；上游不支持该端点时返回 502 与可读消息；
// 按provider 格式带上正确的鉴权头（openai 走 Bearer，anthropic 走 x-api-key）。
func TestHandleProviderModels(t *testing.T) {
	t.Run("openai models returned", func(t *testing.T) {
		var gotAuth string
		var gotPath string
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("authorization")
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4o"},{"id":"gpt-4o-mini"}]}`))
		}))
		defer up.Close()

		srv := newConfigTestServer(t, testConfigYAML("127.0.0.1", 7789, up.URL, "test-secret", 5))
		rec := callProviderModels(t, srv, "primary")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if gotPath != "/v1/models" {
			t.Fatalf("upstream path = %q, want /v1/models", gotPath)
		}
		if gotAuth != "Bearer test-secret" {
			t.Fatalf("auth header = %q, want Bearer test-secret", gotAuth)
		}
		var resp struct {
			Provider string   `json:"provider"`
			Models   []string `json:"models"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Provider != "primary" || len(resp.Models) != 2 || resp.Models[0] != "gpt-4o" {
			t.Fatalf("unexpected response: %#v", resp)
		}
	})

	// 部分上游按 User-Agent 做准入：实测 agentrouter.org 在 Go 默认 UA 下对
	// /v1/models 返回 401 unauthorized_client_error，换成配置的 UA 即返回完整列表。
	// 不带这个头，UA 门禁型 provider 的模型列表永远查不了，前端配路由时选不了它的模型。
	t.Run("sends configured user agent", func(t *testing.T) {
		var gotUA string
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotUA = r.Header.Get("User-Agent")
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"glm-5.3"}]}`))
		}))
		defer up.Close()

		raw := strings.Replace(
			testConfigYAML("127.0.0.1", 7789, up.URL, "test-secret", 5),
			"    format: openai",
			"    format: openai\n    userAgent: \"claude-cli/2.1.161 (external, cli)\"",
			1)
		srv := newConfigTestServer(t, raw)
		if rec := callProviderModels(t, srv, "primary"); rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if gotUA != "claude-cli/2.1.161 (external, cli)" {
			t.Fatalf("upstream User-Agent = %q, want the configured value", gotUA)
		}
	})

	// 未配置时不设该头，交给 Go 填默认值。设成空字符串会让该头彻底消失，
	// 那不是「退回默认」而是「没有 UA」，对按 UA 判断的上游行为不同。
	t.Run("falls back to go default user agent", func(t *testing.T) {
		var gotUA string
		var present bool
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, present = r.Header["User-Agent"]
			gotUA = r.Header.Get("User-Agent")
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4o"}]}`))
		}))
		defer up.Close()

		srv := newConfigTestServer(t, testConfigYAML("127.0.0.1", 7789, up.URL, "test-secret", 5))
		if rec := callProviderModels(t, srv, "primary"); rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if !present || gotUA != "Go-http-client/1.1" {
			t.Fatalf("User-Agent present=%v value=%q, want Go default", present, gotUA)
		}
	})

	t.Run("anthropic uses x-api-key header", func(t *testing.T) {
		var gotAPIKey, gotVersion string
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAPIKey = r.Header.Get("x-api-key")
			gotVersion = r.Header.Get("anthropic-version")
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-3-5-sonnet"}]}`))
		}))
		defer up.Close()

		raw := strings.Replace(testConfigYAML("127.0.0.1", 7789, up.URL, "anthropic-secret", 5), "format: openai", "format: anthropic", 1)
		srv := newConfigTestServer(t, raw)
		rec := callProviderModels(t, srv, "primary")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if gotAPIKey != "anthropic-secret" {
			t.Fatalf("x-api-key = %q, want anthropic-secret", gotAPIKey)
		}
		if gotVersion != "2023-06-01" {
			t.Fatalf("anthropic-version = %q, want 2023-06-01", gotVersion)
		}
	})

	// 复现 anyrouter / agentrouter 这类 new-api 系中转的真实行为：/v1/models 是
	// OpenAI 风味的元数据端点，只认 Authorization，不认 x-api-key。实测 anyrouter.top
	// 用 x-api-key 返回 401、用 Authorization: Bearer 返回 200。
	// 只发 x-api-key 的话，这类 provider 转发路径好好的、模型列表却永远查不出来。
	t.Run("anthropic relay that only accepts bearer still resolves models", func(t *testing.T) {
		var gotAPIKey, gotAuth string
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAPIKey = r.Header.Get("x-api-key")
			gotAuth = r.Header.Get("authorization")
			// 中转只认 Authorization：缺了就 401，与实测一致。
			if gotAuth != "Bearer anthropic-secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-sonnet-4-6"}]}`))
		}))
		defer up.Close()

		raw := strings.Replace(testConfigYAML("127.0.0.1", 7789, up.URL, "anthropic-secret", 5), "format: openai", "format: anthropic", 1)
		srv := newConfigTestServer(t, raw)
		rec := callProviderModels(t, srv, "primary")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "claude-sonnet-4-6") {
			t.Fatalf("模型列表未返回上游模型: %s", rec.Body.String())
		}
		if gotAuth != "Bearer anthropic-secret" {
			t.Fatalf("authorization = %q，期望 Bearer 头被带上", gotAuth)
		}
		// x-api-key 仍要保留：Anthropic 官方只读这个头，两个都带才能同时兼容。
		if gotAPIKey != "anthropic-secret" {
			t.Fatalf("x-api-key = %q，期望仍带上官方鉴权头", gotAPIKey)
		}
	})

	t.Run("upstream unsupported endpoint surfaces 502", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer up.Close()

		srv := newConfigTestServer(t, testConfigYAML("127.0.0.1", 7789, up.URL, "secret", 5))
		rec := callProviderModels(t, srv, "primary")
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502; body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "不支持") {
			t.Fatalf("body should mention unsupported endpoint: %s", rec.Body.String())
		}
	})

	t.Run("missing provider parameter rejected", func(t *testing.T) {
		srv := newConfigTestServer(t, testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "secret", 5))
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/api/providers/models", nil)
		srv.handle(recorder, request)
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", recorder.Code)
		}
	})

	t.Run("unknown provider rejected", func(t *testing.T) {
		srv := newConfigTestServer(t, testConfigYAML("127.0.0.1", 7789, "https://api.example.com", "secret", 5))
		rec := callProviderModels(t, srv, "no-such-provider")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", rec.Code)
		}
	})
}

func callProviderModels(t *testing.T, srv *server, provider string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/api/providers/models?provider="+provider, nil)
	srv.handle(recorder, request)
	return recorder
}

func TestCaptureUpstreamBodyWritesJSONLWhenEnvSet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upstream_debug.jsonl")
	t.Setenv("AI_GATEWAY_DEBUG_UPSTREAM_BODY", path)

	body := []byte(`{"model":"glm-5.3","thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`)
	captureUpstreamBody("r00099", "ar-ld", "glm-5.3", 400, body)

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("抓包文件未生成: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("期望 1 行 JSONL，得到 %d 行: %q", len(lines), string(data))
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatalf("JSONL 行解析失败: %v", err)
	}
	if rec["reqID"] != "r00099" || rec["provider"] != "ar-ld" || rec["targetModel"] != "glm-5.3" {
		t.Fatalf("抓包元数据不符: %#v", rec)
	}
	if got := int(rec["upstreamStatus"].(float64)); got != 400 {
		t.Fatalf("upstreamStatus = %v，期望 400", got)
	}
	bodyObj, ok := rec["body"].(map[string]any)
	if !ok {
		t.Fatalf("body 应为 JSON 对象，得到 %T", rec["body"])
	}
	if bodyObj["model"] != "glm-5.3" {
		t.Fatalf("body.model = %v，期望 glm-5.3", bodyObj["model"])
	}

	// 关闭 env 后不再写盘
	t.Setenv("AI_GATEWAY_DEBUG_UPSTREAM_BODY", "")
	captureUpstreamBody("r00100", "ar-ld", "glm-5.3", 400, body)
	data2, _ := os.ReadFile(path)
	if strings.Count(string(data2), "\n") != 1 {
		t.Fatalf("关闭 env 后仍写入: %q", string(data2))
	}
}

// TestShouldCaptureUpstreamBodyGatesOnEnvAndStatus 锁定判定口径：默认只抓 4xx/5xx，
// ALL 开关非空时所有状态都抓。
//
// 注意本函数**只看状态码与 ALL 开关**，不看 AI_GATEWAY_DEBUG_UPSTREAM_BODY 是否设置：
// 判定「要不要抓」与「抓到哪个文件」是两件事，后者由 captureUpstreamBody 内部
// 的 path == "" 提前返回兜底（见 TestCaptureUpstreamBodySkipsWhenNoOutputPath）。
func TestShouldCaptureUpstreamBodyGatesOnEnvAndStatus(t *testing.T) {
	tests := []struct {
		name        string
		allEnv      string
		status      int
		wantCapture bool
	}{
		{"默认 4xx 抓", "", 400, true},
		{"默认 5xx 抓", "", 500, true},
		{"默认 2xx 不抓", "", 200, false},
		{"默认 3xx 不抓", "", 302, false},
		{"ALL 开启 2xx 也抓", "1", 200, true},
		{"ALL 开启 4xx 照抓", "1", 400, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AI_GATEWAY_DEBUG_UPSTREAM_BODY_ALL", tt.allEnv)
			if got := shouldCaptureUpstreamBody(tt.status); got != tt.wantCapture {
				t.Fatalf("shouldCaptureUpstreamBody(%d) = %v，期望 %v", tt.status, got, tt.wantCapture)
			}
		})
	}
}

// TestCaptureUpstreamBodySkipsWhenNoOutputPath 锁定职责分离：即使判定层说「要抓」
// （ALL 开关开着、状态码也够格），只要 AI_GATEWAY_DEBUG_UPSTREAM_BODY 为空，
// captureUpstreamBody 就不写任何文件、也不报错。
func TestCaptureUpstreamBodySkipsWhenNoOutputPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upstream_debug.jsonl")
	t.Setenv("AI_GATEWAY_DEBUG_UPSTREAM_BODY", "")
	t.Setenv("AI_GATEWAY_DEBUG_UPSTREAM_BODY_ALL", "1")

	// 判定层为 true（ALL 开着），但无输出路径，落盘函数应静默跳过。
	if !shouldCaptureUpstreamBody(200) {
		t.Fatal("ALL 开关开启时判定层应为 true")
	}
	captureUpstreamBody("r00395", "znrx", "glm-5.3", 200, []byte(`{"model":"glm-5.3"}`))

	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("无输出路径时不应创建文件，stat err = %v", err)
	}
}

// TestCaptureUpstreamBodyAllEnvCapturesSuccess 端到端一条：ALL 开关开启后，
// 2xx 成功的请求体也会落盘——这正是对照「成功样本 vs 400 样本」的前提。
func TestCaptureUpstreamBodyAllEnvCapturesSuccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upstream_debug.jsonl")
	t.Setenv("AI_GATEWAY_DEBUG_UPSTREAM_BODY", path)
	t.Setenv("AI_GATEWAY_DEBUG_UPSTREAM_BODY_ALL", "1")

	body := []byte(`{"model":"glm-5.3","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
	if !shouldCaptureUpstreamBody(200) {
		t.Fatal("ALL 开关开启时 2xx 应判定为需落盘")
	}
	captureUpstreamBody("r00393", "znrx", "glm-5.3", 200, body)

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("抓包文件未生成: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("期望 1 行 JSONL，得到 %d 行: %q", len(lines), string(data))
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatalf("JSONL 行解析失败: %v", err)
	}
	if rec["reqID"] != "r00393" || rec["provider"] != "znrx" {
		t.Fatalf("抓包元数据不符: %#v", rec)
	}
	if got := int(rec["upstreamStatus"].(float64)); got != 200 {
		t.Fatalf("upstreamStatus = %v，期望 200", got)
	}

	// 关掉 ALL 后 2xx 不再落盘，4xx 仍落盘（原有行为不回归）。
	t.Setenv("AI_GATEWAY_DEBUG_UPSTREAM_BODY_ALL", "")
	if shouldCaptureUpstreamBody(200) {
		t.Fatal("ALL 开关关闭时 2xx 不应判定为需落盘")
	}
	if !shouldCaptureUpstreamBody(400) {
		t.Fatal("ALL 开关关闭时 4xx 仍应落盘")
	}
	captureUpstreamBody("r00394", "znrx", "glm-5.3", 400, body)
	data2, _ := os.ReadFile(path)
	if strings.Count(string(data2), "\n") != 2 {
		t.Fatalf("关闭 ALL 后 4xx 应继续落盘，得到 %q", string(data2))
	}
}

func TestCaptureUpstreamStreamWritesJSONLWhenEnvSet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upstream_stream.jsonl")
	t.Setenv("AI_GATEWAY_DEBUG_UPSTREAM_STREAM", path)

	raw := []byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\"}}\n\n")
	convErr := errors.New(`stream function call "toolu_1f23" arguments: invalid JSON: unexpected end of JSON input`)
	captureUpstreamStream("r00086", "znrx", "glm-5.2", "openai-responses", "anthropic", raw, true, convErr)

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("抓包文件未生成: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("期望 1 行 JSONL，得到 %d 行: %q", len(lines), string(data))
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatalf("JSONL 行解析失败: %v", err)
	}
	if rec["reqID"] != "r00086" || rec["provider"] != "znrx" || rec["targetModel"] != "glm-5.2" {
		t.Fatalf("抓包元数据不符: %#v", rec)
	}
	if rec["clientFormat"] != "openai-responses" || rec["providerFormat"] != "anthropic" {
		t.Fatalf("格式元数据不符: %#v", rec)
	}
	if rec["truncated"] != true {
		t.Fatalf("truncated = %v，期望 true", rec["truncated"])
	}
	// rawStream 必须原样保留换行，否则拿去重放会缺 SSE 分隔。
	if rec["rawStream"] != string(raw) {
		t.Fatalf("rawStream 与原始字节不一致:\n得到 %q\n期望 %q", rec["rawStream"], string(raw))
	}
	if !strings.Contains(rec["convErr"].(string), "unexpected end of JSON input") {
		t.Fatalf("convErr 未落盘: %v", rec["convErr"])
	}

	// 关闭 env 后不再写盘
	t.Setenv("AI_GATEWAY_DEBUG_UPSTREAM_STREAM", "")
	captureUpstreamStream("r00087", "znrx", "glm-5.2", "openai-responses", "anthropic", raw, false, convErr)
	data2, _ := os.ReadFile(path)
	if strings.Count(string(data2), "\n") != 1 {
		t.Fatalf("关闭 env 后仍写入: %q", string(data2))
	}
}

// TestMaxTokensOverrideReachesUpstream 是端到端一条：配置里的 maxTokens 必须真正
// 出现在转发给上游的请求体里，且用对了字段名。
//
// 特别覆盖透传路径（anthropic→anthropic、responses→responses）：那条路径不经过
// ToXxxBody，走的是客户端原始 body 浅拷贝，早期实现漏了它，导致 Claude Code /
// Codex 直连同格式上游时完全不受配置约束。
func TestMaxTokensOverrideReachesUpstream(t *testing.T) {
	intp := func(v int) *int { return &v }

	tests := []struct {
		name           string
		path           string
		providerFormat string
		requestBody    string
		responseBody   string
		providerMax    *int
		routeMax       *int
		wantKey        string
		wantValue      float64
	}{
		{
			name: "anthropic 透传路径也被覆盖", path: "/v1/messages", providerFormat: "anthropic",
			requestBody:  `{"model":"client-model","max_tokens":4096,"messages":[{"role":"user","content":"hi"}]}`,
			responseBody: `{"id":"m1","type":"message","role":"assistant","model":"upstream","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
			providerMax:  intp(32768),
			wantKey:      "max_tokens", wantValue: 32768,
		},
		{
			name: "responses 透传路径也被覆盖", path: "/v1/responses", providerFormat: "openai-responses",
			requestBody:  `{"model":"client-model","max_output_tokens":4096,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`,
			responseBody: `{"id":"resp1","object":"response","status":"completed","model":"upstream","output":[{"type":"message","id":"msg1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1}}`,
			providerMax:  intp(65536),
			wantKey:      "max_output_tokens", wantValue: 65536,
		},
		{
			name: "跨格式 responses→anthropic", path: "/v1/responses", providerFormat: "anthropic",
			requestBody:  `{"model":"client-model","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`,
			responseBody: `{"id":"m1","type":"message","role":"assistant","model":"upstream","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
			providerMax:  intp(16384),
			wantKey:      "max_tokens", wantValue: 16384,
		},
		{
			name: "route 级覆盖 provider 级", path: "/v1/messages", providerFormat: "anthropic",
			requestBody:  `{"model":"client-model","max_tokens":4096,"messages":[{"role":"user","content":"hi"}]}`,
			responseBody: `{"id":"m1","type":"message","role":"assistant","model":"upstream","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
			providerMax:  intp(8192),
			routeMax:     intp(24576),
			wantKey:      "max_tokens", wantValue: 24576,
		},
		{
			name: "都不配时客户端未传 → 全局默认 32768", path: "/v1/responses", providerFormat: "anthropic",
			requestBody:  `{"model":"client-model","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`,
			responseBody: `{"id":"m1","type":"message","role":"assistant","model":"upstream","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
			wantKey:      "max_tokens", wantValue: 32768,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			captured := make(chan map[string]any, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode upstream request: %v", err)
				}
				captured <- body
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tt.responseBody)
			}))
			defer upstream.Close()

			provider := &config.Provider{
				Name: "primary", BaseURL: upstream.URL, Format: tt.providerFormat,
				MaxConcurrent: 1, MaxQueueWait: 1000, MaxTokens: tt.providerMax,
			}
			srv := &server{
				cfg: &config.Config{
					Host: "127.0.0.1", Port: 7789, Timeout: 500, StreamActivityTimeout: 500,
					DirectMode: true, DirectTimeoutNoStream: 500, DirectTimeoutStreamHeader: 500, DirectTimeoutStreamActive: 500,
					Providers: map[string]*config.Provider{"primary": provider},
					Routes: []config.Route{{
						Match: "*", Provider: "primary", Model: "upstream", MaxTokens: tt.routeMax,
					}},
				},
				qm: queue.NewManager(), resolveHTTPClient: testClientResolver(upstream.Client()),
				metrics: metrics.NewCollector(10), providerHealth: providerhealth.NewChecker(),
				translator: &runtimeVisionSpy{},
			}
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789"+tt.path, strings.NewReader(tt.requestBody))
			request.Header.Set("Content-Type", "application/json")
			srv.handle(recorder, request)
			if recorder.Code != http.StatusOK {
				t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
			}
			body := <-captured
			got, ok := body[tt.wantKey].(float64)
			if !ok {
				t.Fatalf("上游请求体缺少 %q（或类型不对）: %#v", tt.wantKey, body[tt.wantKey])
			}
			if got != tt.wantValue {
				t.Fatalf("%s = %v，期望 %v", tt.wantKey, got, tt.wantValue)
			}
		})
	}
}

// TestMaxTokensPrecedenceClientValueBeatsGlobalDefault 覆盖优先级链里
// 「客户端传入值 > 全局默认 32768」这一环，以及三层都没配、客户端也没传时的兜底。
//
// 与 TestMaxTokensOverrideReachesUpstream 的分工：那条验证「配了就硬覆盖」，
// 这条验证「没配时不许擅自改客户端的值，也不许什么都不发」。
func TestMaxTokensPrecedenceClientValueBeatsGlobalDefault(t *testing.T) {
	tests := []struct {
		name           string
		path           string
		providerFormat string
		requestBody    string
		responseBody   string
		wantKey        string
		wantValue      float64
		wantAbsentKey  string
	}{
		{
			// 三层都没配：客户端传的 64000 必须原样到上游，不能被 32768 压下去
			name: "透传 anthropic：客户端值高于默认也保留", path: "/v1/messages", providerFormat: "anthropic",
			requestBody:  `{"model":"client-model","max_tokens":64000,"messages":[{"role":"user","content":"hi"}]}`,
			responseBody: `{"id":"m1","type":"message","role":"assistant","model":"upstream","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
			wantKey:      "max_tokens", wantValue: 64000,
		},
		{
			// 客户端传的比默认小也不许抬高：那是客户端的显式意图（省费用/要短输出）
			name: "透传 anthropic：客户端值低于默认也保留", path: "/v1/messages", providerFormat: "anthropic",
			requestBody:  `{"model":"client-model","max_tokens":512,"messages":[{"role":"user","content":"hi"}]}`,
			responseBody: `{"id":"m1","type":"message","role":"assistant","model":"upstream","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
			wantKey:      "max_tokens", wantValue: 512,
		},
		{
			// 这条是补上的窄缝：透传 + 客户端没传 + 三层没配。
			// 改之前 upstreamMap 里压根没有 max_tokens，而 Anthropic 该字段必填 → 上游 400。
			name: "透传 anthropic：客户端未传则补默认", path: "/v1/messages", providerFormat: "anthropic",
			requestBody:  `{"model":"client-model","messages":[{"role":"user","content":"hi"}]}`,
			responseBody: `{"id":"m1","type":"message","role":"assistant","model":"upstream","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
			wantKey:      "max_tokens", wantValue: 32768,
		},
		{
			name: "透传 responses：客户端未传则补默认", path: "/v1/responses", providerFormat: "openai-responses",
			requestBody:  `{"model":"client-model","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`,
			responseBody: `{"id":"resp1","object":"response","status":"completed","model":"upstream","output":[{"type":"message","id":"msg1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1}}`,
			wantKey:      "max_output_tokens", wantValue: 32768,
		},
		{
			name: "透传 responses：客户端值保留", path: "/v1/responses", providerFormat: "openai-responses",
			requestBody:  `{"model":"client-model","max_output_tokens":9000,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`,
			responseBody: `{"id":"resp1","object":"response","status":"completed","model":"upstream","output":[{"type":"message","id":"msg1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1}}`,
			wantKey:      "max_output_tokens", wantValue: 9000,
		},
		{
			// 跨格式：客户端 max_output_tokens 要映射成上游的 max_tokens 并保留其值
			name: "跨格式 responses→anthropic：客户端值保留", path: "/v1/responses", providerFormat: "anthropic",
			requestBody:  `{"model":"client-model","max_output_tokens":50000,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`,
			responseBody: `{"id":"m1","type":"message","role":"assistant","model":"upstream","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
			wantKey:      "max_tokens", wantValue: 50000,
			wantAbsentKey: "max_output_tokens",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			captured := make(chan map[string]any, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode upstream request: %v", err)
				}
				captured <- body
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tt.responseBody)
			}))
			defer upstream.Close()

			// 三层 maxTokens 全部不配，专门验证客户端值与全局默认这两环
			provider := &config.Provider{
				Name: "primary", BaseURL: upstream.URL, Format: tt.providerFormat,
				MaxConcurrent: 1, MaxQueueWait: 1000,
			}
			srv := &server{
				cfg: &config.Config{
					Host: "127.0.0.1", Port: 7789, Timeout: 500, StreamActivityTimeout: 500,
					DirectMode: true, DirectTimeoutNoStream: 500, DirectTimeoutStreamHeader: 500, DirectTimeoutStreamActive: 500,
					Providers: map[string]*config.Provider{"primary": provider},
					Routes:    []config.Route{{Match: "*", Provider: "primary", Model: "upstream"}},
				},
				qm: queue.NewManager(), resolveHTTPClient: testClientResolver(upstream.Client()),
				metrics: metrics.NewCollector(10), providerHealth: providerhealth.NewChecker(),
				translator: &runtimeVisionSpy{},
			}
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789"+tt.path, strings.NewReader(tt.requestBody))
			request.Header.Set("Content-Type", "application/json")
			srv.handle(recorder, request)
			if recorder.Code != http.StatusOK {
				t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
			}
			body := <-captured
			got, ok := body[tt.wantKey].(float64)
			if !ok {
				t.Fatalf("上游请求体缺少 %q（或类型不对）: %#v", tt.wantKey, body[tt.wantKey])
			}
			if got != tt.wantValue {
				t.Fatalf("%s = %v，期望 %v", tt.wantKey, got, tt.wantValue)
			}
			if tt.wantAbsentKey != "" {
				if _, exists := body[tt.wantAbsentKey]; exists {
					t.Fatalf("上游请求体不应含 %q: %#v", tt.wantAbsentKey, body[tt.wantAbsentKey])
				}
			}
		})
	}
}

func testBoolPtr(v bool) *bool { return &v }

// TestHandleSkipsDisabledCandidateWithoutConsumingAttempts 锁住「禁用跳过不消耗尝试额度」。
//
// 本例刻意不开 failover：attemptLimit 因此是 1，若禁用跳过消耗了额度，循环在跳过
// 第一个候选后就到顶、第二个健康候选根本不会被尝试，请求以 502 收场。它能通过
// 正是因为 disabledSkips 不计入 attempts。
func TestHandleSkipsDisabledCandidateWithoutConsumingAttempts(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-test","model":"upstream","choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer upstream.Close()

	off := &config.Provider{
		Name: "stopped", BaseURL: upstream.URL, Format: "openai",
		MaxConcurrent: 1, MaxQueueWait: 1000, Enabled: testBoolPtr(false),
	}
	on := &config.Provider{
		Name: "healthy", BaseURL: upstream.URL, Format: "openai",
		MaxConcurrent: 1, MaxQueueWait: 1000,
	}
	srv := &server{
		cfg: &config.Config{
			Host: "127.0.0.1", Port: 7789,
			Timeout: 500, StreamActivityTimeout: 500,
			DirectMode: true, DirectTimeoutNoStream: 500, DirectTimeoutStreamHeader: 500, DirectTimeoutStreamActive: 500,
			Providers: map[string]*config.Provider{"stopped": off, "healthy": on},
			Routes: []config.Route{{Match: "*", Targets: []config.Target{
				{Provider: "stopped", Model: "upstream-a"},
				{Provider: "healthy", Model: "upstream-b"},
			}}},
		},
		qm:                queue.NewManager(),
		resolveHTTPClient: testClientResolver(upstream.Client()),
		metrics:           metrics.NewCollector(10),
		providerHealth:    providerhealth.NewChecker(),
		translator:        &runtimeVisionSpy{},
	}

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789/v1/chat/completions",
		strings.NewReader(`{"model":"client-model","messages":[{"role":"user","content":"hi"}]}`))
	request.Header.Set("Content-Type", "application/json")
	srv.handle(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	if got := recorder.Header().Get("x-ai-gateway-provider"); got != "healthy" {
		t.Errorf("x-ai-gateway-provider = %q, 期望 healthy", got)
	}
	if got := recorder.Header().Get("x-ai-gateway-attempts"); got != "1" {
		t.Errorf("x-ai-gateway-attempts = %q, 期望 1（禁用跳过不算一次尝试）", got)
	}

	logs := srv.metrics.Logs(metrics.LogFilter{Limit: 1})
	if len(logs) != 1 {
		t.Fatalf("请求日志 = %#v", logs)
	}
	if logs[0].Attempts != 1 {
		t.Errorf("Attempts = %d, 期望 1", logs[0].Attempts)
	}
	if !strings.Contains(logs[0].AttemptTrail, "stopped:provider_disabled") {
		t.Errorf("AttemptTrail = %q, 期望含 stopped:provider_disabled", logs[0].AttemptTrail)
	}
	if len(logs[0].AttemptDetails) != 2 {
		t.Fatalf("AttemptDetails 条数 = %d, 期望 2（跳过 + 真实尝试）: %#v", len(logs[0].AttemptDetails), logs[0].AttemptDetails)
	}
	skip := logs[0].AttemptDetails[0]
	if skip.Kind != "provider_disabled" || skip.Outcome != "skipped" || skip.Reason != "provider_disabled" {
		t.Errorf("跳过明细 = %#v", skip)
	}
	if skip.Provider != "stopped" || skip.TargetModel != "upstream-a" {
		t.Errorf("跳过明细未记住候选身份 = %#v", skip)
	}
	// 跳过没有真实尝试，不能占用 AttemptNumber：那个序号是给上游请求编号的。
	if skip.AttemptNumber != 0 {
		t.Errorf("跳过明细 AttemptNumber = %d, 期望 0", skip.AttemptNumber)
	}
}

func TestHandleDisabledTargetSkipsBeforeBreaker(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, openaiOKBody)
	}))
	defer upstream.Close()
	providers := map[string]*config.Provider{
		"a": {Name: "a", BaseURL: upstream.URL, Format: "openai"},
		"b": {Name: "b", BaseURL: upstream.URL, Format: "openai"},
	}
	route := config.Route{Match: "*", Targets: []config.Target{
		{Provider: "a", Model: "m1", Enabled: testBoolPtr(false)},
		{Provider: "b", Model: "m2"},
	}}
	failover := defaultTestFailover()
	*failover.MaxAttempts = 1
	srv := newFailoverTestServer(providers, route, upstream.Client(), failover)
	srv.breaker = breaker.New(breaker.Settings{Enabled: true, ConsecutiveFailures: 1, OpenMs: 60_000, HalfOpenProbes: 1})
	rec := postInference(srv, "/v1/chat/completions", `{"model":"client","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK || rec.Header().Get("x-ai-gateway-provider") != "b" || rec.Header().Get("x-ai-gateway-attempts") != "1" {
		t.Fatalf("跳过禁用候选后应只尝试第二个候选：%d，%v", rec.Code, rec.Header())
	}
	if _, ok := srv.breaker.Snapshot()["a"]; ok {
		t.Fatal("禁用候选不应上报熔断结果")
	}
	entry := srv.metrics.Logs(metrics.LogFilter{Limit: 1})[0]
	if entry.Attempts != 1 || !strings.Contains(entry.AttemptTrail, "a:target_disabled") || len(entry.AttemptDetails) != 2 {
		t.Fatalf("跳过轨迹或尝试次数错误：%+v", entry)
	}
	skip := entry.AttemptDetails[0]
	if skip.Kind != "target_disabled" || skip.Outcome != "skipped" || skip.Reason != "target_disabled" || skip.AttemptNumber != 0 ||
		skip.Provider != "a" || skip.TargetModel != "m1" || skip.ProviderFormat != "openai" || skip.StartedAt == "" {
		t.Fatalf("跳过明细错误：%+v", skip)
	}
}

func TestHandleAllTargetsDisabled(t *testing.T) {
	for _, tc := range []struct {
		name, secondReason string
		mixed              bool
	}{
		{"候选全部禁用", "target_disabled", false},
		{"候选和提供商分别禁用", "provider_disabled", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			providers := map[string]*config.Provider{
				"a": {Name: "a", Format: "openai", Enabled: testBoolPtr(!tc.mixed)},
				"b": {Name: "b", Format: "openai", Enabled: testBoolPtr(!tc.mixed)},
			}
			route := config.Route{Match: "*", Targets: []config.Target{
				{Provider: "a", Model: "m1", Enabled: testBoolPtr(false)},
				{Provider: "b", Model: "m2", Enabled: testBoolPtr(tc.mixed)},
			}}
			srv := newFailoverTestServer(providers, route, http.DefaultClient, defaultTestFailover())
			rec := postInference(srv, "/v1/chat/completions", `{"model":"client","messages":[{"role":"user","content":"hi"}]}`)
			if rec.Code != http.StatusServiceUnavailable || errorTypeOf(t, rec) != "all_candidates_disabled" || rec.Header().Get("retry-after") != "" {
				t.Fatalf("全禁用响应错误：%d，%s", rec.Code, rec.Body)
			}
			entry := srv.metrics.Logs(metrics.LogFilter{Limit: 1})[0]
			if entry.Attempts != 0 || !strings.Contains(entry.AttemptTrail, "a:target_disabled") || !strings.Contains(entry.AttemptTrail, "b:"+tc.secondReason) ||
				!strings.Contains(entry.Error, "候选已禁用") || strings.Contains(entry.Error, "Provider") != tc.mixed {
				t.Fatalf("禁用原因或尝试次数错误：%+v", entry)
			}
		})
	}
}

func TestDisabledTargetSkipsConversionAndVision(t *testing.T) {
	providers := map[string]*config.Provider{
		"p": {Name: "p", Format: "openai-responses"},
		"v": {Name: "v", Format: "openai"},
	}
	route := config.Route{
		Match:   "*",
		Targets: []config.Target{{Provider: "p", Model: "m", Enabled: testBoolPtr(false)}},
		Vision:  &config.Vision{Provider: "v", Model: "vision"},
	}
	srv := newFailoverTestServer(providers, route, http.DefaultClient, defaultTestFailover())
	spy := &runtimeVisionSpy{}
	srv.translator = spy
	// n=2 无法转为 Responses。无论协议是否兼容，禁用候选都应直接跳过。
	for _, n := range []int{1, 2} {
		body := fmt.Sprintf(`{"model":"client","n":%d,"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://images.example/a.png"}}]}]}`, n)
		rec := postInference(srv, "/v1/chat/completions", body)
		if rec.Code != http.StatusServiceUnavailable || errorTypeOf(t, rec) != "all_candidates_disabled" || spy.translateCalls != 0 {
			t.Fatalf("禁用候选不应触发协议转换或视觉翻译：%d，%s，翻译 %d 次", rec.Code, rec.Body, spy.translateCalls)
		}
	}
}

// TestHandleAllCandidatesDisabledReturns503 锁住 503 all_candidates_disabled 终态。
//
// 不带 retry-after 是有意的：人工禁用没有恢复时间，给个假秒数会让客户端按节奏空转重试。
func TestHandleAllCandidatesDisabledReturns503(t *testing.T) {
	off1 := &config.Provider{
		Name: "a", BaseURL: "http://127.0.0.1:1", Format: "openai",
		MaxConcurrent: 1, MaxQueueWait: 1000, Enabled: testBoolPtr(false),
	}
	off2 := &config.Provider{
		Name: "b", BaseURL: "http://127.0.0.1:1", Format: "openai",
		MaxConcurrent: 1, MaxQueueWait: 1000, Enabled: testBoolPtr(false),
	}
	srv := &server{
		cfg: &config.Config{
			Host: "127.0.0.1", Port: 7789,
			Timeout: 500, StreamActivityTimeout: 500,
			DirectMode: true, DirectTimeoutNoStream: 500, DirectTimeoutStreamHeader: 500, DirectTimeoutStreamActive: 500,
			Providers: map[string]*config.Provider{"a": off1, "b": off2},
			Routes: []config.Route{{Match: "*", Targets: []config.Target{
				{Provider: "a", Model: "m-a"},
				{Provider: "b", Model: "m-b"},
			}}},
		},
		qm:                queue.NewManager(),
		resolveHTTPClient: testClientResolver(http.DefaultClient),
		metrics:           metrics.NewCollector(10),
		providerHealth:    providerhealth.NewChecker(),
		translator:        &runtimeVisionSpy{},
	}

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789/v1/chat/completions",
		strings.NewReader(`{"model":"client-model","messages":[{"role":"user","content":"hi"}]}`))
	request.Header.Set("Content-Type", "application/json")
	srv.handle(recorder, request)

	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "all_candidates_disabled") {
		t.Errorf("响应体缺少 all_candidates_disabled: %s", recorder.Body.String())
	}
	if got := recorder.Header().Get("retry-after"); got != "" {
		t.Errorf("retry-after = %q, 人工禁用不应给恢复时间", got)
	}

	logs := srv.metrics.Logs(metrics.LogFilter{Limit: 1})
	if len(logs) != 1 {
		t.Fatalf("请求日志 = %#v", logs)
	}
	if logs[0].Attempts != 0 {
		t.Errorf("Attempts = %d, 期望 0", logs[0].Attempts)
	}
	if !strings.Contains(logs[0].AttemptTrail, "a:provider_disabled") ||
		!strings.Contains(logs[0].AttemptTrail, "b:provider_disabled") {
		t.Errorf("AttemptTrail = %q, 期望两个候选都留痕", logs[0].AttemptTrail)
	}
	if len(logs[0].AttemptDetails) != 2 {
		t.Errorf("AttemptDetails 条数 = %d, 期望 2: %#v", len(logs[0].AttemptDetails), logs[0].AttemptDetails)
	}
}

// TestHandleDisabledVisionProviderDegradesSoftly 锁住 vision provider 被禁用时的软降级。
//
// 请求必须成功（带原始图片块打到目标模型），同时每张图片记一次识别失败，
// 让这个降级在 /api/metrics 与运行异常区可见——否则用户禁用了 vision 却毫无提示，
// 只会看到目标模型答得莫名其妙。
func TestHandleDisabledVisionProviderDegradesSoftly(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-test","model":"upstream","choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer upstream.Close()

	primary := &config.Provider{Name: "primary", BaseURL: upstream.URL, Format: "openai", MaxConcurrent: 1, MaxQueueWait: 1000}
	visual := &config.Provider{
		Name: "visual", BaseURL: upstream.URL, Format: "openai",
		MaxConcurrent: 1, MaxQueueWait: 1000, Enabled: testBoolPtr(false),
	}
	spy := &runtimeVisionSpy{}
	srv := &server{
		cfg: &config.Config{
			Host: "127.0.0.1", Port: 7789,
			Timeout: 500, StreamActivityTimeout: 500,
			DirectMode: true, DirectTimeoutNoStream: 500, DirectTimeoutStreamHeader: 500, DirectTimeoutStreamActive: 500,
			Providers: map[string]*config.Provider{"primary": primary, "visual": visual},
			Routes: []config.Route{{
				Match: "*", Provider: "primary", Model: "upstream",
				Vision: &config.Vision{Provider: "visual", Model: "vision-model"},
			}},
		},
		qm:                queue.NewManager(),
		resolveHTTPClient: testClientResolver(upstream.Client()),
		metrics:           metrics.NewCollector(10),
		providerHealth:    providerhealth.NewChecker(),
		translator:        spy,
	}

	recorder := httptest.NewRecorder()
	body := `{"model":"client-model","messages":[{"role":"user","content":[` +
		`{"type":"image_url","image_url":{"url":"https://images.example/a.png"}},` +
		`{"type":"image_url","image_url":{"url":"https://images.example/b.png"}}]}]}`
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789/v1/chat/completions", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	srv.handle(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("vision 禁用不应影响请求成败，status/body = %d/%s", recorder.Code, recorder.Body.String())
	}
	// 禁用意味着完全不调用视觉模型，一次上游翻译都不该发生。
	if spy.translateCalls != 0 {
		t.Errorf("vision provider 已禁用却调用了翻译器 %d 次", spy.translateCalls)
	}

	logs := srv.metrics.Logs(metrics.LogFilter{Limit: 1})
	if len(logs) != 1 {
		t.Fatalf("请求日志 = %#v", logs)
	}
	if logs[0].Vision {
		t.Errorf("Vision = true，禁用时不该标记为「已启用视觉」")
	}
	if logs[0].VisionImages != 2 || logs[0].VisionFailed != 2 {
		t.Errorf("VisionImages/VisionFailed = %d/%d, 期望 2/2", logs[0].VisionImages, logs[0].VisionFailed)
	}
	if logs[0].VisionCached != 0 || logs[0].VisionRecognized != 0 {
		t.Errorf("禁用时不该有缓存命中或识别成功 = %#v", logs[0])
	}
	if logs[0].VisionFailCategory != "other" || logs[0].VisionFailMessage == "" {
		t.Errorf("失败分类/说明 = %q/%q", logs[0].VisionFailCategory, logs[0].VisionFailMessage)
	}
}

// TestForwardAttemptStripsUnsupportedCodexFields 覆盖 authType=chatgptOAuth 候选的
// 请求体裁剪，重点是**两条构造路径都要覆盖**：透传路径（客户端也是 openai-responses）
// 直接浅拷贝 rawBody，完全不经过 converter 的字段放行名单，是最容易漏掉的一半。
//
// 用假 OAuth 账户 + 假上游，不接触真实 chatgpt.com，也不读 data/chatgpt-accounts.json。
func TestForwardAttemptStripsUnsupportedCodexFields(t *testing.T) {
	// setup 起一个记录请求体的假上游，并造一个带假账户的 OAuth 管理器。
	setup := func(t *testing.T) (*server, *config.Provider, chan map[string]any) {
		t.Helper()
		bodies := make(chan map[string]any, 4)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			bodies <- body
			if _, ok := body["input"].([]any); !ok {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"detail":"Input must be a list"}`)
				return
			}
			w.Header().Set("content-type", "text/event-stream")
			_, _ = io.WriteString(w, "event: response.completed\n"+
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"status\":\"completed\",\"output\":[]}}\n\n")
		}))
		t.Cleanup(upstream.Close)

		mgr, err := chatgptauth.New(filepath.Join(t.TempDir(), "accounts.json"), http.DefaultClient)
		if err != nil {
			t.Fatalf("新建账户管理器: %v", err)
		}
		// refresh_token 留空 + expires_at 在未来：AccessToken 直接返回，不发刷新请求。
		if _, err := mgr.Import([]byte(`[{"access_token":"fake-token","account_id":"acc_fake",`+
			`"expires_at":"2035-01-01T00:00:00Z"}]`), false); err != nil {
			t.Fatalf("导入假账户: %v", err)
		}
		views := mgr.List(nil)
		if len(views) != 1 {
			t.Fatalf("假账户数 = %d，期望 1", len(views))
		}

		provider := &config.Provider{
			Name: "codex", BaseURL: upstream.URL, Format: "openai-responses",
			AuthType: "chatgptOAuth", AccountID: views[0].ID,
		}
		srv := &server{chatgptAuth: mgr, resolveHTTPClient: testClientResolver(http.DefaultClient)}
		return srv, provider, bodies
	}

	// run 补全 forwardAttemptInput 的公共字段并执行一次尝试。
	run := func(t *testing.T, srv *server, provider *config.Provider, in forwardAttemptInput) forwardAttemptOutcome {
		t.Helper()
		in.cfg = &config.Config{
			DirectMode: true,
			// DirectMode 下 timeoutMs 取 DirectTimeoutNoStream，为 0 会让 context 立即过期。
			DirectTimeoutNoStream:     5000,
			DirectTimeoutStreamHeader: 5000,
			DirectTimeoutStreamActive: 5000,
		}
		in.start = time.Now()
		in.reqID = "r-test"
		in.originalModel = "gpt-6-luna"
		in.candidate = router.Candidate{Provider: provider, TargetModel: "gpt-6-luna"}
		in.attemptNo = 1
		in.httpAttemptNo = 1
		request := httptest.NewRequest(http.MethodPost, "http://client.test/v1/messages", nil)
		return srv.forwardAttempt(httptest.NewRecorder(), request, in)
	}

	recvBody := func(t *testing.T, ch chan map[string]any) map[string]any {
		t.Helper()
		select {
		case body := <-ch:
			return body
		case <-time.After(5 * time.Second):
			t.Fatal("上游未收到请求")
			return nil
		}
	}

	assertStripped := func(t *testing.T, body map[string]any) {
		t.Helper()
		for _, key := range []string{"metadata", "temperature", "top_p", "safety_identifier", "background", "truncation"} {
			if _, exists := body[key]; exists {
				t.Fatalf("上游请求体不应含 %q: %#v", key, body)
			}
		}
		if body["model"] != "gpt-6-luna" {
			t.Fatalf("model 应保留，实际 %#v", body["model"])
		}
		if body["stream"] != true || body["store"] != false {
			t.Fatalf("codex 端点应强制 stream=true / store=false，实际 %#v / %#v", body["stream"], body["store"])
		}
	}

	t.Run("跨格式路径剔除被拒字段", func(t *testing.T) {
		srv, provider, bodies := setup(t)
		raw := map[string]any{
			"model": "gpt-6-luna", "max_tokens": 64, "system": "sys",
			"metadata":    map[string]any{"user_id": "u"},
			"temperature": 0.7, "top_p": 0.9,
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		}
		detail := metrics.AttemptDetail{}
		reqLog := metrics.RequestLog{}
		run(t, srv, provider, forwardAttemptInput{
			clientFormat: "anthropic",
			internal:     converter.FromAnthropic(raw),
			rawBody:      raw,
			reqLog:       &reqLog,
			detail:       &detail,
		})
		assertStripped(t, recvBody(t, bodies))
	})

	t.Run("透传路径将字符串 input 转为单条消息且不污染后续候选", func(t *testing.T) {
		srv, provider, bodies := setup(t)
		const text = " 你好\n第二行 "
		raw := map[string]any{"model": "gpt-6-luna", "input": text, "stream": false}
		detail := &metrics.AttemptDetail{}
		run(t, srv, provider, forwardAttemptInput{
			clientFormat: "openai-responses",
			internal:     converter.FromOpenAIResponses(raw),
			rawBody:      raw,
			reqLog:       &metrics.RequestLog{},
			detail:       detail,
		})
		if detail.UpstreamStatus != http.StatusOK {
			t.Fatalf("上游返回 %d: %s", detail.UpstreamStatus, detail.ErrorBody)
		}
		body := recvBody(t, bodies)
		assertStripped(t, body)
		want := []any{map[string]any{
			"type": "message", "role": "user",
			"content": []any{map[string]any{"type": "input_text", "text": text}},
		}}
		if !reflect.DeepEqual(body["input"], want) {
			t.Fatalf("上游 input = %#v，期望 %#v", body["input"], want)
		}
		if raw["input"] != text {
			t.Fatalf("后续候选应仍收到原始字符串，实际 %#v", raw["input"])
		}
	})

	t.Run("透传路径剔除被拒字段与 input item id 且不污染 rawBody", func(t *testing.T) {
		srv, provider, bodies := setup(t)
		origReasoning := map[string]any{
			"id":      "rs_869dda0d939ce1846b527548",
			"type":    "reasoning",
			"summary": []any{map[string]any{"type": "summary_text", "text": "step"}},
		}
		origCall := map[string]any{
			"id":        "fc_001",
			"type":      "function_call",
			"call_id":   "call_001",
			"name":      "lookup",
			"arguments": `{}`,
		}
		raw := map[string]any{
			"model": "gpt-6-luna", "stream": false,
			"input": []any{
				map[string]any{
					"id":   "msg_001",
					"type": "message", "role": "user",
					"content": []any{map[string]any{"type": "input_text", "text": "hi"}},
				},
				origReasoning,
				origCall,
			},
			"metadata":    map[string]any{"user_id": "u"},
			"temperature": 0.7, "top_p": 0.9,
		}
		detail := metrics.AttemptDetail{}
		reqLog := metrics.RequestLog{}
		run(t, srv, provider, forwardAttemptInput{
			clientFormat: "openai-responses",
			internal:     converter.FromOpenAIResponses(raw),
			rawBody:      raw,
			reqLog:       &reqLog,
			detail:       &detail,
		})
		body := recvBody(t, bodies)
		assertStripped(t, body)
		sentInput, ok := body["input"].([]any)
		if !ok || len(sentInput) != 3 {
			t.Fatalf("上游应收到 3 条 input，实际 %#v", body["input"])
		}
		for i, entry := range sentInput {
			item := entry.(map[string]any)
			if _, exists := item["id"]; exists {
				t.Fatalf("input[%d] 不应携带 id: %#v", i, item)
			}
		}
		if sentInput[2].(map[string]any)["call_id"] != "call_001" {
			t.Fatalf("function_call.call_id 应保留，实际 %#v", sentInput[2])
		}
		if origReasoning["id"] != "rs_869dda0d939ce1846b527548" || origCall["id"] != "fc_001" {
			t.Fatalf("透传路径不得污染 rawBody 中的 input item")
		}
	})

	t.Run("会话状态字段触发 build_error 且不发起请求", func(t *testing.T) {
		for _, key := range []string{"previous_response_id", "conversation", "prompt"} {
			t.Run(key, func(t *testing.T) {
				srv, provider, bodies := setup(t)
				raw := map[string]any{
					"model": "gpt-6-luna", "stream": false,
					"input": []any{map[string]any{
						"type": "message", "role": "user",
						"content": []any{map[string]any{"type": "input_text", "text": "hi"}},
					}},
					key: "sentinel",
				}
				detail := metrics.AttemptDetail{}
				reqLog := metrics.RequestLog{}
				outcome := run(t, srv, provider, forwardAttemptInput{
					clientFormat: "openai-responses",
					internal:     converter.FromOpenAIResponses(raw),
					rawBody:      raw,
					reqLog:       &reqLog,
					detail:       &detail,
				})
				if outcome.buildErr == "" {
					t.Fatalf("期望 build_error，实际 %#v", outcome)
				}
				if !strings.Contains(outcome.buildErr, key) {
					t.Fatalf("build_error 应提到 %q，实际 %q", key, outcome.buildErr)
				}
				if detail.Outcome != "build_error" || detail.Reason != "conversion_error" {
					t.Fatalf("明细 = %s/%s，期望 build_error/conversion_error", detail.Outcome, detail.Reason)
				}
				select {
				case body := <-bodies:
					t.Fatalf("不应发起上游请求，实际收到 %#v", body)
				default:
				}
			})
		}
	})
}

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ai-gateway/internal/config"
	"ai-gateway/internal/keypool"
	"ai-gateway/internal/providerhealth"
)

func TestProviderModelsFormatValidationBeforeNetwork(t *testing.T) {
	for _, tc := range []struct {
		name, authType, format, provider string
		status                           int
	}{
		{"非法协议", "", "unknown", "models", http.StatusBadRequest},
		{"空格不是继承", "", "%20", "models", http.StatusBadRequest},
		{"OAuth拒绝跨协议", "chatgptOAuth", "gemini", "models", http.StatusBadRequest},
		{"不存在保持404", "", "unknown", "missing", http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
			}))
			defer upstream.Close()
			srv := newBoundaryTestServer()
			srv.cfg = &config.Config{Providers: map[string]*config.Provider{"models": {
				Format: "openai-responses", AuthType: tc.authType, BaseURL: upstream.URL, APIKey: "test-key",
			}}}
			rec := httptest.NewRecorder()
			srv.handleProviderModels(rec, httptest.NewRequest(http.MethodGet, "/api/providers/models?provider="+tc.provider+"&format="+tc.format, nil))
			if rec.Code != tc.status || calls.Load() != 0 {
				t.Fatalf("响应=%d/%s，出网次数=%d", rec.Code, rec.Body.String(), calls.Load())
			}
		})
	}
}

func TestProviderModelsFormatOverrideIsolation(t *testing.T) {
	var received []http.Header
	var paths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received = append(received, r.Header.Clone())
		paths = append(paths, r.URL.RequestURI())
		if r.ContentLength > 0 {
			t.Error("模型查询不应发送全局请求体")
		}
		if r.URL.Path == "/v1beta/models" {
			if r.URL.Query().Get("pageToken") == "next" {
				_, _ = w.Write([]byte(`{"models":[{"name":"models/gemini-second","supportedGenerationMethods":["generateContent"]}]}`))
			} else {
				_, _ = w.Write([]byte(`{"models":[{"name":"models/gemini-first","supportedGenerationMethods":["generateContent"]}],"nextPageToken":"next"}`))
			}
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"default-model"}]}`))
	}))
	defer upstream.Close()
	provider := &config.Provider{Format: "openai", BaseURL: upstream.URL, APIKey: "test-key", UserAgent: "provider-agent",
		ExtraHeaders: map[string]string{"X-Provider-Only": "private"}, ExtraBody: map[string]any{"private": true}}
	disabled := false
	srv := newBoundaryTestServer()
	srv.cfg = &config.Config{
		Providers:       map[string]*config.Provider{"models": provider},
		GlobalUserAgent: &config.GlobalUserAgents{Gemini: "gemini-global-agent"},
		GlobalUpstreamExtras: &config.GlobalUpstreamExtras{Gemini: &config.UpstreamExtras{
			Headers: map[string]string{"X-Global": "gemini", "X-Disabled": "hidden"}, DisabledHeaders: []string{"X-Disabled"},
			Body: map[string]any{"generationConfig": map[string]any{"temperature": 1}},
		}},
	}
	srv.resolveHTTPClient = testClientResolver(upstream.Client())
	for _, format := range []string{"", "openai", "gemini", "openai"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/providers/models?provider=models&format="+format, nil)
		req.Header.Set("User-Agent", "browser-agent")
		srv.handleProviderModels(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("协议 %q 响应=%d/%s", format, rec.Code, rec.Body.String())
		}
		if format == "gemini" && (!strings.Contains(rec.Body.String(), "gemini-first") || !strings.Contains(rec.Body.String(), "gemini-second") || strings.Contains(rec.Body.String(), "default-model")) {
			t.Fatalf("跨协议目录或分页错误：%s", rec.Body.String())
		}
	}
	if len(received) != 5 || paths[2] != "/v1beta/models" || paths[3] != "/v1beta/models?pageToken=next" {
		t.Fatalf("实际查询路径=%v", paths)
	}
	for index, headers := range received {
		if index == 2 || index == 3 {
			if headers.Get("User-Agent") != "gemini-global-agent" || headers.Get("X-Global") != "gemini" || headers.Get("X-Provider-Only") != "" || headers.Get("X-Disabled") != "" || headers.Get("X-Goog-Api-Key") != "test-key" || headers.Get("Authorization") != "" {
				t.Fatalf("跨协议请求头隔离失败：%v", headers)
			}
		} else if headers.Get("User-Agent") != "provider-agent" || headers.Get("X-Provider-Only") != "private" || headers.Get("Authorization") != "Bearer test-key" || headers.Get("X-Global") != "" {
			t.Fatalf("默认／同协议行为变化：%v", headers)
		}
	}
	srv.cfg.GlobalUserAgentEnabled = &config.GlobalUserAgentEnablement{Gemini: &disabled}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/providers/models?provider=models&format=gemini", nil)
	req.Header.Set("User-Agent", "browser-agent")
	srv.handleProviderModels(rec, req)
	if rec.Code != http.StatusOK || received[len(received)-1].Get("User-Agent") != "Go-http-client/1.1" {
		t.Fatalf("禁用全局 UA 后不应转发浏览器 UA：%d，%v", rec.Code, received[len(received)-1])
	}
	p, err := srv.providerModelsSnapshot("models", "gemini")
	if err != nil || p.UserAgent != "" || len(p.ExtraBody) != 0 {
		t.Fatalf("跨协议快照没有隔离请求体或遵守 UA 开关：%+v，%v", p, err)
	}
	if provider.Format != "openai" || provider.UserAgent != "provider-agent" || provider.ExtraBody["private"] != true || provider.ExtraHeaders["X-Provider-Only"] != "private" {
		t.Fatalf("查询修改了保存配置：%+v", provider)
	}
	if providerCatalogConnection(provider) == providerCatalogConnection(p) {
		t.Fatal("不同有效协议的目录连接指纹不应相同")
	}
}

func TestProviderModelsOverrideSharesKeyCooldown(t *testing.T) {
	var received []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received = append(received, r.Header.Get("X-Api-Key"))
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer upstream.Close()
	provider := modelsTestProvider(upstream.URL)
	cfg := &config.Config{Providers: map[string]*config.Provider{"models": provider}}
	pool := keypool.New(nil)
	pool.Reconcile(cfg)
	primary, _ := pool.Select("models", provider, nil)
	if primary == nil {
		t.Fatal("未取得首个密钥")
	}
	pool.Report(primary, http.StatusTooManyRequests, time.Minute)
	srv := newBoundaryTestServer()
	srv.cfg = cfg
	srv.keyPool = pool
	srv.resolveHTTPClient = testClientResolver(upstream.Client())
	rec := httptest.NewRecorder()
	srv.handleProviderModels(rec, httptest.NewRequest(http.MethodGet, "/api/providers/models?provider=models&format=anthropic", nil))
	if rec.Code != http.StatusBadGateway || !reflect.DeepEqual(received, []string{"models-backup-test-secret"}) {
		t.Fatalf("跨协议查询未共享冷却：%d/%s，密钥=%v", rec.Code, rec.Body.String(), received)
	}
	backup, _ := pool.Select("models", provider, nil)
	if backup == nil || backup.Key.ID != "backup" {
		t.Fatalf("查询失败不得更新冷却或重置原有冷却：%+v", backup)
	}
}

func TestProviderModelsUsesBackupAfterPrimary401(t *testing.T) {
	var received []string
	var receivedMu sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Authorization")
		receivedMu.Lock()
		received = append(received, key)
		receivedMu.Unlock()
		if key == "Bearer models-primary-test-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"model-a"}]}`))
	}))
	defer upstream.Close()

	provider := modelsTestProvider(upstream.URL)
	pool := keypool.New(nil)
	cfg := &config.Config{Providers: map[string]*config.Provider{"models": provider}}
	pool.Reconcile(cfg)
	srv := newBoundaryTestServer()
	srv.cfg = cfg
	srv.keyPool = pool
	srv.resolveHTTPClient = testClientResolver(upstream.Client())

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/api/providers/models?provider=models", nil)
	srv.handleProviderModels(recorder, request)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "model-a") {
		t.Fatalf("模型查询结果 = %d/%s", recorder.Code, recorder.Body.String())
	}
	want := []string{"Bearer models-primary-test-secret", "Bearer models-backup-test-secret"}
	receivedMu.Lock()
	gotKeys := append([]string(nil), received...)
	receivedMu.Unlock()
	if len(gotKeys) != len(want) || gotKeys[0] != want[0] || gotKeys[1] != want[1] {
		t.Fatalf("上游密钥顺序 = %#v，期望 %#v", gotKeys, want)
	}
	if ticket, _ := pool.Select("models", provider, nil); ticket == nil || ticket.Key.ID != "primary" {
		t.Fatalf("模型查询不应更新冷却，后续首选密钥 = %#v", ticket)
	}
}

func TestProviderModelsAllCoolingReturns503(t *testing.T) {
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	provider := modelsTestProvider(upstream.URL)
	pool := keypool.New(nil)
	cfg := &config.Config{Providers: map[string]*config.Provider{"models": provider}}
	pool.Reconcile(cfg)
	excluded := make(map[string]struct{})
	for range provider.APIKeys {
		ticket, _ := pool.Select("models", provider, excluded)
		if ticket == nil {
			t.Fatal("未取得用于设置冷却的密钥 ticket")
		}
		pool.Report(ticket, http.StatusTooManyRequests, time.Minute)
		excluded[ticket.Key.ID] = struct{}{}
	}
	srv := newBoundaryTestServer()
	srv.cfg = cfg
	srv.keyPool = pool
	srv.resolveHTTPClient = testClientResolver(upstream.Client())

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7789/api/providers/models?provider=models", nil)
	srv.handleProviderModels(recorder, request)
	var body struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusServiceUnavailable || body.Error.Type != "no_selectable_provider_key" {
		t.Fatalf("全部冷却响应 = %d/%s", recorder.Code, recorder.Body.String())
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("全部冷却时仍向上游发送 %d 次请求", got)
	}
}

func TestProviderProbeTestKeyIDOnlyTestsSelectedKeyAndKeepsCooldown(t *testing.T) {
	var received []string
	var receivedMu sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedMu.Lock()
		received = append(received, r.Header.Get("Authorization"))
		receivedMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	now := time.Date(2026, time.October, 31, 0, 0, 0, 0, time.UTC)
	pool := keypool.New(func() time.Time { return now })
	provider := &config.Provider{
		Name:    "saved",
		BaseURL: upstream.URL,
		Format:  "openai",
		APIKeys: []config.ProviderKey{
			{ID: "primary", Value: "probe-primary-test-secret"},
			{ID: "selected", Value: "probe-selected-test-secret"},
		},
	}
	cfg := &config.Config{Providers: map[string]*config.Provider{"saved": provider}}
	pool.Reconcile(cfg)
	primary, _ := pool.Select("saved", provider, nil)
	selected, _ := pool.Select("saved", provider, map[string]struct{}{"primary": {}})
	if primary == nil || selected == nil {
		t.Fatal("未取得用于准备冷却的密钥 ticket")
	}
	pool.Report(selected, http.StatusTooManyRequests, time.Minute)
	disabled := false
	provider.APIKeys[1].Enabled = &disabled
	pool.Reconcile(cfg)
	before := pool.Snapshot(cfg)

	srv := newBoundaryTestServer()
	srv.cfg = cfg
	srv.keyPool = pool
	srv.providerHealth = providerhealth.NewChecker()
	srv.resolveHTTPClient = testClientResolver(upstream.Client())
	recorder := callProviderProbe(t, srv, map[string]any{
		"name": "saved", "baseUrl": upstream.URL, "format": "openai",
		"apiKeys": []map[string]any{
			{"id": "primary", "value": config.APIKeyKeepSentinel},
			{"id": "selected", "value": config.APIKeyKeepSentinel, "enabled": false},
		},
		"testKeyId": "selected",
	})
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"status":"ok"`) {
		t.Fatalf("指定密钥探测 = %d/%s", recorder.Code, recorder.Body.String())
	}
	receivedMu.Lock()
	gotRequests := append([]string(nil), received...)
	receivedMu.Unlock()
	if len(gotRequests) != 1 || gotRequests[0] != "Bearer probe-selected-test-secret" {
		t.Fatalf("testKeyId 探测请求 = %#v，期望只请求指定密钥", gotRequests)
	}
	if after := pool.Snapshot(cfg); !reflect.DeepEqual(after, before) {
		t.Fatalf("连接测试改变了冷却状态：before=%#v after=%#v", before, after)
	}
}

func TestProviderProbeRejectsUnknownKeySentinelIdentity(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	srv, _ := newProbeTestServer(upstream)

	recorder := callProviderProbe(t, srv, map[string]any{
		"name": "saved", "baseUrl": upstream.URL, "format": "openai",
		"apiKeys": []map[string]any{{"id": "missing", "value": config.APIKeyKeepSentinel}},
	})
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "没有该身份的已存密钥") {
		t.Fatalf("未知身份 sentinel 响应 = %d/%s", recorder.Code, recorder.Body.String())
	}
}

func TestProviderProbeRedactsEverySubmittedKeyFromError(t *testing.T) {
	const first = "probe-redact-first-test-secret"
	const second = "probe-redact-second-test-secret"
	srv := newBoundaryTestServer()
	srv.providerHealth = providerhealth.NewChecker()
	srv.resolveHTTPClient = func(string) (*http.Client, error) {
		return nil, fmt.Errorf("探测错误回显 %s 与 %s", first, second)
	}
	recorder := callProviderProbe(t, srv, map[string]any{
		"name": "temporary", "baseUrl": "https://probe.example", "format": "openai",
		"apiKeys": []map[string]any{
			{"id": "first", "value": first},
			{"id": "second", "value": second},
		},
		"testKeyId": "first",
	})
	if recorder.Code != http.StatusOK {
		t.Fatalf("连接测试状态 = %d/%s", recorder.Code, recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), first) || strings.Contains(recorder.Body.String(), second) {
		t.Fatalf("连接测试错误消息泄漏密钥明文：%s", recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), config.APIKeyKeepSentinel) {
		t.Fatalf("连接测试错误消息未显示 sentinel：%s", recorder.Body.String())
	}
}

func TestProviderProbeListSentinelInheritsStoredSingleKey(t *testing.T) {
	var received string
	var receivedMu sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedMu.Lock()
		received = r.Header.Get("Authorization")
		receivedMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	srv := newBoundaryTestServer()
	srv.cfg.Providers["saved"] = &config.Provider{
		Name: "saved", BaseURL: upstream.URL, Format: "openai", APIKey: "probe-single-test-secret",
	}
	srv.providerHealth = providerhealth.NewChecker()
	srv.resolveHTTPClient = testClientResolver(upstream.Client())
	recorder := callProviderProbe(t, srv, map[string]any{
		"name": "saved", "baseUrl": upstream.URL, "format": "openai",
		"apiKeys": []map[string]any{{"id": "converted", "value": config.APIKeyKeepSentinel}},
	})
	receivedMu.Lock()
	gotAuth := received
	receivedMu.Unlock()
	if recorder.Code != http.StatusOK || gotAuth != "Bearer probe-single-test-secret" {
		t.Fatalf("旧单值 sentinel 转列表探测 = %d/%s，Authorization=%q", recorder.Code, recorder.Body.String(), gotAuth)
	}
}

func modelsTestProvider(baseURL string) *config.Provider {
	return &config.Provider{
		Name:    "models",
		BaseURL: baseURL,
		Format:  "openai",
		APIKeys: []config.ProviderKey{
			{ID: "primary", Value: "models-primary-test-secret"},
			{ID: "backup", Value: "models-backup-test-secret"},
		},
	}
}

func newProbeTestServer(upstream *httptest.Server) (*server, *keypool.Pool) {
	provider := &config.Provider{
		Name: "saved", BaseURL: upstream.URL, Format: "openai",
		APIKeys: []config.ProviderKey{{ID: "existing", Value: "probe-existing-test-secret"}},
	}
	pool := keypool.New(nil)
	cfg := &config.Config{Providers: map[string]*config.Provider{"saved": provider}}
	pool.Reconcile(cfg)
	srv := newBoundaryTestServer()
	srv.cfg = cfg
	srv.keyPool = pool
	srv.providerHealth = providerhealth.NewChecker()
	srv.resolveHTTPClient = testClientResolver(upstream.Client())
	return srv, pool
}

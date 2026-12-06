package main

import (
	"ai-gateway/internal/config"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProviderModelsHeaderInheritance(t *testing.T) {
	var received http.Header
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		received = r.Header.Clone()
		if r.ContentLength > 0 {
			t.Error("目录不应发送请求体")
		}
		_, _ = w.Write([]byte(`{"models":[{"name":"models/test","supportedGenerationMethods":["generateContent"]}]}`))
	}))
	defer upstream.Close()
	srv := newBoundaryTestServer()
	provider := &config.Provider{Format: "anthropic", BaseURL: upstream.URL, APIKey: "test-key", UserAgent: "provider-agent", ExtraHeaders: map[string]string{"x-shared": "provider"}}
	srv.cfg = &config.Config{Providers: map[string]*config.Provider{"p": provider}, GlobalUserAgent: &config.GlobalUserAgents{Gemini: "global-agent"}, GlobalUpstreamExtras: &config.GlobalUpstreamExtras{Gemini: &config.UpstreamExtras{Headers: map[string]string{"X-Shared": "global", "X-Global": "present"}}}}
	srv.resolveHTTPClient = testClientResolver(upstream.Client())
	for _, inherit := range []string{"true", "false"} {
		rec := httptest.NewRecorder()
		srv.handleProviderModels(rec, httptest.NewRequest("GET", "/api/providers/models?provider=p&format=gemini&inheritProviderHeaders="+inherit, nil))
		if rec.Code != 200 {
			t.Fatalf("查询失败：%d %s", rec.Code, rec.Body.String())
		}
		wantUA, wantHeader := "global-agent", "global"
		if inherit == "true" {
			wantUA, wantHeader = "provider-agent", "provider"
		}
		if received.Get("User-Agent") != wantUA || received.Get("X-Shared") != wantHeader || received.Get("X-Global") != "present" || received.Get("X-Goog-Api-Key") != "test-key" || received.Get("Authorization") != "" {
			t.Fatalf("请求头错误：%v", received)
		}
	}
	for _, value := range []string{"", "1", "yes", "true&inheritProviderHeaders=false"} {
		before := calls
		rec := httptest.NewRecorder()
		srv.handleProviderModels(rec, httptest.NewRequest("GET", "/api/providers/models?provider=p&format=gemini&inheritProviderHeaders="+value, nil))
		if rec.Code != 400 || calls != before {
			t.Fatalf("非法参数不应出网：%q %d", value, rec.Code)
		}
	}
	provider.UserAgent = ""
	p, err := srv.providerModelsSnapshot("p", "gemini", true)
	if err != nil || p.UserAgent != "global-agent" {
		t.Fatal("空提供商 UA 应回退到全局 UA")
	}
	if provider.ExtraHeaders["x-shared"] != "provider" || len(provider.ExtraHeaders) != 1 {
		t.Fatal("保存配置被修改")
	}
}

func TestGenerationProviderInheritance(t *testing.T) {
	for _, headers := range []bool{false, true} {
		for _, body := range []bool{false, true} {
			var captured globalExtrasCapture
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				captured = captureGlobalExtrasRequest(t, r)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(openaiOKBody))
			}))
			provider := &config.Provider{Name: "p", BaseURL: upstream.URL, Format: "anthropic", APIKey: "test-key", UserAgent: "provider-agent", ExtraHeaders: map[string]string{"X-Provider": "present"}, ExtraBody: map[string]any{"provider_only": true}, MaxConcurrent: 1, MaxQueueWait: 1000}
			route := config.Route{Match: "*", Targets: []config.Target{{Provider: "p", Model: "m", Format: "openai", InheritProviderHeaders: headers, InheritProviderBody: body}}}
			srv := newFailoverTestServer(map[string]*config.Provider{"p": provider}, route, upstream.Client(), defaultTestFailover())
			srv.cfg.GlobalUserAgent = &config.GlobalUserAgents{OpenAI: "global-agent"}
			rec := httptest.NewRecorder()
			req := httptest.NewRequest("POST", "http://127.0.0.1:7789/v1/messages", strings.NewReader(anthropicReqBody))
			req.Header.Set("Content-Type", "application/json")
			srv.handle(rec, req)
			upstream.Close()
			if rec.Code != 200 {
				t.Fatalf("生成失败：%d %s", rec.Code, rec.Body.String())
			}
			wantUA := "global-agent"
			if headers {
				wantUA = "provider-agent"
			}
			if captured.header.Get("User-Agent") != wantUA || (captured.header.Get("X-Provider") != "") != headers || (captured.body["provider_only"] != nil) != body || captured.path != "/v1/chat/completions" {
				t.Fatalf("生成继承错误：头=%v 体=%v %+v", headers, body, captured)
			}
		}
	}
}

package proxy

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"ai-gateway/internal/config"
)

func TestResponsesClientMetadataHeaders(t *testing.T) {
	names := []string{"session-id", "thread-id", "x-client-request-id", "x-codex-window-id", "x-codex-turn-metadata", "x-codex-exclude", "x-codex-exclude-stream-fields"}
	for _, tc := range []struct {
		name, client, upstream string
		nilRequest, oauth      bool
		preserve               bool
	}{
		{name: "同协议", client: "openai-responses", upstream: "openai-responses", preserve: true},
		{name: "Anthropic转入", client: "anthropic", upstream: "openai-responses"},
		{name: "Chat转入", client: "openai-chat", upstream: "openai-responses"},
		{name: "Responses转出", client: "openai-responses", upstream: "openai"},
		{name: "缺少客户端请求", client: "openai-responses", upstream: "openai-responses", nilRequest: true},
		{name: "OAuth同协议", client: "openai-responses", upstream: "openai-responses", oauth: true, preserve: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := httptest.NewRequest(http.MethodPost, "http://localhost/v1/responses", nil)
			extras := map[string]string{}
			globals := map[string]string{}
			for _, name := range names {
				client.Header.Add(name, "client-first")
				client.Header.Add(name, "client-second")
				extras[name] = "provider"
				globals[name] = "global"
			}
			client.Header.Set("Authorization", "Bearer client-secret")
			client.Header.Set("Cookie", "private-cookie")
			client.Header.Set("X-Codex-Unknown", "private-metadata")
			client.Header.Set("User-Agent", "client-agent")
			original := client.Header.Clone()
			opts := &Options{ClientReq: client, ClientFormat: tc.client, Provider: &config.Provider{Format: tc.upstream, APIKey: "provider-key", UserAgent: "provider-agent", ExtraHeaders: extras}, GlobalHeaders: globals, OAuthAccessToken: "oauth-key", ChatGPTAccountID: "account"}
			if tc.nilRequest {
				opts.ClientReq = nil
			}
			if tc.oauth {
				opts.Provider.AuthType = "chatgptOAuth"
			}
			req := httptest.NewRequest(http.MethodPost, "http://localhost/upstream", nil)
			setRequestHeaders(req, opts, "client-agent")
			for _, name := range names {
				want := []string{"provider"}
				if tc.preserve {
					want = []string{"client-first", "client-second"}
				}
				if got := req.Header.Values(name); !reflect.DeepEqual(got, want) {
					t.Errorf("%s = %v，期望 %v", name, got, want)
				}
			}
			wantAuth := "Bearer provider-key"
			if tc.oauth {
				wantAuth = "Bearer oauth-key"
			}
			if req.Header.Get("Authorization") != wantAuth || req.Header.Get("User-Agent") != "provider-agent" {
				t.Fatal("元数据转发改变了鉴权或 UA 优先级")
			}
			if req.Header.Get("Cookie") != "" || req.Header.Get("X-Codex-Unknown") != "" {
				t.Fatal("转发了白名单外的客户端头")
			}
			if !reflect.DeepEqual(client.Header, original) {
				t.Fatal("修改了原始客户端请求头")
			}
			req.Header.Set("Session-Id", "changed")
			if !reflect.DeepEqual(client.Header, original) {
				t.Fatal("出站头与入站头共享可变数据")
			}
		})
	}
	t.Run("不生成缺失元数据", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://localhost/upstream", nil)
		opts := &Options{ClientReq: httptest.NewRequest(http.MethodPost, "http://localhost/v1/responses", nil), ClientFormat: "openai-responses", Provider: &config.Provider{Format: "openai-responses"}}
		setRequestHeaders(req, opts, "")
		for _, name := range names {
			if len(req.Header.Values(name)) != 0 {
				t.Errorf("凭空生成 %s", name)
			}
		}
	})
}

func TestForwardResponsesMetadataReachesUpstream(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		name := "非流式"
		if streaming {
			name = "流式"
		}
		t.Run(name, func(t *testing.T) {
			seen := false
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Session-Id") != "real-session" || r.Header.Get("X-Codex-Turn-Metadata") != "real-turn" {
					t.Error("真实客户端元数据没有到达假上游")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"本地测试终态"}}`))
			}))
			defer upstream.Close()
			opts := forwardTestOptions(upstream, httptest.NewRecorder(), "openai-responses", "openai-responses", streaming, 500, 500)
			opts.ClientReq.Header.Set("Session-Id", "real-session")
			opts.ClientReq.Header.Set("X-Codex-Turn-Metadata", "real-turn")
			opts.Provider.ExtraHeaders = map[string]string{"session-id": "static-session"}
			opts.OnBeforeRequest = func(_, _ string, h http.Header, _ []byte) {
				seen = true
				if h.Get("Session-Id") != "real-session" {
					t.Error("采集回调没有看到最终元数据")
				}
			}
			_ = Forward(opts)
			if !seen {
				t.Fatal("没有执行出站请求")
			}
		})
	}
}

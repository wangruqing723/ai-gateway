package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ai-gateway/internal/chatgptauth"
	"ai-gateway/internal/config"
)

// setCodexAccounts 把测试网关的 codex Provider 改为多账户绑定，保留其余配置。
func setCodexAccounts(t *testing.T, srv *server, accountIDs []string) {
	t.Helper()
	srv.cfgMu.Lock()
	defer srv.cfgMu.Unlock()
	next := *srv.cfg
	next.Providers = make(map[string]*config.Provider, len(srv.cfg.Providers))
	for name, p := range srv.cfg.Providers {
		next.Providers[name] = cloneQueryProvider(p)
	}
	codex := next.Providers["codex"]
	codex.AccountID = ""
	codex.AccountIDs = append([]string(nil), accountIDs...)
	srv.cfg = &next
}

func TestProviderCatalogMultiAccountSwitchesOnAccountFailure(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusUnauthorized} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				switch r.Header.Get("ChatGPT-Account-Id") {
				case "remote-a":
					if status == http.StatusTooManyRequests {
						w.Header().Set("Retry-After", "1")
					}
					w.WriteHeader(status)
					_, _ = io.WriteString(w, `{"error":"account rejected"}`)
				case "remote-b":
					if r.Header.Get("Authorization") != "Bearer fake-access-b" {
						t.Error("第二个账户未使用绑定凭据")
					}
					_, _ = io.WriteString(w, `{"models":[{"slug":"catalog-b","visibility":"list"}]}`)
				default:
					t.Errorf("未知远端账户: %s", r.Header.Get("ChatGPT-Account-Id"))
				}
			}))
			defer up.Close()
			target, _ := url.Parse(up.URL)
			srv, first, second := newChatGPTGatewayServer(t, "")
			setCodexAccounts(t, srv, []string{first, second})
			srv.resolveHTTPClient = testClientResolver(&http.Client{Transport: rewriteTransport{target: target}})
			t.Cleanup(srv.stopProviderQueries)
			rec := providerQueryRequest(srv, http.MethodGet, "/api/providers/models?provider=codex", "")
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "catalog-b") {
				t.Fatalf("多账户目录查询=%d %s", rec.Code, rec.Body.String())
			}
			if calls.Load() != 2 {
				t.Fatalf("账户尝试次数=%d，期望 2", calls.Load())
			}
			if !srv.chatgptAuth.CooldownUntil(first).IsZero() || !srv.chatgptAuth.CooldownUntil(second).IsZero() {
				t.Fatal("模型目录查询不应写入账户冷却")
			}
		})
	}
}

func TestProviderCatalogMultiAccountNoSelectable(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("没有可选账户时不应出网")
	}))
	defer up.Close()
	target, _ := url.Parse(up.URL)
	srv, first, second := newChatGPTGatewayServer(t, "")
	setCodexAccounts(t, srv, []string{first, second})
	srv.resolveHTTPClient = testClientResolver(&http.Client{Transport: rewriteTransport{target: target}})
	t.Cleanup(srv.stopProviderQueries)
	for _, id := range []string{first, second} {
		if _, _, _, err := srv.chatgptAuth.SetPaused(id, true, srv.chatgptAuth.Version()); err != nil {
			t.Fatal(err)
		}
	}
	rec := providerQueryRequest(srv, http.MethodGet, "/api/providers/models?provider=codex", "")
	if rec.Code != http.StatusServiceUnavailable || errorTypeOf(t, rec) != "no_selectable_provider_account" || !strings.Contains(rec.Body.String(), "没有可选择的 ChatGPT OAuth 账户") {
		t.Fatalf("全部暂停=%d %s", rec.Code, rec.Body.String())
	}

	// 一个暂停、一个冷却：仍返回 503，并附带最早冷却恢复秒数。
	if _, _, _, err := srv.chatgptAuth.SetPaused(first, false, srv.chatgptAuth.Version()); err != nil {
		t.Fatal(err)
	}
	ticket := srv.chatgptAuth.BeginInvocation(first, "codex", "gpt-6-luna")
	srv.chatgptAuth.ReportAccountCooldown(ticket, chatgptauth.CooldownQuota, http.StatusPaymentRequired, time.Now().Add(time.Minute))
	rec = providerQueryRequest(srv, http.MethodGet, "/api/providers/models?provider=codex", "")
	if rec.Code != http.StatusServiceUnavailable || errorTypeOf(t, rec) != "no_selectable_provider_account" || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("冷却+暂停=%d retry-after=%q %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
}

func TestProviderCatalogMultiAccountOrderInvalidatesConnection(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		slug := "catalog-a"
		if r.Header.Get("ChatGPT-Account-Id") == "remote-b" {
			slug = "catalog-b"
		}
		_, _ = io.WriteString(w, `{"models":[{"slug":"`+slug+`","visibility":"list"}]}`)
	}))
	defer up.Close()
	target, _ := url.Parse(up.URL)
	srv, first, second := newChatGPTGatewayServer(t, "")
	setCodexAccounts(t, srv, []string{first, second})
	srv.resolveHTTPClient = testClientResolver(&http.Client{Transport: rewriteTransport{target: target}})
	t.Cleanup(srv.stopProviderQueries)

	rec := providerQueryRequest(srv, http.MethodGet, "/api/providers/models?provider=codex", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "catalog-a") {
		t.Fatalf("首序目录=%d %s", rec.Code, rec.Body.String())
	}
	if rec := providerQueryRequest(srv, http.MethodGet, "/api/providers/models?provider=codex", ""); rec.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("同序应命中缓存: calls=%d %s", calls.Load(), rec.Body.String())
	}
	setCodexAccounts(t, srv, []string{second, first})
	rec = providerQueryRequest(srv, http.MethodGet, "/api/providers/models?provider=codex", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "catalog-b") || calls.Load() != 2 {
		t.Fatalf("调序后目录=%d calls=%d %s", rec.Code, calls.Load(), rec.Body.String())
	}

	base := &config.Provider{BaseURL: "https://chatgpt.com/backend-api/codex", Format: "openai-responses", AuthType: "chatgptOAuth", AccountIDs: []string{first, second}}
	swapped := &config.Provider{BaseURL: base.BaseURL, Format: base.Format, AuthType: base.AuthType, AccountIDs: []string{second, first}}
	added := &config.Provider{BaseURL: base.BaseURL, Format: base.Format, AuthType: base.AuthType, AccountIDs: []string{first, second, "acc_extra"}}
	if providerCatalogConnection(base) == providerCatalogConnection(swapped) || providerCatalogConnection(base) == providerCatalogConnection(added) {
		t.Fatal("连接指纹应包含完整有序账户列表")
	}
	clone := cloneQueryProvider(base)
	clone.AccountIDs[0] = "acc_mutated"
	if base.AccountIDs[0] != first {
		t.Fatal("cloneQueryProvider 未深拷贝 AccountIDs")
	}
}

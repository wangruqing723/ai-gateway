package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ai-gateway/internal/breaker"
	"ai-gateway/internal/chatgptauth"
)

func debugOAuthMultiAccountYAML(first, second string) string {
	return fmt.Sprintf(`host: "127.0.0.1"
port: 7789
providers:
  codex:
    baseUrl: "https://chatgpt.com/backend-api/codex"
    format: openai-responses
    authType: chatgptOAuth
    accountIds:
      - %q
      - %q
    maxConcurrent: 2
    maxPerSecond: 0
    maxQueueWait: 30000
routes:
  - match: "*"
    provider: codex
    model: gpt-6-luna
`, first, second)
}

func newDebugOAuthMultiAccountServer(t *testing.T, upstream http.Handler) (*server, string, string) {
	t.Helper()
	up := httptest.NewServer(upstream)
	t.Cleanup(up.Close)
	target, err := url.Parse(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: rewriteTransport{target: target}}
	mgr, err := chatgptauth.New(filepath.Join(t.TempDir(), "fake-accounts.json"), client)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Import([]byte(pauseAccountsJSON), false); err != nil {
		t.Fatal(err)
	}
	views := mgr.List(nil)
	first, second := views[0].ID, views[1].ID
	srv := newConfigTestServer(t, debugOAuthMultiAccountYAML(first, second))
	srv.chatgptAuth = mgr
	srv.resolveHTTPClient = testClientResolver(client)
	srv.breaker = breaker.New(breaker.Settings{Enabled: true, ConsecutiveFailures: 3, OpenMs: 60000})
	return srv, first, second
}

func debugOAuthResponsesBody() map[string]any {
	return map[string]any{
		"model":  "gpt-6-luna",
		"stream": false,
		"input": []any{map[string]any{"type": "message", "role": "user",
			"content": []any{map[string]any{"type": "input_text", "text": "hi"}}}},
	}
}

func writeDebugResponsesSSE(w http.ResponseWriter) {
	w.Header().Set("content-type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "event: response.completed\n"+
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}]}}\n\n")
}

func TestDebugConsoleProviderOAuthMultiAccountSwitchesWithoutCooldown(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusUnauthorized} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var mu sync.Mutex
			var auths []string
			upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/backend-api/codex/responses" {
					http.NotFound(w, r)
					return
				}
				mu.Lock()
				auths = append(auths, r.Header.Get("Authorization"))
				mu.Unlock()
				if r.Header.Get("Authorization") == "Bearer fake-access-a" {
					if status == http.StatusTooManyRequests {
						w.Header().Set("Retry-After", "1")
					}
					w.Header().Set("content-type", "application/json")
					w.WriteHeader(status)
					_, _ = io.WriteString(w, `{"error":{"type":"usage_limit_reached","message":"limit"}}`)
					return
				}
				writeDebugResponsesSSE(w)
			})
			srv, first, second := newDebugOAuthMultiAccountServer(t, upstream)
			beforeBreaker := srv.breaker.Snapshot()["codex"]
			response := debugConsoleRun(srv, map[string]any{
				"mode": "provider", "clientFormat": "openai-responses", "provider": "codex",
				"body": debugOAuthResponsesBody(),
			})
			if response.Code != http.StatusOK {
				t.Fatalf("SSE 外层状态码=%d %s", response.Code, response.Body.String())
			}
			events := debugConsoleReadEvents(t, response.Body.String())
			mu.Lock()
			gotAuths := append([]string(nil), auths...)
			mu.Unlock()
			if len(gotAuths) != 2 || gotAuths[0] != "Bearer fake-access-a" || gotAuths[1] != "Bearer fake-access-b" {
				t.Fatalf("账户切换顺序=%v", gotAuths)
			}
			for _, id := range []string{first, second} {
				if !srv.chatgptAuth.CooldownUntil(id).IsZero() {
					t.Fatalf("Provider 调试写入了账户冷却: %s", id)
				}
			}
			afterBreaker := srv.breaker.Snapshot()["codex"]
			if beforeBreaker.State != afterBreaker.State || beforeBreaker.ConsecutiveFailures != afterBreaker.ConsecutiveFailures || beforeBreaker.TotalOpens != afterBreaker.TotalOpens {
				t.Fatalf("Provider 调试改变熔断状态: before=%+v after=%+v", beforeBreaker, afterBreaker)
			}
			entry := debugConsoleDoneLog(t, events).Log
			if entry.Attempts != 1 {
				t.Fatalf("账户切换不应递增候选尝试数: %d", entry.Attempts)
			}
			if len(entry.AttemptDetails) != 2 {
				t.Fatalf("尝试明细=%#v", entry.AttemptDetails)
			}
			if entry.AttemptDetails[0].AccountID != first || entry.AttemptDetails[0].Outcome != "account_switched" {
				t.Fatalf("首账户明细=%#v", entry.AttemptDetails[0])
			}
			if entry.AttemptDetails[1].AccountID != second || entry.AttemptDetails[1].Outcome != "success" {
				t.Fatalf("次账户明细=%#v", entry.AttemptDetails[1])
			}
			if segments := strings.Split(entry.AttemptTrail, " → "); len(segments) < 2 || entry.AttemptTrail == "" {
				t.Fatalf("尝试轨迹未记录账户切换过程: %q", entry.AttemptTrail)
			}
		})
	}
}

func TestDebugConsoleProviderOAuthAllAccountsCooledReturns429(t *testing.T) {
	upstream := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("全部账户冷却时不应调用上游")
	})
	srv, first, second := newDebugOAuthMultiAccountServer(t, upstream)
	now := time.Now()
	for _, id := range []string{first, second} {
		ticket := srv.chatgptAuth.BeginInvocation(id, "codex", "gpt-6-luna")
		srv.chatgptAuth.ReportAccountCooldown(ticket, chatgptauth.CooldownQuota, http.StatusPaymentRequired, now.Add(2*time.Minute))
	}
	response := debugConsoleRun(srv, map[string]any{
		"mode": "provider", "clientFormat": "openai-responses", "provider": "codex",
		"body": debugOAuthResponsesBody(),
	})
	events := debugConsoleReadEvents(t, response.Body.String())
	var start debugResponseStart
	startEvent, ok := debugConsoleEvent(events, debugResponseEvent, 0)
	if !ok {
		t.Fatal("全部账户冷却缺少 response_start")
	}
	if err := json.Unmarshal(startEvent.Data, &start); err != nil {
		t.Fatal(err)
	}
	if start.Status != http.StatusTooManyRequests || !strings.Contains(debugConsoleChunks(t, events), "account_usage_limited") {
		t.Fatalf("全部账户冷却错误 status/body = %d/%s", start.Status, debugConsoleChunks(t, events))
	}
	if retryAfter, _ := start.Headers["Retry-After"].(string); retryAfter == "" {
		t.Fatalf("全部账户冷却缺少 retry-after: %#v", start.Headers)
	}
	entry := debugConsoleDoneLog(t, events).Log
	if len(entry.AttemptDetails) != 1 || entry.AttemptDetails[0].Kind != "account_cooldown" || entry.AttemptDetails[0].Outcome != "skipped" {
		t.Fatalf("冷却跳过明细=%#v", entry.AttemptDetails)
	}
	if !strings.Contains(entry.AttemptTrail, "account_cooldown") {
		t.Fatalf("冷却跳过轨迹=%q", entry.AttemptTrail)
	}
}

func TestDebugConsoleProviderOAuthAllAccountsPausedReturns503(t *testing.T) {
	upstream := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("全部账户暂停时不应调用上游")
	})
	srv, first, second := newDebugOAuthMultiAccountServer(t, upstream)
	for _, id := range []string{first, second} {
		if _, _, _, err := srv.chatgptAuth.SetPaused(id, true, srv.chatgptAuth.Version()); err != nil {
			t.Fatal(err)
		}
	}
	response := debugConsoleRun(srv, map[string]any{
		"mode": "provider", "clientFormat": "openai-responses", "provider": "codex",
		"body": debugOAuthResponsesBody(),
	})
	events := debugConsoleReadEvents(t, response.Body.String())
	var start debugResponseStart
	startEvent, _ := debugConsoleEvent(events, debugResponseEvent, 0)
	if err := json.Unmarshal(startEvent.Data, &start); err != nil {
		t.Fatal(err)
	}
	if start.Status != http.StatusServiceUnavailable || !strings.Contains(debugConsoleChunks(t, events), "account_paused") {
		t.Fatalf("全部账户暂停错误 status/body = %d/%s", start.Status, debugConsoleChunks(t, events))
	}
}

func TestDebugConsoleProviderOAuthSkipsPausedFirstAccount(t *testing.T) {
	var hits atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer fake-access-b" {
			t.Errorf("未跳过暂停账户: %q", r.Header.Get("Authorization"))
		}
		writeDebugResponsesSSE(w)
	})
	srv, first, _ := newDebugOAuthMultiAccountServer(t, upstream)
	if _, _, _, err := srv.chatgptAuth.SetPaused(first, true, srv.chatgptAuth.Version()); err != nil {
		t.Fatal(err)
	}
	response := debugConsoleRun(srv, map[string]any{
		"mode": "provider", "clientFormat": "openai-responses", "provider": "codex",
		"body": debugOAuthResponsesBody(),
	})
	events := debugConsoleReadEvents(t, response.Body.String())
	if hits.Load() != 1 {
		t.Fatalf("暂停账户仍被调用: hits=%d", hits.Load())
	}
	entry := debugConsoleDoneLog(t, events).Log
	if len(entry.AttemptDetails) != 1 || entry.AttemptDetails[0].Outcome != "success" {
		t.Fatalf("跳过暂停账户明细=%#v", entry.AttemptDetails)
	}
}

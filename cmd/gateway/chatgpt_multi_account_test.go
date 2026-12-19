package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ai-gateway/internal/balancer"
	"ai-gateway/internal/breaker"
	"ai-gateway/internal/chatgptauth"
	"ai-gateway/internal/config"
	"ai-gateway/internal/metrics"
	"ai-gateway/internal/router"
)

// 本文件只使用假账户与 diagnoseUpstream 本机假上游，覆盖 ChatGPT OAuth 多账户候选内切换。

// multiAccountYAML 生成单 OAuth Provider 绑定有序多账户的配置。
func multiAccountYAML(accountIDs []string, extra string, localRetry string) string {
	quoted := make([]string, 0, len(accountIDs))
	for _, id := range accountIDs {
		quoted = append(quoted, "      - "+strconv.Quote(id))
	}
	return fmt.Sprintf(`host: "127.0.0.1"
port: 7789
failover:
  enabled: true
  maxAttempts: 3
providers:
  codex:
    baseUrl: "https://chatgpt.com/backend-api/codex"
    format: openai-responses
    authType: chatgptOAuth
    accountIds:
%s
    maxConcurrent: 4
    maxPerSecond: 0
    maxQueueWait: 30000
%s%s
routes:
  - match: "gpt-*"
    provider: codex
    model: gpt-6-luna
`, strings.Join(quoted, "\n"), localRetry, extra)
}

// multiAccountPairYAML 生成 codex(多账户) → codex2(多账户) 的 failover 路由。
func multiAccountPairYAML(first, second []string, maxAttempts int) string {
	ids := func(list []string) string {
		quoted := make([]string, 0, len(list))
		for _, id := range list {
			quoted = append(quoted, "      - "+strconv.Quote(id))
		}
		return strings.Join(quoted, "\n")
	}
	return fmt.Sprintf(`host: "127.0.0.1"
port: 7789
failover:
  enabled: true
  maxAttempts: %d
providers:
  codex:
    baseUrl: "https://chatgpt.com/backend-api/codex"
    format: openai-responses
    authType: chatgptOAuth
    accountIds:
%s
    maxConcurrent: 4
    maxPerSecond: 0
    maxQueueWait: 30000
  codex2:
    baseUrl: "https://chatgpt.com/backend-api/codex"
    format: openai-responses
    authType: chatgptOAuth
    accountIds:
%s
    maxConcurrent: 4
    maxPerSecond: 0
    maxQueueWait: 30000
routes:
  - match: "gpt-*"
    targets:
      - provider: codex
        model: gpt-6-luna
      - provider: codex2
        model: gpt-6-luna
`, maxAttempts, ids(first), ids(second))
}

// newMultiAccountServer 创建绑定 3 个假账户（a/b/c）的网关，返回 srv 与账户 ID。
func newMultiAccountServer(t *testing.T, up *diagnoseUpstream, accounts string, yamlFn func([]string) string) (*server, []string) {
	t.Helper()
	target, err := url.Parse(up.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: rewriteTransport{target: target}}
	mgr, err := chatgptauth.New(filepath.Join(t.TempDir(), "fake-accounts.json"), client)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Import([]byte(accounts), false); err != nil {
		t.Fatal(err)
	}
	views := mgr.List(nil)
	ids := make([]string, 0, len(views))
	for _, view := range views {
		ids = append(ids, view.ID)
	}
	srv := newConfigTestServer(t, yamlFn(ids))
	srv.chatgptAuth = mgr
	srv.resolveHTTPClient = testClientResolver(client)
	srv.breaker = breaker.New(breaker.Settings{Enabled: true, ConsecutiveFailures: 1, OpenMs: 60000})
	return srv, ids
}

const threeAccountsJSON = `[
  {"access_token":"fake-access-a","refresh_token":"fake-refresh-a","account_id":"remote-a","email":"a@example.invalid","expires_at":"2099-01-01T00:00:00Z"},
  {"access_token":"fake-access-b","refresh_token":"fake-refresh-b","account_id":"remote-b","email":"b@example.invalid","expires_at":"2099-01-01T00:00:00Z"},
  {"access_token":"fake-access-c","refresh_token":"fake-refresh-c","account_id":"remote-c","email":"c@example.invalid","expires_at":"2099-01-01T00:00:00Z"}
]`

// statusForTokens 让指定访问令牌的账户返回 status/body/retryAfter，其余账户沿用成功响应。
func statusForTokens(up *diagnoseUpstream, tokens map[string]bool, status int, body string, retryAfter string) {
	up.mu.Lock()
	success := up.responses
	up.mu.Unlock()
	up.set(&up.responses, func(w http.ResponseWriter, r *http.Request) {
		if tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")] {
			if retryAfter != "" {
				w.Header().Set("Retry-After", retryAfter)
			}
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}
		success(w, r)
	})
}

func accountIDsByIndex(t *testing.T, srv *server) []string {
	t.Helper()
	views := srv.chatgptAuth.List(nil)
	out := make([]string, 0, len(views))
	for _, view := range views {
		out = append(out, view.ID)
	}
	return out
}

// 严格按顺序耗尽：A 报 429 usage_limit_reached → 同请求切 B 成功；后续请求直接走 B；A 冷却到期后再回 A。
func TestMultiAccountSequentialExhaustionAndRecovery(t *testing.T) {
	up := newDiagnoseUpstream(t)
	srv, ids := newMultiAccountServer(t, up, threeAccountsJSON, func(ids []string) string {
		return multiAccountYAML(ids, "", "")
	})
	first, second := ids[0], ids[1]
	withAccountEvents(srv)
	up.mu.Lock()
	originalResponses := up.responses
	up.mu.Unlock()
	statusForTokens(up, map[string]bool{"fake-access-a": true}, http.StatusTooManyRequests, usageLimitBody(3600), "")

	recorder := responsesRequest(t, srv, nil)
	if recorder.Code != http.StatusOK || recorder.Header().Get("x-ai-gateway-provider") != "codex" {
		t.Fatalf("首个请求应由同候选内切换成功: %d %s", recorder.Code, recorder.Body.String())
	}
	if recorder.Header().Get("x-ai-gateway-attempts") != "1" {
		t.Fatalf("账户切换不应递增 attempts: %q", recorder.Header().Get("x-ai-gateway-attempts"))
	}
	if up.responsesCalls.Load() != 2 {
		t.Fatalf("应依次尝试 A、B 两个账户: calls=%d", up.responsesCalls.Load())
	}
	until := srv.chatgptAuth.CooldownUntil(first)
	if remaining := time.Until(until); remaining < 59*time.Minute || remaining > time.Hour+time.Minute {
		t.Fatalf("A 冷却截止 = %v（剩余 %s）", until, remaining)
	}
	record := lastRequestLog(t, srv)
	if record.Attempts != 1 || len(record.AttemptDetails) != 2 {
		t.Fatalf("请求日志 attempts=%d details=%d", record.Attempts, len(record.AttemptDetails))
	}
	if record.AttemptDetails[0].AccountID != first || record.AttemptDetails[0].Outcome != "account_switched" || record.AttemptDetails[0].Reason != "429/usage_limit" {
		t.Fatalf("首账户明细 = %#v", record.AttemptDetails[0])
	}
	if record.AttemptDetails[1].AccountID != second || record.AttemptDetails[1].Outcome != "success" {
		t.Fatalf("次账户明细 = %#v", record.AttemptDetails[1])
	}
	if !strings.Contains(record.AttemptTrail, "codex#"+first+":429/usage_limit") || !strings.Contains(record.AttemptTrail, "codex#"+second+":200") {
		t.Fatalf("尝试轨迹 = %q", record.AttemptTrail)
	}
	if state := srv.breaker.Snapshot()["codex"]; state.ConsecutiveFailures != 0 || state.State != breaker.StateClosed {
		t.Fatalf("账户切换不应计入熔断: %#v", state)
	}

	calls := up.responsesCalls.Load()
	recorder = responsesRequest(t, srv, nil)
	if recorder.Code != http.StatusOK || up.responsesCalls.Load() != calls+1 {
		t.Fatalf("后续请求应直接走 B，不再撞 A: %d calls %d→%d", recorder.Code, calls, up.responsesCalls.Load())
	}
	up.mu.Lock()
	auth := up.lastAuth
	up.mu.Unlock()
	if auth != "Bearer fake-access-b" {
		t.Fatalf("应使用 B 账户: %q", auth)
	}

	// 模拟 A 冷却到期且上游恢复：后续请求回到 A。
	if _, changed, err := srv.chatgptAuth.ClearCooldown(first); err != nil || !changed {
		t.Fatalf("清除 A 冷却: changed=%v err=%v", changed, err)
	}
	up.set(&up.responses, originalResponses)
	recorder = responsesRequest(t, srv, nil)
	up.mu.Lock()
	auth = up.lastAuth
	up.mu.Unlock()
	if recorder.Code != http.StatusOK || auth != "Bearer fake-access-a" {
		t.Fatalf("冷却到期后应回到 A: %d auth=%q", recorder.Code, auth)
	}
}

// 普通 429、401、402、403、本地刷新临时失败、本地 ErrReauthorizationRequired 均按序切换下一账户，
// 不消耗 maxAttempts / localRetry，也不计入熔断。
func TestMultiAccountSwitchesOnAccountFailures(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		body       string
		wantReason string
		wantClass  chatgptauth.CooldownClass
	}{
		{"普通 429", http.StatusTooManyRequests, `{"error":{"type":"rate_limit_exceeded","message":"slow down"}}`, "429/account_rate_limit", chatgptauth.CooldownRateLimit},
		{"401 鉴权", http.StatusUnauthorized, `{"error":{"message":"unauthorized"}}`, "401/account_auth", chatgptauth.CooldownAuth},
		{"402 付费", http.StatusPaymentRequired, `{"error":{"message":"payment required"}}`, "402/account_quota", chatgptauth.CooldownQuota},
		{"403 权限", http.StatusForbidden, `{"error":{"message":"forbidden"}}`, "403/account_auth", chatgptauth.CooldownAuth},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := newDiagnoseUpstream(t)
			srv, ids := newMultiAccountServer(t, up, threeAccountsJSON, func(ids []string) string {
				return multiAccountYAML(ids, "", "    localRetry:\n      maxRetries: 3\n      intervalMs: 0\n")
			})
			statusForTokens(up, map[string]bool{"fake-access-a": true}, tc.status, tc.body, "")
			recorder := responsesRequest(t, srv, nil)
			if recorder.Code != http.StatusOK || recorder.Header().Get("x-ai-gateway-attempts") != "1" {
				t.Fatalf("应切换 B 成功且 attempts=1: %d attempts=%q %s", recorder.Code, recorder.Header().Get("x-ai-gateway-attempts"), recorder.Body.String())
			}
			if up.responsesCalls.Load() != 2 {
				t.Fatalf("应只尝试 A、B 两次: %d", up.responsesCalls.Load())
			}
			until, reason, status := srv.chatgptAuth.CooldownInfo(ids[0])
			if until.IsZero() || reason != tc.wantClass || status != tc.status {
				t.Fatalf("A 冷却 = %v %q %d", until, reason, status)
			}
			record := lastRequestLog(t, srv)
			if record.AttemptDetails[0].Reason != tc.wantReason || record.AttemptDetails[0].Outcome != "account_switched" || record.AttemptDetails[0].LocalRetry {
				t.Fatalf("首账户明细 = %#v", record.AttemptDetails[0])
			}
			if state := srv.breaker.Snapshot()["codex"]; state.ConsecutiveFailures != 0 {
				t.Fatalf("账户失败不应计入熔断: %#v", state)
			}
		})
	}
}

// 本地取令牌临时失败：给该账户 30s 刷新冷却并切下一账户；invalid_grant 归为需重授权并切换。
func TestMultiAccountLocalRefreshFailureSwitches(t *testing.T) {
	for _, tc := range []struct {
		name         string
		tokenResp    func(w http.ResponseWriter)
		wantReason   string
		wantCooldown chatgptauth.CooldownClass
	}{
		{"临时 503", func(w http.ResponseWriter) {
			writeTestJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "server_error"})
		}, "account_refresh_failed", chatgptauth.CooldownRefresh},
		{"invalid_grant", func(w http.ResponseWriter) {
			writeTestJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		}, "account_reauth_required", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := newDiagnoseUpstream(t)
			up.set(&up.token, func(w http.ResponseWriter, r *http.Request) { tc.tokenResp(w) })
			accounts := `[
  {"access_token":"fake-access-a","refresh_token":"fake-refresh-a","account_id":"remote-a","email":"a@example.invalid","expires_at":"2000-01-01T00:00:00Z"},
  {"access_token":"fake-access-b","refresh_token":"fake-refresh-b","account_id":"remote-b","email":"b@example.invalid","expires_at":"2099-01-01T00:00:00Z"}
]`
			srv, ids := newMultiAccountServer(t, up, accounts, func(ids []string) string {
				return multiAccountYAML(ids, "", "")
			})
			withAccountEvents(srv)
			recorder := responsesRequest(t, srv, nil)
			if recorder.Code != http.StatusOK || recorder.Header().Get("x-ai-gateway-attempts") != "1" {
				t.Fatalf("应切 B 成功: %d attempts=%q %s", recorder.Code, recorder.Header().Get("x-ai-gateway-attempts"), recorder.Body.String())
			}
			if up.responsesCalls.Load() != 1 {
				t.Fatalf("刷新失败账户不应发出模型请求: %d", up.responsesCalls.Load())
			}
			record := lastRequestLog(t, srv)
			if len(record.AttemptDetails) != 2 || record.AttemptDetails[0].Reason != tc.wantReason {
				t.Fatalf("明细 = %#v", record.AttemptDetails)
			}
			if record.AttemptDetails[0].Outcome != "account_switched" || record.AttemptDetails[1].AccountID != ids[1] {
				t.Fatalf("明细 outcome/账户 = %#v", record.AttemptDetails)
			}
			until, reason, _ := srv.chatgptAuth.CooldownInfo(ids[0])
			if tc.wantCooldown == "" {
				if !until.IsZero() {
					t.Fatalf("重授权失败不应写入冷却: %v %q", until, reason)
				}
			} else if until.IsZero() || reason != tc.wantCooldown || time.Until(until) > 35*time.Second {
				t.Fatalf("临时刷新失败冷却 = %v %q", until, reason)
			}
			if state := srv.breaker.Snapshot()["codex"]; state.ConsecutiveFailures != 0 {
				t.Fatalf("刷新失败不应计入熔断: %#v", state)
			}
		})
	}
}

// 流式预读阶段遇到 response.failed（嵌套与扁平 usage_limit_reached）在 200 提交前切换下一账户并写入精确冷却。
func TestMultiAccountStreamPrereadSwitchesAccount(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload string
	}{
		{"嵌套 response.error", `{"type":"response.failed","response":{"id":"r1","status":"failed","error":{"type":"usage_limit_reached","code":"usage_limit_reached","message":"quota reached","resets_in_seconds":300}}}`},
		{"扁平 error", `{"type":"error","error":{"type":"usage_limit_reached","code":"usage_limit_reached","message":"quota reached","resets_in_seconds":300}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := newDiagnoseUpstream(t)
			succeeded := up.responses
			up.set(&up.responses, func(w http.ResponseWriter, r *http.Request) {
				if strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") == "fake-access-a" {
					w.Header().Set("content-type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, "data: "+tc.payload+"\n\n")
					return
				}
				succeeded(w, r)
			})
			srv, ids := newMultiAccountServer(t, up, threeAccountsJSON, func(ids []string) string {
				return multiAccountYAML(ids, "", "")
			})
			recorder := responsesRequest(t, srv, nil)
			if recorder.Code != http.StatusOK || recorder.Header().Get("x-ai-gateway-attempts") != "1" {
				t.Fatalf("流式预读应切 B 成功: %d attempts=%q %s", recorder.Code, recorder.Header().Get("x-ai-gateway-attempts"), recorder.Body.String())
			}
			if up.responsesCalls.Load() != 2 {
				t.Fatalf("应依次尝试 A、B: %d", up.responsesCalls.Load())
			}
			until := srv.chatgptAuth.CooldownUntil(ids[0])
			if remaining := time.Until(until); remaining < 4*time.Minute || remaining > 6*time.Minute {
				t.Fatalf("应使用流内 resets_in_seconds=300 冷却: %v（剩余 %s）", until, remaining)
			}
			if record := lastRequestLog(t, srv); record.AttemptDetails[0].Reason != "429/usage_limit" {
				t.Fatalf("明细 = %#v", record.AttemptDetails[0])
			}
		})
	}
}

// 已提交响应后（流中途断）不切换账户。
func TestMultiAccountDoesNotSwitchAfterStreamCommit(t *testing.T) {
	up := newDiagnoseUpstream(t)
	succeeded := up.responses
	up.set(&up.responses, func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") == "fake-access-a" {
			w.Header().Set("content-type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n")
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			return
		}
		succeeded(w, r)
	})
	srv, _ := newMultiAccountServer(t, up, threeAccountsJSON, func(ids []string) string {
		return multiAccountYAML(ids, "", "")
	})
	body := `{"model":"gpt-6-luna","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7789/v1/responses", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	srv.handle(recorder, request)
	if up.responsesCalls.Load() != 1 {
		t.Fatalf("流已提交后不应切换账户: calls=%d", up.responsesCalls.Load())
	}
	if !strings.Contains(recorder.Body.String(), "partial") {
		t.Fatalf("应保留已提交内容: %s", recorder.Body.String())
	}
}

// 5xx、传输错误、普通 400、queue_timeout 不切账户。
func TestMultiAccountDoesNotSwitchOnNonAccountFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"5xx", http.StatusServiceUnavailable, `{"error":{"message":"overloaded"}}`},
		{"400", http.StatusBadRequest, `{"error":{"message":"bad request"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := newDiagnoseUpstream(t)
			statusForTokens(up, map[string]bool{"fake-access-a": true}, tc.status, tc.body, "")
			srv, ids := newMultiAccountServer(t, up, threeAccountsJSON, func(ids []string) string {
				return multiAccountYAML(ids, "", "")
			})
			recorder := responsesRequest(t, srv, nil)
			if recorder.Code != tc.status {
				t.Fatalf("应透传上游错误 %d: %d %s", tc.status, recorder.Code, recorder.Body.String())
			}
			if up.responsesCalls.Load() != 1 {
				t.Fatalf("非账户失败不应切换账户: %d", up.responsesCalls.Load())
			}
			if !srv.chatgptAuth.CooldownUntil(ids[0]).IsZero() {
				t.Fatal("非账户失败不应写入冷却")
			}
		})
	}

	t.Run("传输错误", func(t *testing.T) {
		up := newDiagnoseUpstream(t)
		up.set(&up.responses, func(w http.ResponseWriter, r *http.Request) {
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijacker", http.StatusInternalServerError)
				return
			}
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
			}
		})
		srv, ids := newMultiAccountServer(t, up, threeAccountsJSON, func(ids []string) string {
			return multiAccountYAML(ids, "", "")
		})
		recorder := responsesRequest(t, srv, nil)
		if recorder.Code == http.StatusOK {
			t.Fatalf("传输错误不应成功: %s", recorder.Body.String())
		}
		if up.responsesCalls.Load() != 1 {
			t.Fatalf("传输错误不应切换账户: %d", up.responsesCalls.Load())
		}
		if !srv.chatgptAuth.CooldownUntil(ids[0]).IsZero() {
			t.Fatal("传输错误不应写入账户冷却")
		}
	})

	t.Run("queue_timeout", func(t *testing.T) {
		up := newDiagnoseUpstream(t)
		srv, ids := newMultiAccountServer(t, up, threeAccountsJSON, func(ids []string) string {
			return strings.Replace(multiAccountYAML(ids, "", ""), "    maxQueueWait: 30000\n", "    maxQueueWait: 10\n", 1)
		})
		srv.cfgMu.Lock()
		srv.cfg.Providers["codex"].MaxConcurrent = 1
		srv.cfgMu.Unlock()
		release, _, err := srv.qm.AcquireGroup(context.Background(), "codex", 1, 0, 1000, ids[0])
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		recorder := responsesRequest(t, srv, nil)
		if recorder.Code != http.StatusServiceUnavailable || errorTypeOf(t, recorder) != "queue_timeout" {
			t.Fatalf("queue_timeout = %d %s", recorder.Code, recorder.Body.String())
		}
		if up.responsesCalls.Load() != 0 {
			t.Fatalf("排队超时不应出网: %d", up.responsesCalls.Load())
		}
	})
}

// 最后一个可选账户的短暂普通 429 先本地重试再冷却；401/402/403 不原地本地重试。
func TestMultiAccountLastAccountShort429RetriesLocallyBeforeCooldown(t *testing.T) {
	up := newDiagnoseUpstream(t)
	succeeded := up.responses
	var calls atomic.Int32
	up.set(&up.responses, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"type":"rate_limit_exceeded","message":"short"}}`)
			return
		}
		succeeded(w, r)
	})
	srv, ids := newMultiAccountServer(t, up, threeAccountsJSON, func(ids []string) string {
		return multiAccountYAML([]string{ids[0]}, "", "    localRetry:\n      maxRetries: 1\n      intervalMs: 0\n")
	})
	recorder := responsesRequest(t, srv, nil)
	if recorder.Code != http.StatusOK || calls.Load() != 2 {
		t.Fatalf("短暂 429 应在同一账户本地重试成功: %d calls=%d", recorder.Code, calls.Load())
	}
	if !srv.chatgptAuth.CooldownUntil(ids[0]).IsZero() {
		t.Fatal("本地重试成功后不应冷却")
	}

	// 重试耗尽后仍失败：最后一次 429 写入冷却。
	up2 := newDiagnoseUpstream(t)
	statusForTokens(up2, map[string]bool{"fake-access-a": true}, http.StatusTooManyRequests, `{"error":{"type":"rate_limit_exceeded","message":"still"}}`, "")
	srv2, ids2 := newMultiAccountServer(t, up2, threeAccountsJSON, func(ids []string) string {
		return multiAccountYAML([]string{ids[0]}, "", "    localRetry:\n      maxRetries: 1\n      intervalMs: 0\n")
	})
	recorder = responsesRequest(t, srv2, nil)
	if recorder.Code != http.StatusTooManyRequests || up2.responsesCalls.Load() != 2 {
		t.Fatalf("重试耗尽应透传 429: %d calls=%d", recorder.Code, up2.responsesCalls.Load())
	}
	if until, reason, status := srv2.chatgptAuth.CooldownInfo(ids2[0]); until.IsZero() || reason != chatgptauth.CooldownRateLimit || status != http.StatusTooManyRequests {
		t.Fatalf("重试耗尽后应写入普通 429 冷却: %v %q %d", until, reason, status)
	}

	// 401 不原地本地重试。
	for _, status := range []int{http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			up := newDiagnoseUpstream(t)
			statusForTokens(up, map[string]bool{"fake-access-a": true}, status, `{"error":{"message":"denied"}}`, "")
			srv, ids := newMultiAccountServer(t, up, threeAccountsJSON, func(ids []string) string {
				return multiAccountYAML([]string{ids[0]}, "", "    localRetry:\n      maxRetries: 3\n      intervalMs: 0\n")
			})
			recorder := responsesRequest(t, srv, nil)
			if recorder.Code != status || up.responsesCalls.Load() != 1 {
				t.Fatalf("%d 不应原地本地重试: %d calls=%d", status, recorder.Code, up.responsesCalls.Load())
			}
			if srv.chatgptAuth.CooldownUntil(ids[0]).IsZero() {
				t.Fatal("终态应写入账户冷却")
			}
		})
	}
}

// 全部账户耗尽后故障转移到路由下一个候选；若已是最后候选则透传最后账户错误并写入冷却。
func TestMultiAccountFailoverToNextCandidateAndLastCandidatePassthrough(t *testing.T) {
	up := newDiagnoseUpstream(t)
	// codex 两个账户都 429，codex2 的两个账户中 A 成功。
	up.mu.Lock()
	success := up.responses
	up.mu.Unlock()
	up.set(&up.responses, func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") {
		case "fake-access-a", "fake-access-b":
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"type":"usage_limit_reached","resets_in_seconds":3600}}`)
		case "fake-access-c":
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = io.WriteString(w, `{"error":{"message":"payment required"}}`)
		default:
			success(w, r)
		}
	})
	srv, ids := newMultiAccountServer(t, up, `[
  {"access_token":"fake-access-a","refresh_token":"fake-refresh-a","account_id":"remote-a","email":"a@example.invalid","expires_at":"2099-01-01T00:00:00Z"},
  {"access_token":"fake-access-b","refresh_token":"fake-refresh-b","account_id":"remote-b","email":"b@example.invalid","expires_at":"2099-01-01T00:00:00Z"},
  {"access_token":"fake-access-c","refresh_token":"fake-refresh-c","account_id":"remote-c","email":"c@example.invalid","expires_at":"2099-01-01T00:00:00Z"},
  {"access_token":"fake-access-d","refresh_token":"fake-refresh-d","account_id":"remote-d","email":"d@example.invalid","expires_at":"2099-01-01T00:00:00Z"}
]`, func(ids []string) string {
		return multiAccountPairYAML(ids[:2], ids[2:], 3)
	})
	recorder := responsesRequest(t, srv, nil)
	if recorder.Code != http.StatusOK || recorder.Header().Get("x-ai-gateway-provider") != "codex2" {
		t.Fatalf("应故障转移到 codex2 并切到 D 成功: %d provider=%q %s", recorder.Code, recorder.Header().Get("x-ai-gateway-provider"), recorder.Body.String())
	}
	// codex 的 A、B 都是超过 maxRetryAfterMs 的额度耗尽（freeAttempt，不消耗额度）；
	// codex2 的 C 是 402 付费拒绝，消耗 1 次额度后切到 D 成功。
	if recorder.Header().Get("x-ai-gateway-attempts") != "1" {
		t.Fatalf("attempts = %q，期望 1", recorder.Header().Get("x-ai-gateway-attempts"))
	}
	if up.responsesCalls.Load() != 4 {
		t.Fatalf("应尝试 A、B、C、D 四次: %d", up.responsesCalls.Load())
	}
	for _, id := range ids[:3] {
		if srv.chatgptAuth.CooldownUntil(id).IsZero() {
			t.Fatalf("账户 %s 应写入冷却", id)
		}
	}

	// 最后候选：全部账户都 429 时透传最后账户的错误并写入冷却。
	up2 := newDiagnoseUpstream(t)
	srv2, ids2 := newMultiAccountServer(t, up2, `[
  {"access_token":"fake-access-a","refresh_token":"fake-refresh-a","account_id":"remote-a","email":"a@example.invalid","expires_at":"2099-01-01T00:00:00Z"},
  {"access_token":"fake-access-b","refresh_token":"fake-refresh-b","account_id":"remote-b","email":"b@example.invalid","expires_at":"2099-01-01T00:00:00Z"}
]`, func(ids []string) string {
		return multiAccountYAML(ids, "", "")
	})
	up2.set(&up2.responses, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, usageLimitBody(120))
	})
	recorder = responsesRequest(t, srv2, nil)
	if recorder.Code != http.StatusTooManyRequests || !strings.Contains(recorder.Body.String(), "usage_limit_reached") {
		t.Fatalf("最后账户应透传上游 429: %d %s", recorder.Code, recorder.Body.String())
	}
	for _, id := range ids2 {
		if srv2.chatgptAuth.CooldownUntil(id).IsZero() {
			t.Fatalf("最后账户 %s 也应写入冷却", id)
		}
	}
	recorder = responsesRequest(t, srv2, nil)
	if recorder.Code != http.StatusTooManyRequests || errorTypeOf(t, recorder) != "account_usage_limited" || recorder.Header().Get("retry-after") == "" {
		t.Fatalf("全部冷却 = %d %s", recorder.Code, recorder.Body.String())
	}
}

// 准入前竞态暂停/冷却时无缝切下一账户。
func TestMultiAccountAdmissionRaceSwitchesAccount(t *testing.T) {
	up := newDiagnoseUpstream(t)
	// 让 A 必须刷新（过期）才能进入取令牌路径；B 令牌有效。刷新期间暂停 A，
	// 使 forwardAttempt 在准入阶段观察到暂停并返回，外层应直接切 B。
	expired := `[
  {"access_token":"fake-access-a","refresh_token":"fake-refresh-a","account_id":"remote-a","email":"a@example.invalid","expires_at":"2000-01-01T00:00:00Z"},
  {"access_token":"fake-access-b","refresh_token":"fake-refresh-b","account_id":"remote-b","email":"b@example.invalid","expires_at":"2099-01-01T00:00:00Z"}
]`
	srv, ids := newMultiAccountServer(t, up, expired, func(ids []string) string {
		return multiAccountYAML(ids, "", "")
	})
	up.set(&up.token, func(w http.ResponseWriter, r *http.Request) {
		pauseAccount(t, srv, ids[0], true)
		writeTestJSON(w, http.StatusOK, map[string]any{"access_token": "rotated", "refresh_token": "rotated", "expires_in": 3600})
	})
	recorder := responsesRequest(t, srv, nil)
	if recorder.Code != http.StatusOK || recorder.Header().Get("x-ai-gateway-attempts") != "1" {
		t.Fatalf("准入竞态暂停应无缝切 B: %d attempts=%q %s", recorder.Code, recorder.Header().Get("x-ai-gateway-attempts"), recorder.Body.String())
	}
	if up.responsesCalls.Load() != 1 {
		t.Fatalf("应只为 B 发出一次模型请求: %d", up.responsesCalls.Load())
	}
	record := lastRequestLog(t, srv)
	if len(record.AttemptDetails) != 2 || record.AttemptDetails[0].Kind != "account_paused" || record.AttemptDetails[1].AccountID != ids[1] {
		t.Fatalf("明细 = %#v", record.AttemptDetails)
	}
}

// 准入前竞态进入冷却时同样无缝切下一账户。
func TestMultiAccountAdmissionRaceCooldownSwitchesAccount(t *testing.T) {
	up := newDiagnoseUpstream(t)
	expired := `[
  {"access_token":"fake-access-a","refresh_token":"fake-refresh-a","account_id":"remote-a","email":"a@example.invalid","expires_at":"2000-01-01T00:00:00Z"},
  {"access_token":"fake-access-b","refresh_token":"fake-refresh-b","account_id":"remote-b","email":"b@example.invalid","expires_at":"2099-01-01T00:00:00Z"}
]`
	srv, ids := newMultiAccountServer(t, up, expired, func(ids []string) string {
		return multiAccountYAML(ids, "", "")
	})
	up.set(&up.token, func(w http.ResponseWriter, r *http.Request) {
		ticket := srv.chatgptAuth.BeginInvocation(ids[0], "codex", "gpt-6-luna")
		srv.chatgptAuth.ReportAccountCooldown(ticket, chatgptauth.CooldownRateLimit, http.StatusTooManyRequests, time.Now().Add(time.Minute))
		writeTestJSON(w, http.StatusOK, map[string]any{"access_token": "rotated", "refresh_token": "rotated", "expires_in": 3600})
	})
	recorder := responsesRequest(t, srv, nil)
	if recorder.Code != http.StatusOK || recorder.Header().Get("x-ai-gateway-attempts") != "1" {
		t.Fatalf("准入竞态冷却应无缝切 B: %d attempts=%q %s", recorder.Code, recorder.Header().Get("x-ai-gateway-attempts"), recorder.Body.String())
	}
	if up.responsesCalls.Load() != 1 {
		t.Fatalf("应只为 B 发出一次模型请求: %d", up.responsesCalls.Load())
	}
	record := lastRequestLog(t, srv)
	if len(record.AttemptDetails) != 2 || record.AttemptDetails[0].Kind != "account_cooldown" || record.AttemptDetails[1].AccountID != ids[1] {
		t.Fatalf("明细 = %#v", record.AttemptDetails)
	}
	if srv.chatgptAuth.CooldownUntil(ids[0]).IsZero() {
		t.Fatal("A 应保持冷却")
	}
}

// untilDisconnect：耗尽后等冷却恢复；全重授权时直接中止。
func TestMultiAccountUntilDisconnectWaitsCooldownRecoveryAndAbortsReauth(t *testing.T) {
	t.Run("耗尽后等冷却恢复", func(t *testing.T) {
		up := newDiagnoseUpstream(t)
		srv, ids := newMultiAccountServer(t, up, threeAccountsJSON, func(ids []string) string {
			raw := multiAccountYAML([]string{ids[0]}, "", "")
			return strings.Replace(raw, "routes:\n  - match: \"gpt-*\"\n    provider: codex\n    model: gpt-6-luna\n",
				"routes:\n  - match: \"gpt-*\"\n    provider: codex\n    model: gpt-6-luna\n    localRetry:\n      mode: untilDisconnect\n      maxRetries: 0\n      intervalMs: 20\n", 1)
		})
		var calls atomic.Int32
		up.set(&up.responses, func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.Header().Set("content-type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"error":{"type":"usage_limit_reached","resets_in_seconds":1}}`)
				return
			}
			w.Header().Set("content-type", "text/event-stream")
			_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"status\":\"completed\",\"output\":[]}}\n\n")
		})
		started := time.Now()
		recorder := responsesRequest(t, srv, nil)
		elapsed := time.Since(started)
		if recorder.Code != http.StatusOK || calls.Load() != 2 {
			t.Fatalf("耗尽后应等冷却恢复再成功: %d calls=%d %s", recorder.Code, calls.Load(), recorder.Body.String())
		}
		if elapsed < 700*time.Millisecond {
			t.Fatalf("应等待冷却到期再重试，实际耗时 %s", elapsed)
		}
		if !srv.chatgptAuth.CooldownUntil(ids[0]).IsZero() {
			t.Fatal("冷却到期后不应仍有未到期冷却")
		}
	})

	t.Run("全重授权直接中止", func(t *testing.T) {
		mgr := newFixedChatGPTManager(t)
		raw := multiAccountYAML([]string{"acc_reauth"}, "", "")
		raw = strings.Replace(raw, "routes:\n  - match: \"gpt-*\"\n    provider: codex\n    model: gpt-6-luna\n",
			"routes:\n  - match: \"gpt-*\"\n    provider: codex\n    model: gpt-6-luna\n    localRetry:\n      mode: untilDisconnect\n      maxRetries: 0\n      intervalMs: 20\n", 1)
		srv := newConfigTestServer(t, raw)
		srv.chatgptAuth = mgr
		srv.resolveHTTPClient = testClientResolver(blockedClient)
		started := time.Now()
		recorder := responsesRequest(t, srv, nil)
		if recorder.Code != http.StatusServiceUnavailable || errorTypeOf(t, recorder) != "account_reauth_required" {
			t.Fatalf("全重授权 = %d %s", recorder.Code, recorder.Body.String())
		}
		if time.Since(started) > 2*time.Second {
			t.Fatalf("全重授权不应死等: %s", time.Since(started))
		}
	})
}

// 冷却后的新调用成功应触发 account_recovered 事件。
func TestMultiAccountCooldownRecoveryEvent(t *testing.T) {
	up := newDiagnoseUpstream(t)
	srv, ids := newMultiAccountServer(t, up, threeAccountsJSON, func(ids []string) string {
		return multiAccountYAML(ids, "", "")
	})
	withAccountEvents(srv)
	statusForTokens(up, map[string]bool{"fake-access-a": true}, http.StatusTooManyRequests, usageLimitBody(3600), "")
	recorder := responsesRequest(t, srv, nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("首个请求应切 B 成功: %d %s", recorder.Code, recorder.Body.String())
	}
	kinds := accountEventKinds(t, srv)
	if !containsString(kinds, chatgptauth.EventCooldown) {
		t.Fatalf("应写入 account_cooldown 事件: %v", kinds)
	}
	if _, changed, err := srv.chatgptAuth.ClearCooldown(ids[0]); err != nil || !changed {
		t.Fatalf("清除 A 冷却: changed=%v err=%v", changed, err)
	}
	// 上游恢复：下一次请求重新选中 A 并成功，应触发 account_recovered。
	up.set(&up.responses, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"status\":\"completed\",\"output\":[]}}\n\n")
	})
	recorder = responsesRequest(t, srv, nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("恢复请求 = %d %s", recorder.Code, recorder.Body.String())
	}
	up.mu.Lock()
	auth := up.lastAuth
	up.mu.Unlock()
	if auth != "Bearer fake-access-a" {
		t.Fatalf("恢复后应回到 A: %q", auth)
	}
	kinds = accountEventKinds(t, srv)
	if !containsString(kinds, chatgptauth.EventRecovered) {
		t.Fatalf("应触发 account_recovered: %v", kinds)
	}
}

func containsString(list []string, target string) bool {
	for _, item := range list {
		if item == target {
			return true
		}
	}
	return false
}

// untilDisconnect：耗尽后等冷却恢复；全暂停或全重授权时直接中止。
func TestMultiAccountUntilDisconnectWaitsCooldownAndAbortsPaused(t *testing.T) {
	untilDisconnectYAML := func(ids []string) string {
		raw := multiAccountYAML(ids, "", "")
		return strings.Replace(raw, "routes:\n  - match: \"gpt-*\"\n    provider: codex\n    model: gpt-6-luna\n",
			"routes:\n  - match: \"gpt-*\"\n    provider: codex\n    model: gpt-6-luna\n    localRetry:\n      mode: untilDisconnect\n      maxRetries: 0\n      intervalMs: 20\n", 1)
	}
	up := newDiagnoseUpstream(t)
	srv, _ := newMultiAccountServer(t, up, `[
  {"access_token":"fake-access-a","refresh_token":"fake-refresh-a","account_id":"remote-a","email":"a@example.invalid","expires_at":"2099-01-01T00:00:00Z"},
  {"access_token":"fake-access-b","refresh_token":"fake-refresh-b","account_id":"remote-b","email":"b@example.invalid","expires_at":"2099-01-01T00:00:00Z"}
]`, untilDisconnectYAML)
	var hits atomic.Int32
	up.set(&up.responses, func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"type":"rate_limit_exceeded","message":"short"}}`)
			return
		}
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"status\":\"completed\",\"output\":[]}}\n\n")
	})
	// 第一个账户短暂 429：持续模式先本地重试，第二次成功后停止；不应切到 B。
	recorder := responsesRequest(t, srv, nil)
	if recorder.Code != http.StatusOK || hits.Load() != 2 {
		t.Fatalf("持续模式应在原候选重试成功: %d hits=%d", recorder.Code, hits.Load())
	}

	// 全暂停：直接中止，不死等。
	up2 := newDiagnoseUpstream(t)
	srv2, ids2 := newMultiAccountServer(t, up2, threeAccountsJSON, untilDisconnectYAML)
	for _, id := range ids2 {
		pauseAccount(t, srv2, id, true)
	}
	started := time.Now()
	recorder = responsesRequest(t, srv2, nil)
	if recorder.Code != http.StatusServiceUnavailable || errorTypeOf(t, recorder) != "all_candidates_paused" {
		t.Fatalf("全暂停 = %d %s", recorder.Code, recorder.Body.String())
	}
	if time.Since(started) > 2*time.Second {
		t.Fatalf("全暂停不应死等: %s", time.Since(started))
	}
	if up2.responsesCalls.Load() != 0 {
		t.Fatal("全暂停不应出网")
	}
}

// quotaAware（BestQuotaTier）与会话粘性（含有序账户列表、改序失效）。
func TestMultiAccountQuotaOrderAndStickyKey(t *testing.T) {
	up := newDiagnoseUpstream(t)
	usageFor(up, map[string]bool{"fake-access-a": true})
	srv, ids := newMultiAccountServer(t, up, threeAccountsJSON, func(ids []string) string {
		return multiAccountYAML(ids, "", "")
	})
	for _, id := range ids {
		if _, err := srv.chatgptAuth.RefreshAccountUsage(context.Background(), id, true); err != nil {
			t.Fatal(err)
		}
	}
	// A 已耗尽，B 正常：BestQuotaTier 取可选择账户中的最小层级（Normal）。
	if tier := srv.chatgptAuth.BestQuotaTier(ids); tier != chatgptauth.QuotaNormal {
		t.Fatalf("多账户最佳额度层级 = %d", tier)
	}
	if tier := srv.chatgptAuth.BestQuotaTier([]string{ids[0], ids[1]}); tier != chatgptauth.QuotaNormal {
		t.Fatalf("A 耗尽 + B 正常 = %d", tier)
	}
	if tier := srv.chatgptAuth.BestQuotaTier([]string{ids[0]}); tier != chatgptauth.QuotaExhausted {
		t.Fatalf("仅 A（已耗尽）= %d", tier)
	}
	// 多账户候选按 BestQuotaTier 排序：只有耗尽账户的候选应排后。
	exhaustedCandidate := router.Candidate{Provider: &config.Provider{Name: "codex_a", AuthType: "chatgptOAuth", AccountIDs: []string{ids[0]}}, TargetModel: "m"}
	healthyCandidate := router.Candidate{Provider: &config.Provider{Name: "codex_b", AuthType: "chatgptOAuth", AccountIDs: []string{ids[1], ids[2]}}, TargetModel: "m"}
	matched := &router.Match{RouteMatch: "gpt-*", QuotaAware: true, Candidates: []router.Candidate{exhaustedCandidate, healthyCandidate}}
	if got := srv.applyQuotaOrder(matched, []int{0, 1}, -1); got[0] != 1 || got[1] != 0 {
		t.Fatalf("quotaAware 应优先有额度候选: %v", got)
	}
	if got := srv.applyQuotaOrder(matched, []int{0, 1}, 0); got[0] != 0 || got[1] != 1 {
		t.Fatalf("粘性命中的候选应保持队首: %v", got)
	}

	// 粘性键包含有序账户列表；改序或增删账户都会失效。
	c1 := router.Candidate{Provider: &config.Provider{Name: "codex", AuthType: "chatgptOAuth", AccountIDs: []string{"a", "b"}}, TargetModel: "m"}
	c2 := router.Candidate{Provider: &config.Provider{Name: "codex", AuthType: "chatgptOAuth", AccountIDs: []string{"b", "a"}}, TargetModel: "m"}
	c3 := router.Candidate{Provider: &config.Provider{Name: "codex", AuthType: "chatgptOAuth", AccountIDs: []string{"a", "b", "c"}}, TargetModel: "m"}
	if candidateKey(c1) == candidateKey(c2) || candidateKey(c1) == candidateKey(c3) {
		t.Fatal("账户顺序或列表变化应改变粘性键")
	}
	if candidateKey(c1) != "codex/m@a,b" {
		t.Fatalf("多账户粘性键 = %q", candidateKey(c1))
	}
	// 通过 selector 验证：记住旧键后改序，新候选列表不会命中旧粘性映射。
	sel := balancer.New()
	oldKeys := []string{candidateKey(c1), candidateKey(healthyCandidate)}
	sel.SelectWithSticky("gpt-*", balancer.StrategyRoundRobin, oldKeys, "", nil)
	sel.Remember("gpt-*", "session-1", candidateKey(c1))
	newKeys := []string{candidateKey(c2), candidateKey(healthyCandidate)}
	order, sticky := sel.SelectWithSticky("gpt-*", balancer.StrategyRoundRobin, newKeys, "session-1", nil)
	if sticky >= 0 && newKeys[order[0]] == candidateKey(c2) && newKeys[order[0]] != candidateKey(c1) {
		t.Fatalf("改序后不应命中旧粘性键: order=%v sticky=%d", order, sticky)
	}
	if mappings := sel.StickyMappings(); mappings != 1 {
		t.Fatalf("旧映射仍保留直到过期: %d", mappings)
	}
}

// Q12 混合不可选终态：暂停+冷却 → 429 + retry-after；暂停+重授权 → 503 account_reauth_required；全暂停 → 503 all_candidates_paused。
func TestMultiAccountTerminalPriorityMixed(t *testing.T) {
	t.Run("暂停+冷却 -> 429", func(t *testing.T) {
		up := newDiagnoseUpstream(t)
		srv, ids := newMultiAccountServer(t, up, threeAccountsJSON, func(ids []string) string {
			return multiAccountYAML(ids[:2], "", "")
		})
		pauseAccount(t, srv, ids[0], true)
		ticket := srv.chatgptAuth.BeginInvocation(ids[1], "codex", "gpt-6-luna")
		srv.chatgptAuth.ReportAccountCooldown(ticket, chatgptauth.CooldownUsageLimit, http.StatusTooManyRequests, time.Now().Add(time.Hour))
		recorder := responsesRequest(t, srv, nil)
		if recorder.Code != http.StatusTooManyRequests || errorTypeOf(t, recorder) != "account_usage_limited" || recorder.Header().Get("retry-after") == "" {
			t.Fatalf("暂停+冷却 = %d %s retry-after=%q", recorder.Code, recorder.Body.String(), recorder.Header().Get("retry-after"))
		}
		if up.responsesCalls.Load() != 0 {
			t.Fatal("不应出网")
		}
	})

	t.Run("暂停+重授权 -> 503 account_reauth_required", func(t *testing.T) {
		up := newDiagnoseUpstream(t)
		mgr := newFixedChatGPTManager(t)
		srv := newConfigTestServer(t, multiAccountYAML([]string{"acc_ready", "acc_reauth"}, "", ""))
		srv.chatgptAuth = mgr
		srv.resolveHTTPClient = testClientResolver(blockedClient)
		pauseAccount(t, srv, "acc_ready", true)
		recorder := responsesRequest(t, srv, nil)
		if recorder.Code != http.StatusServiceUnavailable || errorTypeOf(t, recorder) != "account_reauth_required" || recorder.Header().Get("retry-after") != "" {
			t.Fatalf("暂停+重授权 = %d %s", recorder.Code, recorder.Body.String())
		}
		if up.responsesCalls.Load() != 0 {
			t.Fatal("不应出网")
		}
	})

	t.Run("全暂停 -> 503 all_candidates_paused", func(t *testing.T) {
		up := newDiagnoseUpstream(t)
		srv, ids := newMultiAccountServer(t, up, threeAccountsJSON, func(ids []string) string {
			return multiAccountYAML(ids, "", "")
		})
		for _, id := range ids {
			pauseAccount(t, srv, id, true)
		}
		recorder := responsesRequest(t, srv, nil)
		if recorder.Code != http.StatusServiceUnavailable || errorTypeOf(t, recorder) != "all_candidates_paused" || recorder.Header().Get("retry-after") != "" {
			t.Fatalf("全暂停 = %d %s", recorder.Code, recorder.Body.String())
		}
	})
}

// 多账户绑定（追加末尾、幂等、超 100 拒）、解绑（剩 ≥2 保持启用、剩 1 归一 accountId 保持启用、剩 0 禁用）、
// 删除被多账户引用的账户报 409。
func TestMultiAccountBindingAndUnbindingAPI(t *testing.T) {
	srv, first, second := newChatGPTGatewayServer(t, "")
	// 绑定到多账户列表：先追加 second。
	recorder := chatGPTAPI(t, srv, http.MethodPut, "/api/chatgpt/accounts/"+second+"/bindings/codex?mode=append", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("追加绑定 = %d %s", recorder.Code, recorder.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["mode"] != "appended" {
		t.Fatalf("追加模式响应 = %#v", payload)
	}
	provider := codexProvider(srv)
	if provider.AccountID != "" || len(provider.AccountIDs) != 2 || provider.AccountIDs[0] != first || provider.AccountIDs[1] != second {
		t.Fatalf("追加后绑定 = %#v", provider)
	}

	// 幂等：再次绑定 second 返回 unchanged。
	recorder = chatGPTAPI(t, srv, http.MethodPut, "/api/chatgpt/accounts/"+second+"/bindings/codex", "")
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"unchanged"`) {
		t.Fatalf("幂等绑定 = %d %s", recorder.Code, recorder.Body.String())
	}

	// 删除仍被多账户引用的账户 → 409 account_in_use。
	recorder = chatGPTAPI(t, srv, http.MethodDelete, "/api/chatgpt/accounts/"+first, "")
	if recorder.Code != http.StatusConflict || errorTypeOf(t, recorder) != "account_in_use" || !strings.Contains(recorder.Body.String(), `"codex"`) {
		t.Fatalf("删除被引用账户 = %d %s", recorder.Code, recorder.Body.String())
	}

	// 解绑 first：剩 1 个账户归一回单值 accountId 且保持启用。
	recorder = chatGPTAPI(t, srv, http.MethodDelete, "/api/chatgpt/accounts/"+first+"/bindings/codex", "")
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"remainingAccounts":1`) || !strings.Contains(recorder.Body.String(), `"enabled":true`) {
		t.Fatalf("解绑剩 1 = %d %s", recorder.Code, recorder.Body.String())
	}
	provider = codexProvider(srv)
	if provider.AccountID != second || len(provider.AccountIDs) != 0 || !provider.IsEnabled() {
		t.Fatalf("剩 1 个应归一回 accountId 且保持启用: %#v", provider)
	}

	// 追加回 first，再解绑 second：剩 1 仍保持启用。
	recorder = chatGPTAPI(t, srv, http.MethodPut, "/api/chatgpt/accounts/"+first+"/bindings/codex?mode=append", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("再次追加 = %d %s", recorder.Code, recorder.Body.String())
	}
	recorder = chatGPTAPI(t, srv, http.MethodDelete, "/api/chatgpt/accounts/"+second+"/bindings/codex", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("解绑 second = %d %s", recorder.Code, recorder.Body.String())
	}
	provider = codexProvider(srv)
	if provider.AccountID != first || len(provider.AccountIDs) != 0 || !provider.IsEnabled() {
		t.Fatalf("解绑后剩 1 个 = %#v", provider)
	}

	// 解绑最后一个账户：清空并禁用。
	recorder = chatGPTAPI(t, srv, http.MethodDelete, "/api/chatgpt/accounts/"+first+"/bindings/codex", "")
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"remainingAccounts":0`) || !strings.Contains(recorder.Body.String(), `"enabled":false`) {
		t.Fatalf("解绑最后一个 = %d %s", recorder.Code, recorder.Body.String())
	}
	provider = codexProvider(srv)
	if provider.AccountID != "" || len(provider.AccountIDs) != 0 || provider.IsEnabled() {
		t.Fatalf("解绑最后一个应禁用: %#v", provider)
	}

	// 解绑不存在的绑定 → 409。
	recorder = chatGPTAPI(t, srv, http.MethodDelete, "/api/chatgpt/accounts/"+second+"/bindings/codex", "")
	if recorder.Code != http.StatusConflict || errorTypeOf(t, recorder) != "binding_not_found" {
		t.Fatalf("重复解绑 = %d %s", recorder.Code, recorder.Body.String())
	}
}

// 多账户绑定上限 100 与列表模式默认追加。
func TestMultiAccountBindingLimitAndListModeAppend(t *testing.T) {
	mgr := newFixedChatGPTManager(t)
	// 构造 101 个账户：基础 3 个 + 补充 98 个。
	extra := make([]string, 0, 100)
	accounts := []map[string]any{
		{"id": "acc_ready", "chatgptAccountId": "remote-ready", "accessToken": "fake-a", "refreshToken": "fake-r", "expiresAt": "2099-01-01T00:00:00Z"},
		{"id": "acc_reauth", "chatgptAccountId": "remote-reauth", "accessToken": "fake-a", "refreshToken": "fake-r", "expiresAt": "2099-01-01T00:00:00Z"},
		{"id": "acc_expired", "chatgptAccountId": "remote-expired", "accessToken": "fake-a", "refreshToken": "fake-r", "expiresAt": "2099-01-01T00:00:00Z"},
	}
	for i := 0; i < 100; i++ {
		id := fmt.Sprintf("acc_extra_%03d", i)
		extra = append(extra, id)
		accounts = append(accounts, map[string]any{
			"id": id, "chatgptAccountId": "remote-" + id, "accessToken": "fake-a", "refreshToken": "fake-r", "expiresAt": "2099-01-01T00:00:00Z",
		})
	}
	raw, _ := json.Marshal(map[string]any{"version": 1, "accounts": accounts})
	path := filepath.Join(t.TempDir(), "accounts.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	var err error
	mgr, err = chatgptauth.New(path, blockedClient)
	if err != nil {
		t.Fatal(err)
	}
	bound := append([]string{"acc_ready"}, extra[:99]...) // 100 个
	srv := newConfigTestServer(t, multiAccountYAML(bound, "", ""))
	srv.chatgptAuth = mgr
	srv.resolveHTTPClient = testClientResolver(blockedClient)
	// 列表模式（len(accountIds) >= 2）绑定新账户默认追加；超 100 返回 400。
	recorder := chatGPTAPI(t, srv, http.MethodPut, "/api/chatgpt/accounts/acc_reauth/bindings/codex", "")
	if recorder.Code != http.StatusBadRequest || errorTypeOf(t, recorder) != "config_validation_error" {
		t.Fatalf("超过 100 上限 = %d %s", recorder.Code, recorder.Body.String())
	}
	// 单元素 accountIds 也视为列表模式，绑定默认追加而不是替换。
	one := multiAccountYAML([]string{"acc_ready"}, "", "")
	srv2 := newConfigTestServer(t, one)
	srv2.chatgptAuth = mgr
	srv2.resolveHTTPClient = testClientResolver(blockedClient)
	recorder = chatGPTAPI(t, srv2, http.MethodPut, "/api/chatgpt/accounts/acc_expired/bindings/codex", "")
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"appended"`) {
		t.Fatalf("单元素 accountIds 应追加 = %d %s", recorder.Code, recorder.Body.String())
	}
	provider := codexProvider(srv2)
	if len(provider.AccountIDs) != 2 || provider.AccountIDs[0] != "acc_ready" || provider.AccountIDs[1] != "acc_expired" {
		t.Fatalf("追加后 = %#v", provider)
	}
}

// 多账户健康检测聚合状态与 AttemptDetail / AttemptTrail / 恢复事件。
func TestMultiAccountProviderHealthAggregation(t *testing.T) {
	up := newDiagnoseUpstream(t)
	srv, ids := newMultiAccountServer(t, up, threeAccountsJSON, func(ids []string) string {
		return multiAccountYAML(ids, "", "")
	})
	provider := codexProvider(srv)
	status := srv.chatGPTProviderStatus("codex", &provider)
	if status.Status != "unverified" || !strings.Contains(status.Message, "3/3 个账户可选") {
		t.Fatalf("初始多账户健康 = %#v", status)
	}
	// 一个账户经该 Provider 成功 → ok 并带可选计数。
	mgr := srv.chatgptAuth
	mgr.FinishInvocation(mgr.BeginInvocation(ids[1], "codex", "gpt-6-luna"), chatgptauth.InvocationResult{Success: true, HTTPStatus: 200})
	status = srv.chatGPTProviderStatus("codex", &provider)
	if status.Status != "ok" || !strings.Contains(status.Message, "3/3 个账户可选") || !strings.Contains(status.Message, "最近一次真实调用成功") {
		t.Fatalf("多账户健康成功 = %#v", status)
	}
	// 暂停一个账户：可选计数变为 2/3。
	pauseAccount(t, srv, ids[0], true)
	status = srv.chatGPTProviderStatus("codex", &provider)
	if status.Status != "ok" || !strings.Contains(status.Message, "2/3 个账户可选") {
		t.Fatalf("部分暂停健康 = %#v", status)
	}
	// 其余可选账户冷却：仅剩一个可选 → 1/3。
	pauseAccount(t, srv, ids[0], false)
	for _, id := range []string{ids[0], ids[2]} {
		ticket := mgr.BeginInvocation(id, "codex", "gpt-6-luna")
		mgr.ReportAccountCooldown(ticket, chatgptauth.CooldownUsageLimit, http.StatusTooManyRequests, time.Now().Add(time.Hour))
	}
	status = srv.chatGPTProviderStatus("codex", &provider)
	if status.Status != "ok" || !strings.Contains(status.Message, "1/3 个账户可选") {
		t.Fatalf("部分冷却健康 = %#v", status)
	}
	// 全部冷却 → warn + 最早恢复时间。
	ticket := mgr.BeginInvocation(ids[1], "codex", "gpt-6-luna")
	mgr.ReportAccountCooldown(ticket, chatgptauth.CooldownUsageLimit, http.StatusTooManyRequests, time.Now().Add(time.Hour))
	status = srv.chatGPTProviderStatus("codex", &provider)
	if status.Status != "warn" || !strings.Contains(status.Message, "0/3 个账户可选") || !strings.Contains(status.Message, "全部账户冷却中") {
		t.Fatalf("全部冷却健康 = %#v", status)
	}
	// 全部暂停 → unchecked。
	for _, id := range ids {
		mgr.ClearCooldown(id)
		pauseAccount(t, srv, id, true)
	}
	status = srv.chatGPTProviderStatus("codex", &provider)
	if status.Status != "unchecked" || !strings.Contains(status.Message, "暂停") {
		t.Fatalf("全部暂停健康 = %#v", status)
	}
}

// 绑定变化事件覆盖多账户追加/移除/改绑。
func TestMultiAccountBindingChangeEvents(t *testing.T) {
	srv, first, second := newChatGPTGatewayServer(t, "")
	withAccountEvents(srv)
	if recorder := putConfig(t, srv, multiAccountYAML([]string{first, second}, "", ""), ""); recorder.Code != http.StatusOK {
		t.Fatalf("保存多账户配置 = %d %s", recorder.Code, recorder.Body.String())
	}
	events := srv.eventLog.AccountEvents("", 0)
	if len(events) != 1 || events[0].Kind != "account_binding_changed" || events[0].Provider != "codex" {
		t.Fatalf("多账户绑定事件 = %#v", events)
	}
	if !strings.Contains(events[0].Detail, "绑定") || len(events[0].AccountIDs) < 2 {
		t.Fatalf("事件详情/账户 = %#v", events[0])
	}
}

// 终态无真实尝试的 accountAuthSkips 明细与轨迹。
func TestMultiAccountReauthSkipDetails(t *testing.T) {
	mgr := newFixedChatGPTManager(t)
	srv := newConfigTestServer(t, multiAccountYAML([]string{"acc_reauth"}, "", ""))
	srv.chatgptAuth = mgr
	srv.resolveHTTPClient = testClientResolver(blockedClient)
	recorder := responsesRequest(t, srv, nil)
	if recorder.Code != http.StatusServiceUnavailable || errorTypeOf(t, recorder) != "account_reauth_required" {
		t.Fatalf("全重授权 = %d %s", recorder.Code, recorder.Body.String())
	}
	record := lastRequestLog(t, srv)
	if len(record.AttemptDetails) != 1 || record.AttemptDetails[0].Kind != "account_auth_skip" || record.AttemptDetails[0].Reason != "account_reauth_required" || record.AttemptDetails[0].AccountID != "acc_reauth" {
		t.Fatalf("明细 = %#v", record.AttemptDetails)
	}
	if record.Attempts != 0 {
		t.Fatalf("无真实请求 attempts 应为 0: %d", record.Attempts)
	}
	if record.AttemptTrail != "codex:account_reauth_required" {
		t.Fatalf("轨迹 = %q", record.AttemptTrail)
	}
}

// usage_limit_reached 嵌套 response.error 形态解析。
func TestUsageLimitResetAtNestedResponseError(t *testing.T) {
	now := time.Unix(1_900_000_000, 0)
	body := `{"type":"response.failed","response":{"status":"failed","error":{"type":"usage_limit_reached","resets_in_seconds":120}}}`
	got, ok := usageLimitResetAt(http.StatusTooManyRequests, body, 0, now)
	if !ok || !got.Equal(now.Add(120*time.Second)) {
		t.Fatalf("嵌套形态 = %v %v", got, ok)
	}
	class, until, reason, ok := classifyAccountCooldown(http.StatusTooManyRequests, body, 0, now)
	if !ok || class != chatgptauth.CooldownUsageLimit || reason != "429/usage_limit" || !until.Equal(now.Add(120*time.Second)) {
		t.Fatalf("classifyAccountCooldown = %q %v %q %v", class, until, reason, ok)
	}
}

// 多账户 AttemptTrail 使用 provider#accountId:reason 格式。
func TestMultiAccountTrailFormat(t *testing.T) {
	if got := accountAttemptTrail("codex", "acc_a", true, nil, 0, "429/usage_limit"); got != "codex#acc_a:429/usage_limit" {
		t.Fatalf("多账户 trail = %q", got)
	}
	if got := accountAttemptTrail("codex", "acc_a", false, nil, 429, "429/ratelimit"); got != "codex:429/ratelimit" {
		t.Fatalf("单账户 trail = %q", got)
	}
	_ = metrics.RequestLog{}
	_ = fmt.Sprint
}

package main

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// newMultiAccountDiagnoseServer 返回 codex Provider 绑定 [first, second] 的网关。
func newMultiAccountDiagnoseServer(t *testing.T, up *diagnoseUpstream) (*server, string, string) {
	t.Helper()
	srv, first, second := newDiagnoseServer(t, up, "")
	srv.cfgMu.Lock()
	codex := srv.cfg.Providers["codex"]
	codex.AccountID = ""
	codex.AccountIDs = []string{first, second}
	srv.cfgMu.Unlock()
	return srv, first, second
}

func TestChatGPTDiagnoseMultiAccountProviderAcceptsBoundAccount(t *testing.T) {
	up := newDiagnoseUpstream(t)
	srv, first, second := newMultiAccountDiagnoseServer(t, up)
	for _, id := range []string{first, second} {
		recorder := diagnoseRequest(t, srv, id, inferenceBody("fake-model"), nil)
		out := decodeDiagnose(t, recorder)
		if step := stepOf(out, "inference"); step.Status != "success" {
			t.Fatalf("账户 %s 实际调用=%#v", id, step)
		}
		if out.Data.AccountID != id {
			t.Fatalf("诊断归属账户=%q，期望 %q", out.Data.AccountID, id)
		}
	}
	if up.responsesCalls.Load() != 2 {
		t.Fatalf("实际调用次数=%d", up.responsesCalls.Load())
	}
}

func TestChatGPTDiagnoseMultiAccountNeverSwitchesAccount(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusUnauthorized} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			up := newDiagnoseUpstream(t)
			var calls atomic.Int32
			var mu sync.Mutex
			var auths []string
			up.set(&up.responses, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				mu.Lock()
				auths = append(auths, r.Header.Get("Authorization"))
				mu.Unlock()
				writeTestJSON(w, status, map[string]any{"error": map[string]any{"message": "secret-response-error"}})
			})
			srv, first, _ := newMultiAccountDiagnoseServer(t, up)
			recorder := diagnoseRequest(t, srv, first, inferenceBody("fake-model"), nil)
			out := decodeDiagnose(t, recorder)
			if step := stepOf(out, "inference"); step.Status != "failure" {
				t.Fatalf("诊断结论=%#v", step)
			}
			mu.Lock()
			gotAuths := append([]string(nil), auths...)
			mu.Unlock()
			if calls.Load() != 1 || len(gotAuths) != 1 || gotAuths[0] != "Bearer fake-access-a" {
				t.Fatalf("诊断切换到其他账户: calls=%d auths=%v", calls.Load(), gotAuths)
			}
			if !srv.chatgptAuth.CooldownUntil(first).IsZero() {
				t.Fatal("诊断不应写入账户冷却")
			}
			assertNoSecrets(t, recorder.Body.String(), "secret-response-error")
		})
	}
}

func TestChatGPTDiagnoseMultiAccountSkipsWhenAccountRemoved(t *testing.T) {
	up := newDiagnoseUpstream(t)
	srv, first, second := newMultiAccountDiagnoseServer(t, up)
	// 请求校验阶段：Provider 不再包含被诊断账户。
	srv.cfgMu.Lock()
	srv.cfg.Providers["codex"].AccountIDs = []string{second}
	srv.cfgMu.Unlock()
	recorder := diagnoseRequest(t, srv, first, inferenceBody("fake-model"), nil)
	if recorder.Code != http.StatusBadRequest || errorTypeOf(t, recorder) != "invalid_diagnose_target" {
		t.Fatalf("未绑定账户诊断=%d %s", recorder.Code, recorder.Body.String())
	}
	if up.responsesCalls.Load() != 0 {
		t.Fatal("未绑定账户仍发起实际调用")
	}

	// 诊断执行期间绑定变化：计划阶段通过后，实际调用前再次校验应跳过。
	step := srv.diagnoseChatGPTInferencePlan(context.Background(), first, chatGPTDiagnosePlan{mode: "provider", provider: "codex", model: "fake-model", prompt: chatGPTDiagnosePrompt})
	if step.Status != "skipped" || !strings.Contains(step.Message, "绑定在诊断期间已变化") {
		t.Fatalf("执行期绑定变化=%#v", step)
	}
	if up.responsesCalls.Load() != 0 {
		t.Fatal("执行期绑定变化仍发起实际调用")
	}
}

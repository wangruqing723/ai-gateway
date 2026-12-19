package chatgptauth

import (
	"testing"
	"time"
)

func TestBestQuotaTierUsesBestSelectableAccount(t *testing.T) {
	env := newTestEnv(t)
	now := env.clock.Now()
	normal := env.addAccount("remote-normal", "normal@example.invalid", "refresh-normal", now.Add(time.Hour))
	low := env.addAccount("remote-low", "low@example.invalid", "refresh-low", now.Add(time.Hour))
	exhausted := env.addAccount("remote-exhausted", "exhausted@example.invalid", "refresh-exhausted", now.Add(time.Hour))
	paused := env.addAccount("remote-paused", "paused@example.invalid", "refresh-paused", now.Add(time.Hour))
	cooling := env.addAccount("remote-cooling", "cooling@example.invalid", "refresh-cooling", now.Add(time.Hour))
	reauth := env.addAccount("remote-reauth", "reauth@example.invalid", "", time.Time{})
	setFreshQuota := func(id string, remaining float64) {
		t.Helper()
		checked := now.Format(time.RFC3339)
		env.m.mu.Lock()
		env.m.accounts[id].Usage = &UsageSnapshot{
			Windows:       []UsageWindow{{Name: "primary", RemainingPercent: remaining}},
			LastAttemptAt: checked, LastSuccessAt: checked, LastCheckedAt: checked,
		}
		env.m.mu.Unlock()
	}
	setFreshQuota(normal, 50)
	setFreshQuota(low, LowQuotaPercent)
	setFreshQuota(exhausted, 0)
	setFreshQuota(paused, 0)
	setFreshQuota(cooling, 0)
	setFreshQuota(reauth, 0)
	if _, _, _, err := env.m.SetPaused(paused, true, env.m.Version()); err != nil {
		t.Fatal(err)
	}
	env.m.ReportAccountCooldown(env.m.BeginInvocation(cooling, "codex", "m"), CooldownQuota, 402, now.Add(time.Minute))

	if got := env.m.BestQuotaTier([]string{exhausted, low, normal}); got != QuotaNormal {
		t.Fatalf("最优可选额度 = %d，期望 normal", got)
	}
	if got := env.m.BestQuotaTier([]string{exhausted, low}); got != QuotaLow {
		t.Fatalf("无 normal 时最优额度 = %d，期望 low", got)
	}
	if got := env.m.BestQuotaTier([]string{exhausted, paused, cooling, reauth}); got != QuotaExhausted {
		t.Fatalf("所有账户不可选时额度 = %d，期望 exhausted", got)
	}
}

func TestQuotaTierUnchangedAndBestQuotaTierUnknown(t *testing.T) {
	env := newTestEnv(t)
	id := env.addAccount("remote-1", "one@example.invalid", "refresh", env.clock.Now().Add(time.Hour))
	if got := env.m.QuotaTier(id); got != QuotaNormal {
		t.Fatalf("无用量快照的既有语义 = %d，期望 normal", got)
	}
	if got := env.m.BestQuotaTier([]string{"missing"}); got != QuotaExhausted {
		t.Fatalf("无可选择账户时 = %d，期望 exhausted", got)
	}
}

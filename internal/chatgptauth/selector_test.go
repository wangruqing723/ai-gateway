package chatgptauth

import (
	"reflect"
	"testing"
	"time"
)

func TestSelectAccountOrderExcludedAndHasMore(t *testing.T) {
	env := newTestEnv(t)
	first := env.addAccount("remote-1", "one@example.invalid", "refresh-1", env.clock.Now().Add(time.Hour))
	second := env.addAccount("remote-2", "two@example.invalid", "refresh-2", env.clock.Now().Add(time.Hour))
	third := env.addAccount("remote-3", "three@example.invalid", "refresh-3", env.clock.Now().Add(time.Hour))

	selected := env.m.SelectAccount([]string{first, second, third}, nil)
	if selected.AccountID != first || !selected.HasMore {
		t.Fatalf("选择结果 = %#v", selected)
	}
	selected = env.m.SelectAccount([]string{first, second, third}, map[string]struct{}{first: {}})
	if selected.AccountID != second || !selected.HasMore {
		t.Fatalf("排除首账户后的选择 = %#v", selected)
	}
	selected = env.m.SelectAccount([]string{first, second, third}, map[string]struct{}{first: {}, second: {}, third: {}})
	if selected.AccountID != "" || selected.HasMore {
		t.Fatalf("全部排除后不应选择账户：%#v", selected)
	}
}

func TestSelectAccountClassifiesMissingPausedReauthCooldown(t *testing.T) {
	env := newTestEnv(t)
	paused := env.addAccount("remote-paused", "paused@example.invalid", "refresh-p", env.clock.Now().Add(time.Hour))
	cooling := env.addAccount("remote-cool", "cool@example.invalid", "refresh-c", env.clock.Now().Add(time.Hour))
	reauth := env.addAccount("remote-reauth", "reauth@example.invalid", "", time.Time{})
	mixedPausedCooldown := env.addAccount("remote-mixed", "mixed@example.invalid", "refresh-m", env.clock.Now().Add(time.Hour))
	if _, _, _, err := env.m.SetPaused(paused, true, env.m.Version()); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := env.m.SetPaused(mixedPausedCooldown, true, env.m.Version()); err != nil {
		t.Fatal(err)
	}
	env.m.ReportAccountCooldown(env.m.BeginInvocation(cooling, "codex", "m"), CooldownQuota, 402, env.clock.Now().Add(2*time.Minute))
	env.m.ReportAccountCooldown(env.m.BeginInvocation(mixedPausedCooldown, "codex", "m"), CooldownQuota, 402, env.clock.Now().Add(time.Minute))

	ids := []string{"missing", paused, reauth, cooling, mixedPausedCooldown}
	selected := env.m.SelectAccount(ids, nil)
	if selected.AccountID != "" || selected.MissingCount != 1 || selected.PausedCount != 2 || selected.ReauthCount != 1 || selected.CooldownCount != 1 {
		t.Fatalf("分类结果 = %#v", selected)
	}
	if want := env.clock.Now().Add(2 * time.Minute); !selected.SoonestCooldown.Equal(want) {
		t.Fatalf("暂停账户应优先于冷却，最早冷却时间 = %v，期望 %v", selected.SoonestCooldown, want)
	}
}

func TestInspectAccountsReturnsFullOrderedSummary(t *testing.T) {
	env := newTestEnv(t)
	selectable := env.addAccount("remote-ok", "ok@example.invalid", "refresh-ok", env.clock.Now().Add(time.Hour))
	paused := env.addAccount("remote-paused", "paused@example.invalid", "refresh-p", env.clock.Now().Add(time.Hour))
	cooling := env.addAccount("remote-cool", "cool@example.invalid", "refresh-c", env.clock.Now().Add(time.Hour))
	reauth := env.addAccount("remote-reauth", "reauth@example.invalid", "", time.Time{})
	if _, _, _, err := env.m.SetPaused(paused, true, env.m.Version()); err != nil {
		t.Fatal(err)
	}
	env.m.ReportAccountCooldown(env.m.BeginInvocation(cooling, "codex", "m"), CooldownUsageLimit, 429, env.clock.Now().Add(time.Minute))
	ids := []string{selectable, "missing", paused, cooling, reauth}
	summary := env.m.InspectAccounts(ids)
	if summary.Total != len(ids) || !reflect.DeepEqual(summary.SelectableIDs, []string{selectable}) || !reflect.DeepEqual(summary.MissingIDs, []string{"missing"}) || !reflect.DeepEqual(summary.PausedIDs, []string{paused}) || !reflect.DeepEqual(summary.CooldownIDs, []string{cooling}) || !reflect.DeepEqual(summary.ReauthIDs, []string{reauth}) {
		t.Fatalf("账户摘要 = %#v", summary)
	}
	if want := env.clock.Now().Add(time.Minute); !summary.SoonestCooldown.Equal(want) {
		t.Fatalf("最早冷却时间 = %v，期望 %v", summary.SoonestCooldown, want)
	}
}

func TestInspectAccountsAndSelectionCooldownSummary(t *testing.T) {
	env := newTestEnv(t)
	first := env.addAccount("remote-first", "first@example.invalid", "refresh-1", env.clock.Now().Add(time.Hour))
	second := env.addAccount("remote-second", "second@example.invalid", "refresh-2", env.clock.Now().Add(time.Hour))
	env.m.ReportAccountCooldown(env.m.BeginInvocation(first, "codex", "m"), CooldownRateLimit, 429, env.clock.Now().Add(2*time.Minute))
	env.m.ReportAccountCooldown(env.m.BeginInvocation(second, "codex", "m"), CooldownQuota, 402, env.clock.Now().Add(time.Minute))
	selection := env.m.SelectAccount([]string{first, second}, nil)
	if selection.AccountID != "" || selection.CooldownCount != 2 || !selection.SoonestCooldown.Equal(env.clock.Now().Add(time.Minute)) {
		t.Fatalf("全冷却选择摘要 = %#v", selection)
	}
	summary := env.m.InspectAccounts([]string{first, second})
	if !reflect.DeepEqual(summary.CooldownIDs, []string{first, second}) || !summary.SoonestCooldown.Equal(selection.SoonestCooldown) {
		t.Fatalf("Inspect 与 Select 冷却摘要不一致：%#v", summary)
	}
}

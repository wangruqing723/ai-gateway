package chatgptauth

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestReportAccountCooldownClassDurationsAndAuthOverride(t *testing.T) {
	tests := []struct {
		class    CooldownClass
		status   int
		duration time.Duration
	}{
		{CooldownUsageLimit, 429, DefaultCooldown},
		{CooldownQuota, 402, QuotaCooldown},
		{CooldownAuth, 401, AuthCooldown},
		{CooldownRateLimit, 429, RateLimitCooldown},
		// 默认时长规则在下方分别验证。
	}
	for _, tt := range tests {
		t.Run(string(tt.class), func(t *testing.T) {
			env := newTestEnv(t)
			id := env.addAccount("remote-1", "one@example.invalid", "fake-refresh", env.clock.Now().Add(time.Hour))
			now := env.clock.Now()
			until := time.Time{}
			if tt.class == CooldownAuth {
				until = now.Add(24 * time.Hour) // auth 必须忽略上游给定时间
			} else if tt.class == CooldownUsageLimit {
				until = now.Add(MaxCooldown + time.Hour) // usage_limit 允许上游时间但限制最大值
			}
			got := env.m.ReportAccountCooldown(env.m.BeginInvocation(id, "codex", "m"), tt.class, tt.status, until)
			want := now.Add(tt.duration)
			if tt.class == CooldownUsageLimit {
				want = now.Add(MaxCooldown)
			}
			if !got.Equal(want) {
				t.Fatalf("冷却截止时间 = %v，期望 %v", got, want)
			}
			gotUntil, reason, status := env.m.CooldownInfo(id)
			if !gotUntil.Equal(got) || reason != tt.class || status != tt.status {
				t.Fatalf("冷却信息 = (%v, %q, %d)", gotUntil, reason, status)
			}
			view, ok := env.m.Account(id)
			if !ok || view.CooldownReason != string(tt.class) || view.CooldownStatus != tt.status {
				t.Fatalf("账户视图未透出冷却原因与状态：%#v", view)
			}
		})
	}
}

func TestReportAccountCooldownMonotonicReasonAndFloor(t *testing.T) {
	env := newTestEnv(t)
	id := env.addAccount("remote-1", "one@example.invalid", "fake-refresh", env.clock.Now().Add(time.Hour))
	now := env.clock.Now()
	first := env.m.BeginInvocation(id, "codex", "m")
	if got := env.m.ReportAccountCooldown(first, CooldownRateLimit, 429, now.Add(time.Hour)); !got.Equal(now.Add(time.Hour)) {
		t.Fatalf("普通限流截止时间 = %v", got)
	}
	// 普通限流升级为异常冷却：保留较晚截止时间并切换为异常原因。
	exception := env.m.BeginInvocation(id, "codex", "m")
	if got := env.m.ReportAccountCooldown(exception, CooldownQuota, 402, now.Add(10*time.Minute)); !got.Equal(now.Add(time.Hour)) {
		t.Fatalf("升级异常冷却不应缩短已有截止时间：%v", got)
	}
	if _, reason, status := env.m.CooldownInfo(id); reason != CooldownQuota || status != 402 {
		t.Fatalf("普通限流升级后原因状态 = %q/%d", reason, status)
	}
	if _, changed, err := env.m.ClearCooldown(id); err != nil || !changed {
		t.Fatalf("清除冷却 changed=%v err=%v", changed, err)
	}
	if got := env.m.ReportAccountCooldown(first, CooldownAuth, 401, time.Time{}); !got.IsZero() {
		t.Fatalf("冷却下限前的迟到结果不应生效：%v", got)
	}
	if until, reason, status := env.m.CooldownInfo(id); !until.IsZero() || reason != "" || status != 0 {
		t.Fatalf("手动解除后仍有冷却元数据：%v %q %d", until, reason, status)
	}
}

func TestCooldownRateLimitDoesNotEmitOrRecover(t *testing.T) {
	env := newTestEnv(t)
	recorder := recordEvents(env.m)
	id := env.addAccount("remote-1", "one@example.invalid", "fake-refresh", env.clock.Now().Add(time.Hour))
	now := env.clock.Now()
	ticket := env.m.BeginInvocation(id, "codex", "m")
	env.m.ReportAccountCooldown(ticket, CooldownRateLimit, 429, time.Time{})
	env.m.FinishInvocation(env.m.BeginInvocation(id, "codex", "m"), InvocationResult{Success: true, HTTPStatus: 200})
	if got := recorder.kinds(); len(got) != 0 {
		t.Fatalf("普通限流不得触发异常/恢复事件：%v", got)
	}
	if until, reason, _ := env.m.CooldownInfo(id); !until.Equal(now.Add(RateLimitCooldown)) || reason != CooldownRateLimit {
		t.Fatalf("普通限流冷却状态 = %v/%q", until, reason)
	}
}

func TestAbnormalCooldownEmitsOnceAndRecoversOnLaterSuccess(t *testing.T) {
	for _, class := range []CooldownClass{CooldownUsageLimit, CooldownQuota, CooldownAuth} {
		t.Run(string(class), func(t *testing.T) {
			env := newTestEnv(t)
			recorder := recordEvents(env.m)
			id := env.addAccount("remote-1", "one@example.invalid", "fake-refresh", env.clock.Now().Add(time.Hour))
			now := env.clock.Now()
			ticket := env.m.BeginInvocation(id, "codex", "m")
			env.m.ReportAccountCooldown(ticket, class, 429, time.Time{})
			env.m.ReportAccountCooldown(env.m.BeginInvocation(id, "codex", "m"), class, 429, now.Add(2*time.Minute))
			if got := recorder.kinds(); !reflect.DeepEqual(got, []string{EventCooldown}) {
				t.Fatalf("冷却延长期间事件不应重复：%v", got)
			}
			env.m.FinishInvocation(env.m.BeginInvocation(id, "codex", "m"), InvocationResult{Success: false, HTTPStatus: 500})
			if got := recorder.kinds(); !reflect.DeepEqual(got, []string{EventCooldown}) {
				t.Fatalf("失败调用不能触发恢复：%v", got)
			}
			env.m.FinishInvocation(env.m.BeginInvocation(id, "codex", "m"), InvocationResult{Success: true, HTTPStatus: 200})
			if got := recorder.kinds(); !reflect.DeepEqual(got, []string{EventCooldown, EventRecovered}) {
				t.Fatalf("新调用成功后的事件 = %v", got)
			}
			if event := recorder.all()[1]; event.Detail != "冷却后的新调用已成功" {
				t.Fatalf("恢复详情 = %q", event.Detail)
			}
			if until := env.m.CooldownUntil(id); until.IsZero() {
				t.Fatal("成功不能清除尚未到期的冷却")
			}
		})
	}
}

func TestRefreshCooldownDefaultsAndDoesNotEmitCooldownEvent(t *testing.T) {
	env := newTestEnv(t)
	recorder := recordEvents(env.m)
	id := env.addAccount("remote-1", "one@example.invalid", "fake-refresh", env.clock.Now().Add(time.Hour))
	env.m.BeginInvocation(id, "codex", "m")
	got := env.m.ReportRefreshCooldown(id, "codex")
	if want := env.clock.Now().Add(RefreshCooldown); !got.Equal(want) {
		t.Fatalf("刷新冷却 = %v，期望 %v", got, want)
	}
	if later := env.m.ReportRefreshCooldown(id, "codex"); !later.Equal(got) {
		t.Fatalf("重复刷新失败应单调不缩短冷却：%v", later)
	}
	if until, reason, status := env.m.CooldownInfo(id); !until.Equal(got) || reason != CooldownRefresh || status != 0 {
		t.Fatalf("刷新冷却信息 = %v/%q/%d", until, reason, status)
	}
	if len(recorder.kinds()) != 0 {
		t.Fatalf("刷新冷却不应重复写异常事件：%v", recorder.kinds())
	}
}

func TestReportRefreshCooldownHonorsCooldownFloor(t *testing.T) {
	env := newTestEnv(t)
	id := env.addAccount("remote-1", "one@example.invalid", "fake-refresh", env.clock.Now().Add(time.Hour))
	env.m.BeginInvocation(id, "codex", "m")
	if _, _, err := env.m.ClearCooldown(id); err != nil {
		t.Fatal(err)
	}
	if got := env.m.ReportRefreshCooldown(id, "codex"); !got.IsZero() {
		t.Fatalf("解除冷却前的刷新失败不应重新建立冷却：%v", got)
	}
	if got := env.m.ReportAccountCooldown(env.m.BeginInvocation(id, "codex", "m"), CooldownRefresh, 0, time.Time{}); !got.IsZero() {
		t.Fatalf("refresh 不能通过通用上游冷却报告入口生效：%v", got)
	}
}

func TestClearCooldownDoesNotDiscardRecoveryEvidence(t *testing.T) {
	env := newTestEnv(t)
	recorder := recordEvents(env.m)
	id := env.addAccount("remote-1", "one@example.invalid", "fake-refresh", env.clock.Now().Add(time.Hour))
	ticket := env.m.BeginInvocation(id, "codex", "m")
	env.m.ReportAccountCooldown(ticket, CooldownQuota, 402, time.Time{})
	_, _, _ = env.m.ClearCooldown(id)
	env.m.FinishInvocation(env.m.BeginInvocation(id, "codex", "m"), InvocationResult{Success: true, HTTPStatus: 200})
	if got := recorder.kinds(); !reflect.DeepEqual(got, []string{EventCooldown, EventCooldownCleared, EventRecovered}) {
		t.Fatalf("手动清除后真实成功应提供恢复证据：%v", got)
	}
}

func TestCooldownConcurrentReadWrite(t *testing.T) {
	env := newTestEnv(t)
	id := env.addAccount("remote-1", "one@example.invalid", "fake-refresh", env.clock.Now().Add(time.Hour))
	const workers, iterations = 8, 40
	var wg sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				switch (worker + i) % 4 {
				case 0:
					ticket := env.m.BeginInvocation(id, "codex", "m")
					env.m.ReportAccountCooldown(ticket, CooldownUsageLimit, 429, env.clock.Now().Add(time.Minute))
				case 1:
					_, _, _ = env.m.CooldownInfo(id)
					_ = env.m.SelectAccount([]string{id}, nil)
				case 2:
					_ = env.m.InspectAccounts([]string{id})
					_ = env.m.BestQuotaTier([]string{id})
				case 3:
					_, _, _ = env.m.ClearCooldown(id)
				}
			}
		}(worker)
	}
	wg.Wait()
}

func TestCooldownExpiredMetadataOmittedFromAccountView(t *testing.T) {
	env := newTestEnv(t)
	id := env.addAccount("remote-1", "one@example.invalid", "fake-refresh", env.clock.Now().Add(time.Hour))
	env.m.ReportAccountCooldown(env.m.BeginInvocation(id, "codex", "m"), CooldownQuota, 402, time.Time{})
	env.clock.Advance(QuotaCooldown + time.Second)
	view, ok := env.m.Account(id)
	if !ok || view.CooldownUntil != "" || view.CooldownReason != "" || view.CooldownStatus != 0 {
		t.Fatalf("到期冷却元数据应省略：%#v", view)
	}
	watch, err := env.m.WatchAdmission(context.Background(), id)
	if err != nil {
		t.Fatalf("冷却到期后准入失败：%v", err)
	}
	watch.Release()
}

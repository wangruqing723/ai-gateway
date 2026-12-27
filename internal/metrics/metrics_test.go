package metrics

import (
	"encoding/json"
	"strconv"
	"sync"
	"testing"
	"time"
)

// 窗口可配：桶数按窗口分配，超界值夹到边界，0 回落默认值。
func TestNewCollectorWithWindowClampsRange(t *testing.T) {
	tests := []struct {
		name  string
		input int
		want  int
	}{
		{name: "零值取默认", input: 0, want: DefaultWindowMinutes},
		{name: "负值取默认", input: -5, want: DefaultWindowMinutes},
		{name: "下界", input: 1, want: 1},
		{name: "上界", input: MaxWindowMinutes, want: MaxWindowMinutes},
		{name: "超上界夹住", input: MaxWindowMinutes + 100, want: MaxWindowMinutes},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewCollectorWithWindow(10, tt.input)
			if got := c.WindowMinutes(); got != tt.want {
				t.Fatalf("WindowMinutes() = %d, want %d", got, tt.want)
			}
			if got := len(c.buckets); got != bucketsForWindow(tt.want) {
				t.Fatalf("桶数 = %d, want %d", got, bucketsForWindow(tt.want))
			}
		})
	}
}

// 窗口出现在响应里，前端据此渲染「最近 N 分钟」文案，不把长度写死。
func TestMetricsReportsWindowMinutes(t *testing.T) {
	c := NewCollectorWithWindow(10, 5)
	now := time.Date(2026, 8, 28, 10, 0, 0, 0, time.UTC)
	if got := c.Metrics(now).Summary.WindowMinutes; got != 5 {
		t.Fatalf("Summary.WindowMinutes = %d, want 5", got)
	}
}

// 放大窗口时，仍落在新窗口内的历史桶要搬过去而不是清零：
// 保存一次配置就把指标归零，会让「改配置」和「指标归零」在界面上分不清。
func TestSetWindowGrowKeepsInWindowHistory(t *testing.T) {
	c := NewCollectorWithWindow(10, 1)
	now := time.Now()
	c.Add(RequestLog{ID: "a", Started: now.Add(-30 * time.Second), Status: 200, Provider: "p", DurationMs: 10})
	c.Add(RequestLog{ID: "b", Started: now.Add(-20 * time.Second), Status: 200, Provider: "p", DurationMs: 20})

	if got := c.Metrics(now).Summary.WindowRequests; got != 2 {
		t.Fatalf("放大前窗口内请求数 = %d, want 2", got)
	}
	c.SetWindow(10)
	if got := c.WindowMinutes(); got != 10 {
		t.Fatalf("SetWindow(10) 后 WindowMinutes() = %d", got)
	}
	if got := c.Metrics(now).Summary.WindowRequests; got != 2 {
		t.Fatalf("放大窗口后历史桶丢失: WindowRequests = %d, want 2", got)
	}
}

// 缩小窗口时，落在新窗口外的桶要丢掉，不能让旧数据继续算进汇总。
func TestSetWindowShrinkDropsOutOfWindowHistory(t *testing.T) {
	c := NewCollectorWithWindow(10, 10)
	now := time.Now()
	c.Add(RequestLog{ID: "old", Started: now.Add(-5 * time.Minute), Status: 200, Provider: "p", DurationMs: 10})
	c.Add(RequestLog{ID: "new", Started: now.Add(-10 * time.Second), Status: 200, Provider: "p", DurationMs: 20})

	if got := c.Metrics(now).Summary.WindowRequests; got != 2 {
		t.Fatalf("缩小前窗口内请求数 = %d, want 2", got)
	}
	c.SetWindow(1)
	if got := c.Metrics(now).Summary.WindowRequests; got != 1 {
		t.Fatalf("缩小窗口后应只剩 1 条（5 分钟前那条已出窗）, got %d", got)
	}
}

// 窗口未变时 SetWindow 是空操作，不重建桶、不丢数据。
func TestSetWindowNoopWhenUnchanged(t *testing.T) {
	c := NewCollectorWithWindow(10, 5)
	now := time.Now()
	c.Add(RequestLog{ID: "a", Started: now.Add(-10 * time.Second), Status: 200, Provider: "p", DurationMs: 10})
	c.SetWindow(5)
	if got := c.Metrics(now).Summary.WindowRequests; got != 1 {
		t.Fatalf("同值 SetWindow 不该动数据: WindowRequests = %d, want 1", got)
	}
}

func TestCollectorLogsFiltersAndRing(t *testing.T) {
	c := NewCollector(2)
	base := time.Date(2026, 6, 27, 10, 0, 0, 0, time.UTC)
	c.Add(RequestLog{ID: "old", Started: base, Status: 200, Provider: "a", Model: "m1", DurationMs: 10})
	c.Add(RequestLog{ID: "keep1", Started: base.Add(time.Second), Status: 500, Provider: "b", Model: "m2", DurationMs: 20, Error: "boom"})
	c.Add(RequestLog{ID: "keep2", Started: base.Add(2 * time.Second), Status: 200, Provider: "b", Model: "m3", Route: "claude-*", TargetModel: "claude-sonnet-4", DurationMs: 30})

	all := c.Logs(LogFilter{Limit: 10})
	if len(all) != 2 {
		t.Fatalf("expected 2 logs after ring overwrite, got %d", len(all))
	}
	if all[0].ID != "keep2" || all[1].ID != "keep1" {
		t.Fatalf("logs should be newest first, got %#v", all)
	}

	errors := c.Logs(LogFilter{Status: "error", Limit: 10})
	if len(errors) != 1 || errors[0].ID != "keep1" {
		t.Fatalf("expected only error log keep1, got %#v", errors)
	}

	provider := c.Logs(LogFilter{Provider: "b", Query: "m3", Limit: 10})
	if len(provider) != 1 || provider[0].ID != "keep2" {
		t.Fatalf("expected provider/query filter to return keep2, got %#v", provider)
	}

	targetModel := c.Logs(LogFilter{Model: "sonnet-4", Limit: 10})
	if len(targetModel) != 1 || targetModel[0].ID != "keep2" {
		t.Fatalf("expected target model filter to return keep2, got %#v", targetModel)
	}
}

func TestCollectorLogsFiltersByAttemptDetails(t *testing.T) {
	c := NewCollector(10)
	c.Add(RequestLog{
		ID: "recovered", Status: 200, Provider: "good", Model: "m", Started: time.Now(),
		AttemptDetails: []AttemptDetail{
			{Sequence: 1, Kind: "request", Provider: "bad", TargetModel: "bad-model", ProviderFormat: "openai", UpstreamStatus: 500, Outcome: "transferred", Reason: "500/server", Error: "upstream failed", UpstreamRequestID: "req_bad"},
			{Sequence: 2, Kind: "request", Provider: "good", ProviderFormat: "openai-responses", UpstreamStatus: 200, Outcome: "success"},
		},
	})
	c.Add(RequestLog{ID: "plain", Status: 200, Provider: "good", Model: "m", Started: time.Now()})

	for _, filter := range []LogFilter{
		{AttemptProvider: "bad", Limit: 10},
		{AttemptStatus: "500", Limit: 10},
		{AttemptStatus: "5xx", Limit: 10},
		{AttemptOutcome: "transferred", Limit: 10},
		{Query: "req_bad", Limit: 10},
	} {
		logs := c.Logs(filter)
		if len(logs) != 1 || logs[0].ID != "recovered" {
			t.Fatalf("filter %#v returned %#v", filter, logs)
		}
	}
}

func TestCollectorLogsOffsetAcrossRingStates(t *testing.T) {
	tests := []struct {
		name     string
		capacity int
		count    int
		offset   int
		limit    int
		want     []string
	}{
		{name: "缓冲未满", capacity: 5, count: 3, offset: 1, limit: 2, want: []string{"request-1", "request-0"}},
		{name: "缓冲刚满", capacity: 3, count: 3, offset: 1, limit: 2, want: []string{"request-1", "request-0"}},
		{name: "缓冲已回绕", capacity: 3, count: 5, offset: 2, limit: 2, want: []string{"request-2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewCollector(tt.capacity)
			for i := 0; i < tt.count; i++ {
				c.Add(RequestLog{ID: "request-" + strconv.Itoa(i), Status: 200, Provider: "p"})
			}
			logs := c.Logs(LogFilter{Offset: tt.offset, Limit: tt.limit})
			if len(logs) != len(tt.want) {
				t.Fatalf("logs length = %d, want %d: %#v", len(logs), len(tt.want), logs)
			}
			for i, want := range tt.want {
				if logs[i].ID != want {
					t.Errorf("logs[%d].ID = %q, want %q", i, logs[i].ID, want)
				}
			}
		})
	}
}

func TestCollectorMetrics(t *testing.T) {
	c := NewCollector(10)
	now := time.Date(2026, 6, 27, 10, 1, 0, 0, time.UTC)
	c.Add(RequestLog{ID: "a", Started: now.Add(-10 * time.Second), Status: 200, Provider: "p1", DurationMs: 10})
	c.Add(RequestLog{ID: "b", Started: now.Add(-9 * time.Second), Status: 200, Provider: "p1", DurationMs: 20, Error: "stream failed"})
	c.Add(RequestLog{ID: "c", Started: now.Add(-8 * time.Second), Status: 503, Provider: "p2", DurationMs: 100, Error: "upstream"})

	m := c.Metrics(now)
	if m.Summary.WindowRequests != 3 {
		t.Fatalf("expected rpm 3, got %d", m.Summary.WindowRequests)
	}
	if m.Summary.SuccessRate != 1.0/3.0 {
		t.Fatalf("unexpected success rate: %f", m.Summary.SuccessRate)
	}
	if m.Summary.P95LatencyMs != 100 {
		t.Fatalf("expected p95 100, got %d", m.Summary.P95LatencyMs)
	}
	if m.Summary.LatencySamples != 3 {
		t.Fatalf("expected 3 latency samples, got %d", m.Summary.LatencySamples)
	}
	if len(m.RecentErrors) != 2 || m.RecentErrors[0].ID != "c" || m.RecentErrors[1].ID != "b" {
		t.Fatalf("expected recent errors c and b, got %#v", m.RecentErrors)
	}
}

func TestCollectorDebugRecordsOnlyEnterLogRing(t *testing.T) {
	c := NewCollectorWithWindow(10, 1)
	now := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	c.Add(RequestLog{
		ID: "real", Started: now.Add(-time.Second), Status: 500, Provider: "primary", DurationMs: 20,
		Error: "real failure", VisionImages: 2, VisionRecognized: 1, VisionFailed: 1,
		VisionFailCategory: "network", VisionFailMessage: "连接失败",
	})
	c.Add(RequestLog{
		ID: "debug", Started: now, Status: 200, Provider: "debug-provider", DurationMs: 500,
		Error: "debug failure", Debug: true, DebugMode: "provider",
		VisionImages: 9, VisionRecognized: 3, VisionFailed: 6,
		VisionFailCategory: "debug", VisionFailMessage: "调试失败",
	})

	got := c.Metrics(now)
	if got.Summary.TotalRequests != 1 || got.Summary.WindowRequests != 1 || got.Summary.LatencySamples != 1 {
		t.Fatalf("调试记录影响请求数或延迟样本: %#v", got.Summary)
	}
	if got.StatusCodes["500"] != 1 || got.StatusCodes["200"] != 0 || len(got.Providers) != 1 ||
		got.Providers[0].Name != "primary" || got.Providers[0].Requests != 1 || got.Providers[0].Errors != 1 {
		t.Fatalf("调试记录影响状态码或 Provider 聚合: statuses=%#v providers=%#v", got.StatusCodes, got.Providers)
	}
	if len(got.RecentErrors) != 1 || got.RecentErrors[0].ID != "real" {
		t.Fatalf("最近错误包含调试记录: %#v", got.RecentErrors)
	}
	if got.Vision.WindowImages != 2 || got.Vision.WindowRecognized != 1 || got.Vision.WindowFailed != 1 ||
		len(got.Vision.RecentFailed) != 1 || got.Vision.RecentFailed[0].ID != "real" {
		t.Fatalf("调试记录影响图片识别统计: %#v", got.Vision)
	}
	if logs := c.Logs(LogFilter{Debug: "only", Limit: 10}); len(logs) != 1 || logs[0].ID != "debug" {
		t.Fatalf("调试记录未保留在日志环: %#v", logs)
	}
	if logs := c.Logs(LogFilter{Debug: "exclude", Limit: 10}); len(logs) != 1 || logs[0].ID != "real" {
		t.Fatalf("排除调试记录的日志筛选错误: %#v", logs)
	}

	debugOnly := NewCollector(10)
	debugOnly.Add(RequestLog{
		ID: "debug-only", Started: now, Status: 500, Provider: "debug-provider", Debug: true,
		VisionImages: 1, VisionFailed: 1,
	})
	debugOnlyMetrics := debugOnly.Metrics(now)
	if len(debugOnlyMetrics.Providers) != 0 || len(debugOnlyMetrics.RecentErrors) != 0 || len(debugOnlyMetrics.Vision.RecentFailed) != 0 {
		t.Fatalf("空聚合窗口从日志环回填了调试记录: %#v", debugOnlyMetrics)
	}
}

func TestCollectorMetricsAggregatesVisionAndKeepsRequestSuccessIndependent(t *testing.T) {
	c := NewCollectorWithWindow(20, 1)
	now := time.Date(2026, 6, 27, 10, 1, 0, 0, time.UTC)
	for i := 9; i >= 0; i-- {
		c.Add(RequestLog{
			ID:                 "vision-" + strconv.Itoa(i),
			Started:            now.Add(-time.Duration(i+1) * time.Second),
			Status:             200,
			Provider:           "p",
			DurationMs:         10,
			VisionImages:       3,
			VisionCached:       1,
			VisionRecognized:   1,
			VisionFailed:       1,
			VisionFailCategory: "network",
			VisionFailMessage:  "连接失败",
		})
	}

	got := c.Metrics(now)
	if got.Summary.SuccessRate != 1 || got.Summary.ErrorRate != 0 {
		t.Fatalf("vision failure changed request success: summary = %#v", got.Summary)
	}
	// 失败率分母只取真实识别尝试（recognized + failed = 20），缓存命中的 10 次不参与，
	// 所以是 10/20 = 0.5 而不是按 WindowImages 算的 10/30。
	if got.Vision.WindowImages != 30 || got.Vision.WindowCached != 10 || got.Vision.WindowRecognized != 10 ||
		got.Vision.WindowFailed != 10 || got.Vision.FailureRate != 0.5 {
		t.Fatalf("vision summary = %#v", got.Vision)
	}
	if len(got.Vision.RecentFailed) != 8 {
		t.Fatalf("recent vision failures = %d, want 8", len(got.Vision.RecentFailed))
	}
	if got.Vision.RecentFailed[0].ID != "vision-0" || got.Vision.RecentFailed[7].ID != "vision-7" {
		t.Fatalf("recent vision failure order/truncation = %#v", got.Vision.RecentFailed)
	}
}

// 失败率的分母是真实识别尝试（recognized + failed），缓存命中不参与。
// agentic 客户端每轮重发同一张图，命中数会远大于真实识别次数；把命中算进
// 分母会按重发次数稀释失败率，让「识别一直在失败」看起来像个位数百分比。
func TestCollectorVisionFailureRateExcludesCacheHitsFromDenominator(t *testing.T) {
	now := time.Date(2026, 6, 27, 10, 1, 0, 0, time.UTC)

	// 7 个图片块：5 次缓存命中 + 1 次识别成功 + 1 次识别失败。
	// 旧口径 1/7≈14.3% 会把 50% 的真实失败率冲淡。
	c := NewCollectorWithWindow(10, 1)
	c.Add(RequestLog{
		ID: "resend", Started: now.Add(-time.Second), Status: 200, Provider: "p",
		VisionImages: 7, VisionCached: 5, VisionRecognized: 1, VisionFailed: 1,
		VisionFailCategory: "network",
	})
	got := c.Metrics(now)
	if got.Vision.FailureRate != 0.5 {
		t.Fatalf("failure rate = %v, want 0.5 (1 failed / 2 real attempts); summary = %#v",
			got.Vision.FailureRate, got.Vision)
	}

	// 全缓存命中：没有真实识别尝试，分母为 0，失败率应为 0 而不是 NaN。
	allCached := NewCollectorWithWindow(10, 1)
	allCached.Add(RequestLog{
		ID: "all-cached", Started: now.Add(-time.Second), Status: 200, Provider: "p",
		VisionImages: 6, VisionCached: 6,
	})
	gotCached := allCached.Metrics(now)
	if gotCached.Vision.FailureRate != 0 || gotCached.Vision.WindowCached != 6 {
		t.Fatalf("all-cached vision summary = %#v, want failureRate 0 and 6 cached", gotCached.Vision)
	}
}

func TestCollectorRecentVisionFailuresUsesLogRingBeyondMetricWindow(t *testing.T) {
	c := NewCollectorWithWindow(10, 1)
	now := time.Date(2026, 6, 27, 10, 1, 0, 0, time.UTC)
	c.Add(RequestLog{
		ID: "old-vision-failure", Started: now.Add(-2 * time.Minute), Status: 200, Provider: "p",
		VisionImages: 3, VisionCached: 1, VisionRecognized: 1, VisionFailed: 1, VisionFailCategory: "network",
	})

	got := c.Metrics(now)
	if len(got.Vision.RecentFailed) != 1 || got.Vision.RecentFailed[0].ID != "old-vision-failure" {
		t.Fatalf("recent vision failures = %#v, want log-ring entry", got.Vision.RecentFailed)
	}
	if got.Vision.WindowImages != 0 || got.Vision.WindowCached != 0 || got.Vision.WindowRecognized != 0 || got.Vision.WindowFailed != 0 {
		t.Fatalf("out-of-window vision was included in window summary: %#v", got.Vision)
	}
}

func TestCollectorMetricsVisionFallbackScansLogRing(t *testing.T) {
	c := NewCollectorWithWindow(10, 1)
	now := time.Date(2026, 6, 27, 10, 1, 0, 0, time.UTC)
	c.Add(RequestLog{
		ID: "fallback", Started: now.Add(-time.Second), Status: 200, Provider: "p",
		VisionImages: 3, VisionCached: 1, VisionRecognized: 1, VisionFailed: 1, VisionFailCategory: "response_parse",
	})

	// 模拟窗口桶暂时没有该记录；日志环仍是设计要求的兜底来源。
	c.mu.Lock()
	for i := range c.buckets {
		c.buckets[i] = metricBucket{}
	}
	c.mu.Unlock()

	got := c.Metrics(now)
	if got.Vision.WindowImages != 3 || got.Vision.WindowCached != 1 || got.Vision.WindowRecognized != 1 || got.Vision.WindowFailed != 1 {
		t.Fatalf("vision fallback = %#v", got.Vision)
	}
}

func TestCollectorLogsFiltersByVisionFailure(t *testing.T) {
	c := NewCollector(10)
	c.Add(RequestLog{ID: "failed", Status: 200, Provider: "p", VisionImages: 2, VisionFailed: 1})
	c.Add(RequestLog{ID: "ok", Status: 200, Provider: "p", VisionImages: 2})

	got := c.Logs(LogFilter{VisionFailed: "yes", Limit: 10})
	if len(got) != 1 || got[0].ID != "failed" {
		t.Fatalf("vision failure filter = %#v", got)
	}
}

func TestCollectorMetricsKeepsSummaryRecent(t *testing.T) {
	// 显式取 1 分钟窗口：这个测试验的是「超出窗口的桶不进汇总」，
	// 跟着默认窗口走会让断言依赖那个默认值（现为 15 分钟），改默认就误报。
	c := NewCollectorWithWindow(10, 1)
	now := time.Date(2026, 6, 27, 10, 2, 0, 0, time.UTC)
	c.Add(RequestLog{ID: "old", Started: now.Add(-2 * time.Minute), Status: 200, Provider: "p1", DurationMs: 75})

	m := c.Metrics(now)
	if m.Summary.WindowRequests != 0 {
		t.Fatalf("expected empty recent window, got rpm %d", m.Summary.WindowRequests)
	}
	if m.Summary.SuccessRate != 0 || m.Summary.P95LatencyMs != 0 {
		t.Fatalf("summary should not use stale history: %#v", m.Summary)
	}
	if len(m.Providers) != 1 || m.Providers[0].Name != "p1" {
		t.Fatalf("provider history should still be available, got %#v", m.Providers)
	}
}

func TestCollectorMetricsAreIndependentFromLogCapacity(t *testing.T) {
	c := NewCollector(10)
	now := time.Date(2026, 7, 11, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 1500; i++ {
		status := 200
		errText := ""
		if i%5 == 0 {
			status = 503
			errText = "upstream"
		}
		c.Add(RequestLog{
			ID:         "request",
			Started:    now.Add(-10 * time.Second),
			Status:     status,
			Provider:   "provider-a",
			DurationMs: int64((i % 100) + 1),
			Error:      errText,
		})
	}

	m := c.Metrics(now)
	if m.Summary.TotalRequests != 1500 {
		t.Fatalf("total requests must not be capped by the log ring: %d", m.Summary.TotalRequests)
	}
	if m.Summary.WindowRequests != 1500 {
		t.Fatalf("rpm must not be capped by the log ring: %d", m.Summary.WindowRequests)
	}
	if m.StatusCodes["200"] != 1200 || m.StatusCodes["503"] != 300 {
		t.Fatalf("unexpected status aggregation: %#v", m.StatusCodes)
	}
	if m.Summary.SuccessRate != 0.8 {
		t.Fatalf("unexpected success rate: %f", m.Summary.SuccessRate)
	}
	if len(m.Providers) != 1 || m.Providers[0].Requests != 1500 || m.Providers[0].Errors != 300 {
		t.Fatalf("provider aggregation must include every request: %#v", m.Providers)
	}
	if m.Summary.P50LatencyMs != 50 || m.Summary.P95LatencyMs != 100 || m.Summary.P99LatencyMs != 100 {
		t.Fatalf("summary histogram must include every request: %#v", m.Summary)
	}
	if m.Summary.LatencySamples != 1500 {
		t.Fatalf("summary latency samples must include every request: %d", m.Summary.LatencySamples)
	}
	provider := m.Providers[0]
	if provider.P50LatencyMs != 50 || provider.P95LatencyMs != 100 || provider.P99LatencyMs != 100 {
		t.Fatalf("provider histogram must include every request: %#v", provider)
	}
	if logs := c.Logs(LogFilter{Limit: 100}); len(logs) != 10 {
		t.Fatalf("log ring should remain bounded, got %d", len(logs))
	}
}

func TestCollectorMetricsMinuteBoundaryAndZeroStarted(t *testing.T) {
	t.Run("minute boundary", func(t *testing.T) {
		// 固定 1 分钟窗口：验的是「窗口边界上那一秒算进、再早一秒算出」，
		// 用默认窗口会让这两条记录都落在窗口内。
		c := NewCollectorWithWindow(10, 1)
		now := time.Now().Truncate(time.Second)
		c.Add(RequestLog{ID: "included", Started: now.Add(-60 * time.Second), Status: 200, Provider: "p", DurationMs: 10})
		c.Add(RequestLog{ID: "excluded", Started: now.Add(-61 * time.Second), Status: 503, Provider: "p", DurationMs: 20})

		m := c.Metrics(now)
		if m.Summary.TotalRequests != 2 || m.Summary.WindowRequests != 1 {
			t.Fatalf("minute boundary totals = %#v", m.Summary)
		}
		if m.StatusCodes["200"] != 1 || m.StatusCodes["503"] != 0 {
			t.Fatalf("minute boundary status codes = %#v", m.StatusCodes)
		}
	})

	t.Run("zero started", func(t *testing.T) {
		c := NewCollector(10)
		c.Add(RequestLog{ID: "zero", Status: 201, Provider: "p", DurationMs: 10})
		logs := c.Logs(LogFilter{Limit: 10})
		if len(logs) != 1 || logs[0].Started.IsZero() || logs[0].StartedAt == "" {
			t.Fatalf("zero Started was not normalized: %#v", logs)
		}
		m := c.Metrics(time.Now())
		if m.Summary.TotalRequests != 1 || m.Summary.WindowRequests != 1 || m.StatusCodes["201"] != 1 {
			t.Fatalf("normalized zero Started missing from metrics: %#v", m)
		}
	})
}

func TestCollectorMetricsWindowExpiresWithoutResettingTotal(t *testing.T) {
	// 同上：验的是过期语义，窗口固定 1 分钟才与断言自洽
	c := NewCollectorWithWindow(1, 1)
	now := time.Date(2026, 7, 11, 10, 0, 0, 0, time.UTC)
	c.Add(RequestLog{ID: "old", Started: now.Add(-2 * time.Minute), Status: 200, Provider: "p", DurationMs: 10})
	c.Add(RequestLog{ID: "recent", Started: now.Add(-5 * time.Second), Status: 500, Provider: "p", DurationMs: 20, Error: "failed"})

	m := c.Metrics(now.Add(time.Minute))
	if m.Summary.TotalRequests != 2 {
		t.Fatalf("expected cumulative total 2, got %d", m.Summary.TotalRequests)
	}
	if m.Summary.WindowRequests != 0 || len(m.StatusCodes) != 0 {
		t.Fatalf("expired minute buckets must be empty: %#v", m)
	}
}

func TestCollectorLateCompletionDoesNotEraseNewerBucket(t *testing.T) {
	// 固定 1 分钟窗口，并让时间差恰好等于桶数——只有这样两条记录才会
	// 落进同一个环形槽，也就是这个测试要覆盖的场景。偏移量从
	// bucketsForWindow 推导而不是写死 61，改桶数公式时测试跟着走。
	c := NewCollectorWithWindow(10, 1)
	collide := time.Duration(bucketsForWindow(1)) * time.Second
	now := time.Date(2026, 7, 11, 10, 0, 0, 0, time.UTC)

	// 两条请求的开始时间相差一整圈，落入同一个环形槽；新请求先完成并上报。
	c.Add(RequestLog{ID: "new", Started: now, Status: 200, Provider: "p", DurationMs: 10})
	c.Add(RequestLog{ID: "slow", Started: now.Add(-collide), Status: 200, Provider: "p", DurationMs: 61_000})

	m := c.Metrics(now)
	if m.Summary.TotalRequests != 2 {
		t.Fatalf("expected cumulative total 2, got %d", m.Summary.TotalRequests)
	}
	if m.Summary.WindowRequests != 1 || m.StatusCodes["200"] != 1 {
		t.Fatalf("late completion must not erase the newer metric bucket: %#v", m)
	}
}

func TestCollectorFutureTimestampDoesNotPoisonCurrentBucket(t *testing.T) {
	c := NewCollector(10)
	now := time.Now().Truncate(time.Second)

	// 未来记录不属于当前窗口，也不能抢占 61 秒前后共用的环形槽。
	c.Add(RequestLog{ID: "future", Started: now.Add(61 * time.Second), Status: 503, Provider: "p", DurationMs: 10})
	c.Add(RequestLog{ID: "current", Started: now, Status: 200, Provider: "p", DurationMs: 10})

	m := c.Metrics(now)
	if m.Summary.TotalRequests != 2 {
		t.Fatalf("expected cumulative total 2, got %d", m.Summary.TotalRequests)
	}
	if m.Summary.WindowRequests != 1 || m.StatusCodes["200"] != 1 || m.StatusCodes["503"] != 0 {
		t.Fatalf("future timestamp must not poison the current metric bucket: %#v", m)
	}
}

func TestLatencyHistogramMatchesInternalBuckets(t *testing.T) {
	var empty LatencyHistogram
	if empty.Count() != 0 || empty.Percentile(95) != 0 {
		t.Fatalf("空直方图 = count %d p95 %d", empty.Count(), empty.Percentile(95))
	}
	var first, second LatencyHistogram
	for _, ms := range []int64{-5, 40, 90} {
		first.Add(ms)
	}
	second.Add(1500)
	first.Merge(second)
	if first.Count() != 4 {
		t.Fatalf("合并后样本数 = %d", first.Count())
	}
	// 分位数返回所在桶的上界：40→50、90→100、1500→2000，负值按 0 计。
	if p50, p95 := first.Percentile(50), first.Percentile(95); p50 != 50 || p95 != 2000 {
		t.Fatalf("p50=%d p95=%d", p50, p95)
	}
	if second.Count() != 1 {
		t.Fatal("合并不应修改来源直方图")
	}
}

// 脱敏聚合计数按非调试请求累计，并按类别聚合 byKind；调试记录写入日志环但不进入聚合。
func TestCollectorRedactionMetricsAggregation(t *testing.T) {
	c := NewCollector(20)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	c.Add(RequestLog{
		ID: "applied", Started: now.Add(-6 * time.Second), Status: 200, Provider: "p",
		Redaction: &RedactionSummary{
			Policy: "standard", Applied: true, HitCount: 3,
			KindCounts: map[string]int{"API_KEY": 1, "IP": 2}, RestoredCount: 2,
		},
	})
	c.Add(RequestLog{
		ID: "blocked", Started: now.Add(-5 * time.Second), Status: 400, Provider: "p",
		Redaction: &RedactionSummary{
			Policy: "standard", Applied: true, HitCount: 1,
			KindCounts: map[string]int{"API_KEY": 1}, Blocked: true,
		},
	})
	c.Add(RequestLog{
		ID: "rerouted", Started: now.Add(-4 * time.Second), Status: 200, Provider: "local",
		Redaction: &RedactionSummary{
			Policy: "standard", HitCount: 2,
			KindCounts: map[string]int{"IP": 2}, ReroutedTo: "ollama-local/qwen",
		},
	})
	c.Add(RequestLog{
		ID: "orphan-warn", Started: now.Add(-3 * time.Second), Status: 200, Provider: "p",
		Redaction: &RedactionSummary{OrphanCount: 2, OrphanAction: "warn", RestoredCount: 1},
	})
	c.Add(RequestLog{
		ID: "orphan-found-unblocked", Started: now.Add(-2500 * time.Millisecond), Status: 200, Provider: "p",
		// 普通回复文本中的孤儿只记录发现；即使工具参数策略是 block，本次也没有实际阻断。
		Redaction: &RedactionSummary{OrphanCount: 1, OrphanAction: "block"},
	})
	c.Add(RequestLog{
		ID: "orphan-block", Started: now.Add(-2 * time.Second), Status: 502, Provider: "p",
		Redaction: &RedactionSummary{OrphanCount: 1, OrphanAction: "block", OrphanBlocked: true},
	})
	c.Add(RequestLog{
		ID: "fail-closed", Started: now.Add(-time.Second), Status: 503, Provider: "p",
		Redaction: &RedactionSummary{FailClosed: true},
	})
	c.Add(RequestLog{ID: "plain", Started: now, Status: 200, Provider: "p"})
	// 调试记录虽然带完整摘要，但不得进入 /api/metrics 聚合。
	c.Add(RequestLog{
		ID: "debug", Started: now, Status: 200, Provider: "p", Debug: true,
		Redaction: &RedactionSummary{
			Policy: "debug", Applied: true, HitCount: 100,
			KindCounts: map[string]int{"API_KEY": 100}, RestoredCount: 50,
			OrphanCount: 5, OrphanAction: "warn", Blocked: true,
			ReroutedTo: "x", FailClosed: true,
		},
	})

	got := c.Metrics(now).Redaction
	if got.RequestsApplied != 2 {
		t.Errorf("RequestsApplied = %d, want 2", got.RequestsApplied)
	}
	if got.TotalHits != 6 {
		t.Errorf("TotalHits = %d, want 6", got.TotalHits)
	}
	if got.TotalRestored != 3 {
		t.Errorf("TotalRestored = %d, want 3", got.TotalRestored)
	}
	if got.OrphanBlocked != 1 {
		t.Errorf("OrphanBlocked = %d, want 1", got.OrphanBlocked)
	}
	if got.OrphanWarned != 3 {
		t.Errorf("OrphanWarned = %d, want 3", got.OrphanWarned)
	}
	if got.RequestsBlocked != 1 {
		t.Errorf("RequestsBlocked = %d, want 1", got.RequestsBlocked)
	}
	if got.RequestsRerouted != 1 {
		t.Errorf("RequestsRerouted = %d, want 1", got.RequestsRerouted)
	}
	if got.FailClosedErrors != 1 {
		t.Errorf("FailClosedErrors = %d, want 1", got.FailClosedErrors)
	}
	if len(got.ByKind) != 2 || got.ByKind["API_KEY"] != 2 || got.ByKind["IP"] != 4 {
		t.Errorf("ByKind = %#v, want API_KEY=2 IP=4", got.ByKind)
	}
	if got.Enabled || got.VaultEntries != 0 {
		t.Errorf("默认注入状态应为未启用且 0 条: %#v", got)
	}
}

// 日志写入与读取都必须深拷贝 RedactionSummary 的 KindCounts，避免调用方修改与并发读取冲突。
func TestCollectorRedactionSummaryDeepCopy(t *testing.T) {
	c := NewCollector(10)
	now := time.Now()
	kinds := map[string]int{"API_KEY": 1}
	summary := &RedactionSummary{
		Policy: "standard", Applied: true, HitCount: 1, KindCounts: kinds, RestoredCount: 1,
		HitDetails: []RedactionHitDetail{{Kind: "API_KEY", Action: "mask", Preview: "sk-p…1234", Placeholder: "masked"}},
	}
	c.Add(RequestLog{ID: "r1", Started: now, Status: 500, Provider: "p", Error: "failed", Redaction: summary})

	// 写入后修改调用方自己的 map 与摘要对象，不得影响已落库记录与聚合。
	kinds["API_KEY"] = 99
	kinds["IP"] = 5
	summary.HitCount = 99
	summary.KindCounts = map[string]int{"EMAIL": 7}
	summary.HitDetails[0].Preview = "mutated"

	logs := c.Logs(LogFilter{Limit: 10})
	if len(logs) != 1 || logs[0].Redaction == nil {
		t.Fatalf("日志缺少脱敏摘要: %#v", logs)
	}
	if logs[0].Redaction.HitCount != 1 || logs[0].Redaction.KindCounts["API_KEY"] != 1 || len(logs[0].Redaction.KindCounts) != 1 || len(logs[0].Redaction.HitDetails) != 0 {
		t.Fatalf("写入时未深拷贝脱敏摘要: %#v", logs[0].Redaction)
	}

	// 修改查询返回的 map 不得污染内部记录。
	logs[0].Redaction.KindCounts["API_KEY"] = 42
	logs[0].Redaction.Policy = "mutated"
	again := c.Logs(LogFilter{Limit: 10})
	if again[0].Redaction.Policy != "standard" || again[0].Redaction.KindCounts["API_KEY"] != 1 || len(again[0].Redaction.KindCounts) != 1 || len(again[0].Redaction.HitDetails) != 0 {
		t.Fatalf("Logs 返回未深拷贝: %#v", again[0].Redaction)
	}

	details, found := c.LogRedactionDetails("r1", logs[0].StartedAt)
	if !found || len(details.HitDetails) != 1 || details.HitDetails[0].Preview != "sk-p…1234" {
		t.Fatalf("写入时未深拷贝命中明细: %#v", details)
	}
	details.HitDetails[0].Preview = "mutated"
	if next, _ := c.LogRedactionDetails("r1", logs[0].StartedAt); next.HitDetails[0].Preview != "sk-p…1234" {
		t.Fatalf("读取时未深拷贝命中明细: %#v", next)
	}

	metrics := c.Metrics(now)
	if metrics.Redaction.TotalHits != 1 || metrics.Redaction.ByKind["API_KEY"] != 1 || len(metrics.Redaction.ByKind) != 1 {
		t.Fatalf("聚合结果受调用方修改影响: %#v", metrics.Redaction)
	}
	if len(metrics.RecentErrors) != 1 || metrics.RecentErrors[0].Redaction == nil {
		t.Fatalf("最近错误缺少脱敏摘要: %#v", metrics.RecentErrors)
	}
	metrics.RecentErrors[0].Redaction.KindCounts["API_KEY"] = 77
	metrics.Redaction.ByKind["API_KEY"] = 77
	next := c.Metrics(now)
	if next.Redaction.ByKind["API_KEY"] != 1 || next.RecentErrors[0].Redaction.KindCounts["API_KEY"] != 1 {
		t.Fatalf("Metrics 返回未深拷贝: redaction=%#v errors=%#v", next.Redaction, next.RecentErrors[0].Redaction)
	}
}

// 并发生成与读取脱敏摘要，配合 -race 验证不存在 map 并发读写。
func TestCollectorRedactionConcurrentAccess(t *testing.T) {
	c := NewCollector(32)
	now := time.Now()
	const workers = 8
	const iterations = 200

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				kinds := map[string]int{"API_KEY": 1, "IP": 1}
				c.Add(RequestLog{
					ID: strconv.Itoa(worker*iterations + i), Started: now, Status: 200, Provider: "p",
					Redaction: &RedactionSummary{
						Policy: "standard", Applied: true, HitCount: 2,
						KindCounts: kinds, RestoredCount: 1,
					},
				})
				// 写入后立刻改调用方自己的 map 与查询返回的副本；若未深拷贝，-race 会报错。
				kinds["API_KEY"] = 100
				for _, record := range c.Logs(LogFilter{Limit: 40}) {
					if record.Redaction != nil {
						record.Redaction.KindCounts["MUTATED"] = 1
					}
				}
				m := c.Metrics(now)
				if m.Redaction.ByKind != nil {
					m.Redaction.ByKind["MUTATED"] = 1
				}
			}
		}(w)
	}
	wg.Wait()

	m := c.Metrics(now)
	want := int64(workers * iterations)
	if m.Redaction.RequestsApplied != want || m.Redaction.TotalHits != want*2 ||
		m.Redaction.TotalRestored != want {
		t.Fatalf("并发聚合计数错误: %#v, want applied/hits/restored = %d/%d/%d",
			m.Redaction, want, want*2, want)
	}
	if m.Redaction.ByKind["API_KEY"] != want || m.Redaction.ByKind["IP"] != want {
		t.Fatalf("并发 byKind 聚合错误: %#v, want each %d", m.Redaction.ByKind, want)
	}
	if _, ok := m.Redaction.ByKind["MUTATED"]; ok {
		t.Fatalf("返回副本的修改污染了内部 map: %#v", m.Redaction.ByKind)
	}
}

// 脱敏开关与兜底表条目数通过 SetRedactionStatus 注入，默认零值安全且回调在快照时实时读取。
func TestCollectorSetRedactionStatus(t *testing.T) {
	c := NewCollector(10)
	now := time.Now()

	zero := c.Metrics(now).Redaction
	if zero.Enabled || zero.VaultEntries != 0 || zero.ByKind != nil {
		t.Fatalf("零值 Collector 的脱敏状态应安全: %#v", zero)
	}

	entries := 0
	c.SetRedactionStatus(true, func() int { return entries })
	entries = 42
	got := c.Metrics(now).Redaction
	if !got.Enabled || got.VaultEntries != 42 {
		t.Fatalf("注入状态未生效: %#v", got)
	}

	entries = -3
	if got := c.Metrics(now).Redaction; got.VaultEntries != 0 {
		t.Fatalf("回调返回负值时应保持 0: %#v", got)
	}

	c.SetRedactionStatus(false, nil)
	if got := c.Metrics(now).Redaction; got.Enabled || got.VaultEntries != 0 {
		t.Fatalf("nil 回调时应安全回落零值: %#v", got)
	}
}

// 校验 JSON 字段契约与 API_SPEC 第 2.3 / 2.4 节一致，且零值字段按 omitempty 省略。
func TestRedactionJSONContract(t *testing.T) {
	summaryRaw, err := json.Marshal(&RedactionSummary{
		Policy: "standard", Applied: true, HitCount: 3,
		KindCounts:    map[string]int{"API_KEY": 1, "IP": 2},
		HitDetails:    []RedactionHitDetail{{Kind: "API_KEY", Action: "mask", Preview: "safe"}},
		RestoredCount: 3, DurationMs: 2,
	})
	if err != nil {
		t.Fatalf("marshal RedactionSummary: %v", err)
	}
	var summary map[string]any
	if err := json.Unmarshal(summaryRaw, &summary); err != nil {
		t.Fatalf("unmarshal RedactionSummary: %v", err)
	}
	for _, key := range []string{"policy", "applied", "hitCount", "kindCounts", "restoredCount", "orphanCount", "orphanBlocked", "durationMs"} {
		if _, ok := summary[key]; !ok {
			t.Errorf("RedactionSummary JSON 缺少字段 %q: %s", key, summaryRaw)
		}
	}
	if summary["orphanBlocked"] != false {
		t.Errorf("普通孤儿发现应显式序列化 orphanBlocked=false: %s", summaryRaw)
	}
	for _, key := range []string{"hitDetails", "orphanAction", "blocked", "reroutedTo", "layer2Used", "failClosed"} {
		if _, ok := summary[key]; ok {
			t.Errorf("零值字段 %q 应被 omitempty 省略: %s", key, summaryRaw)
		}
	}

	metricsRaw, err := json.Marshal(RedactionMetrics{
		Enabled: true, VaultEntries: 128, RequestsApplied: 340, TotalHits: 1520,
		TotalRestored: 1490, OrphanBlocked: 2, OrphanWarned: 1, RequestsBlocked: 3,
		RequestsRerouted: 15, FailClosedErrors: 0, ByKind: map[string]int64{"API_KEY": 420},
	})
	if err != nil {
		t.Fatalf("marshal RedactionMetrics: %v", err)
	}
	var metrics map[string]any
	if err := json.Unmarshal(metricsRaw, &metrics); err != nil {
		t.Fatalf("unmarshal RedactionMetrics: %v", err)
	}
	for _, key := range []string{
		"enabled", "vaultEntries", "requestsApplied", "totalHits", "totalRestored",
		"orphanBlocked", "orphanWarned", "requestsBlocked", "requestsRerouted",
		"failClosedErrors", "byKind",
	} {
		if _, ok := metrics[key]; !ok {
			t.Errorf("RedactionMetrics JSON 缺少字段 %q: %s", key, metricsRaw)
		}
	}

	nilLog, err := json.Marshal(RequestLog{ID: "a"})
	if err != nil {
		t.Fatalf("marshal RequestLog: %v", err)
	}
	var nilRecord map[string]any
	if err := json.Unmarshal(nilLog, &nilRecord); err != nil {
		t.Fatalf("unmarshal RequestLog: %v", err)
	}
	if _, ok := nilRecord["redaction"]; ok {
		t.Errorf("未参与脱敏时 redaction 字段应省略: %s", nilLog)
	}
	withRedaction, err := json.Marshal(RequestLog{ID: "b", Redaction: &RedactionSummary{Applied: true}})
	if err != nil {
		t.Fatalf("marshal RequestLog with redaction: %v", err)
	}
	var record map[string]any
	if err := json.Unmarshal(withRedaction, &record); err != nil {
		t.Fatalf("unmarshal RequestLog with redaction: %v", err)
	}
	if _, ok := record["redaction"]; !ok {
		t.Errorf("参与脱敏时 redaction 字段缺失: %s", withRedaction)
	}
}

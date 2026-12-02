package vision

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ai-gateway/internal/cache"
	"ai-gateway/internal/config"
	"ai-gateway/internal/keypool"
	"ai-gateway/internal/queue"
)

func TestGeminiVisionRequestAndGlobalDefaults(t *testing.T) {
	for _, providerUA := range []string{"", "provider-agent"} {
		t.Run(providerUA, func(t *testing.T) {
			var gotBody map[string]any
			var gotHeader http.Header
			var gotURI string
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				gotHeader = r.Header.Clone()
				gotURI = r.URL.RequestURI()
				if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
					t.Fatalf("解析视觉请求失败: %v", err)
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"parts":[{"thought":true,"text":"思考"},{"text":"图片"},{"text":"描述"}]}}]}`))}, nil
			})}
			translator := &Translator{resolve: func(string) (*http.Client, error) { return client, nil }}
			p := &config.Provider{BaseURL: "https://vision.example", Format: "gemini", APIKey: "gemini-test-key", UserAgent: providerUA}
			extras := RequestExtras{
				GlobalUserAgent: "global-agent",
				GlobalHeaders:   map[string]string{"x-global": "enabled", "x-goog-api-key": "hijacked", "Authorization": "hijacked", "User-Agent": "hijacked"},
				GlobalBody: map[string]any{
					"contents":         "hijacked",
					"generationConfig": map[string]any{"temperature": 0.25, "maxOutputTokens": 1, "MAXOUTPUTTOKENS": 2},
					"safetySettings":   []any{map[string]any{"category": "HARM_CATEGORY_HARASSMENT", "threshold": "BLOCK_NONE"}},
				},
			}
			text, err := translator.doRecognize(context.Background(), imageBlock("aGVsbG8="), p, "models/gemini/model name", extras)
			if err != nil || text != "图片描述" {
				t.Fatalf("识别结果 = %q，错误 = %v", text, err)
			}
			if gotURI != "/v1beta/models/gemini%2Fmodel%20name:generateContent" {
				t.Errorf("视觉端点 = %q", gotURI)
			}
			if gotHeader.Get("x-goog-api-key") != p.APIKey || gotHeader.Get("Authorization") != "" || gotHeader.Get("Content-Type") != "application/json" || gotHeader.Get("x-global") != "enabled" {
				t.Error("视觉请求头不正确或受保护头被覆盖")
			}
			wantUA := providerUA
			if wantUA == "" {
				wantUA = "global-agent"
			}
			if gotHeader.Get("User-Agent") != wantUA {
				t.Errorf("User-Agent = %q，期望 %q", gotHeader.Get("User-Agent"), wantUA)
			}
			generation, _ := gotBody["generationConfig"].(map[string]any)
			if generation["maxOutputTokens"] != float64(3000) || generation["temperature"] != 0.25 || generation["MAXOUTPUTTOKENS"] != nil {
				t.Errorf("生成参数未正确合并或预算被覆盖: %#v", generation)
			}
			contents, _ := gotBody["contents"].([]any)
			if len(contents) != 1 {
				t.Fatalf("视觉 contents = %#v", gotBody["contents"])
			}
			content := contents[0].(map[string]any)
			parts := content["parts"].([]any)
			inline := parts[0].(map[string]any)["inlineData"].(map[string]any)
			if content["role"] != "user" || inline["mimeType"] != "image/png" || inline["data"] != "aGVsbG8=" || parts[1].(map[string]any)["text"] != visionPrompt || gotBody["safetySettings"] == nil {
				t.Errorf("视觉请求内容不正确: %#v", gotBody)
			}
		})
	}
}

func TestExtractGeminiVisionText(t *testing.T) {
	for _, tt := range []struct{ body, want string }{
		{`{"candidates":[{"content":{"parts":[{"thought":true,"text":"思考一"},{"thought":true,"text":"思考二"}]}}]}`, "思考一思考二"},
		{`{"candidates":[{"content":{"parts":[{"thought":true,"text":"思考"},{"text":"正文"}]}}]}`, "正文"},
		{`{"candidates":[{"content":{"parts":[{"text":""},{"thought":true,"text":"兜底"}]}}]}`, "兜底"},
		{`{"candidates":[]}`, ""},
		{`{"candidates":[{"content":{"parts":[{"functionCall":{}}]}}]}`, ""},
	} {
		var body map[string]any
		if err := json.Unmarshal([]byte(tt.body), &body); err != nil {
			t.Fatal(err)
		}
		if got := extractGeminiVisionText(body); got != tt.want {
			t.Errorf("提取文本 = %q，期望 %q", got, tt.want)
		}
	}
}

func TestGeminiVisionInvalidResponseSoftDegrades(t *testing.T) {
	for _, body := range []string{`{"candidates":[]}`, `not-json`, strings.Repeat("x", maxVisionResponseBodyBytes+1)} {
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		translator := &Translator{resolve: func(string) (*http.Client, error) { return client, nil }}
		p := &config.Provider{BaseURL: "https://vision.example", Format: "gemini", APIKey: "test-key"}
		if _, err := translator.doRecognize(context.Background(), imageBlock("invalid-response"), p, "gemini-model"); err == nil || ClassifyFailure(err) != "response_parse" {
			t.Fatalf("无有效正文或超大响应未触发解析失败: %v", err)
		}
	}
}

func TestGeminiVisionURLImageSoftDegrades(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	translator, p := newTestTranslator(t, server, true)
	p.Format = "gemini"
	block := map[string]any{"type": "image", "source": map[string]any{"type": "url", "url": "https://image.example/picture.png"}}
	_, err := translator.doRecognize(context.Background(), block, p, "gemini-model")
	if err == nil || !strings.Contains(err.Error(), "不支持外部图片 URL，仅支持 base64 图片") || ClassifyFailure(err) != "image_format" {
		t.Fatalf("外部图片错误 = %v，期望明确提示并归类 image_format", err)
	}
	messages := []any{map[string]any{"role": "user", "content": []any{block}}}
	out, result := translator.Translate(context.Background(), messages, p, "gemini-model", discardLog)
	if result.Failed != 1 || result.Recognized != 0 || result.FirstFailure == nil || result.FirstFailure.Category != "image_format" {
		t.Fatalf("软降级统计 = %#v", result)
	}
	content := out[0].(map[string]any)["content"].([]any)
	if content[0].(map[string]any)["type"] != "text" || !strings.Contains(content[0].(map[string]any)["text"].(string), "识别失败") || requests.Load() != 0 {
		t.Fatalf("外部图片未正确软降级或发送了上游请求: %#v", out)
	}
}

func TestGeminiVisionKeySwitchAndCooldown(t *testing.T) {
	for _, code := range []int{401, 402, 403, 429} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			var keys []string
			var mu sync.Mutex
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				key := r.Header.Get("x-goog-api-key")
				mu.Lock()
				keys = append(keys, key)
				mu.Unlock()
				if r.Header.Get("Authorization") != "" {
					t.Error("Gemini 请求不得携带 Bearer 头")
				}
				if r.URL.RequestURI() != "/v1/models/gemini-model:generateContent" {
					t.Errorf("显式版本视觉端点 = %q", r.URL.RequestURI())
				}
				if key == "primary-test-key" {
					w.Header().Set("Retry-After", "60")
					w.WriteHeader(code)
					return
				}
				_, _ = io.WriteString(w, `{"candidates":[{"content":{"parts":[{"thought":true,"text":"备用识别结果"}]}}]}`)
			}))
			defer server.Close()
			p := &config.Provider{Name: "gemini", Format: "gemini", BaseURL: server.URL + "/v1", MaxConcurrent: 1, MaxQueueWait: 1000, APIKeys: []config.ProviderKey{{ID: "primary", Value: "primary-test-key"}, {ID: "backup", Value: "backup-test-key"}}}
			cfg := &config.Config{Providers: map[string]*config.Provider{p.Name: p}}
			now := time.Now()
			pool := keypool.New(func() time.Time { return now })
			pool.Reconcile(cfg)
			translator := New(nil, queue.NewManager(), func(string) (*http.Client, error) { return server.Client(), nil }, false)
			translator.SetKeyPool(pool)
			text, err := translator.doRecognize(context.Background(), imageBlock("key-switch"), p, "gemini-model")
			if err != nil || text != "备用识别结果" {
				t.Fatalf("切换结果 = %q，错误 = %v", text, err)
			}
			mu.Lock()
			gotKeys := strings.Join(keys, ",")
			mu.Unlock()
			if gotKeys != "primary-test-key,backup-test-key" {
				t.Fatalf("密钥顺序 = %q", gotKeys)
			}
			if ticket, _ := pool.Select(p.Name, p, map[string]struct{}{"backup": {}}); ticket != nil {
				t.Fatal("失败的主密钥未进入冷却")
			}
			wantReason := "auth"
			wantRemaining := int64(300000)
			if code == 402 {
				wantReason, wantRemaining = "quota", 60000
			} else if code == 429 {
				wantReason, wantRemaining = "rateLimit", 60000
			}
			for _, state := range pool.Snapshot(cfg)[p.Name] {
				if state.ID == "primary" && (state.Reason != wantReason || state.RemainingMs != wantRemaining) {
					t.Errorf("主密钥冷却 = %#v，期望 %s / %dms", state, wantReason, wantRemaining)
				}
			}
		})
	}
}

func TestDoRecognizeRejectsOversizedResponse(t *testing.T) {
	const responseLimit = 4 << 20
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(strings.Repeat("x", responseLimit+1))),
		}, nil
	})}
	translator := &Translator{resolve: func(string) (*http.Client, error) { return client, nil }}
	provider := &config.Provider{BaseURL: "https://vision.example", APIKey: "test-key", Format: "openai"}

	_, err := translator.doRecognize(context.Background(), imageBlock("oversized-response"), provider, "vision-model")
	if err == nil || !strings.Contains(err.Error(), "超过大小限制") {
		t.Fatalf("doRecognize() error = %v, want bounded response rejection", err)
	}
}

// 视觉识别请求必须带上 provider 配置的 userAgent（UA 门禁型上游对 Go 默认 UA 返回 401），
// 未配置时则不设头、保持默认行为。
func TestDoRecognizeSendsConfiguredUserAgent(t *testing.T) {
	tests := []struct {
		name       string
		userAgent  string
		wantHeader string // 期望收到的 User-Agent；空串表示期望未显式设置
	}{
		{name: "配置了 userAgent 则使用配置值", userAgent: "claude-cli/2.1.161 (external, cli)", wantHeader: "claude-cli/2.1.161 (external, cli)"},
		{name: "未配置 userAgent 则不设置该头", userAgent: "", wantHeader: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotUA string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotUA = r.Header.Get("User-Agent")
				writeVisionResponse(t, w, "ok")
			}))
			defer server.Close()

			client := server.Client()
			translator := &Translator{resolve: func(string) (*http.Client, error) { return client, nil }}
			provider := &config.Provider{BaseURL: server.URL, APIKey: "test-key", Format: "openai", UserAgent: tt.userAgent}

			if _, err := translator.doRecognize(context.Background(), imageBlock("ua-check"), provider, "vision-model"); err != nil {
				t.Fatalf("doRecognize() error = %v", err)
			}
			switch {
			case tt.wantHeader != "":
				if gotUA != tt.wantHeader {
					t.Fatalf("User-Agent = %q, want %q", gotUA, tt.wantHeader)
				}
			case gotUA == "":
				// 未配置时不得 Set 空 UA（那会让该头彻底消失），应留给 Go 默认值 Go-http-client/1.1。
				t.Fatal("未配置 userAgent 时 User-Agent 头消失，服务端收不到任何 UA")
			}
		})
	}
}

// 图片识别本身固定走 OpenAI Chat 请求，但仍必须接收网关选出的全局 openai 默认项。
// Provider 局部 extraHeaders/extraBody 过去不参与视觉路径，不能因新增全局项而被顺手带入。
func TestDoRecognizeAppliesGlobalRequestDefaults(t *testing.T) {
	tests := []struct {
		name       string
		providerUA string
		globalUA   string
		wantUA     string
	}{
		{name: "provider user agent wins", providerUA: "vision-provider/1.0", globalUA: "global-agent/1.0", wantUA: "vision-provider/1.0"},
		{name: "global user agent is fallback", globalUA: "global-agent/1.0", wantUA: "global-agent/1.0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotHeader http.Header
			var gotBody map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotHeader = r.Header.Clone()
				if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
					t.Errorf("decode vision body: %v", err)
				}
				writeVisionResponse(t, w, "ok")
			}))
			defer server.Close()

			translator := &Translator{resolve: func(string) (*http.Client, error) { return server.Client(), nil }}
			provider := &config.Provider{
				BaseURL: server.URL, APIKey: "test-key", Format: "openai", UserAgent: tt.providerUA,
				ExtraHeaders: map[string]string{"x-provider-only": "must-not-reach-vision"},
				ExtraBody:    map[string]any{"provider_only": "must-not-reach-vision"},
			}
			extras := RequestExtras{
				GlobalUserAgent: tt.globalUA,
				GlobalHeaders: map[string]string{
					"x-global-vision": "enabled",
					"authorization":   "hijacked",
					"User-Agent":      "hijacked-agent",
				},
				GlobalBody: map[string]any{
					"enable_thinking":       true,
					"model":                 "hijacked-model",
					"max_completion_tokens": 1,
				},
			}

			if _, err := translator.doRecognize(context.Background(), imageBlock("global-defaults"), provider, "vision-model", extras); err != nil {
				t.Fatalf("doRecognize() error = %v", err)
			}
			if got := gotHeader.Get("User-Agent"); got != tt.wantUA {
				t.Errorf("User-Agent = %q, want %q", got, tt.wantUA)
			}
			if got := gotHeader.Get("x-global-vision"); got != "enabled" {
				t.Errorf("x-global-vision = %q", got)
			}
			if got := gotHeader.Get("authorization"); got != "Bearer test-key" {
				t.Errorf("authorization = %q, want protected key", got)
			}
			if got := gotHeader.Get("x-provider-only"); got != "" {
				t.Errorf("provider-only visual header unexpectedly reached request: %q", got)
			}
			if got := gotBody["enable_thinking"]; got != true {
				t.Errorf("enable_thinking = %#v, want true", got)
			}
			if got := gotBody["model"]; got != "vision-model" {
				t.Errorf("model = %#v, want managed vision-model", got)
			}
			if got := gotBody["max_completion_tokens"]; got != float64(3000) {
				t.Errorf("max_completion_tokens = %#v, want managed 3000", got)
			}
			if _, ok := gotBody["provider_only"]; ok {
				t.Errorf("provider-only visual body unexpectedly reached request: %#v", gotBody)
			}
		})
	}
}

func TestHasImagesMatchesOneLevelToolResultGate(t *testing.T) {
	tests := []struct {
		name     string
		content  []any
		expected bool
	}{
		{name: "top-level image", content: []any{imageBlock("top")}, expected: true},
		{
			name: "one tool-result level",
			content: []any{map[string]any{
				"type":    "tool_result",
				"content": []any{imageBlock("one-level")},
			}},
			expected: true,
		},
		{
			name: "two tool-result levels",
			content: []any{map[string]any{
				"type": "tool_result",
				"content": []any{map[string]any{
					"type":    "tool_result",
					"content": []any{imageBlock("two-level")},
				}},
			}},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			messages := []any{map[string]any{"role": "user", "content": tt.content}}
			if got := HasImages(messages); got != tt.expected {
				t.Fatalf("HasImages() = %v, want %v", got, tt.expected)
			}
		})
	}
}

func TestTranslateStopsBeforeNextImageWhenContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		writeVisionResponse(t, w, "图片描述")
	}))
	defer server.Close()

	translator, provider := newTestTranslator(t, server, true)
	cacheWrite := &blockingRecognitionCache{
		recognitionCache: translator.cache,
		setStarted:       make(chan struct{}),
		releaseSet:       make(chan struct{}),
	}
	translator.cache = cacheWrite
	var releaseOnce sync.Once
	releaseCacheWrite := func() { releaseOnce.Do(func() { close(cacheWrite.releaseSet) }) }
	var recognitionRun *recognition
	t.Cleanup(func() {
		releaseCacheWrite()
		if recognitionRun == nil {
			return
		}
		select {
		case <-recognitionRun.done:
		case <-time.After(time.Second):
			t.Errorf("取消后的后台识别未在清理前结束")
		}
	})

	messages := []any{map[string]any{
		"role": "user",
		"content": []any{
			imageBlock("first-image"),
			imageBlock("second-image"),
		},
	}}

	translateDone := make(chan struct{})
	go func() {
		translator.Translate(ctx, messages, provider, "vision-model", discardLog)
		close(translateDone)
	}()
	waitForSignal(t, cacheWrite.setStarted, "首张图片未进入缓存写入")

	translator.mu.Lock()
	recognitionRun = translator.pending[cache.ImageHash(imageBlock("first-image"))]
	translator.mu.Unlock()
	if recognitionRun == nil {
		t.Fatal("缓存写入期间未找到共享识别任务")
	}
	cancel()
	waitForSignal(t, translateDone, "取消上下文后 Translate 未返回")

	if got := requests.Load(); got != 1 {
		t.Fatalf("请求取消后仍继续识别后续图片：请求次数 = %d，期望 1", got)
	}
	select {
	case <-recognitionRun.done:
		t.Fatal("缓存写入仍被阻塞时后台识别已结束")
	default:
	}

	releaseCacheWrite()
	waitForSignal(t, recognitionRun.done, "Translate 返回后的后台缓存写入未结束")
}

func TestClassifyFailureUsesStableCategories(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "canceled", err: context.Canceled, want: "timeout_or_cancel"},
		{name: "deadline", err: context.DeadlineExceeded, want: "timeout_or_cancel"},
		{name: "network", err: errors.New("视觉 API 网络请求失败: dial tcp: connection refused"), want: "network"},
		{name: "upstream http", err: errors.New("视觉 API 响应异常 (HTTP 401): unauthorized"), want: "upstream_http"},
		{name: "response parse", err: errors.New("解析视觉响应失败: invalid character"), want: "response_parse"},
		{name: "image format", err: errors.New("不支持的图片 source 类型: file"), want: "image_format"},
		{name: "queue", err: queue.ErrQueueTimeout, want: "queue"},
		{name: "other", err: errors.New("未知视觉错误"), want: "other"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ClassifyFailure(tt.err); got != tt.want {
				t.Fatalf("ClassifyFailure(%v) = %q, want %q", tt.err, got, tt.want)
			}
		})
	}
}

func TestTranslateReturnsStructuredFailureResult(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		body     string
		badImage bool
		want     string
	}{
		{name: "upstream http", status: http.StatusUnauthorized, body: "unauthorized", want: "upstream_http"},
		{name: "response parse", status: http.StatusOK, body: "not-json", want: "response_parse"},
		{name: "bad source", status: http.StatusOK, body: "unused", badImage: true, want: "image_format"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer server.Close()

			translator, provider := newTestTranslator(t, server, true)
			image := imageBlock(tt.name)
			if tt.badImage {
				image["source"] = map[string]any{"type": "file"}
			}
			messages := []any{map[string]any{
				"role":    "user",
				"content": []any{image},
			}}
			translated, result := translator.Translate(context.Background(), messages, provider, "vision-model", discardLog)
			if len(translated) != 1 || result.Total != 1 || result.Failed != 1 || result.Cached != 0 || result.Recognized != 0 {
				t.Fatalf("Translate() result = %#v, translated = %#v", result, translated)
			}
			if result.FirstFailure == nil || result.FirstFailure.Category != tt.want {
				t.Fatalf("FirstFailure = %#v, want category %q", result.FirstFailure, tt.want)
			}
			if len([]rune(result.FirstFailure.Message)) > maxFailureMessageRunes {
				t.Fatalf("failure message length = %d, want <= %d", len([]rune(result.FirstFailure.Message)), maxFailureMessageRunes)
			}
		})
	}
}

func TestCallVisionCanceledWaiterDoesNotCancelSharedRecognition(t *testing.T) {
	started := make(chan struct{})
	upstreamCanceled := make(chan struct{})
	respond := make(chan struct{})
	var startedOnce sync.Once
	var canceledOnce sync.Once
	var respondOnce sync.Once
	var requests atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		startedOnce.Do(func() { close(started) })
		select {
		case <-r.Context().Done():
			canceledOnce.Do(func() { close(upstreamCanceled) })
		case <-respond:
			writeVisionResponse(t, w, "共享图片描述")
		case <-time.After(2 * time.Second):
			t.Error("视觉上游等待测试信号超时")
		}
	}))
	defer server.Close()
	defer respondOnce.Do(func() { close(respond) })

	translator, provider := newTestTranslator(t, server, true)
	image := imageBlock("shared-image-one-cancel")
	hash := cache.ImageHash(image)
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()

	result1 := callVisionAsync(translator, ctx1, image, provider)
	waitForSignal(t, started, "视觉上游请求未启动")
	result2 := callVisionAsync(translator, ctx2, image, provider)
	waitForWaiterCount(t, translator, hash, 2)

	cancel1()
	got1 := waitForVisionResult(t, result1)
	if !errors.Is(got1.err, context.Canceled) {
		t.Fatalf("被取消 waiter 的错误 = %v，期望 context.Canceled", got1.err)
	}
	select {
	case <-upstreamCanceled:
		t.Fatal("仍有 waiter 时共享视觉上游被取消")
	case <-time.After(100 * time.Millisecond):
	}

	respondOnce.Do(func() { close(respond) })
	got2 := waitForVisionResult(t, result2)
	if got2.err != nil {
		t.Fatalf("存活 waiter 收到共享错误: %v", got2.err)
	}
	if got2.text != "共享图片描述" {
		t.Fatalf("存活 waiter 结果 = %q，期望共享图片描述", got2.text)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("同图并发请求次数 = %d，期望 1", got)
	}
	if cached, ok := translator.cache.Get(hash); !ok || cached != "共享图片描述" {
		t.Fatalf("共享任务未正确写入缓存：命中=%v，内容=%q", ok, cached)
	}
}

func TestCallVisionRechecksCacheAfterPendingCompletes(t *testing.T) {
	firstRequestStarted := make(chan struct{})
	releaseFirstRequest := make(chan struct{})
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(firstRequestStarted)
			<-releaseFirstRequest
		}
		writeVisionResponse(t, w, "共享完成结果")
	}))
	defer server.Close()

	translator, provider := newTestTranslator(t, server, true)
	cacheSpy := newRecognitionCacheSpy()
	translator.cache = cacheSpy
	image := imageBlock("cache-pending-race")
	hash := cache.ImageHash(image)

	first := callVisionAsync(translator, context.Background(), image, provider)
	waitForSignal(t, firstRequestStarted, "首个视觉请求未启动")
	cacheSpy.blockNextGet.Store(true)
	second := callVisionAsync(translator, context.Background(), image, provider)
	waitForSignal(t, cacheSpy.secondGetStarted, "第二个调用未完成首次 cache miss")

	close(releaseFirstRequest)
	waitForSignal(t, cacheSpy.setDone, "首个识别未写入缓存")
	waitForNoPendingRecognition(t, translator, hash)
	close(cacheSpy.releaseSecondGet)

	firstResult := waitForVisionResult(t, first)
	secondResult := waitForVisionResult(t, second)
	if firstResult.err != nil || secondResult.err != nil {
		t.Fatalf("vision results = first %v, second %v", firstResult.err, secondResult.err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("completed pending result triggered %d upstream requests, want 1", got)
	}
	if !secondResult.fromCache || secondResult.text != "共享完成结果" {
		t.Fatalf("second result = %#v, want cache hit from completed pending", secondResult)
	}
}

func TestCallVisionCancelsUpstreamWhenAllWaitersLeave(t *testing.T) {
	started := make(chan struct{})
	upstreamCanceled := make(chan struct{})
	var startedOnce sync.Once
	var canceledOnce sync.Once
	var requests atomic.Int32

	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	translator, provider := newTestTranslator(t, server, true)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests.Add(1)
		startedOnce.Do(func() { close(started) })
		<-r.Context().Done()
		canceledOnce.Do(func() { close(upstreamCanceled) })
		return nil, r.Context().Err()
	})}
	translator.resolve = func(string) (*http.Client, error) { return client, nil }

	image := imageBlock("shared-image-all-cancel")
	hash := cache.ImageHash(image)
	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2, cancel2 := context.WithCancel(context.Background())
	result1 := callVisionAsync(translator, ctx1, image, provider)
	waitForSignal(t, started, "视觉上游请求未启动")
	result2 := callVisionAsync(translator, ctx2, image, provider)
	waitForWaiterCount(t, translator, hash, 2)
	translator.mu.Lock()
	shared := translator.pending[hash]
	translator.mu.Unlock()

	cancel1()
	cancel2()
	for i, result := range []<-chan visionCallResult{result1, result2} {
		got := waitForVisionResult(t, result)
		if !errors.Is(got.err, context.Canceled) {
			t.Fatalf("waiter %d 的错误 = %v，期望 context.Canceled", i+1, got.err)
		}
	}
	select {
	case <-shared.done:
		if !errors.Is(shared.err, context.Canceled) {
			t.Fatalf("共享识别错误 = %v，期望 context.Canceled", shared.err)
		}
	case <-time.After(time.Second):
		t.Fatal("共享识别在全部 waiter 离开后未结束")
	}
	waitForSignal(t, upstreamCanceled, "最后一个 waiter 离开后未取消视觉上游")
	waitForNoPendingRecognition(t, translator, hash)

	if got := requests.Load(); got != 1 {
		t.Fatalf("同图并发请求次数 = %d，期望 1", got)
	}
	if cached, ok := translator.cache.Get(hash); ok {
		t.Fatalf("被取消的共享任务不应写入缓存，实际内容 = %q", cached)
	}
}

func TestTranslatorSetDirectModeTakesEffectForNewRecognition(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		writeVisionResponse(t, w, "动态模式图片描述")
	}))
	defer server.Close()

	translator, provider := newTestTranslator(t, server, false)
	releaseBlocker, _, err := translator.qm.Acquire(
		context.Background(),
		provider.Name,
		provider.MaxConcurrent,
		provider.MaxPerSecond,
		provider.MaxQueueWait,
	)
	if err != nil {
		t.Fatalf("占用视觉队列 slot 失败: %v", err)
	}
	defer releaseBlocker()

	translator.SetDirectMode(true)
	directResult := callVisionAsync(translator, context.Background(), imageBlock("direct-mode-image"), provider)
	if got := waitForVisionResult(t, directResult); got.err != nil {
		t.Fatalf("开启 direct mode 后识别失败: %v", got.err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("开启 direct mode 后请求次数 = %d，期望 1", got)
	}

	translator.SetDirectMode(false)
	queuedResult := callVisionAsync(translator, context.Background(), imageBlock("queue-mode-image"), provider)
	waitForQueuedCount(t, translator, provider, 1)
	select {
	case got := <-queuedResult:
		t.Fatalf("关闭 direct mode 后请求未等待队列：结果错误 = %v", got.err)
	default:
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("队列 slot 未释放前请求次数 = %d，期望 1", got)
	}

	releaseBlocker()
	if got := waitForVisionResult(t, queuedResult); got.err != nil {
		t.Fatalf("释放队列 slot 后识别失败: %v", got.err)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("释放队列 slot 后请求次数 = %d，期望 2", got)
	}
}

func newTestTranslator(t *testing.T, server *httptest.Server, directMode bool) (*Translator, *config.Provider) {
	t.Helper()
	oldDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("读取当前目录失败: %v", err)
	}
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatalf("切换到测试目录失败: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(oldDir); err != nil {
			t.Errorf("恢复当前目录失败: %v", err)
		}
	})

	c, err := cache.Open()
	if err != nil {
		t.Fatalf("创建测试缓存失败: %v", err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("关闭测试缓存失败: %v", err)
		}
	})

	provider := &config.Provider{
		Name:          "vision-test",
		BaseURL:       server.URL,
		APIKey:        "test-key",
		Format:        "openai",
		MaxConcurrent: 1,
		MaxQueueWait:  1000,
	}
	return New(c, queue.NewManager(), func(string) (*http.Client, error) { return server.Client(), nil }, directMode), provider
}

func imageBlock(data string) map[string]any {
	return map[string]any{
		"type": "image",
		"source": map[string]any{
			"type":       "base64",
			"media_type": "image/png",
			"data":       data,
		},
	}
}

type visionCallResult struct {
	text      string
	fromCache bool
	err       error
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type recognitionCacheSpy struct {
	mu               sync.Mutex
	values           map[string]string
	blockNextGet     atomic.Bool
	secondGetStarted chan struct{}
	releaseSecondGet chan struct{}
	setDone          chan struct{}
	setOnce          sync.Once
}

type blockingRecognitionCache struct {
	recognitionCache
	setStarted chan struct{}
	releaseSet chan struct{}
	setOnce    sync.Once
}

func (c *blockingRecognitionCache) Set(hash, description string) error {
	c.setOnce.Do(func() { close(c.setStarted) })
	<-c.releaseSet
	return c.recognitionCache.Set(hash, description)
}

func newRecognitionCacheSpy() *recognitionCacheSpy {
	return &recognitionCacheSpy{
		values:           make(map[string]string),
		secondGetStarted: make(chan struct{}),
		releaseSecondGet: make(chan struct{}),
		setDone:          make(chan struct{}),
	}
}

func (c *recognitionCacheSpy) Get(hash string) (string, bool) {
	c.mu.Lock()
	value, ok := c.values[hash]
	c.mu.Unlock()
	if c.blockNextGet.CompareAndSwap(true, false) {
		close(c.secondGetStarted)
		<-c.releaseSecondGet
	}
	return value, ok
}

func (c *recognitionCacheSpy) Set(hash, description string) error {
	c.mu.Lock()
	c.values[hash] = description
	c.mu.Unlock()
	c.setOnce.Do(func() { close(c.setDone) })
	return nil
}

func callVisionAsync(translator *Translator, ctx context.Context, image map[string]any, provider *config.Provider) <-chan visionCallResult {
	result := make(chan visionCallResult, 1)
	go func() {
		text, fromCache, err := translator.callVision(ctx, image, provider, "vision-model")
		result <- visionCallResult{text: text, fromCache: fromCache, err: err}
	}()
	return result
}

func waitForVisionResult(t *testing.T, result <-chan visionCallResult) visionCallResult {
	t.Helper()
	select {
	case got := <-result:
		return got
	case <-time.After(time.Second):
		t.Fatal("等待视觉识别调用返回超时")
		return visionCallResult{}
	}
}

func waitForSignal(t *testing.T, signal <-chan struct{}, message string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(time.Second):
		t.Fatal(message)
	}
}

func waitForWaiterCount(t *testing.T, translator *Translator, hash string, want int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		translator.mu.Lock()
		got := 0
		if r := translator.pending[hash]; r != nil {
			got = r.waiters
		}
		translator.mu.Unlock()
		if got == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("等待 waiter 数量达到 %d 超时", want)
}

func waitForNoPendingRecognition(t *testing.T, translator *Translator, hash string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		translator.mu.Lock()
		_, ok := translator.pending[hash]
		translator.mu.Unlock()
		if !ok {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("被取消的共享识别仍残留在 pending 中")
}

func waitForQueuedCount(t *testing.T, translator *Translator, provider *config.Provider, want int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		status := translator.qm.StatusOf(provider.Name, provider.MaxConcurrent, provider.MaxPerSecond)
		if status.Queued == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("等待视觉队列长度达到 %d 超时", want)
}

func writeVisionResponse(t *testing.T, w http.ResponseWriter, text string) {
	t.Helper()
	w.Header().Set("content-type", "application/json")
	if _, err := w.Write([]byte(`{"choices":[{"message":{"content":"` + text + `"}}]}`)); err != nil {
		t.Errorf("写入视觉响应失败: %v", err)
	}
}

func discardLog(string, ...any) {}

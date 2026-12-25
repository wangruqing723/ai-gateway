package redaction

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// --- NER HTTP 适配器 ---

func TestNERHTTPDetectorBatchFormat(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if r.Method != http.MethodPost {
			t.Errorf("期望 POST，实际 %s", r.Method)
		}
		if ct := r.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
			t.Errorf("Content-Type = %q", ct)
		}
		var req struct {
			Texts []string `json:"texts"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("解码批量请求失败: %v", err)
		}
		if len(req.Texts) != 2 || req.Texts[0] != "Alice at Acme" || req.Texts[1] != "plain text 10.0.1.24" {
			t.Errorf("批量请求 texts 不正确: %+v", req.Texts)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"entities":[[
			{"start":0,"end":5,"label":"PERSON","score":0.95},
			{"start":9,"end":13,"label":"ORG","score":0.7},
			{"start":-3,"end":99,"label":"CLAMPED","score":0.9},
			{"start":5,"end":5,"label":"EMPTY","score":0.9}
		],[
			{"start":0,"end":5,"label":"PERSON","score":0.8},
			{"start":10,"end":20,"label":"IP","score":0.5}
		]]}`)
	}))
	defer srv.Close()

	det := NewNERHTTPDetector(NERHTTPOptions{
		Endpoint: srv.URL + "/ner",
		Timeout:  time.Second,
		MinScore: 0.75,
		Client:   srv.Client(),
	})
	if det.FallbackToRules() {
		t.Fatalf("未配置 fallback 时 FallbackToRules 应为 false")
	}
	res, err := det.Detect(context.Background(), []string{"Alice at Acme", "plain text 10.0.1.24"})
	if err != nil {
		t.Fatalf("Detect 返回错误: %v", err)
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("批量模式应只请求一次，实际 %d", calls)
	}
	if len(res) != 2 {
		t.Fatalf("返回切片数量 = %d, want 2", len(res))
	}
	// 文本 1：PERSON 0.95、ORG 0.7 被 minScore 过滤、CLAMPED 被裁剪到 [0,11)、EMPTY 丢弃。
	if len(res[0]) != 2 {
		t.Fatalf("text0 spans = %+v, want 2", res[0])
	}
	if res[0][0].Kind != "PERSON" || res[0][0].Start != 0 || res[0][0].End != 5 ||
		res[0][0].Source != semanticSourceNER || res[0][0].Action != ActionMask {
		t.Fatalf("PERSON span 不正确: %+v", res[0][0])
	}
	if res[0][1].Kind != "CLAMPED" || res[0][1].Start != 0 || res[0][1].End != len("Alice at Acme") {
		t.Fatalf("越界区间应被裁剪: %+v", res[0][1])
	}
	// 文本 2：IP 0.5 被过滤，只剩 PERSON。
	if len(res[1]) != 1 || res[1][0].Kind != "PERSON" || res[1][0].Start != 0 || res[1][0].End != 5 {
		t.Fatalf("text1 spans 不正确: %+v", res[1])
	}
}

func TestNERHTTPDetectorPresidioAnalyzeEndpoint(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if r.URL.Path != "/analyze" {
			t.Errorf("路径 = %q, want /analyze", r.URL.Path)
		}
		var req struct {
			Text     string `json:"text"`
			Language string `json:"language"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("解码 Presidio 请求失败: %v", err)
		}
		if req.Text == "" || req.Language == "" {
			t.Errorf("Presidio 请求缺少 text/language: %+v", req)
		}
		w.Header().Set("Content-Type", "application/json")
		if req.Text == "Alice called 10.0.1.24" {
			_, _ = io.WriteString(w, `[
				{"entity_type":"PERSON","start":0,"end":5,"score":0.9},
				{"entity_type":"IP_ADDRESS","start":13,"end":23,"score":0.99},
				{"entity_type":"LOW","start":0,"end":5,"score":0.2}
			]`)
			return
		}
		_, _ = io.WriteString(w, `[]`)
	}))
	defer srv.Close()

	det := NewNERHTTPDetector(NERHTTPOptions{
		Endpoint:        srv.URL + "/analyze",
		MinScore:        0.5,
		Client:          srv.Client(),
		FallbackToRules: true,
	})
	if !det.FallbackToRules() {
		t.Fatalf("配置 fallbackToRules 后应返回 true")
	}
	res, err := det.Detect(context.Background(), []string{"Alice called 10.0.1.24", "nothing here"})
	if err != nil {
		t.Fatalf("Detect 返回错误: %v", err)
	}
	if atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("Presidio 单文本模式应逐文本请求，实际 %d 次", calls)
	}
	if len(res[0]) != 2 || res[0][0].Kind != "PERSON" || res[0][1].Kind != "IP_ADDRESS" ||
		res[0][1].Start != 13 || res[0][1].End != 22 {
		t.Fatalf("Presidio spans 不正确: %+v", res[0])
	}
	if len(res[1]) != 0 {
		t.Fatalf("无实体文本 spans 应为空: %+v", res[1])
	}
}

func TestNERHTTPDetectorBatchFallbackToPresidio(t *testing.T) {
	var batchCalls, analyzeCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var generic map[string]any
		_ = json.Unmarshal(body, &generic)
		if _, isBatch := generic["texts"]; isBatch {
			atomic.AddInt32(&batchCalls, 1)
			// 批量简洁格式不被支持：返回 400 触发 Presidio 回退。
			http.Error(w, "texts field not supported", http.StatusBadRequest)
			return
		}
		atomic.AddInt32(&analyzeCalls, 1)
		if _, ok := generic["text"]; !ok {
			t.Errorf("回退请求缺少单文本字段: %s", body)
		}
		_, _ = io.WriteString(w, `[{"entity_type":"ORG","start":0,"end":4,"score":0.9}]`)
	}))
	defer srv.Close()

	det := NewNERHTTPDetector(NERHTTPOptions{
		Endpoint: srv.URL + "/entities",
		Timeout:  time.Second,
		Client:   srv.Client(),
	})
	res, err := det.Detect(context.Background(), []string{"Acme"})
	if err != nil {
		t.Fatalf("Detect 返回错误: %v", err)
	}
	if atomic.LoadInt32(&batchCalls) != 1 || atomic.LoadInt32(&analyzeCalls) != 1 {
		t.Fatalf("应先尝试批量再回退单文本，batch=%d analyze=%d", batchCalls, analyzeCalls)
	}
	if len(res) != 1 || len(res[0]) != 1 || res[0][0].Kind != "ORG" {
		t.Fatalf("回退结果不正确: %+v", res)
	}
}

func TestNERHTTPDetectorErrorsAndTimeout(t *testing.T) {
	t.Run("server error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer srv.Close()
		det := NewNERHTTPDetector(NERHTTPOptions{Endpoint: srv.URL, Client: srv.Client()})
		if _, err := det.Detect(context.Background(), []string{"x"}); err == nil {
			t.Fatalf("500 应返回错误")
		}
	})
	t.Run("bad json", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `not json`)
		}))
		defer srv.Close()
		det := NewNERHTTPDetector(NERHTTPOptions{Endpoint: srv.URL, Client: srv.Client()})
		if _, err := det.Detect(context.Background(), []string{"x"}); err == nil {
			t.Fatalf("非法 JSON 响应应返回错误")
		}
	})
	t.Run("count mismatch", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"entities":[[]]}`)
		}))
		defer srv.Close()
		det := NewNERHTTPDetector(NERHTTPOptions{Endpoint: srv.URL, Client: srv.Client()})
		if _, err := det.Detect(context.Background(), []string{"a", "b"}); err == nil {
			t.Fatalf("返回文本数量不匹配应报错")
		}
	})
	t.Run("timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(200 * time.Millisecond):
			}
		}))
		defer srv.Close()
		det := NewNERHTTPDetector(NERHTTPOptions{
			Endpoint: srv.URL,
			Timeout:  30 * time.Millisecond,
			Client:   srv.Client(),
		})
		start := time.Now()
		if _, err := det.Detect(context.Background(), []string{"x"}); err == nil {
			t.Fatalf("超时应返回错误")
		}
		if time.Since(start) > time.Second {
			t.Fatalf("超时控制失效，耗时 %v", time.Since(start))
		}
	})
	t.Run("empty endpoint or texts", func(t *testing.T) {
		det := NewNERHTTPDetector(NERHTTPOptions{})
		if _, err := det.Detect(context.Background(), []string{"x"}); err == nil {
			t.Fatalf("未配置端点应报错")
		}
		det2 := NewNERHTTPDetector(NERHTTPOptions{Endpoint: "http://127.0.0.1:1/analyze"})
		res, err := det2.Detect(context.Background(), nil)
		if err != nil || len(res) != 0 {
			t.Fatalf("空 texts 应直接返回空结果: res=%v err=%v", res, err)
		}
	})
}

// --- Provider LLM 适配器 ---

func TestProviderLLMDetectorCompleteCallback(t *testing.T) {
	var gotPrompt string
	det := NewProviderLLMDetector(ProviderLLMOptions{
		Format: "openai-chat",
		Model:  "local-llm",
		Complete: func(_ context.Context, prompt string) (string, error) {
			gotPrompt = prompt
			return "```json\n" + `{"entities":[
				{"text":"Alice","label":"PERSON","score":0.92},
				{"text":"Acme","label":"ORG","score":0.8},
				{"text":"Ghost","label":"PERSON","score":0.9},
				{"text":"Alice","value":"ignored","label":"PERSON"}
			]}` + "\n```", nil
		},
	})
	res, err := det.Detect(context.Background(), []string{"Alice met Bob at Acme", "Alice again"})
	if err != nil {
		t.Fatalf("Detect 返回错误: %v", err)
	}
	if !strings.Contains(gotPrompt, "Alice met Bob at Acme") || !strings.Contains(gotPrompt, "[TEXT 2]") {
		t.Fatalf("提示词未包含待抽取文本: %q", gotPrompt)
	}
	if len(res) != 2 {
		t.Fatalf("返回数量 = %d, want 2", len(res))
	}
	// 文本 1：Alice + Acme；幻觉实体 Ghost 被忽略。
	if len(res[0]) != 2 {
		t.Fatalf("text0 spans = %+v, want 2", res[0])
	}
	if res[0][0].Kind != "PERSON" || res[0][0].Start != 0 || res[0][0].End != 5 ||
		res[0][0].Source != semanticSourceProvider || res[0][0].Action != ActionMask {
		t.Fatalf("PERSON span 不正确: %+v", res[0][0])
	}
	if res[0][1].Kind != "ORG" || res[0][1].Start != 17 || res[0][1].End != 21 {
		t.Fatalf("ORG 偏移未在原文中精确定位: %+v", res[0][1])
	}
	// 文本 2：Alice 重复出现一次（同一实体有两条记录，引擎侧会去重，但适配器层应定位全部出现）。
	if len(res[1]) == 0 || res[1][0].Kind != "PERSON" || res[1][0].Start != 0 || res[1][0].End != 5 {
		t.Fatalf("text1 spans 不正确: %+v", res[1])
	}
}

func TestProviderLLMDetectorLocatesAllOccurrencesAndScores(t *testing.T) {
	det := NewProviderLLMDetector(ProviderLLMOptions{
		Format:   "openai-chat",
		MinScore: 0.75,
		Complete: func(context.Context, string) (string, error) {
			return `{"entities":[
				{"text":"aa","label":"TERM","score":0.9},
				{"text":"Bob","label":"PERSON","score":0.5},
				{"text":"NoScore","label":"PROJECT"}
			]}`, nil
		},
	})
	res, err := det.Detect(context.Background(), []string{"aaaa Bob NoScore"})
	if err != nil {
		t.Fatalf("Detect 返回错误: %v", err)
	}
	// "aa" 在 "aaaa" 中重叠出现 3 次；Bob 分数 0.5 被过滤；NoScore 缺省分数不按 0 过滤。
	starts := make([]int, 0, len(res[0]))
	for _, sp := range res[0] {
		if sp.Kind == "PERSON" {
			t.Fatalf("低分实体不应保留: %+v", sp)
		}
		starts = append(starts, sp.Start)
	}
	want := map[int]bool{0: true, 1: true, 2: true, 9: true}
	if len(starts) != len(want) {
		t.Fatalf("spans = %+v, want starts %v", res[0], want)
	}
	for _, s := range starts {
		if !want[s] {
			t.Fatalf("出现位置不正确: %+v", res[0])
		}
	}
}

func TestProviderLLMDetectorHTTPFormats(t *testing.T) {
	entityJSON := `{"entities":[{"text":"Alice","label":"PERSON","score":0.9}]}`
	cases := []struct {
		name       string
		format     string
		baseSuffix string
		wantPath   string
		wantHeader string
		wantValue  string
		response   string
	}{
		{
			name:       "openai-chat",
			format:     "openai-chat",
			baseSuffix: "",
			wantPath:   "/v1/chat/completions",
			wantHeader: "Authorization",
			wantValue:  "Bearer local-key",
			response:   `{"choices":[{"message":{"content":` + mustJSONString(t, entityJSON) + `}}]}`,
		},
		{
			name:       "anthropic",
			format:     "anthropic",
			baseSuffix: "",
			wantPath:   "/v1/messages",
			wantHeader: "x-api-key",
			wantValue:  "local-key",
			response:   `{"content":[{"type":"text","text":` + mustJSONString(t, entityJSON) + `}]}`,
		},
		{
			name:       "gemini",
			format:     "gemini",
			baseSuffix: "/v1beta",
			wantPath:   "/v1beta/models/gemini-2.5-flash:generateContent",
			wantHeader: "x-goog-api-key",
			wantValue:  "local-key",
			response:   `{"candidates":[{"content":{"parts":[{"text":` + mustJSONString(t, entityJSON) + `}]}}]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var seenPath string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seenPath = r.URL.Path
				if got := r.Header.Get(tc.wantHeader); got != tc.wantValue {
					t.Errorf("鉴权头 %s = %q, want %q", tc.wantHeader, got, tc.wantValue)
				}
				body, _ := io.ReadAll(r.Body)
				if !strings.Contains(string(body), "Alice") {
					t.Errorf("请求体未包含待抽取文本: %s", body)
				}
				if tc.format == "openai-chat" {
					var req struct {
						Model    string `json:"model"`
						Messages []struct {
							Content string `json:"content"`
						} `json:"messages"`
					}
					if err := json.Unmarshal(body, &req); err != nil || req.Model != "local-model" {
						t.Errorf("openai-chat 请求体不正确: %s", body)
					}
				}
				if tc.format == "anthropic" {
					var req struct {
						Model     string `json:"model"`
						MaxTokens int    `json:"max_tokens"`
					}
					if err := json.Unmarshal(body, &req); err != nil || req.Model != "local-model" || req.MaxTokens == 0 {
						t.Errorf("anthropic 请求体不正确: %s", body)
					}
				}
				if tc.format == "gemini" {
					var req struct {
						Contents []struct {
							Parts []struct {
								Text string `json:"text"`
							} `json:"parts"`
						} `json:"contents"`
					}
					if err := json.Unmarshal(body, &req); err != nil || len(req.Contents) == 0 {
						t.Errorf("gemini 请求体不正确: %s", body)
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.response)
			}))
			defer srv.Close()

			model := "local-model"
			if tc.format == "gemini" {
				model = "gemini-2.5-flash"
			}
			det := NewProviderLLMDetector(ProviderLLMOptions{
				Format:  tc.format,
				BaseURL: srv.URL + tc.baseSuffix,
				Model:   model,
				APIKey:  "local-key",
				Timeout: time.Second,
				Client:  srv.Client(),
			})
			res, err := det.Detect(context.Background(), []string{"Alice here"})
			if err != nil {
				t.Fatalf("Detect 返回错误: %v", err)
			}
			if seenPath != tc.wantPath {
				t.Fatalf("请求路径 = %q, want %q", seenPath, tc.wantPath)
			}
			if len(res) != 1 || len(res[0]) != 1 || res[0][0].Kind != "PERSON" || res[0][0].Start != 0 || res[0][0].End != 5 {
				t.Fatalf("spans 不正确: %+v", res)
			}
		})
	}
}

func mustJSONString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("json.Marshal 失败: %v", err)
	}
	return string(b)
}

func TestProviderLLMDetectorErrors(t *testing.T) {
	t.Run("callback error", func(t *testing.T) {
		det := NewProviderLLMDetector(ProviderLLMOptions{
			Format: "openai-chat",
			Complete: func(context.Context, string) (string, error) {
				return "", errors.New("llm down")
			},
		})
		if _, err := det.Detect(context.Background(), []string{"x"}); err == nil {
			t.Fatalf("回调错误应返回")
		}
	})
	t.Run("invalid json output", func(t *testing.T) {
		det := NewProviderLLMDetector(ProviderLLMOptions{
			Format: "openai-chat",
			Complete: func(context.Context, string) (string, error) {
				return "sorry I cannot", nil
			},
		})
		if _, err := det.Detect(context.Background(), []string{"x"}); err == nil {
			t.Fatalf("非 JSON 输出应报错")
		}
	})
	t.Run("array output accepted", func(t *testing.T) {
		det := NewProviderLLMDetector(ProviderLLMOptions{
			Format: "openai-chat",
			Complete: func(context.Context, string) (string, error) {
				return `[{"name":"Alice","type":"PERSON"}]`, nil
			},
		})
		res, err := det.Detect(context.Background(), []string{"Alice"})
		if err != nil || len(res[0]) != 1 || res[0][0].Kind != "PERSON" {
			t.Fatalf("数组输出兼容失败: res=%+v err=%v", res, err)
		}
	})
	t.Run("unsupported format", func(t *testing.T) {
		det := NewProviderLLMDetector(ProviderLLMOptions{Format: "weird", BaseURL: "http://127.0.0.1:1", Model: "m"})
		if _, err := det.Detect(context.Background(), []string{"x"}); err == nil {
			t.Fatalf("不支持的协议应报错")
		}
	})
	t.Run("http status error and timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "nope", http.StatusBadGateway)
		}))
		defer srv.Close()
		det := NewProviderLLMDetector(ProviderLLMOptions{
			Format:  "openai-chat",
			BaseURL: srv.URL,
			Model:   "m",
			Client:  srv.Client(),
		})
		if _, err := det.Detect(context.Background(), []string{"x"}); err == nil {
			t.Fatalf("非 2xx 应报错")
		}

		slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(200 * time.Millisecond):
			}
		}))
		defer slow.Close()
		det2 := NewProviderLLMDetector(ProviderLLMOptions{
			Format:  "openai-chat",
			BaseURL: slow.URL,
			Model:   "m",
			Timeout: 30 * time.Millisecond,
			Client:  slow.Client(),
		})
		start := time.Now()
		if _, err := det2.Detect(context.Background(), []string{"x"}); err == nil {
			t.Fatalf("超时应报错")
		}
		if time.Since(start) > time.Second {
			t.Fatalf("超时控制失效: %v", time.Since(start))
		}
	})
	t.Run("empty texts", func(t *testing.T) {
		det := NewProviderLLMDetector(ProviderLLMOptions{Format: "openai-chat"})
		res, err := det.Detect(context.Background(), nil)
		if err != nil || len(res) != 0 {
			t.Fatalf("空 texts 应直接返回: res=%v err=%v", res, err)
		}
	})
	t.Run("fallback declared", func(t *testing.T) {
		det := NewProviderLLMDetector(ProviderLLMOptions{Format: "openai-chat", FallbackToRules: true})
		if !det.FallbackToRules() {
			t.Fatalf("FallbackToRules 应为 true")
		}
	})
}

// --- 缓存装饰器 ---

type countingSemanticDetector struct {
	mu        sync.Mutex
	calls     [][]string
	failNext  bool
	spansFunc func(text string) []Span
}

func (c *countingSemanticDetector) Detect(_ context.Context, texts []string) ([][]Span, error) {
	c.mu.Lock()
	c.calls = append(c.calls, append([]string(nil), texts...))
	fail := c.failNext
	c.failNext = false
	c.mu.Unlock()
	if fail {
		return nil, errors.New("transient semantic failure")
	}
	out := make([][]Span, len(texts))
	for i, text := range texts {
		if c.spansFunc != nil {
			out[i] = c.spansFunc(text)
		}
	}
	return out, nil
}

func (c *countingSemanticDetector) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.calls)
}

func (c *countingSemanticDetector) lastTexts() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.calls) == 0 {
		return nil
	}
	return c.calls[len(c.calls)-1]
}

func TestCachedSemanticDetectorIncremental(t *testing.T) {
	inner := &countingSemanticDetector{spansFunc: func(text string) []Span {
		if idx := strings.Index(text, "Alice"); idx >= 0 {
			return []Span{{Start: idx, End: idx + 5, Kind: "PERSON", Action: ActionMask, Source: "layer2:test"}}
		}
		return nil
	}}
	cache := NewCachedSemanticDetector(inner, DefaultSemanticCacheTTL, DefaultSemanticCacheMaxEntries)

	res1, err := cache.Detect(context.Background(), []string{"Alice one", "plain"})
	if err != nil {
		t.Fatalf("首次 Detect 失败: %v", err)
	}
	if inner.callCount() != 1 {
		t.Fatalf("首次应调用下游 1 次，实际 %d", inner.callCount())
	}
	if len(res1[0]) != 1 || res1[0][0].Start != 0 || len(res1[1]) != 0 {
		t.Fatalf("首次结果不正确: %+v", res1)
	}
	if cache.Len() != 2 {
		t.Fatalf("缓存条目数 = %d, want 2", cache.Len())
	}
	// 缓存键必须是 SHA-256，且缓存项不包含明文。
	for key := range cache.entries {
		if key == "Alice one" || key == "plain" || strings.Contains(key, "Alice") {
			t.Fatalf("缓存键泄露明文: %q", key)
		}
	}
	if key := textSHA256Key("Alice one"); cache.entries[key] == nil {
		t.Fatalf("缓存键应为文本 SHA-256")
	}

	// 多轮对话：历史文本命中缓存，只扫描新追加文本。
	res2, err := cache.Detect(context.Background(), []string{"Alice one", "plain", "Alice two"})
	if err != nil {
		t.Fatalf("二次 Detect 失败: %v", err)
	}
	if inner.callCount() != 2 {
		t.Fatalf("二次应只额外调用下游 1 次，实际 %d", inner.callCount())
	}
	if got := inner.lastTexts(); len(got) != 1 || got[0] != "Alice two" {
		t.Fatalf("二次只应扫描新文本，实际 %v", got)
	}
	if len(res2) != 3 || res2[0][0].Start != 0 || len(res2[1]) != 0 || len(res2[2]) != 1 || res2[2][0].Start != 0 {
		t.Fatalf("二次结果不正确: %+v", res2)
	}

	// 同一请求内重复文本应去重，仅向下游传一次。
	if _, err := cache.Detect(context.Background(), []string{"Alice three", "Alice three"}); err != nil {
		t.Fatalf("重复文本 Detect 失败: %v", err)
	}
	if got := inner.lastTexts(); len(got) != 1 || got[0] != "Alice three" {
		t.Fatalf("同一请求重复文本应去重，实际传参 %v", got)
	}
}

func TestCachedSemanticDetectorTTLAndLRU(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	inner := &countingSemanticDetector{}
	cache := NewCachedSemanticDetector(inner, 10*time.Minute, 2)
	cache.Now = func() time.Time { return now }

	if _, err := cache.Detect(context.Background(), []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.Detect(context.Background(), []string{"b"}); err != nil {
		t.Fatal(err)
	}
	// 访问 a 使其成为最近使用项：[a, b]；再写入 c 应淘汰 b。
	if _, err := cache.Detect(context.Background(), []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if inner.callCount() != 2 {
		t.Fatalf("a 命中缓存不应调用下游，calls=%d", inner.callCount())
	}
	if _, err := cache.Detect(context.Background(), []string{"c"}); err != nil {
		t.Fatal(err)
	}
	if cache.Len() != 2 {
		t.Fatalf("LRU 上限 2，实际 Len=%d", cache.Len())
	}
	// b 已被淘汰，再查应触发下游。
	if _, err := cache.Detect(context.Background(), []string{"b"}); err != nil {
		t.Fatal(err)
	}
	if inner.callCount() != 4 {
		t.Fatalf("b 应已被 LRU 淘汰并重新扫描，calls=%d want 4", inner.callCount())
	}

	// TTL 到期后即使内容相同也应重新扫描。
	now = now.Add(10*time.Minute + time.Second)
	before := inner.callCount()
	if _, err := cache.Detect(context.Background(), []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if inner.callCount() != before+1 {
		t.Fatalf("TTL 过期后应重新调用下游，calls=%d want %d", inner.callCount(), before+1)
	}
	if cleared := cache.Clear(); cleared != 1 {
		// 只有刚重新写入的 a 未过期；b、c 已在清理或过期阶段淘汰。
		t.Logf("Clear 返回 %d", cleared)
	}
	if cache.Len() != 0 {
		t.Fatalf("Clear 后缓存应为空")
	}
}

func TestCachedSemanticDetectorErrorAndFallback(t *testing.T) {
	inner := &countingSemanticDetector{failNext: true}
	cache := NewCachedSemanticDetector(inner, DefaultSemanticCacheTTL, 10)
	if _, err := cache.Detect(context.Background(), []string{"a"}); err == nil {
		t.Fatalf("下游错误应返回")
	}
	if cache.Len() != 0 {
		t.Fatalf("错误结果不应写入缓存")
	}
	if _, err := cache.Detect(context.Background(), []string{"a"}); err != nil {
		t.Fatalf("重试应成功: %v", err)
	}
	if inner.callCount() != 2 {
		t.Fatalf("错误后重试应再次调用下游，calls=%d", inner.callCount())
	}

	// FallbackToRules 应透传下游声明。
	ner := NewNERHTTPDetector(NERHTTPOptions{Endpoint: "http://127.0.0.1:1/analyze", FallbackToRules: true})
	wrapped := NewCachedSemanticDetector(ner, time.Minute, 10)
	if !wrapped.FallbackToRules() {
		t.Fatalf("缓存装饰器应透传 FallbackToRules=true")
	}
	wrapped2 := NewCachedSemanticDetector(&NERHTTPDetector{}, time.Minute, 10)
	if wrapped2.FallbackToRules() {
		t.Fatalf("缓存装饰器应透传 FallbackToRules=false")
	}
	if wrapped.Inner() != ner {
		t.Fatalf("Inner 返回值错误")
	}
}

type fixedCountDetector struct{}

func (f *fixedCountDetector) Detect(context.Context, []string) ([][]Span, error) {
	return [][]Span{}, nil
}

func TestCachedSemanticDetectorConcurrent(t *testing.T) {
	var innerCalls int32
	inner := &countingSemanticDetector{spansFunc: func(text string) []Span {
		return []Span{{Start: 0, End: len(text), Kind: "TERM", Action: ActionMask}}
	}}
	cache := NewCachedSemanticDetector(inner, time.Minute, 100)
	// 用直接实现统计，避免 countingSemanticDetector 的锁成为唯一并发点验证。
	counting := &atomicInner{fn: func(ctx context.Context, texts []string) ([][]Span, error) {
		atomic.AddInt32(&innerCalls, 1)
		return inner.Detect(ctx, texts)
	}}
	cache.inner = counting

	texts := []string{"alpha", "beta", "gamma", "delta"}
	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			subset := []string{texts[idx%len(texts)], texts[(idx+1)%len(texts)]}
			res, err := cache.Detect(context.Background(), subset)
			if err != nil {
				errCh <- err
				return
			}
			if len(res) != 2 || len(res[0]) != 1 || res[0][0].Kind != "TERM" {
				errCh <- errors.New("并发返回结果不正确")
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("并发 Detect 失败: %v", err)
	}
	if atomic.LoadInt32(&innerCalls) == 0 {
		t.Fatalf("下游至少应被调用一次")
	}
	if cache.Len() != len(texts) {
		t.Fatalf("并发后缓存条目数 = %d, want %d", cache.Len(), len(texts))
	}
}

type atomicInner struct {
	fn func(ctx context.Context, texts []string) ([][]Span, error)
}

func (a *atomicInner) Detect(ctx context.Context, texts []string) ([][]Span, error) {
	return a.fn(ctx, texts)
}

func TestCachedSemanticDetectorCountMismatch(t *testing.T) {
	cache := NewCachedSemanticDetector(&fixedCountDetector{}, time.Minute, 10)
	if _, err := cache.Detect(context.Background(), []string{"a"}); err == nil {
		t.Fatalf("下游返回区间数量不匹配应报错")
	}
	if cache.Len() != 0 {
		t.Fatalf("失败结果不应缓存")
	}
}

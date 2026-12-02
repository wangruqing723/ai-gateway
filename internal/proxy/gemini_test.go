package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"ai-gateway/internal/config"
)

func TestBuildGeminiBaseURL(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"example.com", "https://example.com/v1beta"},
		{"https://example.com///", "https://example.com/v1beta"},
		{"http://example.com/proxy/", "http://example.com/proxy/v1beta"},
		{"https://example.com/v1/", "https://example.com/v1"},
		{"https://example.com/v1beta///", "https://example.com/v1beta"},
		{"example.com/v1alpha", "https://example.com/v1alpha"},
		{"https://example.com/v10", "https://example.com/v10/v1beta"},
		{"https://example.com/notv1beta", "https://example.com/notv1beta/v1beta"},
		{"http-example.com", "https://http-example.com/v1beta"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			if got := BuildGeminiBaseURL(tc.input); got != tc.want {
				t.Fatalf("基础地址错误：得到 %q，期望 %q", got, tc.want)
			}
		})
	}
}

func TestGeminiUpstreamURLAndAuth(t *testing.T) {
	p := &config.Provider{BaseURL: "example.com/v1", Format: "gemini"}
	for _, streaming := range []bool{false, true} {
		base, path := buildUpstreamURLForTarget(p, " models/a/b?c ", streaming)
		want := "/models/a%2Fb%3Fc:generateContent"
		if streaming {
			want = "/models/a%2Fb%3Fc:streamGenerateContent?alt=sse"
		}
		if base != "https://example.com/v1" || path != want {
			t.Fatalf("模型端点错误：%s%s", base, path)
		}
	}
	for _, format := range []string{"anthropic", "openai", "openai-responses"} {
		p.Format = format
		base, path := buildUpstreamURLForTarget(p, "ignored", true)
		oldBase, oldPath := buildUpstreamURL(p)
		if base != oldBase || path != oldPath {
			t.Fatalf("旧格式端点发生改变：%s", format)
		}
	}
	for _, key := range []string{"", "test-key"} {
		h := make(http.Header)
		SetUpstreamAuthHeaders(h, "gemini", key)
		if h.Get("x-goog-api-key") != key || h.Get("Authorization") != "" || h.Get("x-api-key") != "" {
			t.Fatalf("Gemini 鉴权头错误：%v", h)
		}
		if key == "" && len(h) != 0 {
			t.Fatalf("空密钥不应设置鉴权头：%v", h)
		}
	}
}

func TestGeminiExtraBodyGenerationConfig(t *testing.T) {
	existing := map[string]any{"maxOutputTokens": 1024, "temperature": 0.2, "topP": 0.5}
	values := map[string]any{" MAXOUTPUTTOKENS ": 99999, "topP": 0.8, "topK": 10, " ": true}
	extra := map[string]any{" GenerationConfig ": values, "CONTENTS": []any{"禁止覆盖"}, "custom": true}
	before, _ := json.Marshal(extra)
	body := map[string]any{"generationConfig": existing, "contents": []any{"原始请求"}}
	ApplyExtraBody(body, extra)
	want := map[string]any{"maxOutputTokens": 1024, "temperature": 0.2, "topP": 0.8, "topK": 10}
	if !reflect.DeepEqual(body["generationConfig"], want) || !reflect.DeepEqual(body["contents"], []any{"原始请求"}) || body["custom"] != true {
		t.Fatalf("嵌套合并或字段保护错误：%v", body)
	}
	after, _ := json.Marshal(extra)
	if string(before) != string(after) || existing["topP"] != 0.5 {
		t.Fatal("合并修改了配置或原请求共享的嵌套对象")
	}
	body = map[string]any{}
	ApplyExtraBody(body, map[string]any{"generationConfig": values})
	if !reflect.DeepEqual(body["generationConfig"], map[string]any{"topP": 0.8, "topK": 10}) {
		t.Fatalf("初始化或保护失败：%v", body)
	}
}

func TestGeminiPreamble(t *testing.T) {
	for _, tc := range []struct {
		name, payload string
		commit        bool
	}{
		{"空对象", `{}`, false},
		{"空候选", `{"candidates":[]}`, false},
		{"空内容", `{"candidates":[{"content":{"parts":[]}}]}`, false},
		{"空文本", `{"candidates":[{"content":{"parts":[{"text":""}]}}]}`, false},
		{"用量心跳", `{"usageMetadata":{"promptTokenCount":3}}`, false},
		{"策略拦截", `{"promptFeedback":{"blockReason":"SAFETY"},"candidates":[]}`, true},
		{"空拦截原因", `{"promptFeedback":{"blockReason":""}}`, false},
		{"有候选不按拦截提交", `{"promptFeedback":{"blockReason":"SAFETY"},"candidates":[{}]}`, false},
		{"文本", `{"candidates":[{"content":{"parts":[{"text":"你好"}]}}]}`, true},
		{"空白文本", `{"candidates":[{"content":{"parts":[{"text":" "}]}}]}`, true},
		{"思考", `{"candidates":[{"content":{"parts":[{"thought":true,"text":"思考"}]}}]}`, true},
		{"工具调用", `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"run"}}]}}]}`, true},
		{"后续候选有内容", `{"candidates":[{}, {"content":{"parts":[{"text":"你好"}]}}]}`, true},
		{"结束", `{"candidates":[{"finishReason":"STOP"}]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &streamPreamble{format: "gemini"}
			frame := "data: " + tc.payload + "\n\n"
			// 刻意拆开 SSE 帧，覆盖分块读取。
			if commit, failure := p.feed([]byte(frame[:5])); commit || failure != nil {
				t.Fatal("未完整读取事件就提交")
			}
			if commit, failure := p.feed([]byte(frame[5:])); commit != tc.commit || failure != nil {
				t.Fatalf("预读判定错误：提交=%v，失败=%v", commit, failure)
			}
		})
	}
}

func TestGeminiStreamErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		code         any
		want         int
		wantCode     string
	}{
		{"整数优先", "UNAVAILABLE", 429, 429, "429"},
		{"JSON 数字优先", "RESOURCE_EXHAUSTED", float64(503), 503, "503"},
		{"小数无效", "UNAVAILABLE", 429.5, 503, "UNAVAILABLE"},
		{"越界无效", "RESOURCE_EXHAUSTED", 600, 429, "RESOURCE_EXHAUSTED"},
		{"低值无效", "UNAVAILABLE", 200, 503, "UNAVAILABLE"},
		{"字符串不作为整数", "UNAVAILABLE", "429", 503, "UNAVAILABLE"},
		{"限流", "RESOURCE_EXHAUSTED", nil, 429, "RESOURCE_EXHAUSTED"},
		{"不可用", "UNAVAILABLE", nil, 503, "UNAVAILABLE"},
		{"超时", "DEADLINE_EXCEEDED", nil, 504, "DEADLINE_EXCEEDED"},
		{"内部错误", "INTERNAL", nil, 500, "INTERNAL"},
		{"未认证", "UNAUTHENTICATED", nil, 401, "UNAUTHENTICATED"},
		{"权限", "PERMISSION_DENIED", nil, 403, "PERMISSION_DENIED"},
		{"参数", "INVALID_ARGUMENT", nil, 400, "INVALID_ARGUMENT"},
		{"未知", "UNKNOWN", nil, 502, "UNKNOWN"},
		{"缺省", "", nil, 502, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := map[string]any{"status": tc.status, "code": tc.code, "message": "上游失败"}
			raw := []byte(`{"error":{}}`)
			e := geminiStreamError(obj, raw)
			wantType := tc.status
			if wantType == "" {
				wantType = "error"
			}
			if e.Status != tc.want || e.Code != tc.wantCode || e.Type != wantType || e.Message != "上游失败" || string(e.Raw) != string(raw) {
				t.Fatalf("错误映射不符：%+v", e)
			}
			p := &streamPreamble{format: "gemini"}
			commit, failure := p.classify(map[string]any{"error": obj, "candidates": []any{map[string]any{"finishReason": "STOP"}}}, raw)
			if commit || failure == nil || failure.Status != tc.want {
				t.Fatalf("错误事件未优先拦截：提交=%v，失败=%v", commit, failure)
			}
		})
	}
}

func geminiProxyTestOptions(upstream *httptest.Server, recorder *httptest.ResponseRecorder) *Options {
	return &Options{
		ClientReq:    httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil),
		ClientRes:    recorder,
		Provider:     &config.Provider{BaseURL: upstream.URL, Format: "gemini", APIKey: "test-key"},
		ClientFormat: "openai-chat", OriginalModel: "client-model", TargetModel: "models/gemini-test",
		UpstreamBody: []byte(`{"contents":[{"role":"user","parts":[{"text":"你好"}]}]}`),
		HTTPClient:   upstream.Client(), StartTime: time.Now(), TimeoutMs: 3000, StreamActivityTimeout: 3000,
	}
}

func TestForwardGeminiResponse(t *testing.T) {
	for _, format := range []string{"openai-chat", "anthropic", "openai-responses"} {
		for _, fallback := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/回退=%v", format, fallback), func(t *testing.T) {
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					model := "gemini-test"
					if fallback {
						model = "client-model"
					}
					if r.Method != http.MethodPost || r.URL.Path != "/v1beta/models/"+model+":generateContent" || r.URL.RawQuery != "" {
						t.Errorf("请求端点错误：%s %s", r.Method, r.URL)
					}
					if r.Header.Get("x-goog-api-key") != "test-key" || r.Header.Get("Authorization") != "" {
						t.Errorf("鉴权头错误：%v", r.Header)
					}
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"你好"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":1}}`)
				}))
				defer upstream.Close()
				recorder := httptest.NewRecorder()
				opts := geminiProxyTestOptions(upstream, recorder)
				opts.ClientFormat = format
				if fallback {
					opts.TargetModel = ""
				}
				if err := Forward(opts); err != nil {
					t.Fatalf("转发失败：%v", err)
				}
				var result map[string]any
				if json.Unmarshal(recorder.Body.Bytes(), &result) != nil || recorder.Code != 200 || result["model"] != "client-model" || !strings.Contains(recorder.Body.String(), "你好") {
					t.Fatalf("客户端响应错误：%d %s", recorder.Code, recorder.Body.String())
				}
			})
		}
	}
}

func TestForwardGeminiStream(t *testing.T) {
	for _, tc := range []struct{ format, terminal string }{
		{"openai-chat", "[DONE]"}, {"anthropic", "message_stop"}, {"openai-responses", "response.completed"},
	} {
		t.Run(tc.format, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1beta/models/gemini-test:streamGenerateContent" || r.URL.Query().Get("alt") != "sse" {
					t.Errorf("流式端点错误：%s", r.URL)
				}
				if r.Header.Get("Authorization") != "" || r.Header.Get("x-goog-api-key") != "test-key" {
					t.Error("流式鉴权头错误")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"candidates\":[]}\n\n")
				fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"你好\"}]}}]}\n\n")
				fmt.Fprint(w, "data: {\"candidates\":[{\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":2,\"candidatesTokenCount\":1}}\n\n")
			}))
			defer upstream.Close()
			recorder := httptest.NewRecorder()
			opts := geminiProxyTestOptions(upstream, recorder)
			opts.ClientFormat, opts.IsStreaming = tc.format, true
			if err := Forward(opts); err != nil {
				t.Fatalf("流式转发失败：%v", err)
			}
			if recorder.Code != 200 || !strings.Contains(recorder.Body.String(), "你好") || !strings.Contains(recorder.Body.String(), tc.terminal) {
				t.Fatalf("流式响应错误：%d %s", recorder.Code, recorder.Body.String())
			}
		})
	}
}

func TestForwardGeminiOpeningErrorRetry(t *testing.T) {
	for _, code := range []int{429, 503, 504, 500, 401, 403} {
		for _, retry := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/重试=%v", code, retry), func(t *testing.T) {
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "data: {\"candidates\":[]}\n\ndata: {\"error\":{\"code\":%d,\"message\":\"上游失败\"}}\n\n", code)
				}))
				defer upstream.Close()
				recorder := httptest.NewRecorder()
				opts := geminiProxyTestOptions(upstream, recorder)
				opts.IsStreaming = true
				started, called, realStatus := false, false, 0
				opts.OnResponseStarted = func() { started = true }
				opts.OnUpstreamStatus = func(status int) { realStatus = status }
				opts.ShouldRetry = func(status int, _ time.Duration, err error) bool {
					called = true
					var streamErr *UpstreamStreamError
					if status != code || !errors.As(err, &streamErr) || started {
						t.Errorf("等效状态码或提交时机错误：%d %v", status, err)
					}
					return retry
				}
				err := Forward(opts)
				if !called || realStatus != 200 {
					t.Fatalf("错误未走既有回调：调用=%v，真实状态=%d", called, realStatus)
				}
				if retry {
					if !errors.Is(err, ErrAttemptAbandoned) || started || recorder.Body.Len() != 0 {
						t.Fatalf("放弃尝试失败：%v %s", err, recorder.Body.String())
					}
				} else {
					var streamErr *UpstreamStreamError
					if !errors.As(err, &streamErr) || recorder.Code != code || !started {
						t.Fatalf("错误回传失败：%v %d", err, recorder.Code)
					}
				}
			})
		}
	}
}

func TestForwardGeminiPolicyBlockDoesNotRetry(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"promptFeedback\":{\"blockReason\":\"SAFETY\"},\"candidates\":[]}\n\n")
	}))
	defer upstream.Close()
	recorder := httptest.NewRecorder()
	opts := geminiProxyTestOptions(upstream, recorder)
	opts.IsStreaming = true
	called := false
	opts.ShouldRetry = func(_ int, _ time.Duration, _ error) bool {
		called = true
		return true
	}
	err := Forward(opts)
	if err == nil || called || recorder.Code != 200 || !strings.Contains(recorder.Body.String(), "SAFETY") {
		t.Fatalf("策略拦截未交由转换器处理：错误=%v，重试=%v，响应=%d %s", err, called, recorder.Code, recorder.Body.String())
	}
}

func TestGeminiDiagnosticObserverRedactsClientKey(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.Header.Set("x-goog-api-key", "google-test-secret")
	var captured []ErrorDiagnostic
	opts := &Options{Provider: &config.Provider{Format: "gemini"}, ClientReq: req, OnDiagnostic: func(d ErrorDiagnostic) { captured = append(captured, d) }}
	observer := &streamErrorObserver{opts: opts}
	observer.feed([]byte("data: {\"error\":{\"code\":429,\"status\":\"RESOURCE_EXHAUSTED\",\"message\":\"google-test-secret\"}}\n\n"))
	observer.finish()
	if len(captured) != 1 || captured[0].Type != "RESOURCE_EXHAUSTED" || captured[0].Code != "429" || captured[0].Message != "[REDACTED]" || strings.Contains(captured[0].Body, "google-test-secret") {
		t.Fatalf("Gemini 诊断或脱敏错误：%+v", captured)
	}
}

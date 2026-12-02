package converter

import (
	"strings"
	"testing"
)

func TestGeminiStreamsCompleteFinalFrame(t *testing.T) {
	for _, format := range []string{"openai-chat", "anthropic", "openai-responses"} {
		t.Run(format, func(t *testing.T) {
			resetThoughtSignatureCacheForTest()
			tr := NewStreamTransformer("gemini", format)
			out := tr.Transform(`data: {"modelVersion":"gemini","candidates":[{"content":{"parts":[{"thought":true,"text":"reason"},{"text":"hello"}]}}]}`)
			if StreamCompleted(tr) {
				t.Fatal("过早完成")
			}
			out = append(out, tr.Transform(`data: {"candidates":[{"content":{"parts":[{"functionCall":{"id":"saved","name":"run","args":{"x":1}},"thoughtSignature":"signature"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":3,"thoughtsTokenCount":2}}`)...)
			if err := StreamError(tr); err != nil {
				t.Fatal(err)
			}
			if !StreamCompleted(tr) {
				t.Fatal("未完成")
			}
			joined := strings.Join(out, "")
			if !strings.Contains(joined, "hello") || !strings.Contains(joined, "run") {
				t.Fatal(joined)
			}
			if sig, ok := LookupThoughtSignature("saved"); !ok || sig != "signature" {
				t.Fatal(sig, ok)
			}
			switch format {
			case "openai-chat":
				if !strings.Contains(joined, `"completion_tokens":5`) || !strings.HasSuffix(joined, "data: [DONE]\n\n") {
					t.Fatal(joined)
				}
			case "anthropic":
				if strings.Contains(joined, "reason") && !strings.Contains(joined, "stop_reason") {
					t.Fatal(joined)
				}
				if !strings.Contains(joined, `"output_tokens":5`) || !strings.Contains(joined, "event: message_stop") {
					t.Fatal(joined)
				}
			case "openai-responses":
				if !strings.Contains(joined, "response.reasoning_summary_text.delta") || !strings.Contains(joined, "response.function_call_arguments.done") || !strings.Contains(joined, "response.completed") {
					t.Fatal(joined)
				}
			}
			if len(tr.Transform(`data: {"candidates":[{"finishReason":"STOP"}]}`)) != 0 {
				t.Fatal("重复终态")
			}
			if len(StreamFailure(tr)) != 0 || len(AbortStream(tr, "timeout", "late")) != 0 {
				t.Fatal("成功后不得失败")
			}
		})
	}
}

func TestGeminiStreamErrorsAndEOF(t *testing.T) {
	for _, format := range []string{"openai-chat", "anthropic", "openai-responses"} {
		for _, frame := range []string{
			`data: {"error":{"code":429,"message":"slow","status":"RESOURCE_EXHAUSTED"}}`,
			`data: {"candidates":[],"promptFeedback":{"blockReason":"SAFETY"}}`,
			`data: {"candidates":[{"finishReason":"MALFORMED_FUNCTION_CALL"}]}`,
			`data: {broken`,
		} {
			tr := NewStreamTransformer("gemini", format)
			tr.Transform(frame)
			if StreamError(tr) == nil {
				t.Fatal("未设置错误", format, frame)
			}
			out := StreamFailure(tr)
			if len(out) == 0 || len(StreamFailure(tr)) != 0 || StreamCompleted(tr) {
				t.Fatal("失败终态必须唯一", format, out)
			}
		}
		tr := NewStreamTransformer("gemini", format)
		tr.Transform(`data: {"candidates":[{"content":{"parts":[{"text":"partial"}]}}]}`)
		finisher, ok := tr.(interface{ Finish() []string })
		if !ok {
			t.Fatal("缺少 Finish")
		}
		if len(finisher.Finish()) == 0 || StreamError(tr) == nil || StreamCompleted(tr) {
			t.Fatal("EOF 不得伪造成功")
		}
	}
}

func TestGeminiStreamFinishReasons(t *testing.T) {
	for _, tc := range []struct{ format, finish, want string }{{"openai-chat", "MAX_TOKENS", `"finish_reason":"length"`}, {"anthropic", "MAX_TOKENS", `"stop_reason":"max_tokens"`}, {"openai-responses", "MAX_TOKENS", `"reason":"max_output_tokens"`}, {"openai-chat", "SAFETY", `"finish_reason":"content_filter"`}, {"anthropic", "SAFETY", `"stop_reason":"refusal"`}, {"openai-responses", "SAFETY", `"reason":"content_filter"`}} {
		tr := NewStreamTransformer("gemini", tc.format)
		out := tr.Transform(`data: {"candidates":[{"content":{"parts":[{"text":"last"}]},"finishReason":"` + tc.finish + `"}],"usageMetadata":{"promptTokenCount":1,"totalTokenCount":4}}`)
		joined := strings.Join(out, "")
		if !strings.Contains(joined, tc.want) || !StreamCompleted(tr) {
			t.Fatal(tc, joined)
		}
		if strings.Index(joined, "last") > strings.LastIndex(joined, tc.want) {
			t.Fatal("终态先于内容", joined)
		}
	}
}

func TestParseGeminiUpstreamError(t *testing.T) {
	e := ParseUpstreamError(map[string]any{"error": map[string]any{"code": 429, "message": "slow", "status": "RESOURCE_EXHAUSTED"}}, "gemini")
	if e == nil || e.Code != "429" || e.Type != "RESOURCE_EXHAUSTED" || e.Message != "slow" {
		t.Fatal(e)
	}
}

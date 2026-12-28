package converter

import "testing"

func TestOverrideReasoningEffort(t *testing.T) {
	t.Run("Anthropic 覆盖预算并保留输出格式", func(t *testing.T) {
		thinking := map[string]any{"type": "enabled", "budget_tokens": 4096, "display": "summarized"}
		output := map[string]any{"effort": "medium", "format": "fixture"}
		body := map[string]any{"thinking": thinking, "output_config": output}
		OverrideReasoningEffort(body, "anthropic", "model", "xhigh")
		requireJSONEqual(t, map[string]any{"type": "adaptive", "display": "summarized"}, body["thinking"])
		requireJSONEqual(t, map[string]any{"effort": "max", "format": "fixture"}, body["output_config"])
		OverrideReasoningEffort(body, "anthropic", "model", "none")
		requireJSONEqual(t, map[string]any{"type": "disabled"}, body["thinking"])
		requireJSONEqual(t, map[string]any{"format": "fixture"}, body["output_config"])
		if thinking["type"] != "enabled" || thinking["budget_tokens"] != 4096 || output["effort"] != "medium" {
			t.Fatal("原始请求被改写")
		}
	})
	t.Run("Gemini 按模型映射档位且不与预算并存", func(t *testing.T) {
		thinking := map[string]any{"thinkingBudget": 8192, "includeThoughts": false}
		generation := map[string]any{"maxOutputTokens": 1024, "thinkingConfig": thinking}
		body := map[string]any{"generationConfig": generation}
		for _, tc := range []struct{ model, want string }{{"gemini-4-neon", "xhigh"}, {"other", "high"}} {
			OverrideReasoningEffort(body, "gemini", tc.model, "xhigh")
			got := body["generationConfig"].(map[string]any)
			requireJSONEqual(t, map[string]any{"thinkingLevel": tc.want, "includeThoughts": false}, got["thinkingConfig"])
		}
		OverrideReasoningEffort(body, "gemini", "model", "none")
		requireJSONEqual(t, map[string]any{"thinkingConfig": map[string]any{"thinkingBudget": 0}, "maxOutputTokens": 1024}, body["generationConfig"])
		requireJSONEqual(t, map[string]any{"thinkingBudget": 8192, "includeThoughts": false}, generation["thinkingConfig"])
	})
}

func TestClampReasoningEffortAcrossFormats(t *testing.T) {
	t.Run("openai chat 裁剪且只降不升", func(t *testing.T) {
		body := map[string]any{"model": "gpt-6", "reasoning_effort": "xhigh"}
		ClampReasoningEffort(body, "openai", "high")
		if got := body["reasoning_effort"]; got != "high" {
			t.Fatalf("reasoning_effort = %#v，期望 high", got)
		}

		lowBody := map[string]any{"model": "gpt-6", "reasoning_effort": "low"}
		ClampReasoningEffort(lowBody, "openai", "high")
		if got := lowBody["reasoning_effort"]; got != "low" {
			t.Fatalf("低于上限不应被抬高，实际 = %#v", got)
		}

		unknownBody := map[string]any{"model": "gpt-6", "reasoning_effort": "custom-tier"}
		ClampReasoningEffort(unknownBody, "openai", "high")
		if got := unknownBody["reasoning_effort"]; got != "custom-tier" {
			t.Fatalf("未知档位应保持原样，实际 = %#v", got)
		}
	})

	t.Run("openai-responses 裁剪且不污染原 nested map", func(t *testing.T) {
		origReasoning := map[string]any{"effort": "xhigh", "summary": "auto"}
		body := map[string]any{"model": "gpt-6", "reasoning": origReasoning}
		ClampReasoningEffort(body, "openai-responses", "high")
		gotReasoning := body["reasoning"].(map[string]any)
		if gotReasoning["effort"] != "high" || gotReasoning["summary"] != "auto" {
			t.Fatalf("裁剪后 reasoning 异常: %#v", gotReasoning)
		}
		if origReasoning["effort"] != "xhigh" {
			t.Fatalf("原始 reasoning map 被原地污染: %#v", origReasoning)
		}
	})

	t.Run("gemini 裁剪并忽略大小写且 minimal 落为 low", func(t *testing.T) {
		origThinking := map[string]any{"thinkingLevel": "XHIGH", "includeThoughts": true}
		origGen := map[string]any{"thinkingConfig": origThinking, "maxOutputTokens": 4096}
		body := map[string]any{"generationConfig": origGen}

		ClampReasoningEffort(body, "gemini", "minimal")
		gotGen := body["generationConfig"].(map[string]any)
		gotThinking := gotGen["thinkingConfig"].(map[string]any)
		if gotThinking["thinkingLevel"] != "low" || gotThinking["includeThoughts"] != true {
			t.Fatalf("Gemini 裁剪后 thinkingConfig 异常: %#v", gotThinking)
		}
		if origThinking["thinkingLevel"] != "XHIGH" {
			t.Fatalf("原始 thinkingConfig 被原地污染: %#v", origThinking)
		}
	})

	t.Run("anthropic 裁剪 max 与 minimal 落为 low", func(t *testing.T) {
		origOut := map[string]any{"effort": "max", "format": map[string]any{"type": "json_schema"}}
		body := map[string]any{"output_config": origOut}
		ClampReasoningEffort(body, "anthropic", "high")
		gotOut := body["output_config"].(map[string]any)
		if gotOut["effort"] != "high" {
			t.Fatalf("Anthropic effort = %#v，期望 high", gotOut["effort"])
		}
		if origOut["effort"] != "max" {
			t.Fatalf("原始 output_config 被原地污染: %#v", origOut)
		}

		body2 := map[string]any{"output_config": map[string]any{"effort": "medium"}}
		ClampReasoningEffort(body2, "anthropic", "minimal")
		if got := body2["output_config"].(map[string]any)["effort"]; got != "low" {
			t.Fatalf("Anthropic minimal 上限应落为 low，实际 = %#v", got)
		}
	})

	t.Run("空上限或非法上限为空操作", func(t *testing.T) {
		body := map[string]any{"reasoning_effort": "xhigh"}
		ClampReasoningEffort(body, "openai", "")
		ClampReasoningEffort(body, "openai", "invalid")
		if body["reasoning_effort"] != "xhigh" {
			t.Fatalf("无效上限不应改动请求体: %#v", body)
		}
	})
}

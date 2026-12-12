package converter

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestGeminiMaxTokens(t *testing.T) {
	body := map[string]any{}
	EnsureMaxTokens(body, "gemini")
	config := body["generationConfig"].(map[string]any)
	if config["maxOutputTokens"] != DefaultMaxTokens {
		t.Fatal(body)
	}
	OverrideMaxTokens(body, "gemini", 2000)
	EnsureMaxTokens(body, "gemini")
	LimitMaxTokens(body, "gemini", 1500)
	if config["maxOutputTokens"] != 1500 {
		t.Fatal(body)
	}
	LimitMaxTokens(body, "gemini", 3000)
	if config["maxOutputTokens"] != 1500 {
		t.Fatal("预算不应抬高输出上限")
	}
	if _, ok := body["max_tokens"]; ok {
		t.Fatal(body)
	}
}

func TestGeminiRequestToolsAndSignature(t *testing.T) {
	resetThoughtSignatureCacheForTest()
	RememberThoughtSignature("cached", "original")
	in := &Internal{MaxTokens: 4000, System: "system", Extra: map[string]any{"temperature": 0.5, "tool_choice": map[string]any{"type": "function", "function": map[string]any{"name": "run"}}, "reasoning_effort": "minimal", "response_format": map[string]any{"type": "json_object"}}, Tools: []any{map[string]any{"name": "run", "input_schema": map[string]any{"type": "object", "additionalProperties": false}}}, Messages: []any{
		map[string]any{"role": "developer", "content": "developer"},
		map[string]any{"role": "user", "content": "first"}, map[string]any{"role": "user", "content": "second"},
		map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "thinking", "thinking": "secret"}, map[string]any{"type": "tool_use", "id": "cached", "name": "run", "input": map[string]any{}}, map[string]any{"type": "tool_use", "id": "missing", "name": "run", "input": nil}}},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "cached", "is_error": true, "content": []any{map[string]any{"type": "text", "text": "failed"}, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "aGVsbG8="}}}}}},
	}}
	body, err := ToGeminiBodyChecked(in, "gemini-model")
	if err != nil {
		t.Fatal(err)
	}
	contents := body["contents"].([]any)
	if len(contents) != 4 {
		t.Fatal(contents)
	}
	parts := contents[1].(map[string]any)["parts"].([]any)
	if parts[0].(map[string]any)["thoughtSignature"] != "original" || parts[1].(map[string]any)["thoughtSignature"] != GeminiThoughtSignatureBypass {
		t.Fatal(parts)
	}
	userParts := contents[2].(map[string]any)["parts"].([]any)
	response := userParts[0].(map[string]any)["functionResponse"].(map[string]any)
	if response["name"] != "run" || response["response"].(map[string]any)["error"] != "failed" || len(userParts) != 1 {
		t.Fatal(userParts)
	}
	mediaParts := contents[3].(map[string]any)["parts"].([]any)
	if len(mediaParts) != 1 || mediaParts[0].(map[string]any)["inlineData"] == nil {
		t.Fatal(mediaParts)
	}
	config := body["generationConfig"].(map[string]any)
	if config["responseMimeType"] != nil || config["responseSchema"] != nil || config["thinkingConfig"].(map[string]any)["thinkingLevel"] != "low" {
		t.Fatal(config)
	}
	choice := body["toolConfig"].(map[string]any)["functionCallingConfig"].(map[string]any)
	if choice["mode"] != "ANY" {
		t.Fatal(choice)
	}
	if _, ok := body["model"]; ok {
		t.Fatal("Gemini 模型由 URL 承载")
	}
}

func TestGeminiCompatibility(t *testing.T) {
	for _, key := range []string{"previous_response_id", "store", "conversation", "background", "approval_request_id", "n", "logit_bias", "prediction", "modalities", "audio", "logprobs", "top_logprobs"} {
		t.Run(key, func(t *testing.T) {
			in := &Internal{Extra: map[string]any{key: true}}
			if err := ValidateTargetCompatibility(in, "gemini"); err == nil {
				t.Fatal("应拒绝", key)
			}
		})
	}
	for _, extra := range []map[string]any{{"store": false, "n": 1, "metadata": map[string]any{}, "parallel_tool_calls": false}, {"tool_choice": "none"}, {"reasoning": map[string]any{"effort": "high"}}, {"text": map[string]any{"format": map[string]any{"type": "json_schema", "name": "x", "schema": map[string]any{"type": "object"}}}}} {
		if err := ValidateTargetCompatibility(&Internal{Extra: extra}, "gemini"); err != nil {
			t.Fatal(err)
		}
	}
	for _, block := range []map[string]any{{"type": "image", "source": map[string]any{"type": "url", "url": "https://invalid.example/image"}}, {"type": "server_tool_use"}, {"type": "tool_use", "id": "x", "name": "run", "input": []any{}}, {"type": "tool_result", "tool_use_id": "unknown"}} {
		in := &Internal{Messages: []any{map[string]any{"role": "user", "content": []any{block}}}}
		if err := ValidateTargetCompatibility(in, "gemini"); err == nil {
			t.Fatal("应拒绝", block)
		}
	}
}

func TestGeminiFunctionResponseTurns(t *testing.T) {
	result := map[string]any{"type": "tool_result", "tool_use_id": "call", "content": "结果"}
	text := map[string]any{"type": "text", "text": "继续"}
	image := map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "aGVsbG8="}}
	for _, tc := range []struct {
		name     string
		messages []any
		want     [][]string
	}{
		{"纯工具结果", []any{map[string]any{"role": "user", "content": []any{result, result}}}, [][]string{{"functionResponse", "functionResponse"}}},
		{"纯文本媒体", []any{map[string]any{"role": "user", "content": []any{text, image}}}, [][]string{{"text", "inlineData"}}},
		{"混合消息", []any{map[string]any{"role": "user", "content": []any{text, result, image, result}}}, [][]string{{"functionResponse", "functionResponse"}, {"text", "inlineData"}}},
		{"相邻消息合并后拆分", []any{map[string]any{"role": "user", "content": []any{result}}, map[string]any{"role": "user", "content": []any{text, image}}}, [][]string{{"functionResponse"}, {"text", "inlineData"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			contents := geminiContents(tc.messages)
			if len(contents) != len(tc.want) {
				t.Fatalf("content 数量不符: %v", contents)
			}
			for i, want := range tc.want {
				content := contents[i].(map[string]any)
				parts := content["parts"].([]any)
				if content["role"] != "user" || len(parts) != len(want) {
					t.Fatal(content)
				}
				for j, key := range want {
					if parts[j].(map[string]any)[key] == nil {
						t.Fatal(parts)
					}
				}
			}
		})
	}
}

func TestGeminiToolsSuppressResponseFormat(t *testing.T) {
	for _, format := range []map[string]any{
		{"type": "json_object"},
		{"type": "json_schema", "schema": map[string]any{"type": "object"}},
	} {
		for _, key := range []string{"response_format", "text"} {
			for _, hasTools := range []bool{false, true} {
				extra := map[string]any{key: format}
				if key == "text" {
					extra[key] = map[string]any{"format": format}
				}
				in := &Internal{MaxTokens: 100, Extra: extra}
				if hasTools {
					in.Tools = []any{map[string]any{"name": "run", "input_schema": map[string]any{"type": "object"}}}
				}
				body, err := ToGeminiBodyChecked(in, "m")
				if err != nil {
					t.Fatal(err)
				}
				config := body["generationConfig"].(map[string]any)
				if hasTools {
					if config["responseMimeType"] != nil || config["responseSchema"] != nil {
						t.Fatal(config)
					}
				} else if config["responseMimeType"] != "application/json" || (format["type"] == "json_schema" && config["responseSchema"] == nil) {
					t.Fatal(config)
				}
			}
		}
	}
	for _, value := range []any{"错误", map[string]any{"format": "错误"}, map[string]any{"format": map[string]any{"type": "json_schema"}}} {
		if err := validateGeminiTargetExtras(map[string]any{"text": value}); err == nil {
			t.Fatalf("应拒绝不合法 text: %v", value)
		}
	}
}

func TestGeminiToolResultDocuments(t *testing.T) {
	for _, tc := range []struct {
		name      string
		source    any
		wantText  string
		wantMedia bool
		wantError string
	}{
		{"文本", map[string]any{"type": "text", "data": "文档正文"}, "前言\n文档正文", false, ""},
		{"空文本", map[string]any{"type": "text", "data": ""}, "前言\n", false, ""},
		{"PDF", map[string]any{"type": "base64", "media_type": "application/pdf", "data": "cGRm"}, "前言", true, ""},
		{"缺少对象", nil, "", false, "source 必须为对象"},
		{"非对象", "错误", "", false, "source 必须为对象"},
		{"文本缺少数据", map[string]any{"type": "text"}, "", false, "data 必须为字符串"},
		{"文本数据类型错误", map[string]any{"type": "text", "data": 1}, "", false, "data 必须为字符串"},
		{"PDF缺少类型", map[string]any{"type": "base64", "data": "cGRm"}, "", false, "media_type 或 data"},
		{"PDF缺少数据", map[string]any{"type": "base64", "media_type": "application/pdf", "data": ""}, "", false, "media_type 或 data"},
		{"URL", map[string]any{"type": "url", "url": "https://invalid.example/doc"}, "", false, "仅支持 text 或 base64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := &Internal{MaxTokens: 100, Messages: []any{
				map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "doc", "name": "read", "input": map[string]any{}}}},
				map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "doc", "content": []any{map[string]any{"type": "text", "text": "前言"}, map[string]any{"type": "document", "source": tc.source}}}}},
			}}
			before, _ := json.Marshal(in)
			body, err := ToGeminiBodyChecked(in, "m")
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("错误不符: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			contents := body["contents"].([]any)
			wantCount := 2
			if tc.wantMedia {
				wantCount++
			}
			if len(contents) != wantCount {
				t.Fatal(contents)
			}
			parts := contents[1].(map[string]any)["parts"].([]any)
			response := parts[0].(map[string]any)["functionResponse"].(map[string]any)["response"].(map[string]any)
			if len(parts) != 1 || response["result"] != tc.wantText {
				t.Fatal(parts)
			}
			if tc.wantMedia {
				media := contents[2].(map[string]any)["parts"].([]any)[0].(map[string]any)["inlineData"].(map[string]any)
				if media["mimeType"] != "application/pdf" || media["data"] != "cGRm" {
					t.Fatal(media)
				}
			}
			after, _ := json.Marshal(in)
			if string(before) != string(after) {
				t.Fatal("转换修改了原始请求")
			}
		})
	}
}

func TestGeminiHighReasoningEffort(t *testing.T) {
	for _, effort := range []string{"xhigh", "max"} {
		for _, extra := range []map[string]any{{"reasoning_effort": effort}, {"reasoning": map[string]any{"effort": effort}}} {
			body, err := ToGeminiBodyChecked(&Internal{MaxTokens: 100, Extra: extra}, "gemini-3.1-pro-preview")
			if err != nil {
				t.Fatal(err)
			}
			thinking := body["generationConfig"].(map[string]any)["thinkingConfig"].(map[string]any)
			if thinking["thinkingLevel"] != "high" || thinking["includeThoughts"] != true {
				t.Fatal(thinking)
			}
			for _, model := range []string{"gemini-4-neon", "gemini-4-hydrogen", "google/gemini-4-neon"} {
				body4, err := ToGeminiBodyChecked(&Internal{MaxTokens: 100, Extra: extra}, model)
				if err != nil {
					t.Fatal(err)
				}
				thinking4 := body4["generationConfig"].(map[string]any)["thinkingConfig"].(map[string]any)
				if thinking4["thinkingLevel"] != "xhigh" || thinking4["includeThoughts"] != true {
					t.Fatalf("model=%s thinking=%#v", model, thinking4)
				}
			}
		}
	}
}

func TestGeminiAnthropicOutputConfigEffort(t *testing.T) {
	cases := []struct {
		name      string
		model     string
		extra     map[string]any
		wantLevel any
		wantBudg  any
	}{
		{
			name:      "adaptive+low",
			model:     "gemini-4-neon",
			extra:     map[string]any{"thinking": map[string]any{"type": "adaptive"}, "output_config": map[string]any{"effort": "low"}},
			wantLevel: "low",
		},
		{
			name:      "adaptive+medium",
			model:     "gemini-4-neon",
			extra:     map[string]any{"thinking": map[string]any{"type": "adaptive"}, "output_config": map[string]any{"effort": "medium"}},
			wantLevel: "medium",
		},
		{
			name:      "adaptive+high",
			model:     "gemini-4-neon",
			extra:     map[string]any{"thinking": map[string]any{"type": "adaptive"}, "output_config": map[string]any{"effort": "high"}},
			wantLevel: "high",
		},
		{
			name:      "adaptive+xhigh_on_neon",
			model:     "gemini-4-neon",
			extra:     map[string]any{"thinking": map[string]any{"type": "adaptive", "display": "summarized"}, "output_config": map[string]any{"effort": "xhigh"}},
			wantLevel: "xhigh",
		},
		{
			name:      "adaptive+max_on_hydrogen",
			model:     "gemini-4-hydrogen",
			extra:     map[string]any{"thinking": map[string]any{"type": "adaptive"}, "output_config": map[string]any{"effort": "max"}},
			wantLevel: "xhigh",
		},
		{
			name:      "adaptive+xhigh_on_carbon_clamped_to_high",
			model:     "gemini-4-carbon",
			extra:     map[string]any{"thinking": map[string]any{"type": "adaptive"}, "output_config": map[string]any{"effort": "xhigh"}},
			wantLevel: "high",
		},
		{
			name:      "adaptive_without_effort",
			model:     "gemini-4-neon",
			extra:     map[string]any{"thinking": map[string]any{"type": "adaptive"}},
			wantLevel: nil,
		},
		{
			name:      "omit_thinking+output_config",
			model:     "gemini-4-neon",
			extra:     map[string]any{"output_config": map[string]any{"effort": "xhigh"}},
			wantLevel: "xhigh",
		},
		{
			name:      "enabled_budget_wins_over_effort",
			model:     "gemini-2.5-pro",
			extra:     map[string]any{"thinking": map[string]any{"type": "enabled", "budget_tokens": 8192}, "output_config": map[string]any{"effort": "high"}},
			wantLevel: nil,
			wantBudg:  8192,
		},
		{
			name:     "disabled_wins_over_effort",
			model:    "gemini-2.5-pro",
			extra:    map[string]any{"thinking": map[string]any{"type": "disabled"}, "output_config": map[string]any{"effort": "max"}},
			wantBudg: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, err := ToGeminiBodyChecked(&Internal{MaxTokens: 100, Extra: tc.extra}, tc.model)
			if err != nil {
				t.Fatal(err)
			}
			thinking := body["generationConfig"].(map[string]any)["thinkingConfig"].(map[string]any)
			if thinking["thinkingLevel"] != tc.wantLevel {
				t.Fatalf("thinkingLevel = %#v, want %#v (all=%#v)", thinking["thinkingLevel"], tc.wantLevel, thinking)
			}
			if tc.wantBudg != nil && thinking["thinkingBudget"] != tc.wantBudg {
				t.Fatalf("thinkingBudget = %#v, want %#v (all=%#v)", thinking["thinkingBudget"], tc.wantBudg, thinking)
			}
		})
	}
}

func TestGeminiMidConversationInstructionStaysInPlace(t *testing.T) {
	in := &Internal{MaxTokens: 100, Messages: []any{
		map[string]any{"role": "system", "content": "开头指令"},
		map[string]any{"role": "user", "content": "问题"},
		map[string]any{"role": "assistant", "content": "回答"},
		map[string]any{"role": "developer", "content": "中途指令"},
		map[string]any{"role": "user", "content": "追问"},
	}}
	body, err := ToGeminiBodyChecked(in, "m")
	if err != nil {
		t.Fatal(err)
	}
	system := body["systemInstruction"].(map[string]any)["parts"].([]any)
	if len(system) != 1 || system[0].(map[string]any)["text"] != "开头指令" {
		t.Fatal(system)
	}
	contents := body["contents"].([]any)
	if len(contents) != 3 {
		t.Fatal(contents)
	}
	last := contents[2].(map[string]any)
	if last["role"] != "user" || !reflect.DeepEqual(last["parts"], []any{map[string]any{"text": "中途指令"}, map[string]any{"text": "追问"}}) {
		t.Fatal(last)
	}
}

func TestSanitizeGeminiSchema(t *testing.T) {
	var raw map[string]any
	if err := json.Unmarshal([]byte(`{"type":"object","$defs":{"leaf":{"type":["string","null"],"default":"x"},"loop":{"$ref":"#/$defs/loop"}},"properties":{"a":{"$ref":"#/$defs/leaf"},"b":{"oneOf":[{"type":"integer","const":1},{"type":"null"}]},"c":{"$ref":"#/$defs/loop"},"d":{"anyOf":[{"type":"string"},{"type":"number"}]}},"required":["a","missing"],"additionalProperties":false,"title":"drop"}`), &raw); err != nil {
		t.Fatal(err)
	}
	before, _ := json.Marshal(raw)
	got := SanitizeGeminiSchema(raw)
	after, _ := json.Marshal(raw)
	if string(before) != string(after) {
		t.Fatal("清洗修改了原对象")
	}
	props := got["properties"].(map[string]any)
	a := props["a"].(map[string]any)
	if a["type"] != "string" || a["nullable"] != true {
		t.Fatal(a)
	}
	b := props["b"].(map[string]any)
	if b["type"] != "integer" || b["nullable"] != true {
		t.Fatal(b)
	}
	if !reflect.DeepEqual(got["required"], []any{"a"}) {
		t.Fatal(got)
	}
	if _, ok := got["additionalProperties"]; ok {
		t.Fatal(got)
	}
	if props["d"].(map[string]any)["nullable"] == true {
		t.Fatal("非可空联合不可误判")
	}
}

func TestThoughtSignatureCache(t *testing.T) {
	resetThoughtSignatureCacheForTest()
	now := time.Now()
	defaultThoughtSigCache.now = func() time.Time { return now }
	RememberThoughtSignature("first", "sig")
	for i := 0; i < thoughtSignatureMaxEntries-1; i++ {
		RememberThoughtSignature(fmt.Sprint(i), "sig")
	}
	LookupThoughtSignature("first")
	RememberThoughtSignature("new", "sig")
	if _, ok := LookupThoughtSignature("0"); ok {
		t.Fatal("未淘汰最久未使用项")
	}
	if _, ok := LookupThoughtSignature("first"); !ok {
		t.Fatal("命中未刷新 LRU")
	}
	now = now.Add(thoughtSignatureTTL)
	if _, ok := LookupThoughtSignature("first"); ok {
		t.Fatal("TTL 未生效")
	}
	resetThoughtSignatureCacheForTest()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				RememberThoughtSignature("same", "value")
				LookupThoughtSignature("same")
			}
		}()
	}
	wg.Wait()
}

func TestGeminiResponseFinishPriority(t *testing.T) {
	for _, finish := range []string{"MAX_TOKENS", "SAFETY", "RECITATION", "PROHIBITED_CONTENT", "SPII", "BLOCKLIST", "STOP", ""} {
		for _, hasTools := range []bool{false, true} {
			parts := []any{map[string]any{"text": "正文"}}
			if hasTools {
				parts = append(parts, map[string]any{"functionCall": map[string]any{"id": "priority", "name": "run", "args": map[string]any{}}})
			}
			wantChat, wantAnthropic, wantStatus, wantReason := "stop", "end_turn", "completed", ""
			if finish == "MAX_TOKENS" {
				wantChat, wantAnthropic, wantStatus, wantReason = "length", "max_tokens", "incomplete", "max_output_tokens"
			} else if finish != "STOP" && finish != "" {
				wantChat, wantAnthropic, wantStatus, wantReason = "content_filter", "refusal", "incomplete", "content_filter"
			} else if hasTools {
				wantChat, wantAnthropic = "tool_calls", "tool_use"
			}
			for _, format := range []string{"openai-chat", "anthropic", "openai-responses"} {
				data := map[string]any{"candidates": []any{map[string]any{"finishReason": finish, "content": map[string]any{"parts": parts}}}}
				got, err := ConvertGeminiResponseChecked(data, format, "m")
				if err != nil {
					t.Fatal(err)
				}
				switch format {
				case "openai-chat":
					if got["choices"].([]any)[0].(map[string]any)["finish_reason"] != wantChat {
						t.Fatal(finish, hasTools, got)
					}
				case "anthropic":
					if got["stop_reason"] != wantAnthropic {
						t.Fatal(finish, hasTools, got)
					}
				case "openai-responses":
					if got["status"] != wantStatus {
						t.Fatal(finish, hasTools, got)
					}
					if wantReason != "" && got["incomplete_details"].(map[string]any)["reason"] != wantReason {
						t.Fatal(got)
					}
					if wantReason == "" && got["incomplete_details"] != nil {
						t.Fatal(got)
					}
				}
			}
		}
	}
}

func TestGeminiAnthropicUsage(t *testing.T) {
	for _, tc := range []struct{ input, cached, fresh int }{{10, 4, 6}, {10, 0, 10}, {0, 0, 0}, {10, 10, 0}, {10, 12, 0}} {
		data := map[string]any{"candidates": []any{map[string]any{"finishReason": "STOP", "content": map[string]any{"parts": []any{map[string]any{"text": "正文"}}}}}, "usageMetadata": map[string]any{"promptTokenCount": tc.input, "candidatesTokenCount": 3, "thoughtsTokenCount": 2, "cachedContentTokenCount": tc.cached}}
		got, err := ConvertGeminiResponseChecked(data, "anthropic", "m")
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"input_tokens": tc.fresh, "output_tokens": 5, "cache_read_input_tokens": tc.cached, "cache_creation_input_tokens": 0}
		if !reflect.DeepEqual(got["usage"], want) {
			t.Fatalf("usage 不符: %v，预期 %v", got["usage"], want)
		}
	}
}

func TestGeminiResponse(t *testing.T) {
	for _, format := range []string{"anthropic", "openai-chat", "openai-responses"} {
		t.Run(format, func(t *testing.T) {
			resetThoughtSignatureCacheForTest()
			data := map[string]any{"candidates": []any{map[string]any{"finishReason": "STOP", "content": map[string]any{"parts": []any{map[string]any{"thought": true, "text": "reason"}, map[string]any{"text": "answer"}, map[string]any{"functionCall": map[string]any{"id": "call_saved", "name": "run", "args": map[string]any{"a": 1}}, "thoughtSignature": "sig"}}}}}, "usageMetadata": map[string]any{"promptTokenCount": 10, "candidatesTokenCount": 3, "thoughtsTokenCount": 2, "cachedContentTokenCount": 4}}
			result, err := ConvertGeminiResponseChecked(data, format, "original")
			if err != nil {
				t.Fatal(err)
			}
			if sig, ok := LookupThoughtSignature("call_saved"); !ok || sig != "sig" {
				t.Fatal(sig, ok)
			}
			usage := result["usage"].(map[string]any)
			if format == "openai-chat" {
				if usage["completion_tokens"] != 5 {
					t.Fatal(usage)
				}
			} else if usage["output_tokens"] != 5 {
				t.Fatal(usage)
			}
			if format == "anthropic" {
				if result["stop_reason"] != "tool_use" {
					t.Fatal(result)
				}
			}
		})
	}
	for _, finish := range []string{"MAX_TOKENS", "SAFETY", "STOP"} {
		data := map[string]any{"candidates": []any{map[string]any{"finishReason": finish, "content": map[string]any{"parts": []any{map[string]any{"text": "x"}}}}}, "usageMetadata": map[string]any{"promptTokenCount": 10, "totalTokenCount": 17}}
		result, err := ConvertGeminiResponseChecked(data, "openai-responses", "m")
		if err != nil {
			t.Fatal(err)
		}
		if result["usage"].(map[string]any)["output_tokens"] != 7 {
			t.Fatal(result)
		}
		if finish != "STOP" && result["status"] != "incomplete" {
			t.Fatal(result)
		}
	}
	for _, data := range []map[string]any{{"error": map[string]any{"code": 429, "message": "slow", "status": "RESOURCE_EXHAUSTED"}}, {"promptFeedback": map[string]any{"blockReason": "SAFETY"}}, {"candidates": []any{map[string]any{"finishReason": "MALFORMED_FUNCTION_CALL"}}}, {}} {
		if _, err := ConvertGeminiResponseChecked(data, "openai-chat", "m"); err == nil {
			t.Fatal("应拒绝", data)
		}
	}
}

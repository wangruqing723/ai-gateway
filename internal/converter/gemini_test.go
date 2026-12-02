package converter

import (
	"encoding/json"
	"fmt"
	"reflect"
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
	if len(contents) != 3 {
		t.Fatal(contents)
	}
	parts := contents[1].(map[string]any)["parts"].([]any)
	if parts[0].(map[string]any)["thoughtSignature"] != "original" || parts[1].(map[string]any)["thoughtSignature"] != GeminiThoughtSignatureBypass {
		t.Fatal(parts)
	}
	userParts := contents[2].(map[string]any)["parts"].([]any)
	response := userParts[0].(map[string]any)["functionResponse"].(map[string]any)
	if response["name"] != "run" || response["response"].(map[string]any)["error"] != "failed" || len(userParts) != 2 {
		t.Fatal(userParts)
	}
	config := body["generationConfig"].(map[string]any)
	if config["responseMimeType"] != "application/json" || config["thinkingConfig"].(map[string]any)["thinkingLevel"] != "LOW" {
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

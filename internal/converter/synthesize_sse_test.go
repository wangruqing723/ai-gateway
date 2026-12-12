package converter

import (
	"encoding/json"
	"strings"
	"testing"
)

func parseSSEEvents(t *testing.T, chunks []string) ([]string, []map[string]any, bool) {
	t.Helper()
	var events []string
	var payloads []map[string]any
	sawDone := false
	for _, chunk := range chunks {
		var eventName string
		for _, line := range strings.Split(chunk, "\n") {
			if strings.HasPrefix(line, "event: ") {
				eventName = strings.TrimPrefix(line, "event: ")
			} else if strings.HasPrefix(line, "data: ") {
				raw := strings.TrimPrefix(line, "data: ")
				if raw == "[DONE]" {
					sawDone = true
					continue
				}
				var obj map[string]any
				if err := json.Unmarshal([]byte(raw), &obj); err != nil {
					t.Fatalf("SSE data 不是合法 JSON: %v\nraw=%s", err, raw)
				}
				events = append(events, eventName)
				payloads = append(payloads, obj)
			}
		}
	}
	return events, payloads, sawDone
}

func TestSynthesizeSSEAnthropic(t *testing.T) {
	resp := map[string]any{
		"id":    "msg_123",
		"type":  "message",
		"role":  "assistant",
		"model": "claude-opus-5-5",
		"content": []any{
			map[string]any{"type": "thinking", "thinking": "先想一下", "signature": "sig_abc"},
			map[string]any{"type": "redacted_thinking", "data": "enc_xyz"},
			map[string]any{"type": "text", "text": "你好"},
			map[string]any{"type": "tool_use", "id": "toolu_1", "name": "read_file", "input": map[string]any{"path": "a.go"}},
		},
		"stop_reason":   "tool_use",
		"stop_sequence": nil,
		"usage": map[string]any{
			"input_tokens":            100,
			"output_tokens":           25,
			"cache_read_input_tokens": 50,
		},
	}

	chunks := SynthesizeSSE(resp, "anthropic")
	events, payloads, _ := parseSSEEvents(t, chunks)

	wantOrder := []string{
		"message_start",
		"content_block_start", "content_block_delta", "content_block_delta", "content_block_stop",
		"content_block_start", "content_block_stop",
		"content_block_start", "content_block_delta", "content_block_stop",
		"content_block_start", "content_block_delta", "content_block_stop",
		"message_delta",
		"message_stop",
	}
	if len(events) != len(wantOrder) {
		t.Fatalf("事件数量 = %d (%v)，期望 %d (%v)", len(events), events, len(wantOrder), wantOrder)
	}
	for i, want := range wantOrder {
		if events[i] != want {
			t.Fatalf("event[%d] = %q，期望 %q", i, events[i], want)
		}
	}

	// message_start 的 output_tokens 应归零，保留 input/cache
	startMsg := payloads[0]["message"].(map[string]any)
	startUsage := startMsg["usage"].(map[string]any)
	if startUsage["input_tokens"] != float64(100) || startUsage["output_tokens"] != float64(0) || startUsage["cache_read_input_tokens"] != float64(50) {
		t.Fatalf("message_start usage 异常: %#v", startUsage)
	}
	// tool_use 的 input_json_delta 应为合法 JSON
	toolDelta := payloads[11]["delta"].(map[string]any)
	if toolDelta["type"] != "input_json_delta" || toolDelta["partial_json"] != `{"path":"a.go"}` {
		t.Fatalf("tool_use delta 异常: %#v", toolDelta)
	}
	// message_delta 保留最终 stop_reason 与 usage
	msgDelta := payloads[13]
	if msgDelta["delta"].(map[string]any)["stop_reason"] != "tool_use" {
		t.Fatalf("stop_reason 异常: %#v", msgDelta)
	}
	if msgDelta["usage"].(map[string]any)["output_tokens"] != float64(25) {
		t.Fatalf("message_delta usage 异常: %#v", msgDelta["usage"])
	}
}

func TestSynthesizeSSEOpenAIChat(t *testing.T) {
	resp := map[string]any{
		"id":      "chatcmpl-1",
		"object":  "chat.completion",
		"created": 1700000000,
		"model":   "gpt-6-astra",
		"choices": []any{
			map[string]any{
				"index": 0,
				"message": map[string]any{
					"role":              "assistant",
					"reasoning_content": "推理中",
					"content":           "完成",
					"tool_calls": []any{
						map[string]any{
							"id":   "call_1",
							"type": "function",
							"function": map[string]any{
								"name":      "lookup",
								"arguments": `{"q":"hi"}`,
							},
						},
					},
				},
				"finish_reason": "tool_calls",
			},
		},
		"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
	}

	chunks := SynthesizeSSE(resp, "openai-chat")
	_, payloads, sawDone := parseSSEEvents(t, chunks)
	if !sawDone {
		t.Fatal("缺少 [DONE] 终态")
	}
	if len(payloads) != 6 {
		t.Fatalf("chunk 数量 = %d，期望 6", len(payloads))
	}
	if payloads[0]["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)["role"] != "assistant" {
		t.Fatalf("首帧缺少 role=assistant: %#v", payloads[0])
	}
	if payloads[1]["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)["reasoning_content"] != "推理中" {
		t.Fatalf("缺少 reasoning_content: %#v", payloads[1])
	}
	if payloads[2]["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)["content"] != "完成" {
		t.Fatalf("缺少 content: %#v", payloads[2])
	}
	tc := payloads[3]["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	if tc["id"] != "call_1" || tc["function"].(map[string]any)["arguments"] != `{"q":"hi"}` {
		t.Fatalf("tool_calls delta 异常: %#v", tc)
	}
	if payloads[4]["choices"].([]any)[0].(map[string]any)["finish_reason"] != "tool_calls" {
		t.Fatalf("finish_reason 异常: %#v", payloads[4])
	}
	if payloads[5]["usage"].(map[string]any)["total_tokens"] != float64(15) {
		t.Fatalf("usage chunk 异常: %#v", payloads[5])
	}
}

func TestSynthesizeSSEOpenAIResponses(t *testing.T) {
	resp := map[string]any{
		"id":     "resp_1",
		"object": "response",
		"model":  "gpt-6-astra",
		"status": "incomplete",
		"output": []any{
			map[string]any{
				"id":   "rs_1",
				"type": "reasoning",
				"summary": []any{
					map[string]any{"type": "summary_text", "text": "思路"},
				},
			},
			map[string]any{
				"id":     "msg_1",
				"type":   "message",
				"role":   "assistant",
				"status": "completed",
				"content": []any{
					map[string]any{"type": "output_text", "text": "答案"},
				},
			},
			map[string]any{
				"id":        "fc_1",
				"type":      "function_call",
				"call_id":   "call_1",
				"name":      "exec",
				"arguments": `{"cmd":"ls"}`,
				"status":    "completed",
			},
		},
		"usage": map[string]any{"input_tokens": 12, "output_tokens": 8, "total_tokens": 20},
	}

	chunks := SynthesizeSSE(resp, "openai-responses")
	events, payloads, _ := parseSSEEvents(t, chunks)

	if len(events) == 0 || events[0] != "response.created" || events[1] != "response.in_progress" {
		t.Fatalf("开场事件异常: %v", events)
	}
	if events[len(events)-1] != "response.incomplete" {
		t.Fatalf("终态事件 = %q，期望 response.incomplete", events[len(events)-1])
	}
	for i, p := range payloads {
		if p["sequence_number"] != float64(i) {
			t.Fatalf("sequence_number[%d] = %v，期望递增序号", i, p["sequence_number"])
		}
	}
	rawAll := strings.Join(chunks, "")
	for _, want := range []string{
		"response.reasoning_summary_text.delta",
		"response.output_text.delta",
		"response.function_call_arguments.delta",
		`"答案"`,
		`"思路"`,
	} {
		if !strings.Contains(rawAll, want) {
			t.Fatalf("合成的 Responses SSE 缺少 %s", want)
		}
	}
}

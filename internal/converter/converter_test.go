package converter

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func requireJSONEqual(t *testing.T, want, got any) {
	t.Helper()
	wantJSON, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("marshal want: %v", err)
	}
	gotJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal got: %v", err)
	}
	if string(wantJSON) != string(gotJSON) {
		t.Fatalf("JSON mismatch\nwant: %s\n got: %s", wantJSON, gotJSON)
	}
}

func TestResponsesStrictFunctionPreservedWhenConvertingToChat(t *testing.T) {
	internal := FromOpenAIResponses(map[string]any{
		"model": "client-model",
		"input": []any{map[string]any{"role": "user", "content": "hello"}},
		"tools": []any{map[string]any{
			"type": "function", "name": "lookup", "strict": true,
			"parameters": map[string]any{"type": "object"},
		}},
	})
	body, err := ToOpenAIChatBodyChecked(internal, "upstream")
	if err != nil {
		t.Fatal(err)
	}
	tools, _ := body["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %#v", body["tools"])
	}
	tool, _ := tools[0].(map[string]any)
	function, _ := tool["function"].(map[string]any)
	if function["strict"] != true {
		t.Fatalf("strict flag was dropped: %#v", body)
	}
}

func TestAnthropicRequestToResponsesMapsMessagesToolsAndImages(t *testing.T) {
	in := FromAnthropic(map[string]any{
		"model":  "claude-client",
		"system": "Be concise.",
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "Look at this."},
				map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "YWJj"}},
			}},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "tool_use", "id": "call_weather", "name": "weather", "input": map[string]any{"city": "Paris"}},
			}},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "call_weather", "content": "sunny"},
			}},
		},
		"tools": []any{map[string]any{"name": "weather", "input_schema": map[string]any{"type": "object"}}},
	})
	body, err := ToOpenAIResponsesBodyChecked(in, "gpt-upstream")
	if err != nil {
		t.Fatal(err)
	}
	if body["instructions"] != "Be concise." {
		t.Fatalf("instructions = %#v", body["instructions"])
	}
	input, _ := body["input"].([]any)
	if len(input) != 3 {
		t.Fatalf("input = %#v", body["input"])
	}
	message, _ := input[0].(map[string]any)
	content, _ := message["content"].([]any)
	image, _ := content[1].(map[string]any)
	if image["image_url"] != "data:image/png;base64,YWJj" {
		t.Fatalf("image = %#v", image)
	}
	call, _ := input[1].(map[string]any)
	if call["type"] != "function_call" || call["call_id"] != "call_weather" || call["arguments"] != `{"city":"Paris"}` {
		t.Fatalf("function call = %#v", call)
	}
	result, _ := input[2].(map[string]any)
	if result["type"] != "function_call_output" || result["output"] != "sunny" {
		t.Fatalf("function output = %#v", result)
	}
	tools, _ := body["tools"].([]any)
	tool, _ := tools[0].(map[string]any)
	if tool["type"] != "function" || tool["parameters"] == nil {
		t.Fatalf("responses tool = %#v", tool)
	}
}

func TestAnthropicToolAdditionProjectsToOpenAITargets(t *testing.T) {
	tool := func(name string) map[string]any {
		return map[string]any{"name": name, "input_schema": map[string]any{"type": "object"}}
	}
	reference := func(name string) map[string]any {
		return map[string]any{"type": "tool_addition", "tool": map[string]any{"type": "tool_reference", "name": name}}
	}
	in := FromAnthropic(map[string]any{
		"messages": []any{map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "text", "text": "before"},
			reference("tool_one"),
			reference("tool_two"),
			map[string]any{"type": "text", "text": "after"},
		}}},
		"tools": []any{tool("tool_one"), tool("tool_two")},
	})

	tests := []struct {
		name  string
		build func(*Internal) (map[string]any, error)
	}{
		{name: "openai chat", build: func(in *Internal) (map[string]any, error) { return ToOpenAIChatBodyChecked(in, "upstream") }},
		{name: "openai responses", build: func(in *Internal) (map[string]any, error) { return ToOpenAIResponsesBodyChecked(in, "upstream") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, err := tt.build(in)
			if err != nil {
				t.Fatalf("tool_addition 转换失败：%v", err)
			}
			encoded, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), "tool_addition") || strings.Contains(string(encoded), "tool_reference") {
				t.Fatalf("工具可用性元数据泄漏到请求体：%s", encoded)
			}
			if !strings.Contains(string(encoded), "before") || !strings.Contains(string(encoded), "after") {
				t.Fatalf("普通消息内容丢失：%s", encoded)
			}
			tools, ok := body["tools"].([]any)
			if !ok || len(tools) != 2 {
				t.Fatalf("请求级工具定义 = %#v，期望保留两个 schema", body["tools"])
			}
		})
	}
}

func TestAnthropicToolAdditionRequiresDeclaredToolReference(t *testing.T) {
	in := FromAnthropic(map[string]any{
		"messages": []any{map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "tool_addition", "tool": map[string]any{"type": "tool_reference", "name": "missing_tool"}},
		}}},
		"tools": []any{map[string]any{"name": "declared_tool", "input_schema": map[string]any{"type": "object"}}},
	})

	for _, tt := range []struct {
		name  string
		build func(*Internal) (map[string]any, error)
	}{
		{name: "openai chat", build: func(in *Internal) (map[string]any, error) { return ToOpenAIChatBodyChecked(in, "upstream") }},
		{name: "openai responses", build: func(in *Internal) (map[string]any, error) { return ToOpenAIResponsesBodyChecked(in, "upstream") }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := tt.build(in); err == nil || !strings.Contains(err.Error(), "missing_tool") {
				t.Fatalf("错误 = %v，期望明确指出未声明的工具引用", err)
			}
		})
	}
}

func TestAnthropicToolAdditionRejectsUnknownReferenceShape(t *testing.T) {
	for _, block := range []map[string]any{
		{"type": "tool_addition"},
		{"type": "tool_addition", "tool": map[string]any{"type": "tool_input", "name": "tool_one"}},
		{"type": "tool_addition", "tool": map[string]any{"type": "tool_reference"}},
	} {
		in := FromAnthropic(map[string]any{
			"messages": []any{map[string]any{"role": "assistant", "content": []any{block}}},
			"tools":    []any{map[string]any{"name": "tool_one", "input_schema": map[string]any{"type": "object"}}},
		})
		for _, tt := range []struct {
			name  string
			build func(*Internal) (map[string]any, error)
		}{
			{name: "openai chat", build: func(in *Internal) (map[string]any, error) { return ToOpenAIChatBodyChecked(in, "upstream") }},
			{name: "openai responses", build: func(in *Internal) (map[string]any, error) { return ToOpenAIResponsesBodyChecked(in, "upstream") }},
		} {
			t.Run(tt.name, func(t *testing.T) {
				if _, err := tt.build(in); err == nil || !strings.Contains(err.Error(), "tool_addition") {
					t.Fatalf("错误 = %v，期望明确指出未知的 tool_addition 结构", err)
				}
			})
		}
	}
}

func TestResponsesRequestMapsChatResponseFormatAndReasoningEffort(t *testing.T) {
	in := FromOpenAIChat(map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "json please"}},
		"response_format": map[string]any{"type": "json_schema", "json_schema": map[string]any{
			"name": "answer", "schema": map[string]any{"type": "object"}, "strict": true,
		}},
		"reasoning_effort": "high",
	})
	body, err := ToOpenAIResponsesBodyChecked(in, "gpt-upstream")
	if err != nil {
		t.Fatal(err)
	}
	text, _ := body["text"].(map[string]any)
	format, _ := text["format"].(map[string]any)
	if format["type"] != "json_schema" || format["name"] != "answer" {
		t.Fatalf("responses text format = %#v", text)
	}
	reasoning, _ := body["reasoning"].(map[string]any)
	if reasoning["effort"] != "high" {
		t.Fatalf("responses reasoning = %#v", reasoning)
	}
}

func TestCheckedBodiesApplyExtraFieldPolicy(t *testing.T) {
	t.Run("Anthropic 到 Chat 映射 stop_sequences", func(t *testing.T) {
		in := FromAnthropic(map[string]any{
			"messages":       []any{map[string]any{"role": "user", "content": "你好"}},
			"stop_sequences": []any{"结束"},
			"top_k":          3,
			"metadata":       map[string]any{"user_id": "u_1"},
		})
		body, err := ToOpenAIChatBodyChecked(in, "gpt-upstream")
		if err != nil {
			t.Fatalf("转换失败：%v", err)
		}
		requireJSONEqual(t, []any{"结束"}, body["stop"])
	})

	t.Run("Responses 默认字段和可丢弃字段到 Chat", func(t *testing.T) {
		in := FromOpenAIResponses(map[string]any{
			"input":     []any{map[string]any{"role": "user", "content": "你好"}},
			"store":     false,
			"include":   []any{"reasoning.encrypted_content"},
			"reasoning": map[string]any{"summary": "auto"},
		})
		if _, err := ToOpenAIChatBodyChecked(in, "gpt-upstream"); err != nil {
			t.Fatalf("转换失败：%v", err)
		}
	})

	t.Run("Anthropic 到 Responses 丢弃 stop_sequences", func(t *testing.T) {
		in := FromAnthropic(map[string]any{
			"messages":       []any{map[string]any{"role": "user", "content": "你好"}},
			"stop_sequences": []any{"结束"},
			"temperature":    0.7,
		})
		body, err := ToOpenAIResponsesBodyChecked(in, "glm-upstream")
		if err != nil {
			t.Fatalf("带 stop_sequences 转 Responses 不应报错（应静默丢弃）: %v", err)
		}
		if _, exists := body["stop_sequences"]; exists {
			t.Errorf("Responses 体不应包含 stop_sequences（应丢弃）")
		}
		if _, exists := body["stop"]; exists {
			t.Errorf("Responses API 无 stop 字段，不应映射")
		}
		// temperature 仍正常透传，确认丢弃只针对 stop_sequences
		if body["temperature"] != 0.7 {
			t.Errorf("temperature 应透传，得到 %v", body["temperature"])
		}
	})

	t.Run("Chat 到 Anthropic 映射工具选择和并行开关", func(t *testing.T) {
		in := FromOpenAIChat(map[string]any{
			"messages": []any{map[string]any{"role": "user", "content": "你好"}},
			// 必须带 tools：tool_choice 只在有工具时才转发，否则 Anthropic 对
			// 「有 tool_choice 无 tools」返回不可重试的 400。
			"tools": []any{map[string]any{
				"type": "function",
				"function": map[string]any{
					"name": "lookup", "parameters": map[string]any{"type": "object"},
				},
			}},
			"tool_choice": map[string]any{
				"type":     "function",
				"function": map[string]any{"name": "lookup"},
			},
			"parallel_tool_calls": false,
		})
		body, err := ToAnthropicBodyChecked(in, "claude-upstream")
		if err != nil {
			t.Fatalf("转换失败：%v", err)
		}
		requireJSONEqual(t, map[string]any{
			"type":                      "tool",
			"name":                      "lookup",
			"disable_parallel_tool_use": true,
		}, body["tool_choice"])
	})

	for _, tt := range []struct {
		name  string
		key   string
		value any
	}{
		{name: "previous_response_id", key: "previous_response_id", value: "resp_123"},
		{name: "conversation", key: "conversation", value: "conv_123"},
		{name: "background", key: "background", value: true},
		{name: "store true", key: "store", value: true},
		{name: "n 大于一", key: "n", value: 2},
	} {
		t.Run("拒绝 "+tt.name, func(t *testing.T) {
			in := FromOpenAIResponses(map[string]any{
				"input": []any{map[string]any{"role": "user", "content": "你好"}},
				tt.key:  tt.value,
			})
			if _, err := ToOpenAIChatBodyChecked(in, "gpt-upstream"); err == nil {
				t.Fatalf("字段 %q 应被拒绝", tt.key)
			}
		})
	}
}

func TestToolChoiceToResponses(t *testing.T) {
	// 每个用例都要带 tools：tool_choice 只在确实有工具时才转发，否则上游会因
	// 「有 tool_choice 无 tools」返回不可重试的 400。见 ToOpenAIResponsesBody。
	lookupTool := []any{map[string]any{
		"name": "lookup", "input_schema": map[string]any{"type": "object"},
	}}
	chatTool := []any{map[string]any{
		"type": "function",
		"function": map[string]any{
			"name": "lookup", "parameters": map[string]any{"type": "object"},
		},
	}}
	tests := []struct {
		name string
		in   *Internal
		want any
	}{
		{
			name: "Anthropic 指定工具",
			in: FromAnthropic(map[string]any{
				"messages":    []any{map[string]any{"role": "user", "content": "你好"}},
				"tools":       lookupTool,
				"tool_choice": map[string]any{"type": "tool", "name": "lookup"},
			}),
			want: map[string]any{"type": "function", "name": "lookup"},
		},
		{
			name: "Chat 指定函数",
			in: FromOpenAIChat(map[string]any{
				"messages": []any{map[string]any{"role": "user", "content": "你好"}},
				"tools":    chatTool,
				"tool_choice": map[string]any{
					"type":     "function",
					"function": map[string]any{"name": "lookup"},
				},
			}),
			want: map[string]any{"type": "function", "name": "lookup"},
		},
		{
			name: "auto 保持字符串",
			in: FromOpenAIChat(map[string]any{
				"messages":    []any{map[string]any{"role": "user", "content": "你好"}},
				"tools":       chatTool,
				"tool_choice": "auto",
			}),
			want: "auto",
		},
		{
			name: "无 tools 时不转发 tool_choice",
			in: FromOpenAIChat(map[string]any{
				"messages":    []any{map[string]any{"role": "user", "content": "你好"}},
				"tool_choice": "auto",
			}),
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, err := ToOpenAIResponsesBodyChecked(tt.in, "gpt-upstream")
			if err != nil {
				t.Fatalf("转换失败：%v", err)
			}
			requireJSONEqual(t, tt.want, body["tool_choice"])
		})
	}
}

func TestAnthropicRequestToOpenAIChatMapsToolsCallsResultsAndSystem(t *testing.T) {
	schema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"city": map[string]any{"type": "string"}},
	}
	in := FromAnthropic(map[string]any{
		"model": "claude-test",
		"system": []any{
			map[string]any{"type": "text", "text": "policy one"},
			map[string]any{"type": "text", "text": "policy two"},
		},
		"messages": []any{
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "text", "text": "Checking."},
				map[string]any{"type": "tool_use", "id": "call_weather", "name": "weather", "input": map[string]any{"city": "Paris"}},
			}},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "call_weather", "content": "sunny"},
			}},
		},
		"tools": []any{
			map[string]any{"name": "weather", "description": "Get weather", "input_schema": schema},
		},
		"max_tokens": 100,
	})

	if in.System != "policy one\npolicy two" {
		t.Fatalf("system = %#v, want joined text", in.System)
	}

	got := ToOpenAIChatBody(in, "gpt-test")
	requireJSONEqual(t, []any{
		map[string]any{"role": "system", "content": "policy one\npolicy two"},
		map[string]any{
			"role":    "assistant",
			"content": "Checking.",
			"tool_calls": []any{map[string]any{
				"id": "call_weather", "type": "function",
				"function": map[string]any{"name": "weather", "arguments": `{"city":"Paris"}`},
			}},
		},
		map[string]any{"role": "tool", "tool_call_id": "call_weather", "content": "sunny"},
	}, got["messages"])
	requireJSONEqual(t, []any{
		map[string]any{
			"type": "function",
			"function": map[string]any{
				"name": "weather", "description": "Get weather", "parameters": schema,
			},
		},
	}, got["tools"])
}

func TestOpenAIChatRequestToAnthropicNormalizesToolsCallsResultsAndSystem(t *testing.T) {
	schema := map[string]any{"type": "object", "required": []any{"city"}}
	in := FromOpenAIChat(map[string]any{
		"model": "gpt-test",
		"messages": []any{
			map[string]any{"role": "system", "content": []any{
				map[string]any{"type": "text", "text": "policy one"},
				map[string]any{"type": "text", "text": "policy two"},
			}},
			map[string]any{"role": "system", "content": "policy three"},
			map[string]any{
				"role": "assistant", "content": "Checking.",
				"tool_calls": []any{map[string]any{
					"id": "call_weather", "type": "function",
					"function": map[string]any{"name": "weather", "arguments": `{"city":"Paris"}`},
				}},
			},
			map[string]any{"role": "tool", "tool_call_id": "call_weather", "content": "sunny"},
		},
		"tools": []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name": "weather", "description": "Get weather", "parameters": schema,
			},
		}},
	})

	if in.System != "policy one\npolicy two\npolicy three" {
		t.Fatalf("system = %#v, want all system blocks", in.System)
	}
	requireJSONEqual(t, []any{
		map[string]any{"name": "weather", "description": "Get weather", "input_schema": schema},
	}, in.Tools)
	requireJSONEqual(t, []any{
		map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "text", "text": "Checking."},
			map[string]any{"type": "tool_use", "id": "call_weather", "name": "weather", "input": map[string]any{"city": "Paris"}},
		}},
		map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "call_weather", "content": "sunny"},
		}},
	}, in.Messages)

	got := ToAnthropicBody(in, "claude-test")
	requireJSONEqual(t, in.Messages, got["messages"])
	requireJSONEqual(t, in.Tools, got["tools"])
}

func TestResponsesRequestToOpenAIChatMapsToolsCallsAndResults(t *testing.T) {
	schema := map[string]any{"type": "object", "additionalProperties": false}
	in := FromOpenAIResponses(map[string]any{
		"model": "gpt-test",
		"instructions": []any{
			map[string]any{"type": "input_text", "text": "policy one"},
			map[string]any{"type": "input_text", "text": "policy two"},
		},
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": []any{
				map[string]any{"type": "input_text", "text": "Weather?"},
			}},
			map[string]any{"type": "function_call", "call_id": "call_weather", "name": "weather", "arguments": `{"city":"Paris"}`},
			map[string]any{"type": "function_call_output", "call_id": "call_weather", "output": "sunny"},
		},
		"tools": []any{map[string]any{
			"type": "function", "name": "weather", "description": "Get weather", "parameters": schema,
		}},
	})

	if in.System != "policy one\npolicy two" {
		t.Fatalf("system = %#v, want joined instructions", in.System)
	}
	requireJSONEqual(t, []any{
		map[string]any{"name": "weather", "description": "Get weather", "input_schema": schema},
	}, in.Tools)

	got := ToOpenAIChatBody(in, "gpt-upstream")
	requireJSONEqual(t, []any{
		map[string]any{"role": "system", "content": "policy one\npolicy two"},
		map[string]any{"role": "user", "content": "Weather?"},
		map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
			map[string]any{
				"id": "call_weather", "type": "function",
				"function": map[string]any{"name": "weather", "arguments": `{"city":"Paris"}`},
			},
		}},
		map[string]any{"role": "tool", "tool_call_id": "call_weather", "content": "sunny"},
	}, got["messages"])
	requireJSONEqual(t, []any{map[string]any{
		"type": "function",
		"function": map[string]any{
			"name": "weather", "description": "Get weather", "parameters": schema,
		},
	}}, got["tools"])
}

func TestOpenAIChatRequestWithoutSystemKeepsCanonicalSystemNil(t *testing.T) {
	in := FromOpenAIChat(map[string]any{
		"model":    "gpt-test",
		"messages": []any{map[string]any{"role": "user", "content": "Hello"}},
	})
	if in.System != nil {
		t.Fatalf("system = %#v, want nil", in.System)
	}
}

func TestAnthropicToolResultThenTextPreservesValidChatOrder(t *testing.T) {
	in := FromAnthropic(map[string]any{
		"model": "claude-test",
		"messages": []any{
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "tool_use", "id": "call_weather", "name": "weather", "input": map[string]any{}},
			}},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "call_weather", "content": "sunny"},
				map[string]any{"type": "text", "text": "Summarize it."},
			}},
		},
	})

	got := ToOpenAIChatBody(in, "gpt-test")
	messages, _ := got["messages"].([]any)
	if len(messages) != 3 {
		t.Fatalf("messages = %#v", messages)
	}
	requireJSONEqual(t, map[string]any{
		"role": "assistant", "content": nil,
		"tool_calls": []any{map[string]any{
			"id": "call_weather", "type": "function",
			"function": map[string]any{"name": "weather", "arguments": `{}`},
		}},
	}, messages[0])
	requireJSONEqual(t, map[string]any{"role": "tool", "tool_call_id": "call_weather", "content": "sunny"}, messages[1])
	requireJSONEqual(t, map[string]any{"role": "user", "content": "Summarize it."}, messages[2])
}

func TestResponsesFunctionCallOutputArrayNormalizesForChat(t *testing.T) {
	in := FromOpenAIResponses(map[string]any{
		"model": "gpt-test",
		"input": []any{
			map[string]any{"type": "function_call", "call_id": "call_weather", "name": "weather", "arguments": `{}`},
			map[string]any{"type": "function_call_output", "call_id": "call_weather", "output": []any{
				map[string]any{"type": "input_text", "text": "sunny"},
				map[string]any{"type": "input_text", "text": "warm"},
			}},
		},
	})

	requireJSONEqual(t, []any{
		map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "tool_use", "id": "call_weather", "name": "weather", "input": map[string]any{}},
		}},
		map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "call_weather", "content": []any{
				map[string]any{"type": "text", "text": "sunny"},
				map[string]any{"type": "text", "text": "warm"},
			}},
		}},
	}, in.Messages)

	body := ToOpenAIChatBody(in, "gpt-upstream")
	messages, _ := body["messages"].([]any)
	requireJSONEqual(t, map[string]any{
		"role": "tool", "tool_call_id": "call_weather", "content": "sunny\nwarm",
	}, messages[1])
}

func requireInternalError(t *testing.T, in *Internal, contains ...string) {
	t.Helper()
	if in.Err == nil {
		t.Fatal("expected request conversion error")
	}
	for _, part := range contains {
		if !strings.Contains(in.Err.Error(), part) {
			t.Fatalf("error %q does not contain %q", in.Err, part)
		}
	}
}

func TestRequestFunctionArgumentsMustBeJSONObject(t *testing.T) {
	tests := []struct {
		name string
		in   *Internal
	}{
		{
			name: "chat-malformed",
			in: FromOpenAIChat(map[string]any{"messages": []any{map[string]any{
				"role": "assistant", "tool_calls": []any{map[string]any{
					"id": "call_bad", "type": "function",
					"function": map[string]any{"name": "bad", "arguments": `{"x":`},
				}},
			}}}),
		},
		{
			name: "chat-array",
			in: FromOpenAIChat(map[string]any{"messages": []any{map[string]any{
				"role": "assistant", "tool_calls": []any{map[string]any{
					"id": "call_bad", "type": "function",
					"function": map[string]any{"name": "bad", "arguments": `[]`},
				}},
			}}}),
		},
		{
			name: "responses-array",
			in: FromOpenAIResponses(map[string]any{"input": []any{
				map[string]any{"type": "function_call", "call_id": "call_bad", "name": "bad", "arguments": `[]`},
			}}),
		},
		{
			name: "anthropic-array",
			in: FromAnthropic(map[string]any{"messages": []any{map[string]any{
				"role": "assistant", "content": []any{map[string]any{
					"type": "tool_use", "id": "call_bad", "name": "bad", "input": []any{},
				}},
			}}}),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requireInternalError(t, tt.in, "arguments", "object")
		})
	}
}

func TestUnsupportedRequestToolsReturnExplicitError(t *testing.T) {
	tests := []struct {
		name string
		in   *Internal
	}{
		{
			name: "chat",
			in: FromOpenAIChat(map[string]any{"tools": []any{
				map[string]any{"type": "function", "function": map[string]any{"name": "ok", "parameters": map[string]any{"type": "object"}}},
				map[string]any{"type": "web_search"},
			}}),
		},
		{
			// Responses 侧的内置工具改为丢弃，见
			// TestResponsesHostedToolsAreDroppedNotRejected；这里只保留 chat 与
			// anthropic 两条仍应报错的路径。
			name: "anthropic",
			in: FromAnthropic(map[string]any{"tools": []any{
				map[string]any{"type": "computer_20241022", "name": "computer"},
			}}),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requireInternalError(t, tt.in, "unsupported", "tool")
		})
	}
}

// Responses 的服务端内置工具（web_search / tool_search / image_generation 等）由
// OpenAI 后端执行，第三方上游既不认也无法代为执行。必须丢弃而非报错：Codex CLI
// 每一轮都声明 web_search，报错等于整个 Codex 完全不可用（实测 400
// `unsupported responses tool type "namespace"` / web_search）。
func TestResponsesHostedToolsAreDroppedNotRejected(t *testing.T) {
	in := FromOpenAIResponses(map[string]any{"tools": []any{
		map[string]any{"type": "function", "name": "ok", "parameters": map[string]any{"type": "object"}},
		map[string]any{"type": "web_search", "external_web_access": true},
		map[string]any{"type": "web_search_preview"},
		map[string]any{"type": "image_generation"},
		map[string]any{"type": "local_shell"},
	}})
	if in.Err != nil {
		t.Fatalf("Err = %v, want nil（内置工具应被丢弃）", in.Err)
	}
	tools, _ := in.Tools.([]any)
	if len(tools) != 1 {
		t.Fatalf("Tools = %#v, want 只保留 1 个 function", tools)
	}
	tool, _ := tools[0].(map[string]any)
	if getString(tool, "name") != "ok" {
		t.Fatalf("保留的工具 = %#v, want name=ok", tool)
	}
}

// 工具全是内置类型时 Tools 必须为 nil 而非空数组，且不得留下悬空 tool_choice：
// Anthropic 对「有 tool_choice 无 tools」返回不可重试的 400。
func TestResponsesAllHostedToolsLeaveNoDanglingToolChoice(t *testing.T) {
	in := FromOpenAIResponses(map[string]any{
		"tools":       []any{map[string]any{"type": "web_search"}},
		"tool_choice": "auto",
	})
	if in.Err != nil {
		t.Fatalf("Err = %v, want nil", in.Err)
	}
	if in.Tools != nil {
		t.Fatalf("Tools = %#v, want nil", in.Tools)
	}
	for _, target := range []string{"anthropic", "openai-responses"} {
		var body map[string]any
		var err error
		if target == "anthropic" {
			body, err = ToAnthropicBodyChecked(in, "claude-upstream")
		} else {
			body, err = ToOpenAIResponsesBodyChecked(in, "gpt-upstream")
		}
		if err != nil {
			t.Fatalf("%s: error = %v", target, err)
		}
		if _, exists := body["tools"]; exists {
			t.Errorf("%s: 不应写出 tools: %#v", target, body["tools"])
		}
		if _, exists := body["tool_choice"]; exists {
			t.Errorf("%s: 不应留下悬空 tool_choice: %#v", target, body["tool_choice"])
		}
	}
}

func TestAnthropicTextBeforeToolResultRecordsUnrepresentableChatOrder(t *testing.T) {
	in := FromAnthropic(map[string]any{"messages": []any{map[string]any{
		"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "premature"},
			map[string]any{"type": "tool_result", "tool_use_id": "call_weather", "content": "sunny"},
		},
	}}})
	requireInternalError(t, in, "tool_result", "order")
}

func TestUnsupportedResponsesFunctionOutputBlockReturnsError(t *testing.T) {
	in := FromOpenAIResponses(map[string]any{"input": []any{
		map[string]any{"type": "function_call_output", "call_id": "call_file", "output": []any{
			map[string]any{"type": "input_file", "file_id": "file_123"},
		}},
	}})
	requireInternalError(t, in, "unsupported", "input_file")
}

// TestResponsesReasoningInputIsDroppedNotRejected
//
// 原先这里断言 reasoning input item 必须报错，理由是「不得静默转换」。但网关自己
// 就会向 Responses 客户端产出 reasoning item（anthropicToResponses），透传场景下
// 上游的 reasoning item 也会原样到达客户端；客户端按协议回传完整对话历史，报错
// 等于任何带推理的多轮会话在第二轮必然 400（实测 /v1/responses 返回
// conversion_error）。改为丢弃，与 stripReasoningBlocks 处理 Anthropic thinking
// 历史的口径一致。
func TestResponsesReasoningInputIsDroppedNotRejected(t *testing.T) {
	in := FromOpenAIResponses(map[string]any{"input": []any{
		map[string]any{"type": "message", "role": "user", "content": []any{
			map[string]any{"type": "input_text", "text": "1+1"},
		}},
		map[string]any{"type": "reasoning", "id": "rs_123", "summary": []any{
			map[string]any{"type": "summary_text", "text": "上一轮的思考"},
		}},
		map[string]any{"type": "message", "role": "assistant", "content": []any{
			map[string]any{"type": "output_text", "text": "2"},
		}},
	}})
	if in.Err != nil {
		t.Fatalf("Err = %v, want nil（reasoning 历史应被丢弃而非报错）", in.Err)
	}
	// 三个 item 里只有两条消息该进 messages，reasoning 不占位。
	if len(in.Messages) != 2 {
		t.Fatalf("Messages = %d 条, want 2: %#v", len(in.Messages), in.Messages)
	}
	for _, target := range []string{"chat", "anthropic"} {
		var body map[string]any
		var err error
		if target == "chat" {
			body, err = ToOpenAIChatBodyChecked(in, "gpt-upstream")
		} else {
			body, err = ToAnthropicBodyChecked(in, "claude-upstream")
		}
		if err != nil {
			t.Fatalf("%s: error = %v, want nil", target, err)
		}
		encoded, marshalErr := json.Marshal(body)
		if marshalErr != nil {
			t.Fatalf("marshal: %v", marshalErr)
		}
		if strings.Contains(string(encoded), "上一轮的思考") {
			t.Fatalf("%s: 推理历史不应转发给上游: %s", target, encoded)
		}
		if !strings.Contains(string(encoded), "2") {
			t.Fatalf("%s: assistant 正文丢失: %s", target, encoded)
		}
	}
}

func TestResponsesInputFileIsRejectedForOpenAIChatTarget(t *testing.T) {
	in := FromOpenAIResponses(map[string]any{"input": []any{map[string]any{
		"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_file", "file_id": "file_123"}},
	}}})
	if _, err := ToOpenAIChatBodyChecked(in, "gpt-upstream"); err == nil || !strings.Contains(err.Error(), "input_file") {
		t.Fatalf("checked body error = %v, want unsupported input_file", err)
	}
}

func TestResponsesFunctionOutputFileIDImageReturnsError(t *testing.T) {
	in := FromOpenAIResponses(map[string]any{"input": []any{
		map[string]any{"type": "function_call_output", "call_id": "call_image", "output": []any{
			map[string]any{"type": "input_image", "file_id": "file_123"},
		}},
	}})
	requireInternalError(t, in, "input_image", "file_id")
}

func TestResponsesURLImageToolOutputUsesTargetAwareCheckedBodies(t *testing.T) {
	in := FromOpenAIResponses(map[string]any{"input": []any{
		map[string]any{"type": "function_call", "call_id": "call_image", "name": "inspect", "arguments": `{}`},
		map[string]any{"type": "function_call_output", "call_id": "call_image", "output": []any{
			map[string]any{"type": "input_image", "image_url": "https://example.com/result.png"},
		}},
	}})
	if in.Err != nil {
		t.Fatalf("URL image normalization error = %v", in.Err)
	}

	body, err := ToAnthropicBodyChecked(in, "claude-upstream")
	if err != nil {
		t.Fatalf("anthropic checked body error = %v", err)
	}
	messages, _ := body["messages"].([]any)
	resultMessage, _ := messages[1].(map[string]any)
	resultContent, _ := resultMessage["content"].([]any)
	resultBlock, _ := resultContent[0].(map[string]any)
	imageContent, _ := resultBlock["content"].([]any)
	requireJSONEqual(t, []any{map[string]any{
		"type": "image", "source": map[string]any{"type": "url", "url": "https://example.com/result.png"},
	}}, imageContent)

	if _, err := ToOpenAIChatBodyChecked(in, "gpt-upstream"); err == nil || !strings.Contains(err.Error(), "tool_result") || !strings.Contains(err.Error(), "image") {
		t.Fatalf("chat checked body error = %v", err)
	}
	if legacy := ToOpenAIChatBody(in, "gpt-upstream"); legacy == nil {
		t.Fatal("legacy ToOpenAIChatBody must remain available")
	}
}

// TestToolResultToolReferenceDegradesToText 锁定工具搜索场景的 tool_reference 占位块
// 不再让整条请求失败：校验放行，转换时降级成一行文本。
// 原来这里会报 "tool_result tool_reference content is unsupported" 并跳过候选。
func TestToolResultToolReferenceDegradesToText(t *testing.T) {
	newInternal := func(block map[string]any) *Internal {
		return &Internal{
			Model: "any",
			Messages: []any{
				map[string]any{"role": "assistant", "content": []any{
					map[string]any{"type": "tool_use", "id": "call_search", "name": "ToolSearch", "input": map[string]any{}},
				}},
				map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": "call_search", "content": []any{block}},
				}},
			},
		}
	}

	tests := []struct {
		name  string
		block map[string]any
		want  string
	}{
		{"toolName", map[string]any{"type": "tool_reference", "toolName": "get_weather"}, "[tool_reference: get_weather]"},
		{"tool_name", map[string]any{"type": "tool_reference", "tool_name": "get_forecast"}, "[tool_reference: get_forecast]"},
		{"name", map[string]any{"type": "tool_reference", "name": "get_temp"}, "[tool_reference: get_temp]"},
		{"hyphenated", map[string]any{"type": "tool-reference", "toolName": "hyphen_tool"}, "[tool_reference: hyphen_tool]"},
		{"no name field", map[string]any{"type": "tool_reference"}, "[tool_reference]"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := newInternal(tt.block)
			body, err := ToOpenAIChatBodyChecked(in, "gpt-upstream")
			if err != nil {
				t.Fatalf("checked body error = %v, want nil", err)
			}
			messages, _ := body["messages"].([]any)
			if len(messages) < 2 {
				t.Fatalf("messages = %#v, want at least 2", messages)
			}
			// 单个 tool_reference 降级成唯一的 text 块后，toOpenAIContent 的
			// 「全是文本就合并成字符串」分支会把它压成纯字符串。
			requireJSONEqual(t, map[string]any{
				"role": "tool", "tool_call_id": "call_search", "content": tt.want,
			}, messages[1])
		})
	}
}

// TestToolResultToolReferenceMixedWithText 覆盖 tool_reference 与真实文本混排：
// 两者都要保留，顺序不变。
func TestToolResultToolReferenceMixedWithText(t *testing.T) {
	in := &Internal{
		Model: "any",
		Messages: []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "call_search", "content": []any{
					map[string]any{"type": "text", "text": "found 2 tools"},
					map[string]any{"type": "tool_reference", "toolName": "get_weather"},
				}},
			}},
		},
	}
	body, err := ToOpenAIChatBodyChecked(in, "gpt-upstream")
	if err != nil {
		t.Fatalf("checked body error = %v, want nil", err)
	}
	messages, _ := body["messages"].([]any)
	requireJSONEqual(t, map[string]any{
		"role": "tool", "tool_call_id": "call_search",
		"content": "found 2 tools\n[tool_reference: get_weather]",
	}, messages[0])
}

// TestToolResultUnknownBlockStillRejected 确认放行只针对 tool_reference，
// 其他不认识的 block 仍要在转换前报错，而不是塞给上游让它 400。
func TestToolResultUnknownBlockStillRejected(t *testing.T) {
	in := &Internal{
		Model: "any",
		Messages: []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "call_x", "content": []any{
					map[string]any{"type": "some_future_block"},
				}},
			}},
		},
	}
	if _, err := ToOpenAIChatBodyChecked(in, "gpt-upstream"); err == nil || !strings.Contains(err.Error(), "some_future_block") {
		t.Fatalf("checked body error = %v, want unsupported some_future_block", err)
	}
}

// responsesToolReferenceInput 构造一段含 tool_reference 占位块的 Responses 目标历史。
// assistant 先发 ToolSearch，user 侧回放 tool_result——与真实 Claude Code 工具搜索
// 会话的结构一致。
func responsesToolReferenceInput(blocks []any) *Internal {
	return &Internal{
		Model: "any",
		Messages: []any{
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "tool_use", "id": "call_search", "name": "ToolSearch", "input": map[string]any{}},
			}},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "call_search", "content": blocks},
			}},
		},
	}
}

// TestResponsesToolResultToolReferenceDegradesToText 锁定 responses 路径与 Chat 路径
// 同口径：工具搜索场景的 tool_reference 占位块降级成一行文本，不再让整条请求失败。
// 修复前这里会报 "tool_result tool_reference content is unsupported" 并跳过候选
// （实测命中 ar-ld / shangtang 这类 openai-responses 上游）。
func TestResponsesToolResultToolReferenceDegradesToText(t *testing.T) {
	tests := []struct {
		name  string
		block map[string]any
		want  string
	}{
		{"toolName", map[string]any{"type": "tool_reference", "toolName": "get_weather"}, "[tool_reference: get_weather]"},
		{"tool_name", map[string]any{"type": "tool_reference", "tool_name": "get_forecast"}, "[tool_reference: get_forecast]"},
		{"name", map[string]any{"type": "tool_reference", "name": "get_temp"}, "[tool_reference: get_temp]"},
		{"hyphenated", map[string]any{"type": "tool-reference", "toolName": "hyphen_tool"}, "[tool_reference: hyphen_tool]"},
		{"no name field", map[string]any{"type": "tool_reference"}, "[tool_reference]"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, err := ToOpenAIResponsesBodyChecked(responsesToolReferenceInput([]any{tt.block}), "responses-upstream")
			if err != nil {
				t.Fatalf("checked body error = %v, want nil", err)
			}
			input, _ := body["input"].([]any)
			var output string
			for _, item := range input {
				entry, ok := item.(map[string]any)
				if !ok || getString(entry, "type") != "function_call_output" {
					continue
				}
				output, _ = entry["output"].(string)
			}
			if output != tt.want {
				t.Fatalf("function_call_output.output = %q, want %q", output, tt.want)
			}
		})
	}
}

// TestResponsesToolResultToolReferenceMixedWithText 覆盖 tool_reference 与真实文本
// 混排：两者都保留，顺序不变，降级后仍以结构化的 input_text part 数组输出。
func TestResponsesToolResultToolReferenceMixedWithText(t *testing.T) {
	body, err := ToOpenAIResponsesBodyChecked(responsesToolReferenceInput([]any{
		map[string]any{"type": "text", "text": "found 2 tools"},
		map[string]any{"type": "tool_reference", "toolName": "get_weather"},
	}), "responses-upstream")
	if err != nil {
		t.Fatalf("checked body error = %v, want nil", err)
	}
	input, _ := body["input"].([]any)
	var parts []any
	for _, item := range input {
		entry, ok := item.(map[string]any)
		if !ok || getString(entry, "type") != "function_call_output" {
			continue
		}
		parts, _ = entry["output"].([]any)
	}
	requireJSONEqual(t, []any{
		map[string]any{"type": "input_text", "text": "found 2 tools"},
		map[string]any{"type": "input_text", "text": "[tool_reference: get_weather]"},
	}, parts)
}

// TestResponsesToolResultUnknownBlockStillRejected 确认 responses 路径的放行同样
// 只针对 tool_reference，其他不认识的 block 仍要在构建前报错。
func TestResponsesToolResultUnknownBlockStillRejected(t *testing.T) {
	_, err := ToOpenAIResponsesBodyChecked(responsesToolReferenceInput([]any{
		map[string]any{"type": "some_future_block"},
	}), "responses-upstream")
	if err == nil || !strings.Contains(err.Error(), "some_future_block") {
		t.Fatalf("checked body error = %v, want unsupported some_future_block", err)
	}
}

// TestAnthropicThinkingBlocksDroppedForNonAnthropicTargets 覆盖 Claude Code 多轮历史里的
// thinking / redacted_thinking 块：转 Chat 与 Responses 时必须丢掉（signature 是 Anthropic
// 专有加密签名，跨厂商无法验签），同时 text 与 tool_use 必须完整保留。
func TestAnthropicThinkingBlocksDroppedForNonAnthropicTargets(t *testing.T) {
	newBody := func() map[string]any {
		return map[string]any{
			"model": "claude-opus-5",
			"messages": []any{
				map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "text", "text": "问题"},
				}},
				map[string]any{"role": "assistant", "content": []any{
					map[string]any{"type": "thinking", "thinking": "内部思考", "signature": "sig-abc"},
					map[string]any{"type": "redacted_thinking", "data": "opaque"},
					map[string]any{"type": "text", "text": "回答"},
					map[string]any{"type": "tool_use", "id": "call_1", "name": "lookup", "input": map[string]any{"q": "x"}},
				}},
			},
		}
	}

	t.Run("chat 目标丢弃思考块", func(t *testing.T) {
		in := FromAnthropic(newBody())
		if in.Err != nil {
			t.Fatalf("FromAnthropic err = %v", in.Err)
		}
		body, err := ToOpenAIChatBodyChecked(in, "glm-5.2")
		if err != nil {
			t.Fatalf("ToOpenAIChatBodyChecked err = %v，思考块应被丢弃而不是报错", err)
		}
		raw, _ := json.Marshal(body)
		for _, banned := range []string{"thinking", "redacted_thinking", "sig-abc", "内部思考", "opaque"} {
			if strings.Contains(string(raw), banned) {
				t.Fatalf("Chat 请求体仍含 %q: %s", banned, raw)
			}
		}
		if !strings.Contains(string(raw), "回答") || !strings.Contains(string(raw), "lookup") {
			t.Fatalf("text / tool_use 未保留: %s", raw)
		}
	})

	t.Run("responses 目标丢弃思考块", func(t *testing.T) {
		in := FromAnthropic(newBody())
		body, err := ToOpenAIResponsesBodyChecked(in, "glm-5.3")
		if err != nil {
			t.Fatalf("ToOpenAIResponsesBodyChecked err = %v，思考块应被丢弃而不是报错", err)
		}
		raw, _ := json.Marshal(body)
		for _, banned := range []string{"redacted_thinking", "sig-abc", "内部思考", "opaque"} {
			if strings.Contains(string(raw), banned) {
				t.Fatalf("Responses 请求体仍含 %q: %s", banned, raw)
			}
		}
		if !strings.Contains(string(raw), "回答") || !strings.Contains(string(raw), "lookup") {
			t.Fatalf("text / tool_use 未保留: %s", raw)
		}
	})

	t.Run("anthropic 目标保留思考块与签名", func(t *testing.T) {
		in := FromAnthropic(newBody())
		body, err := ToAnthropicBodyChecked(in, "claude-opus-5")
		if err != nil {
			t.Fatalf("ToAnthropicBodyChecked err = %v，同厂商应原样保留", err)
		}
		raw, _ := json.Marshal(body)
		for _, kept := range []string{"thinking", "redacted_thinking", "sig-abc", "内部思考"} {
			if !strings.Contains(string(raw), kept) {
				t.Fatalf("Anthropic 请求体丢了 %q: %s", kept, raw)
			}
		}
	})
}

// TestClientSystemMessageMapsToDeveloperForResponses 覆盖 Claude Code 直接在 messages
// 数组里放 role:"system" 的情况：Responses 只认 developer，必须映射而不是拒绝。
func TestClientSystemMessageMapsToDeveloperForResponses(t *testing.T) {
	in := FromAnthropic(map[string]any{
		"model": "claude-opus-5",
		"messages": []any{
			map[string]any{"role": "system", "content": []any{
				map[string]any{"type": "text", "text": "遵守规则"},
			}},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "你好"},
			}},
		},
	})
	if in.Err != nil {
		t.Fatalf("FromAnthropic err = %v", in.Err)
	}
	body, err := ToOpenAIResponsesBodyChecked(in, "glm-5.3")
	if err != nil {
		t.Fatalf("ToOpenAIResponsesBodyChecked err = %v，system 应映射为 developer", err)
	}
	input, ok := body["input"].([]any)
	if !ok || len(input) == 0 {
		t.Fatalf("input = %#v", body["input"])
	}
	first, _ := input[0].(map[string]any)
	if got := getString(first, "role"); got != "developer" {
		t.Fatalf("首条 role = %q, want developer", got)
	}
	raw, _ := json.Marshal(body)
	if !strings.Contains(string(raw), "遵守规则") {
		t.Fatalf("system 指令内容丢失: %s", raw)
	}
	if strings.Contains(string(raw), `"role":"system"`) {
		t.Fatalf("Responses 请求体仍含 role:system: %s", raw)
	}
}

// TestInstructionRoleMessagesHoistToSystem 锁定 Codex → Anthropic 的实际故障：
// Codex 的 Responses 请求首个 input item 是 role: developer，而 Anthropic 的
// messages 只认 user / assistant。实测 GLM 的 Anthropic 兼容入口收到第三种角色时
// 返回 400 "Request body format invalid"，正文不指向具体字段。
func TestInstructionRoleMessagesHoistToSystem(t *testing.T) {
	for _, role := range []string{"developer", "system"} {
		t.Run(role, func(t *testing.T) {
			in := FromOpenAIResponses(map[string]any{
				"model":        "gpt-5.6-sol",
				"instructions": "全局指令",
				"input": []any{
					map[string]any{"type": "message", "role": role, "content": []any{
						map[string]any{"type": "input_text", "text": "项目指令"},
					}},
					map[string]any{"type": "message", "role": "user", "content": []any{
						map[string]any{"type": "input_text", "text": "你好"},
					}},
				},
			})
			if in.Err != nil {
				t.Fatalf("FromOpenAIResponses err = %v", in.Err)
			}

			body, err := ToAnthropicBodyChecked(in, "glm-5.2")
			if err != nil {
				t.Fatalf("ToAnthropicBodyChecked err = %v", err)
			}
			messages, _ := body["messages"].([]any)
			if len(messages) != 1 {
				t.Fatalf("messages 长度 = %d, want 1（指令消息应提升到 system）: %#v", len(messages), messages)
			}
			first, _ := messages[0].(map[string]any)
			if got := getString(first, "role"); got != "user" {
				t.Fatalf("messages[0].role = %q, want user", got)
			}
			// 顶层 instructions 在前、消息里的指令在后，与客户端原始顺序一致
			if got := body["system"]; got != "全局指令\n项目指令" {
				t.Fatalf("system = %#v, want \"全局指令\\n项目指令\"", got)
			}

			// Chat 目标做同样的归一：官方虽认 developer，第三方兼容入口支持不一致。
			chat, err := ToOpenAIChatBodyChecked(in, "glm-5.2")
			if err != nil {
				t.Fatalf("ToOpenAIChatBodyChecked err = %v", err)
			}
			chatMessages, _ := chat["messages"].([]any)
			if len(chatMessages) != 2 {
				t.Fatalf("chat messages 长度 = %d, want 2: %#v", len(chatMessages), chatMessages)
			}
			head, _ := chatMessages[0].(map[string]any)
			if getString(head, "role") != "system" || head["content"] != "全局指令\n项目指令" {
				t.Fatalf("chat 首条 = %#v, want role=system 且含两段指令", head)
			}
			if raw, _ := json.Marshal(chat); strings.Contains(string(raw), `"role":"developer"`) {
				t.Fatalf("Chat 请求体仍含 role:developer: %s", raw)
			}
		})
	}
}

// TestInstructionRoleWithImageDemotesToUser 覆盖含非文本块的指令消息：Anthropic 的
// system 只接受文本，提升等于静默丢图，这类消息要降级成 user 并完整保留内容。
func TestInstructionRoleWithImageDemotesToUser(t *testing.T) {
	in := FromOpenAIResponses(map[string]any{
		"model": "gpt-5.6-sol",
		"input": []any{
			map[string]any{"type": "message", "role": "developer", "content": []any{
				map[string]any{"type": "input_text", "text": "看图"},
				map[string]any{"type": "input_image", "image_url": "https://example.com/a.png"},
			}},
			map[string]any{"type": "message", "role": "user", "content": []any{
				map[string]any{"type": "input_text", "text": "这是什么"},
			}},
		},
	})
	if in.Err != nil {
		t.Fatalf("FromOpenAIResponses err = %v", in.Err)
	}
	body, err := ToAnthropicBodyChecked(in, "glm-5.2")
	if err != nil {
		t.Fatalf("ToAnthropicBodyChecked err = %v", err)
	}
	messages, _ := body["messages"].([]any)
	if len(messages) != 1 {
		t.Fatalf("messages 长度 = %d, want 1（降级后合并相邻 user）: %#v", len(messages), messages)
	}
	first, _ := messages[0].(map[string]any)
	if got := getString(first, "role"); got != "user" {
		t.Fatalf("messages[0].role = %q, want user", got)
	}
	if _, exists := body["system"]; exists {
		t.Fatalf("system = %#v, 含图消息不应被提升", body["system"])
	}
	if raw, _ := json.Marshal(body); !strings.Contains(string(raw), "example.com/a.png") {
		t.Fatalf("图片内容丢失: %s", raw)
	}
}

// TestUnsupportedTargetMessageRoleRejectedBeforeSend 确认放行只覆盖
// system / developer：其他角色要在构建阶段失败，而不是送出去换一个
// 不指向字段的上游 400。
func TestUnsupportedTargetMessageRoleRejectedBeforeSend(t *testing.T) {
	in := &Internal{
		Model:     "glm-5.2",
		MaxTokens: 64,
		Messages: []any{
			map[string]any{"role": "tool", "content": []any{
				map[string]any{"type": "text", "text": "结果"},
			}},
		},
	}
	if _, err := ToAnthropicBodyChecked(in, "glm-5.2"); err == nil || !strings.Contains(err.Error(), `role "tool"`) {
		t.Fatalf("Anthropic 目标 err = %v, want unsupported role \"tool\"", err)
	}
	if _, err := ToOpenAIChatBodyChecked(in, "glm-5.2"); err == nil || !strings.Contains(err.Error(), `role "tool"`) {
		t.Fatalf("Chat 目标 err = %v, want unsupported role \"tool\"", err)
	}
}

// TestUnknownContentBlockStillRejected 确认这次放行只针对思考块，
// 其他不认识的块仍要在转换前报错，不能借机把 deny-list 打穿。
func TestUnknownContentBlockStillRejected(t *testing.T) {
	in := FromAnthropic(map[string]any{
		"model": "claude-opus-5",
		"messages": []any{
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "some_future_block", "data": "x"},
			}},
		},
	})
	if _, err := ToOpenAIChatBodyChecked(in, "glm-5.2"); err == nil || !strings.Contains(err.Error(), "some_future_block") {
		t.Fatalf("Chat 目标 err = %v, want unsupported some_future_block", err)
	}
	if _, err := ToOpenAIResponsesBodyChecked(in, "glm-5.3"); err == nil || !strings.Contains(err.Error(), "some_future_block") {
		t.Fatalf("Responses 目标 err = %v, want unsupported some_future_block", err)
	}
}

// TestOverrideMaxTokensByProviderFormat 验证按 provider 格式改写正确的字段名。
func TestOverrideMaxTokensByProviderFormat(t *testing.T) {
	tests := []struct {
		name           string
		providerFormat string
		body           map[string]any
		maxTokens      int
		wantKey        string
		wantValue      any
		wantAbsentKeys []string
	}{
		{
			name:           "anthropic 用 max_tokens",
			providerFormat: "anthropic",
			body:           map[string]any{"max_tokens": 4096},
			maxTokens:      32768,
			wantKey:        "max_tokens",
			wantValue:      32768,
		},
		{
			name:           "openai-responses 用 max_output_tokens",
			providerFormat: "openai-responses",
			body:           map[string]any{"max_output_tokens": 4096},
			maxTokens:      32768,
			wantKey:        "max_output_tokens",
			wantValue:      32768,
		},
		{
			name:           "openai chat 默认写 max_tokens",
			providerFormat: "openai",
			body:           map[string]any{"max_tokens": 4096},
			maxTokens:      16384,
			wantKey:        "max_tokens",
			wantValue:      16384,
			// 不能顺手补上 max_completion_tokens：部分上游把两者视为互斥字段，同时出现直接 400
			wantAbsentKeys: []string{"max_completion_tokens"},
		},
		{
			name:           "openai chat 客户端带 max_completion_tokens 时只改它",
			providerFormat: "openai",
			body:           map[string]any{"max_completion_tokens": 4096},
			maxTokens:      16384,
			wantKey:        "max_completion_tokens",
			wantValue:      16384,
			wantAbsentKeys: []string{"max_tokens"},
		},
		{
			name:           "硬覆盖：客户端值比配置大也照改",
			providerFormat: "anthropic",
			body:           map[string]any{"max_tokens": 200000},
			maxTokens:      8192,
			wantKey:        "max_tokens",
			wantValue:      8192,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			OverrideMaxTokens(tt.body, tt.providerFormat, tt.maxTokens)
			if got := tt.body[tt.wantKey]; got != tt.wantValue {
				t.Fatalf("body[%q] = %#v，期望 %#v", tt.wantKey, got, tt.wantValue)
			}
			for _, key := range tt.wantAbsentKeys {
				if _, exists := tt.body[key]; exists {
					t.Fatalf("body 不应含 %q，实际 = %#v", key, tt.body[key])
				}
			}
		})
	}
}

// maxTokens <= 0 或 body 为 nil 时必须完全不动，避免把「未配置」写成非法值。
func TestOverrideMaxTokensIgnoresNonPositiveAndNilBody(t *testing.T) {
	body := map[string]any{"max_tokens": 4096}
	OverrideMaxTokens(body, "anthropic", 0)
	if body["max_tokens"] != 4096 {
		t.Fatalf("maxTokens=0 时被改写: %#v", body["max_tokens"])
	}
	OverrideMaxTokens(body, "anthropic", -1)
	if body["max_tokens"] != 4096 {
		t.Fatalf("maxTokens=-1 时被改写: %#v", body["max_tokens"])
	}
	OverrideMaxTokens(nil, "anthropic", 32768) // 不能 panic
}

// 客户端未传输出上限时，三种客户端格式都应落到全局默认 32768。
// 4096 是曾把 Codex 推进死循环的旧默认值，这条测试就是防它回归。
func TestClientOmittedMaxTokensDefaultsTo32768(t *testing.T) {
	tests := []struct {
		name string
		in   *Internal
	}{
		{"anthropic", FromAnthropic(map[string]any{
			"model": "claude", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
		})},
		{"openai-chat", FromOpenAIChat(map[string]any{
			"model": "gpt", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
		})},
		{"openai-responses", FromOpenAIResponses(map[string]any{
			"model": "gpt", "input": []any{map[string]any{"role": "user", "content": "hi"}},
		})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.in.MaxTokens != 32768 {
				t.Fatalf("MaxTokens = %d，期望 32768", tt.in.MaxTokens)
			}
		})
	}
}

// TestEnsureMaxTokensOnlyFillsWhenAbsent 验证优先级链的最后一环：
// 客户端传了就保留客户端的值（客户端传入值 > 全局默认），一个都没传才补默认值。
func TestEnsureMaxTokensOnlyFillsWhenAbsent(t *testing.T) {
	tests := []struct {
		name           string
		providerFormat string
		body           map[string]any
		wantBody       map[string]any
	}{
		{
			name: "anthropic 缺失则补默认", providerFormat: "anthropic",
			body:     map[string]any{},
			wantBody: map[string]any{"max_tokens": DefaultMaxTokens},
		},
		{
			name: "anthropic 客户端传了就不动", providerFormat: "anthropic",
			body:     map[string]any{"max_tokens": 64000},
			wantBody: map[string]any{"max_tokens": 64000},
		},
		{
			name: "anthropic 客户端传的比默认小也保留", providerFormat: "anthropic",
			body:     map[string]any{"max_tokens": 512},
			wantBody: map[string]any{"max_tokens": 512},
		},
		{
			name: "responses 缺失则补默认", providerFormat: "openai-responses",
			body:     map[string]any{},
			wantBody: map[string]any{"max_output_tokens": DefaultMaxTokens},
		},
		{
			name: "responses 客户端传了就不动", providerFormat: "openai-responses",
			body:     map[string]any{"max_output_tokens": 8000},
			wantBody: map[string]any{"max_output_tokens": 8000},
		},
		{
			name: "openai-chat 两个键都没有则补 max_tokens", providerFormat: "openai",
			body:     map[string]any{},
			wantBody: map[string]any{"max_tokens": DefaultMaxTokens},
		},
		{
			// 补第二个键会被部分上游判为互斥字段冲突而 400
			name: "openai-chat 已有 max_completion_tokens 则不补 max_tokens", providerFormat: "openai",
			body:     map[string]any{"max_completion_tokens": 8000},
			wantBody: map[string]any{"max_completion_tokens": 8000},
		},
		{
			name: "openai-chat 已有 max_tokens 则不动", providerFormat: "openai",
			body:     map[string]any{"max_tokens": 8000},
			wantBody: map[string]any{"max_tokens": 8000},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			EnsureMaxTokens(tt.body, tt.providerFormat)
			if len(tt.body) != len(tt.wantBody) {
				t.Fatalf("body 键数 = %d，期望 %d: %#v", len(tt.body), len(tt.wantBody), tt.body)
			}
			for key, want := range tt.wantBody {
				if got := tt.body[key]; got != want {
					t.Fatalf("body[%q] = %#v，期望 %#v", key, got, want)
				}
			}
		})
	}
	EnsureMaxTokens(nil, "anthropic") // 不能 panic
}

func TestLimitMaxTokensClampsOnlyWhenBudgetRequiresIt(t *testing.T) {
	tests := []struct {
		name           string
		providerFormat string
		body           map[string]any
		budget         int
		want           map[string]any
	}{
		{
			name:           "anthropic 压制客户端值",
			providerFormat: "anthropic",
			body:           map[string]any{"max_tokens": float64(64000)},
			budget:         8000,
			want:           map[string]any{"max_tokens": 8000},
		},
		{
			name:           "anthropic 保留较小客户端值",
			providerFormat: "anthropic",
			body:           map[string]any{"max_tokens": float64(4000)},
			budget:         8000,
			want:           map[string]any{"max_tokens": float64(4000)},
		},
		{
			name:           "缺失字段使用预算",
			providerFormat: "openai-responses",
			body:           map[string]any{},
			budget:         8000,
			want:           map[string]any{"max_output_tokens": 8000},
		},
		{
			name:           "缺失字段不抬高全局默认",
			providerFormat: "anthropic",
			body:           map[string]any{},
			budget:         65536,
			want:           map[string]any{"max_tokens": DefaultMaxTokens},
		},
		{
			name:           "chat 只改 max_completion_tokens",
			providerFormat: "openai",
			body:           map[string]any{"max_completion_tokens": float64(64000)},
			budget:         8000,
			want:           map[string]any{"max_completion_tokens": 8000},
		},
		{
			name:           "chat 默认使用 max_tokens",
			providerFormat: "openai",
			body:           map[string]any{},
			budget:         8000,
			want:           map[string]any{"max_tokens": 8000},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			LimitMaxTokens(tt.body, tt.providerFormat, tt.budget)
			if !reflect.DeepEqual(tt.body, tt.want) {
				t.Fatalf("LimitMaxTokens() = %#v，期望 %#v", tt.body, tt.want)
			}
		})
	}
	body := map[string]any{"max_tokens": 64000}
	LimitMaxTokens(body, "anthropic", 0)
	if !reflect.DeepEqual(body, map[string]any{"max_tokens": 64000}) {
		t.Fatalf("budget=0 不应改写请求体: %#v", body)
	}
}

func TestStripResponsesEncryptedContent(t *testing.T) {
	input := []any{
		map[string]any{"type": "reasoning", "id": "rs_1", "summary": []any{"summary"}, "encrypted_content": "cipher"},
		map[string]any{"type": "reasoning", "encrypted_content": nil},
		map[string]any{"type": "reasoning", "id": "rs_2"},
		map[string]any{"type": "compaction", "encrypted_content": "keep"},
		map[string]any{"type": "function_call_output", "call_id": "call", "output": "encrypted_content"},
		"plain", nil,
	}
	original := map[string]any{
		"input": input, "include": []any{"reasoning.encrypted_content"},
		"reasoning": map[string]any{"effort": "xhigh", "summary": "auto"},
	}
	before, _ := json.Marshal(original)
	body := shallowCopyMap(original)
	StripResponsesEncryptedContent(body)
	StripResponsesEncryptedContent(body)
	after, _ := json.Marshal(original)
	if string(before) != string(after) {
		t.Fatal("过滤不能修改共享的历史输入")
	}
	want := shallowCopyMap(original)
	want["input"] = append([]any{
		map[string]any{"type": "reasoning", "id": "rs_1", "summary": []any{"summary"}},
		map[string]any{"type": "reasoning"},
	}, input[2:]...)
	requireJSONEqual(t, want, body)
	for _, in := range []any{nil, "hello", []any{}} {
		body := map[string]any{"input": in}
		StripResponsesEncryptedContent(body)
		requireJSONEqual(t, in, body["input"])
	}
}

// TestStripUnsupportedCodexResponsesFields 覆盖 ChatGPT Codex 端点的字段裁剪：
// 静默档按名单顺序删除并返回名称，会话状态档返回错误且不删任何字段。
func TestStripUnsupportedCodexResponsesFields(t *testing.T) {
	cases := []struct {
		name        string
		body        map[string]any
		wantDropped []string
		wantErrKey  string // 期望错误信息里包含的字段名，空表示不应报错
	}{
		{
			name: "静默档全部剔除并按名单顺序返回",
			body: map[string]any{
				"model": "gpt-6-luna", "input": []any{}, "stream": true,
				"temperature": 0.7, "top_p": 0.9, "metadata": map[string]any{"user_id": "u"},
				"truncation": "auto", "background": false, "safety_identifier": "s",
			},
			wantDropped: []string{"metadata", "safety_identifier", "background", "truncation", "temperature", "top_p"},
		},
		{
			name: "官方 Codex 字段与网关自有字段一律保留",
			body: map[string]any{
				"model": "gpt-6-luna", "input": []any{}, "stream": true, "store": false,
				"include": []any{"reasoning.encrypted_content"}, "parallel_tool_calls": false,
				"prompt_cache_key": "k", "reasoning": map[string]any{"effort": "low"},
				"service_tier": "priority", "text": map[string]any{"verbosity": "low"},
				"tool_choice": "auto", "client_metadata": map[string]any{},
				"max_output_tokens": 1024, "instructions": "sys", "tools": []any{},
			},
		},
		{
			// 命中会话状态档时必须整体拒绝：连同静默档一起原样留在 body 里，
			// 不能出现「删了一半然后报错」的中间态。
			name:       "previous_response_id 报错且不删同一 body 里的静默档字段",
			body:       map[string]any{"previous_response_id": "resp_1", "metadata": map[string]any{"a": "b"}},
			wantErrKey: "previous_response_id",
		},
		{
			name:       "conversation 报错",
			body:       map[string]any{"conversation": "conv_1"},
			wantErrKey: "conversation",
		},
		{
			name:       "prompt 报错",
			body:       map[string]any{"prompt": map[string]any{"id": "pmpt_1"}},
			wantErrKey: "prompt",
		},
		{
			name: "nil body 不做任何事",
			body: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := make(map[string]any, len(tc.body))
			for k, v := range tc.body {
				before[k] = v
			}

			dropped, err := StripUnsupportedCodexResponsesFields(tc.body)

			if tc.wantErrKey != "" {
				if err == nil {
					t.Fatalf("期望报错并提到 %q，实际 nil", tc.wantErrKey)
				}
				if !strings.Contains(err.Error(), tc.wantErrKey) {
					t.Fatalf("错误信息应含 %q，实际 %q", tc.wantErrKey, err.Error())
				}
				if !reflect.DeepEqual(tc.body, before) {
					t.Fatalf("报错时不得改动 body：\n改动前 %#v\n改动后 %#v", before, tc.body)
				}
				if len(dropped) != 0 {
					t.Fatalf("报错时不应返回被删字段，实际 %v", dropped)
				}
				return
			}

			if err != nil {
				t.Fatalf("不应报错: %v", err)
			}
			if len(tc.wantDropped) != 0 && !reflect.DeepEqual(dropped, tc.wantDropped) {
				t.Fatalf("被删字段 = %v，期望 %v", dropped, tc.wantDropped)
			}
			if len(tc.wantDropped) == 0 && len(dropped) != 0 {
				t.Fatalf("不应删除任何字段，实际删了 %v", dropped)
			}
			for _, key := range tc.wantDropped {
				if _, exists := tc.body[key]; exists {
					t.Fatalf("字段 %q 应已删除", key)
				}
			}
			for key := range before {
				if _, gone := tc.body[key]; !gone {
					found := false
					for _, d := range tc.wantDropped {
						if d == key {
							found = true
							break
						}
					}
					if !found {
						t.Fatalf("字段 %q 不应被删除", key)
					}
				}
			}
		})
	}
}

func TestStripUnsupportedCodexResponsesFieldsInputItemID(t *testing.T) {
	t.Run("剥离 input item 的 id 且不污染原始切片和 map", func(t *testing.T) {
		origReasoning := map[string]any{
			"id":                "rs_869dda0d939ce1846b527548",
			"type":              "reasoning",
			"summary":           []any{map[string]any{"type": "summary_text", "text": "thinking"}},
			"encrypted_content": "enc_abc",
		}
		origCall := map[string]any{
			"id":        "fc_123",
			"type":      "function_call",
			"call_id":   "call_456",
			"name":      "get_weather",
			"arguments": `{"city":"beijing"}`,
		}
		origMsg := map[string]any{
			"type":    "message",
			"role":    "user",
			"content": []any{map[string]any{"type": "input_text", "text": "hi"}},
		}
		origInput := []any{origReasoning, origCall, origMsg}
		body := map[string]any{
			"model":       "gpt-6-luna",
			"store":       false,
			"temperature": 0.5,
			"input":       origInput,
		}

		dropped, err := StripUnsupportedCodexResponsesFields(body)
		if err != nil {
			t.Fatalf("不应报错: %v", err)
		}
		wantDropped := []string{"temperature", "input[].id"}
		if !reflect.DeepEqual(dropped, wantDropped) {
			t.Fatalf("dropped = %v，期望 %v", dropped, wantDropped)
		}

		gotInput, ok := body["input"].([]any)
		if !ok || len(gotInput) != 3 {
			t.Fatalf("input 长度异常: %#v", body["input"])
		}
		r0 := gotInput[0].(map[string]any)
		if _, exists := r0["id"]; exists {
			t.Fatalf("reasoning.id 应已删除: %#v", r0)
		}
		if r0["encrypted_content"] != "enc_abc" || r0["type"] != "reasoning" {
			t.Fatalf("reasoning 其他字段应保留: %#v", r0)
		}
		c1 := gotInput[1].(map[string]any)
		if _, exists := c1["id"]; exists {
			t.Fatalf("function_call.id 应已删除: %#v", c1)
		}
		if c1["call_id"] != "call_456" || c1["name"] != "get_weather" {
			t.Fatalf("function_call.call_id 等字段不应受影响: %#v", c1)
		}
		// 写时拷贝断言：原始 item map 与原始切片均未被修改。
		if origReasoning["id"] != "rs_869dda0d939ce1846b527548" {
			t.Fatalf("原始 reasoning map 不得被原地修改: %#v", origReasoning)
		}
		if origCall["id"] != "fc_123" {
			t.Fatalf("原始 function_call map 不得被原地修改: %#v", origCall)
		}
		if origInput[0].(map[string]any)["id"] != "rs_869dda0d939ce1846b527548" {
			t.Fatalf("原始 input 切片不得被原地修改: %#v", origInput)
		}
	})

	t.Run("input 含 item_reference 时报错且不改动任何字段", func(t *testing.T) {
		body := map[string]any{
			"model":    "gpt-6-luna",
			"metadata": map[string]any{"a": "b"},
			"input": []any{
				map[string]any{"type": "item_reference", "id": "rs_ref_1"},
			},
		}
		dropped, err := StripUnsupportedCodexResponsesFields(body)
		if err == nil || !strings.Contains(err.Error(), "item_reference") {
			t.Fatalf("期望 item_reference 报错，实际 err=%v", err)
		}
		if len(dropped) != 0 {
			t.Fatalf("报错时不应返回被删字段，实际 %v", dropped)
		}
		if _, exists := body["metadata"]; !exists {
			t.Fatalf("报错时不应删除 metadata")
		}
	})

	t.Run("展开空字符串且不重复包装已有数组", func(t *testing.T) {
		body := map[string]any{"input": "", "instructions": "保持简洁"}
		want := []any{map[string]any{
			"type": "message", "role": "user",
			"content": []any{map[string]any{"type": "input_text", "text": ""}},
		}}
		for range 2 {
			dropped, err := StripUnsupportedCodexResponsesFields(body)
			if err != nil || len(dropped) != 0 {
				t.Fatalf("展开字符串不应报错或删除字段：err=%v, dropped=%v", err, dropped)
			}
			if !reflect.DeepEqual(body["input"], want) || body["instructions"] != "保持简洁" {
				t.Fatalf("空文本和独立指令应保留，实际 %#v", body)
			}
		}
	})

	t.Run("原生数组保留消息扩展及字符串内容", func(t *testing.T) {
		body := map[string]any{"input": []any{map[string]any{"type": "message", "role": "user", "content": "hi", "name": "alice"}}}
		before, _ := json.Marshal(body)
		dropped, err := StripUnsupportedCodexResponsesFields(body)
		after, _ := json.Marshal(body)
		if err != nil || len(dropped) != 0 || string(before) != string(after) {
			t.Fatalf("不应改写已有数组：err=%v, dropped=%v, body=%s", err, dropped, after)
		}
	})
}

func TestToOpenAIResponsesBodyJSONObjectInputHint(t *testing.T) {
	t.Run("system 含 json 且 input 不含 json 时前置 developer 提示", func(t *testing.T) {
		in := FromOpenAIChat(map[string]any{
			"model":           "dafeiyu",
			"response_format": map[string]any{"type": "json_object"},
			"messages": []any{
				map[string]any{"role": "system", "content": "Always output a valid JSON object."},
				map[string]any{"role": "user", "content": "Say hello"},
			},
		})
		body, err := ToOpenAIResponsesBodyChecked(in, "gpt-6-luna")
		if err != nil {
			t.Fatalf("ToOpenAIResponsesBodyChecked() error = %v", err)
		}
		input, ok := body["input"].([]any)
		if !ok || len(input) != 2 {
			t.Fatalf("input = %#v, want 2 items", body["input"])
		}
		first, _ := input[0].(map[string]any)
		if first["role"] != "developer" || !responsesInputContainsJSON([]any{first}) {
			t.Fatalf("首条应为含 json 的 developer 提示，实际 %#v", first)
		}
		if body["instructions"] != "Always output a valid JSON object." {
			t.Fatalf("instructions 应原样保留，实际 %#v", body["instructions"])
		}
	})

	t.Run("input 已含 json 时不重复插入", func(t *testing.T) {
		in := FromOpenAIChat(map[string]any{
			"model":           "dafeiyu",
			"response_format": map[string]any{"type": "json_object"},
			"messages": []any{
				map[string]any{"role": "system", "content": "Output JSON."},
				map[string]any{"role": "user", "content": "Return json for hello"},
			},
		})
		body, err := ToOpenAIResponsesBodyChecked(in, "gpt-6-luna")
		if err != nil {
			t.Fatalf("ToOpenAIResponsesBodyChecked() error = %v", err)
		}
		input, _ := body["input"].([]any)
		if len(input) != 1 {
			t.Fatalf("input 已含 json 时不应插入额外消息，实际长度 %d", len(input))
		}
	})

	t.Run("system 和 input 都不含 json 时不伪造提示", func(t *testing.T) {
		in := FromOpenAIChat(map[string]any{
			"model":           "dafeiyu",
			"response_format": map[string]any{"type": "json_object"},
			"messages": []any{
				map[string]any{"role": "system", "content": "Be concise."},
				map[string]any{"role": "user", "content": "Say hello"},
			},
		})
		body, err := ToOpenAIResponsesBodyChecked(in, "gpt-6-luna")
		if err != nil {
			t.Fatalf("ToOpenAIResponsesBodyChecked() error = %v", err)
		}
		input, _ := body["input"].([]any)
		if len(input) != 1 {
			t.Fatalf("原请求未提 json 时不应伪造提示，实际长度 %d", len(input))
		}
	})
}

func TestResponsesToolStrictDefault(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra map[string]any
		want  any
	}{
		{"缺省", nil, false},
		{"显式开启", map[string]any{"strict": true}, true},
		{"显式关闭", map[string]any{"strict": false}, false},
		{"显式空值", map[string]any{"strict": nil}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := map[string]any{"name": "lookup", "input_schema": map[string]any{"type": "object"}}
			for k, v := range tc.extra {
				tool[k] = v
			}
			got := canonicalToolsToOpenAIResponses([]any{tool}).([]any)[0].(map[string]any)
			if value, exists := got["strict"]; !exists || value != tc.want {
				t.Fatalf("strict = %#v，预期 %#v", got, tc.want)
			}
			if _, exists := tool["strict"]; exists != (tc.extra != nil) {
				t.Fatal("源工具被修改")
			}
		})
	}
}

func TestChatMaxCompletionTokensFallback(t *testing.T) {
	for _, tc := range []struct {
		name string
		body map[string]any
		want int
	}{
		{"默认", map[string]any{}, DefaultMaxTokens},
		{"兼容字段", map[string]any{"max_completion_tokens": float64(1024)}, 1024},
		{"旧字段优先", map[string]any{"max_tokens": 2048, "max_completion_tokens": 1024}, 2048},
		{"显式零值", map[string]any{"max_tokens": 0, "max_completion_tokens": 1024}, 0},
		{"存在但为空", map[string]any{"max_tokens": nil, "max_completion_tokens": 1024}, DefaultMaxTokens},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := FromOpenAIChat(tc.body).MaxTokens; got != tc.want {
				t.Fatalf("MaxTokens = %d，预期 %d", got, tc.want)
			}
		})
	}
}

func TestChatToolChoiceMapping(t *testing.T) {
	function := map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}}
	for _, tc := range []struct {
		name    string
		choice  any
		want    any
		invalid bool
	}{
		{"自动", "auto", "auto", false},
		{"禁用", "none", "none", false},
		{"必须", "required", "required", false},
		{"任意", "any", "required", false},
		{"自动对象", map[string]any{"type": "auto"}, "auto", false},
		{"禁用对象", map[string]any{"type": "none"}, "none", false},
		{"任意对象", map[string]any{"type": "any"}, "required", false},
		{"必须对象", map[string]any{"type": "required"}, "required", false},
		{"Anthropic工具", map[string]any{"type": "tool", "name": "lookup"}, function, false},
		{"Responses工具", map[string]any{"type": "function", "name": "lookup"}, function, false},
		{"Chat工具", function, function, false},
		{"未知字符串", "other", nil, true},
		{"未知对象", map[string]any{"type": "other"}, nil, true},
		{"缺少名称", map[string]any{"type": "function"}, nil, true},
		{"错误类型", true, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := &Internal{Tools: []any{map[string]any{"name": "lookup"}}, Extra: map[string]any{"tool_choice": tc.choice}}
			body, err := ToOpenAIChatBodyChecked(in, "model")
			if tc.invalid {
				if err == nil {
					t.Fatal("无效选择应拒绝")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			requireJSONEqual(t, tc.want, body["tool_choice"])
		})
	}
}

func TestChatParallelToolCallsMapping(t *testing.T) {
	for _, tc := range []struct {
		name    string
		tools   any
		extra   map[string]any
		want    any
		present bool
	}{
		{"显式开启优先", []any{}, map[string]any{"parallel_tool_calls": true, "tool_choice": map[string]any{"type": "auto", "disable_parallel_tool_use": true}}, true, true},
		{"显式关闭", []any{}, map[string]any{"parallel_tool_calls": false}, false, true},
		{"Anthropic禁用", []any{}, map[string]any{"tool_choice": map[string]any{"type": "auto", "disable_parallel_tool_use": true}}, false, true},
		{"空值回退", []any{}, map[string]any{"parallel_tool_calls": nil, "tool_choice": map[string]any{"type": "auto", "disable_parallel_tool_use": true}}, false, true},
		{"默认不写", []any{}, nil, nil, false},
		{"无工具不写", nil, map[string]any{"parallel_tool_calls": false, "tool_choice": "required"}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := ToOpenAIChatBodyChecked(&Internal{Tools: tc.tools, Extra: tc.extra}, "model")
			if err != nil {
				t.Fatal(err)
			}
			got, present := body["parallel_tool_calls"]
			if present != tc.present || got != tc.want {
				t.Fatalf("parallel_tool_calls = %#v", body)
			}
			if tc.tools == nil && body["tool_choice"] != nil {
				t.Fatal("无工具仍写入选择")
			}
		})
	}
}

func TestInstructionMessagesKeepMiddlePosition(t *testing.T) {
	for _, source := range []string{"chat", "responses", "anthropic"} {
		for _, role := range []string{"system", "developer"} {
			t.Run(source+"/"+role, func(t *testing.T) {
				messages := []any{
					map[string]any{"role": role, "content": "开头"},
					map[string]any{"role": "system", "content": "连续指令"},
					map[string]any{"role": "user", "content": "问题"},
					map[string]any{"role": "assistant", "content": "回答"},
					map[string]any{"role": role, "content": "中途指令"},
					map[string]any{"role": "assistant", "content": "继续"},
				}
				var in *Internal
				switch source {
				case "chat":
					in = FromOpenAIChat(map[string]any{"messages": messages})
				case "responses":
					in = FromOpenAIResponses(map[string]any{"input": messages})
				default:
					in = FromAnthropic(map[string]any{"messages": messages})
				}
				before, _ := json.Marshal(in)
				chat, err := ToOpenAIChatBodyChecked(in, "model")
				if err != nil {
					t.Fatal(err)
				}
				cm := chat["messages"].([]any)
				if len(cm) != 5 {
					t.Fatalf("Chat 消息 = %#v", cm)
				}
				requireJSONEqual(t, map[string]any{"role": "system", "content": "开头\n连续指令"}, cm[0])
				requireJSONEqual(t, map[string]any{"role": "system", "content": "中途指令"}, cm[3])
				anthropic, err := ToAnthropicBodyChecked(in, "model")
				if err != nil {
					t.Fatal(err)
				}
				if anthropic["system"] != "开头\n连续指令" {
					t.Fatalf("系统前缀被中途指令改变：%#v", anthropic)
				}
				am := anthropic["messages"].([]any)
				if len(am) != 4 || am[2].(map[string]any)["role"] != "user" {
					t.Fatalf("Anthropic 消息 = %#v", am)
				}
				if systemTextFromContent(am[2].(map[string]any)["content"]) != "中途指令" {
					t.Fatal("中途指令丢失")
				}
				after, _ := json.Marshal(in)
				if string(before) != string(after) {
					t.Fatal("内部请求被修改")
				}
			})
		}
	}
}

func TestAnthropicMessagesCleanAndMerge(t *testing.T) {
	text := func(s string) any { return map[string]any{"type": "text", "text": s} }
	message := func(role string, content any) any { return map[string]any{"role": role, "content": content} }
	tool := map[string]any{"type": "tool_use", "id": "call", "name": "lookup", "input": map[string]any{}}
	for _, tc := range []struct {
		name     string
		messages []any
		want     []any
	}{
		{"空列表", []any{}, []any{}},
		{"全部为空", []any{message("user", ""), message("assistant", []any{text("")})}, []any{}},
		{"清理与合并", []any{message("user", []any{text(""), text("a")}), message("user", "b"), message("assistant", []any{text(""), tool}), message("assistant", "c"), message("user", "d")}, []any{message("user", []any{text("a"), text("b")}), message("assistant", []any{tool, text("c")}), message("user", []any{text("d")})}},
		{"跨空消息合并", []any{message("user", "a"), message("assistant", ""), message("user", "b")}, []any{message("user", []any{text("a"), text("b")})}},
		{"中途指令合并", []any{message("user", "a"), message("developer", []any{text("b")}), message("user", "c")}, []any{message("user", []any{text("a"), text("b"), text("c")})}},
		{"保留空白", []any{message("user", " ")}, []any{message("user", []any{text(" ")})}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := &Internal{Messages: tc.messages}
			before, _ := json.Marshal(in)
			body, err := ToAnthropicBodyChecked(in, "model")
			if err != nil {
				t.Fatal(err)
			}
			requireJSONEqual(t, tc.want, body["messages"])
			after, _ := json.Marshal(in)
			if string(before) != string(after) {
				t.Fatal("内部消息被清理或合并污染")
			}
		})
	}
}

func TestAnthropicReasoningEffortToOpenAI(t *testing.T) {
	for _, tc := range []struct {
		name     string
		thinking map[string]any
		output   any
		want     string
	}{
		{"关闭", map[string]any{"type": "disabled"}, map[string]any{"effort": "max"}, "none"},
		{"低边界", map[string]any{"type": "enabled", "budget_tokens": 4096}, nil, "low"},
		{"中下边界", map[string]any{"type": "enabled", "budget_tokens": float64(4097)}, nil, "medium"},
		{"中上边界", map[string]any{"type": "enabled", "budget_tokens": 16384}, nil, "medium"},
		{"高", map[string]any{"type": "enabled", "budget_tokens": 16385}, nil, "high"},
		{"自适应默认", map[string]any{"type": "adaptive"}, nil, "medium"},
		{"最大优先", map[string]any{"type": "enabled", "budget_tokens": 1024}, map[string]any{"effort": "max"}, "xhigh"},
		{"低优先", map[string]any{"type": "adaptive"}, map[string]any{"effort": "low"}, "low"},
		{"中优先", map[string]any{"type": "enabled", "budget_tokens": 32768}, map[string]any{"effort": "medium"}, "medium"},
		{"高优先", map[string]any{"type": "adaptive"}, map[string]any{"effort": "high"}, "high"},
		{"超高优先", map[string]any{"type": "adaptive"}, map[string]any{"effort": "xhigh"}, "xhigh"},
		{"省略thinking仅output_config", nil, map[string]any{"effort": "xhigh"}, "xhigh"},
		{"省略thinking低档", nil, map[string]any{"effort": "low"}, "low"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			extra := map[string]any{"output_config": tc.output}
			if tc.thinking != nil {
				extra["thinking"] = tc.thinking
			}
			in := &Internal{Extra: extra}
			chat, err := ToOpenAIChatBodyChecked(in, "model")
			if err != nil {
				t.Fatal(err)
			}
			if chat["reasoning_effort"] != tc.want {
				t.Fatalf("Chat = %#v", chat)
			}
			responses, err := ToOpenAIResponsesBodyChecked(in, "model")
			if err != nil {
				t.Fatal(err)
			}
			requireJSONEqual(t, map[string]any{"effort": tc.want}, responses["reasoning"])
		})
	}
}

func TestOpenAIReasoningEffortToAnthropic(t *testing.T) {
	for _, source := range []string{"chat", "responses"} {
		for _, effort := range []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "unknown", ""} {
			t.Run(source+"/"+effort, func(t *testing.T) {
				extra := map[string]any{}
				if source == "chat" {
					extra["reasoning_effort"] = effort
				} else {
					extra["reasoning"] = map[string]any{"effort": effort}
				}
				body, err := ToAnthropicBodyChecked(&Internal{Extra: extra}, "model")
				if err != nil {
					t.Fatal(err)
				}
				switch effort {
				case "none":
					requireJSONEqual(t, map[string]any{"type": "disabled"}, body["thinking"])
				case "", "unknown":
					if body["thinking"] != nil {
						t.Fatalf("未知档位不应映射：%#v", body)
					}
				default:
					requireJSONEqual(t, map[string]any{"type": "adaptive"}, body["thinking"])
					mapped := effort
					if mapped == "minimal" {
						mapped = "low"
					}
					if mapped == "xhigh" {
						mapped = "max"
					}
					requireJSONEqual(t, map[string]any{"effort": mapped}, body["output_config"])
				}
			})
		}
	}
}

func TestNativeReasoningConfigTakesPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra map[string]any
		want  string
	}{
		{"Chat字段", map[string]any{"thinking": map[string]any{"type": "disabled"}, "reasoning_effort": "high"}, "high"},
		{"Responses字段", map[string]any{"thinking": map[string]any{"type": "disabled"}, "reasoning": map[string]any{"effort": "low"}, "reasoning_effort": "high"}, "low"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := &Internal{Extra: tc.extra}
			before, _ := json.Marshal(in)
			if body := ToOpenAIChatBody(in, "model"); body["reasoning_effort"] != tc.want {
				t.Fatalf("Chat = %#v", body)
			}
			body := ToOpenAIResponsesBody(in, "model")
			requireJSONEqual(t, map[string]any{"effort": tc.want}, body["reasoning"])
			anthropic := ToAnthropicBody(in, "model")
			requireJSONEqual(t, tc.extra["thinking"], anthropic["thinking"])
			after, _ := json.Marshal(in)
			if string(before) != string(after) {
				t.Fatal("原请求被修改")
			}
		})
	}
	for _, thinking := range []any{nil, map[string]any{"type": "enabled", "budget_tokens": 8192}, map[string]any{"type": "adaptive"}} {
		extra := map[string]any{"thinking": thinking, "output_config": map[string]any{"effort": "max"}, "reasoning_effort": "low"}
		body := ToAnthropicBody(&Internal{Extra: extra}, "model")
		requireJSONEqual(t, thinking, body["thinking"])
		requireJSONEqual(t, extra["output_config"], body["output_config"])
	}
}

func TestHoistOnlyLeadingInstructionRun(t *testing.T) {
	message := func(role, text string) any { return map[string]any{"role": role, "content": text} }
	for _, tc := range []struct {
		name         string
		messages     []any
		wantMessages []any
		wantSystem   any
	}{
		{"空消息", nil, nil, "顶层"},
		{"开头连续", []any{message("system", "一"), message("developer", "二"), message("user", "问题")}, []any{message("user", "问题")}, "顶层\n一\n二"},
		{"中途不提升", []any{message("user", "问题"), message("system", "中途")}, []any{message("user", "问题"), message("system", "中途")}, "顶层"},
		{"全部指令", []any{message("developer", "一")}, []any{}, "顶层\n一"},
		{"无效消息终止前缀", []any{false, message("system", "中途")}, []any{false, message("system", "中途")}, "顶层"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			messages, system := hoistInstructionMessages(tc.messages, "顶层")
			requireJSONEqual(t, tc.wantMessages, messages)
			requireJSONEqual(t, tc.wantSystem, system)
		})
	}
}

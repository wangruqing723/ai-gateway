package converter

import (
	"encoding/json"
	"maps"
	"reflect"
	"strings"
	"testing"
)

func mustDataLine(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal SSE payload: %v", err)
	}
	return "data: " + string(encoded)
}

func customToolSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"input": map[string]any{
				"type":        "string",
				"description": "The raw text input for this custom tool.",
			},
		},
		"required": []any{"input"},
	}
}

func TestNormalizeResponsesCustomTools(t *testing.T) {
	cases := []struct {
		name       string
		tools      []any
		wantCustom map[string]bool
		wantSchema map[string]any
		target     string
	}{
		{
			name: "custom tool without parameters receives input schema",
			tools: []any{
				map[string]any{"type": "custom", "name": "apply_patch", "description": "自由文本补丁"},
			},
			wantCustom: map[string]bool{"apply_patch": true},
			wantSchema: customToolSchema(),
			target:     "apply_patch",
		},
		{
			name: "custom tool with explicit parameters keeps them",
			tools: []any{
				map[string]any{
					"type":        "custom",
					"name":        "apply_patch",
					"description": "补丁",
					"parameters":  map[string]any{"type": "object", "properties": map[string]any{"patch": map[string]any{"type": "string"}}},
				},
			},
			wantCustom: map[string]bool{"apply_patch": true},
			wantSchema: map[string]any{"type": "object", "properties": map[string]any{"patch": map[string]any{"type": "string"}}},
			target:     "apply_patch",
		},
		{
			name: "function tools alone leave CustomTools nil",
			tools: []any{
				map[string]any{"type": "function", "name": "read_file", "parameters": map[string]any{"type": "object"}},
			},
			wantCustom: nil,
			wantSchema: map[string]any{"type": "object"},
			target:     "read_file",
		},
		{
			name: "mixed tools record only custom names",
			tools: []any{
				map[string]any{"type": "function", "name": "read_file", "parameters": map[string]any{"type": "object"}},
				map[string]any{"type": "custom", "name": "apply_patch"},
			},
			wantCustom: map[string]bool{"apply_patch": true},
			wantSchema: customToolSchema(),
			target:     "apply_patch",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := FromOpenAIResponses(map[string]any{
				"model": "m",
				"input": []any{},
				"tools": tc.tools,
			})
			if in.Err != nil {
				t.Fatalf("FromOpenAIResponses error: %v", in.Err)
			}
			if !maps.Equal(in.CustomTools, tc.wantCustom) {
				t.Fatalf("CustomTools = %#v, want %#v", in.CustomTools, tc.wantCustom)
			}
			tools, ok := in.Tools.([]any)
			if !ok {
				t.Fatalf("Tools 类型 = %T", in.Tools)
			}
			found := false
			for _, raw := range tools {
				tool, _ := raw.(map[string]any)
				if getString(tool, "name") != tc.target {
					continue
				}
				found = true
				if !reflect.DeepEqual(tool["input_schema"], tc.wantSchema) {
					t.Errorf("input_schema = %#v, want %#v", tool["input_schema"], tc.wantSchema)
				}
			}
			if !found {
				t.Fatalf("未找到目标工具 %q: %#v", tc.target, tools)
			}
		})
	}
}

func TestFromOpenAIResponsesCustomToolCallItems(t *testing.T) {
	cases := []struct {
		name      string
		input     any
		wantInput map[string]any
		wantErr   bool
	}{
		{name: "string input", input: "*** Begin Patch", wantInput: map[string]any{"input": "*** Begin Patch"}},
		{name: "missing input", input: nil, wantInput: map[string]any{"input": ""}},
		{name: "object input preserved", input: map[string]any{"input": "obj text"}, wantInput: map[string]any{"input": "obj text"}},
		{name: "invalid input type", input: 42, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			item := map[string]any{
				"type":    "custom_tool_call",
				"call_id": "call_1",
				"name":    "apply_patch",
			}
			if tc.input != nil {
				item["input"] = tc.input
			}
			in := FromOpenAIResponses(map[string]any{
				"model": "m",
				"input": []any{item, map[string]any{
					"type":    "custom_tool_call_output",
					"call_id": "call_1",
					"output":  "ok",
				}},
				"tools": []any{map[string]any{"type": "custom", "name": "apply_patch"}},
			})
			if tc.wantErr {
				if in.Err == nil {
					t.Fatal("期望 conversion error，但 Err 为 nil")
				}
				return
			}
			if in.Err != nil {
				t.Fatalf("FromOpenAIResponses error: %v", in.Err)
			}
			if len(in.Messages) != 2 {
				t.Fatalf("Messages 数量 = %d, want 2", len(in.Messages))
			}
			assistant, _ := in.Messages[0].(map[string]any)
			blocks, _ := assistant["content"].([]any)
			block, _ := blocks[0].(map[string]any)
			if getString(block, "type") != "tool_use" || getString(block, "name") != "apply_patch" || getString(block, "id") != "call_1" {
				t.Fatalf("tool_use block = %#v", block)
			}
			if !reflect.DeepEqual(block["input"], tc.wantInput) {
				t.Fatalf("tool_use input = %#v, want %#v", block["input"], tc.wantInput)
			}
			user, _ := in.Messages[1].(map[string]any)
			resultBlocks, _ := user["content"].([]any)
			result, _ := resultBlocks[0].(map[string]any)
			if getString(result, "type") != "tool_result" || getString(result, "tool_use_id") != "call_1" || getString(result, "content") != "ok" {
				t.Fatalf("tool_result block = %#v", result)
			}
		})
	}
}

func TestFromOpenAIResponsesCustomToolCallNamespace(t *testing.T) {
	in := FromOpenAIResponses(map[string]any{
		"model": "m",
		"tools": []any{
			map[string]any{"type": "custom", "name": "apply_patch"},
			map[string]any{
				"type": "namespace",
				"name": "ns",
				"tools": []any{
					map[string]any{"type": "function", "name": "apply_patch", "parameters": map[string]any{"type": "object"}},
				},
			},
		},
		"input": []any{
			map[string]any{
				"type":      "custom_tool_call",
				"call_id":   "call_1",
				"name":      "apply_patch",
				"namespace": "ns",
				"input":     "patch",
			},
		},
	})
	if in.Err != nil {
		t.Fatalf("FromOpenAIResponses error: %v", in.Err)
	}
	assistant, _ := in.Messages[0].(map[string]any)
	blocks, _ := assistant["content"].([]any)
	block, _ := blocks[0].(map[string]any)
	if getString(block, "name") != "ns__apply_patch" {
		t.Fatalf("namespace 未展平: %#v", block)
	}
}

func TestCustomToolChoiceMapping(t *testing.T) {
	choice := map[string]any{"type": "custom", "name": "apply_patch"}
	gotChat, err := toolChoiceToOpenAIChat(choice)
	if err != nil {
		t.Fatalf("toolChoiceToOpenAIChat: %v", err)
	}
	wantChat := map[string]any{"type": "function", "function": map[string]any{"name": "apply_patch"}}
	if !reflect.DeepEqual(gotChat, wantChat) {
		t.Errorf("OpenAI Chat tool_choice = %#v, want %#v", gotChat, wantChat)
	}
	gotAnthropic, err := toolChoiceToAnthropic(choice)
	if err != nil {
		t.Fatalf("toolChoiceToAnthropic: %v", err)
	}
	wantAnthropic := map[string]any{"type": "tool", "name": "apply_patch"}
	if !reflect.DeepEqual(gotAnthropic, wantAnthropic) {
		t.Errorf("Anthropic tool_choice = %#v, want %#v", gotAnthropic, wantAnthropic)
	}
	gotResponses, err := toolChoiceToResponses(choice)
	if err != nil {
		t.Fatalf("toolChoiceToResponses: %v", err)
	}
	if !reflect.DeepEqual(gotResponses, choice) {
		t.Errorf("Responses tool_choice = %#v, want %#v", gotResponses, choice)
	}
	gotGemini, err := geminiToolChoiceChecked(choice)
	if err != nil {
		t.Fatalf("geminiToolChoiceChecked: %v", err)
	}
	config, _ := gotGemini["functionCallingConfig"].(map[string]any)
	if getString(config, "mode") != "ANY" || !reflect.DeepEqual(config["allowedFunctionNames"], []any{"apply_patch"}) {
		t.Errorf("Gemini tool_choice = %#v", gotGemini)
	}
}

func TestCustomToolCrossFormatRequestBodies(t *testing.T) {
	body := map[string]any{
		"model": "m",
		"input": []any{
			map[string]any{"type": "custom_tool_call", "call_id": "call_1", "name": "apply_patch", "input": "line1\nline2"},
			map[string]any{"type": "custom_tool_call_output", "call_id": "call_1", "output": "done"},
		},
		"tools":       []any{map[string]any{"type": "custom", "name": "apply_patch", "description": "补丁"}},
		"tool_choice": map[string]any{"type": "custom", "name": "apply_patch"},
	}
	in := FromOpenAIResponses(body)
	if in.Err != nil {
		t.Fatalf("FromOpenAIResponses error: %v", in.Err)
	}

	t.Run("anthropic", func(t *testing.T) {
		got, err := ToAnthropicBodyChecked(in, "claude")
		if err != nil {
			t.Fatalf("ToAnthropicBodyChecked: %v", err)
		}
		tools, _ := got["tools"].([]any)
		tool, _ := tools[0].(map[string]any)
		if !reflect.DeepEqual(tool["input_schema"], customToolSchema()) {
			t.Errorf("anthropic input_schema = %#v", tool["input_schema"])
		}
		if !reflect.DeepEqual(got["tool_choice"], map[string]any{"type": "tool", "name": "apply_patch"}) {
			t.Errorf("anthropic tool_choice = %#v", got["tool_choice"])
		}
		messages, _ := got["messages"].([]any)
		var sawToolUse, sawToolResult bool
		for _, raw := range messages {
			message, _ := raw.(map[string]any)
			blocks, _ := message["content"].([]any)
			for _, rawBlock := range blocks {
				block, _ := rawBlock.(map[string]any)
				switch getString(block, "type") {
				case "tool_use":
					sawToolUse = true
					input, _ := block["input"].(map[string]any)
					if getString(block, "name") != "apply_patch" || getString(input, "input") != "line1\nline2" {
						t.Errorf("anthropic tool_use = %#v", block)
					}
				case "tool_result":
					sawToolResult = true
					if getString(block, "tool_use_id") != "call_1" || getString(block, "content") != "done" {
						t.Errorf("anthropic tool_result = %#v", block)
					}
				}
			}
		}
		if !sawToolUse || !sawToolResult {
			t.Errorf("anthropic messages 缺少 tool_use/tool_result: %#v", messages)
		}
	})

	t.Run("openai-chat", func(t *testing.T) {
		got, err := ToOpenAIChatBodyChecked(in, "gpt")
		if err != nil {
			t.Fatalf("ToOpenAIChatBodyChecked: %v", err)
		}
		tools, _ := got["tools"].([]any)
		tool, _ := tools[0].(map[string]any)
		function, _ := tool["function"].(map[string]any)
		if !reflect.DeepEqual(function["parameters"], customToolSchema()) {
			t.Errorf("chat parameters = %#v", function["parameters"])
		}
		wantChoice := map[string]any{"type": "function", "function": map[string]any{"name": "apply_patch"}}
		if !reflect.DeepEqual(got["tool_choice"], wantChoice) {
			t.Errorf("chat tool_choice = %#v", got["tool_choice"])
		}
		messages, _ := got["messages"].([]any)
		var sawToolCall, sawToolMessage bool
		for _, raw := range messages {
			message, _ := raw.(map[string]any)
			if getString(message, "role") == "tool" {
				sawToolMessage = true
				if getString(message, "tool_call_id") != "call_1" || getString(message, "content") != "done" {
					t.Errorf("chat tool message = %#v", message)
				}
			}
			if calls, ok := message["tool_calls"].([]any); ok {
				for _, rawCall := range calls {
					call, _ := rawCall.(map[string]any)
					fn, _ := call["function"].(map[string]any)
					if getString(fn, "name") != "apply_patch" {
						continue
					}
					sawToolCall = true
					var args map[string]any
					if err := json.Unmarshal([]byte(getString(fn, "arguments")), &args); err != nil {
						t.Fatalf("chat arguments 不是合法 JSON: %v", err)
					}
					if getString(args, "input") != "line1\nline2" {
						t.Errorf("chat arguments = %#v", args)
					}
				}
			}
		}
		if !sawToolCall || !sawToolMessage {
			t.Errorf("chat messages 缺少 tool_calls/tool 消息: %#v", messages)
		}
	})

	t.Run("gemini", func(t *testing.T) {
		got, err := ToGeminiBodyChecked(in, "gemini")
		if err != nil {
			t.Fatalf("ToGeminiBodyChecked: %v", err)
		}
		tools, _ := got["tools"].([]any)
		toolGroup, _ := tools[0].(map[string]any)
		decls, _ := toolGroup["functionDeclarations"].([]any)
		decl, _ := decls[0].(map[string]any)
		if getString(decl, "name") != "apply_patch" || decl["parameters"] == nil {
			t.Errorf("gemini function declaration = %#v", decl)
		}
		config, _ := got["toolConfig"].(map[string]any)
		fc, _ := config["functionCallingConfig"].(map[string]any)
		if getString(fc, "mode") != "ANY" || !reflect.DeepEqual(fc["allowedFunctionNames"], []any{"apply_patch"}) {
			t.Errorf("gemini toolConfig = %#v", got["toolConfig"])
		}
		contents, _ := got["contents"].([]any)
		joined, _ := json.Marshal(contents)
		if !strings.Contains(string(joined), `"input":"line1\nline2"`) && !strings.Contains(string(joined), `"input":"line1\u000aline2"`) {
			// 只做宽松断言：contents 里应出现包装后的 input 字段。
			if !strings.Contains(string(joined), "line1") {
				t.Errorf("gemini contents 缺少 custom input: %s", joined)
			}
		}
	})

	t.Run("responses", func(t *testing.T) {
		got, err := ToOpenAIResponsesBodyChecked(in, "gpt")
		if err != nil {
			t.Fatalf("ToOpenAIResponsesBodyChecked: %v", err)
		}
		if !reflect.DeepEqual(got["tool_choice"], map[string]any{"type": "custom", "name": "apply_patch"}) {
			t.Errorf("responses tool_choice = %#v", got["tool_choice"])
		}
	})
}

func TestRestoreCustomToolCallsNonStreaming(t *testing.T) {
	cases := []struct {
		name        string
		arguments   string
		toolName    string
		customTools map[string]bool
		wantChanged bool
		wantInput   string
		wantType    string
	}{
		{
			name:        "unpacks input field",
			arguments:   `{"input":"hello\nworld"}`,
			toolName:    "apply_patch",
			customTools: map[string]bool{"apply_patch": true},
			wantChanged: true,
			wantInput:   "hello\nworld",
			wantType:    "custom_tool_call",
		},
		{
			name:        "single other string field fallback",
			arguments:   `{"patch":"diff text"}`,
			toolName:    "apply_patch",
			customTools: map[string]bool{"apply_patch": true},
			wantChanged: true,
			wantInput:   "diff text",
			wantType:    "custom_tool_call",
		},
		{
			name:        "invalid json keeps raw arguments",
			arguments:   `{"input": truncated`,
			toolName:    "apply_patch",
			customTools: map[string]bool{"apply_patch": true},
			wantChanged: true,
			wantInput:   `{"input": truncated`,
			wantType:    "custom_tool_call",
		},
		{
			name:        "multiple fields without input keeps raw arguments",
			arguments:   `{"cmd":"ls","path":"/"}`,
			toolName:    "apply_patch",
			customTools: map[string]bool{"apply_patch": true},
			wantChanged: true,
			wantInput:   `{"cmd":"ls","path":"/"}`,
			wantType:    "custom_tool_call",
		},
		{
			name:        "non custom function untouched",
			arguments:   `{"path":"a.go"}`,
			toolName:    "read_file",
			customTools: map[string]bool{"apply_patch": true},
			wantChanged: false,
			wantInput:   "",
			wantType:    "function_call",
		},
		{
			name:        "empty custom tools noop",
			arguments:   `{"input":"x"}`,
			toolName:    "apply_patch",
			customTools: nil,
			wantChanged: false,
			wantInput:   "",
			wantType:    "function_call",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			item := map[string]any{
				"type":      "function_call",
				"call_id":   "call_1",
				"name":      tc.toolName,
				"arguments": tc.arguments,
			}
			response := map[string]any{"output": []any{item}}
			changed := RestoreCustomToolCalls(response, tc.customTools)
			if changed != tc.wantChanged {
				t.Fatalf("changed = %v, want %v", changed, tc.wantChanged)
			}
			if getString(item, "type") != tc.wantType {
				t.Errorf("type = %q, want %q", getString(item, "type"), tc.wantType)
			}
			if tc.wantChanged {
				if getString(item, "input") != tc.wantInput {
					t.Errorf("input = %q, want %q", getString(item, "input"), tc.wantInput)
				}
				if _, exists := item["arguments"]; exists {
					t.Errorf("arguments 字段未删除: %#v", item)
				}
			} else if _, exists := item["arguments"]; !exists {
				t.Errorf("未命中项不应删除 arguments: %#v", item)
			}
		})
	}
}

func TestRestoreCustomToolCallsWithNamespace(t *testing.T) {
	item := map[string]any{
		"type":      "function_call",
		"call_id":   "call_1",
		"name":      "ns__apply_patch",
		"arguments": `{"input":"patch body"}`,
	}
	response := map[string]any{"output": []any{item}}
	customTools := map[string]bool{"ns__apply_patch": true}
	owners := map[string]NamespacedName{
		"ns__apply_patch": {Namespace: "ns", Name: "apply_patch"},
	}
	if !RestoreCustomToolCalls(response, customTools) {
		t.Fatal("RestoreCustomToolCalls 应报告改动")
	}
	if !RestoreNamespacedCalls(response, owners) {
		t.Fatal("RestoreNamespacedCalls 应识别 custom_tool_call")
	}
	if getString(item, "type") != "custom_tool_call" ||
		getString(item, "name") != "apply_patch" ||
		getString(item, "namespace") != "ns" ||
		getString(item, "input") != "patch body" {
		t.Fatalf("还原结果 = %#v", item)
	}
	if _, exists := item["arguments"]; exists {
		t.Fatalf("arguments 应被删除: %#v", item)
	}
}

func assertCustomToolStream(t *testing.T, events []capturedSSE, wantInput string) {
	t.Helper()
	var sawAdded, sawDelta, sawDone, sawItemDone, sawCompleted bool
	lastSeq := -1
	for _, ev := range events {
		if rawSeq, ok := ev.data["sequence_number"]; ok {
			seq := valueIndex(rawSeq)
			if seq <= lastSeq {
				t.Errorf("sequence_number 非严格递增: %d after %d (event=%s)", seq, lastSeq, ev.event)
			}
			lastSeq = seq
		}
		if strings.HasPrefix(ev.event, "response.function_call_arguments.") {
			t.Errorf("不应再向客户端发出 function_call 参数事件: %s %#v", ev.event, ev.data)
		}
		switch ev.event {
		case "response.output_item.added":
			item, _ := ev.data["item"].(map[string]any)
			if getString(item, "type") != "custom_tool_call" {
				continue
			}
			sawAdded = true
			if getString(item, "input") != "" {
				t.Errorf("added item.input = %q, want empty", getString(item, "input"))
			}
			if _, exists := item["arguments"]; exists {
				t.Errorf("added item 不应带 arguments: %#v", item)
			}
		case "response.custom_tool_call_input.delta":
			sawDelta = true
			if getString(ev.data, "delta") != wantInput {
				t.Errorf("custom delta = %q, want %q", getString(ev.data, "delta"), wantInput)
			}
			if getString(ev.data, "item_id") == "" {
				t.Errorf("custom delta 缺少 item_id: %#v", ev.data)
			}
		case "response.custom_tool_call_input.done":
			sawDone = true
			if getString(ev.data, "input") != wantInput {
				t.Errorf("custom done input = %q, want %q", getString(ev.data, "input"), wantInput)
			}
		case "response.output_item.done":
			item, _ := ev.data["item"].(map[string]any)
			if getString(item, "type") != "custom_tool_call" {
				continue
			}
			sawItemDone = true
			if getString(item, "input") != wantInput {
				t.Errorf("done item.input = %q, want %q", getString(item, "input"), wantInput)
			}
			if _, exists := item["arguments"]; exists {
				t.Errorf("done item 不应带 arguments: %#v", item)
			}
		case "response.completed":
			response, _ := ev.data["response"].(map[string]any)
			output, _ := response["output"].([]any)
			for _, raw := range output {
				item, _ := raw.(map[string]any)
				if getString(item, "type") != "custom_tool_call" {
					continue
				}
				sawCompleted = true
				if getString(item, "input") != wantInput {
					t.Errorf("completed item.input = %q, want %q", getString(item, "input"), wantInput)
				}
				if _, exists := item["arguments"]; exists {
					t.Errorf("completed item 不应带 arguments: %#v", item)
				}
			}
		}
	}
	if !sawAdded || !sawDelta || !sawDone || !sawItemDone || !sawCompleted {
		t.Fatalf("custom 生命周期事件不完整: added=%v delta=%v done=%v itemDone=%v completed=%v",
			sawAdded, sawDelta, sawDone, sawItemDone, sawCompleted)
	}
}

func TestWithCustomToolRestoreStreaming(t *testing.T) {
	customTools := map[string]bool{"apply_patch": true}

	t.Run("anthropic to responses", func(t *testing.T) {
		inner := NewStreamTransformer("anthropic", "openai-responses")
		transformer := WithCustomToolRestore(inner, customTools)
		lines := []string{
			mustDataLine(t, map[string]any{"type": "message_start", "message": map[string]any{"model": "claude"}}),
			mustDataLine(t, map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "tool_use", "id": "toolu_1", "name": "apply_patch", "input": map[string]any{}}}),
			mustDataLine(t, map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "input_json_delta", "partial_json": `{"input":"line1\n`}}),
			mustDataLine(t, map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "input_json_delta", "partial_json": `line2"}`}}),
			mustDataLine(t, map[string]any{"type": "content_block_stop", "index": 0}),
			mustDataLine(t, map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "tool_use"}}),
			mustDataLine(t, map[string]any{"type": "message_stop"}),
		}
		out := transformAll(t, transformer, lines...)
		events := captureEvents(t, out)
		assertCustomToolStream(t, events, "line1\nline2")
	})

	t.Run("openai chat to responses", func(t *testing.T) {
		chunk := func(delta map[string]any, finish any) string {
			return mustDataLine(t, map[string]any{
				"id":      "c1",
				"object":  "chat.completion.chunk",
				"model":   "m",
				"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
			})
		}
		lines := []string{
			chunk(map[string]any{"tool_calls": []any{map[string]any{
				"index": 0, "id": "call_1", "type": "function",
				"function": map[string]any{"name": "apply_patch", "arguments": ""},
			}}}, nil),
			chunk(map[string]any{"tool_calls": []any{map[string]any{
				"index":    0,
				"function": map[string]any{"arguments": `{"input":"hel`},
			}}}, nil),
			chunk(map[string]any{"tool_calls": []any{map[string]any{
				"index":    0,
				"function": map[string]any{"arguments": `lo"}`},
			}}}, nil),
			chunk(map[string]any{}, "tool_calls"),
			"data: [DONE]",
		}
		inner := NewStreamTransformer("openai", "openai-responses")
		transformer := WithCustomToolRestore(inner, customTools)
		out := transformAll(t, transformer, lines...)
		events := captureEvents(t, out)
		assertCustomToolStream(t, events, "hello")
	})

	t.Run("delta without arguments done falls back at item done", func(t *testing.T) {
		inner := NewStreamTransformer("openai-responses", "openai-responses")
		transformer := WithCustomToolRestore(inner, customTools)
		lines := []string{
			mustDataLine(t, map[string]any{
				"type": "response.output_item.added", "output_index": 0, "sequence_number": 0,
				"item": map[string]any{"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "apply_patch", "arguments": "", "status": "in_progress"},
			}),
			mustDataLine(t, map[string]any{
				"type": "response.function_call_arguments.delta", "item_id": "fc_1", "output_index": 0,
				"sequence_number": 1, "delta": `{"input":"partial`,
			}),
			mustDataLine(t, map[string]any{
				"type": "response.output_item.done", "output_index": 0, "sequence_number": 2,
				"item": map[string]any{"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "apply_patch", "arguments": `{"input":"from item done"}`, "status": "completed"},
			}),
		}
		out := transformAll(t, transformer, lines...)
		events := captureEvents(t, out)
		var deltas, dones int
		var finalItem map[string]any
		for _, ev := range events {
			switch ev.event {
			case "response.custom_tool_call_input.delta":
				deltas++
				if getString(ev.data, "delta") != "from item done" {
					t.Errorf("补发 delta = %q", getString(ev.data, "delta"))
				}
			case "response.custom_tool_call_input.done":
				dones++
				if getString(ev.data, "input") != "from item done" {
					t.Errorf("补发 done input = %q", getString(ev.data, "input"))
				}
			case "response.output_item.done":
				finalItem, _ = ev.data["item"].(map[string]any)
			}
		}
		if deltas != 1 || dones != 1 {
			t.Fatalf("补发事件次数 = delta %d done %d, want 1/1", deltas, dones)
		}
		if getString(finalItem, "type") != "custom_tool_call" || getString(finalItem, "input") != "from item done" {
			t.Fatalf("output_item.done 未改写: %#v", finalItem)
		}
	})

	t.Run("combined with namespace restore", func(t *testing.T) {
		inner := NewStreamTransformer("openai-responses", "openai-responses")
		custom := map[string]bool{"ns__apply_patch": true}
		owners := map[string]NamespacedName{"ns__apply_patch": {Namespace: "ns", Name: "apply_patch"}}
		transformer := WithNamespaceRestore(WithCustomToolRestore(inner, custom), owners)
		lines := []string{
			mustDataLine(t, map[string]any{
				"type": "response.output_item.added", "output_index": 0, "sequence_number": 0,
				"item": map[string]any{"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "ns__apply_patch", "arguments": "", "status": "in_progress"},
			}),
			mustDataLine(t, map[string]any{
				"type": "response.function_call_arguments.done", "item_id": "fc_1", "output_index": 0,
				"sequence_number": 1, "arguments": `{"input":"ns text"}`,
			}),
			mustDataLine(t, map[string]any{
				"type": "response.output_item.done", "output_index": 0, "sequence_number": 2,
				"item": map[string]any{"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "ns__apply_patch", "arguments": `{"input":"ns text"}`, "status": "completed"},
			}),
			mustDataLine(t, map[string]any{
				"type": "response.completed", "sequence_number": 3,
				"response": map[string]any{
					"id": "resp_1", "status": "completed",
					"output": []any{map[string]any{"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "ns__apply_patch", "arguments": `{"input":"ns text"}`, "status": "completed"}},
				},
			}),
		}
		out := transformAll(t, transformer, lines...)
		events := captureEvents(t, out)
		var sawAdded, sawDone, sawCompleted bool
		for _, ev := range events {
			switch ev.event {
			case "response.output_item.added":
				item, _ := ev.data["item"].(map[string]any)
				if getString(item, "type") == "custom_tool_call" {
					sawAdded = true
					if getString(item, "name") != "apply_patch" || getString(item, "namespace") != "ns" {
						t.Errorf("added item 名称未还原: %#v", item)
					}
				}
			case "response.output_item.done":
				item, _ := ev.data["item"].(map[string]any)
				if getString(item, "type") == "custom_tool_call" {
					sawDone = true
					if getString(item, "name") != "apply_patch" || getString(item, "namespace") != "ns" || getString(item, "input") != "ns text" {
						t.Errorf("done item = %#v", item)
					}
				}
			case "response.completed":
				response, _ := ev.data["response"].(map[string]any)
				output, _ := response["output"].([]any)
				for _, raw := range output {
					item, _ := raw.(map[string]any)
					if getString(item, "type") == "custom_tool_call" {
						sawCompleted = true
						if getString(item, "name") != "apply_patch" || getString(item, "namespace") != "ns" || getString(item, "input") != "ns text" {
							t.Errorf("completed item = %#v", item)
						}
					}
				}
			}
		}
		if !sawAdded || !sawDone || !sawCompleted {
			t.Fatalf("namespace 组合还原不完整: added=%v done=%v completed=%v", sawAdded, sawDone, sawCompleted)
		}
	})

	t.Run("empty map returns inner", func(t *testing.T) {
		inner := NewStreamTransformer("anthropic", "openai-responses")
		if WithCustomToolRestore(inner, nil) != inner {
			t.Fatal("空映射应原样返回 inner")
		}
	})

	t.Run("passthrough unwrap", func(t *testing.T) {
		inner := NewStreamTransformer("openai-responses", "openai-responses")
		transformer := WithCustomToolRestore(inner, customTools)
		if !IsPassthroughTransformer(transformer) {
			t.Fatal("IsPassthroughTransformer 应剥开 customToolRestorer")
		}
		combined := WithNamespaceRestore(WithCustomToolRestore(inner, customTools), map[string]NamespacedName{
			"ns__t": {Namespace: "ns", Name: "t"},
		})
		if !IsPassthroughTransformer(combined) {
			t.Fatal("IsPassthroughTransformer 应剥开多层装饰器")
		}
	})

	t.Run("forwards optional interfaces", func(t *testing.T) {
		inner := NewStreamTransformer("anthropic", "openai-responses")
		transformer := WithCustomToolRestore(inner, customTools)
		transformAll(t, transformer,
			`data: {"type":"message_start","message":{"model":"m"}}`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"s1"}}`,
		)
		if StreamError(transformer) == nil {
			t.Fatal("Err() 未透传内层错误")
		}
		if len(StreamFailure(transformer)) == 0 {
			t.Fatal("Failure() 未透传内层失败终态")
		}
		if StreamCompleted(transformer) {
			t.Fatal("Completed() 应为 false")
		}

		fresh := WithCustomToolRestore(NewStreamTransformer("anthropic", "openai-responses"), customTools)
		transformAll(t, fresh, `data: {"type":"message_start","message":{"model":"m"}}`)
		if len(AbortStream(fresh, "upstream_error", "boom")) == 0 {
			t.Fatal("Abort() 未透传内层失败终态")
		}

		done := WithCustomToolRestore(NewStreamTransformer("anthropic", "openai-responses"), customTools)
		transformAll(t, done,
			`data: {"type":"message_start","message":{"model":"m"}}`,
			`data: {"type":"message_stop"}`,
		)
		if !StreamCompleted(done) {
			t.Fatal("Completed() 应透传内层成功终态")
		}
	})
}

func TestSynthesizeSSECustomToolCall(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		wantDelta bool
	}{
		{name: "non empty input emits delta", input: "*** Begin Patch", wantDelta: true},
		{name: "empty input skips delta", input: "", wantDelta: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := map[string]any{
				"id":     "resp_1",
				"model":  "m",
				"status": "completed",
				"output": []any{map[string]any{
					"type": "custom_tool_call", "id": "ctc_1", "call_id": "call_1",
					"name": "apply_patch", "input": tc.input, "status": "completed",
				}},
			}
			chunks := SynthesizeSSE(resp, "openai-responses")
			events, payloads, _ := parseSSEEvents(t, chunks)
			byType := map[string]map[string]any{}
			for i, event := range events {
				byType[event] = payloads[i]
			}
			added, ok := byType["response.output_item.added"]
			if !ok {
				t.Fatalf("缺少 output_item.added: %v", events)
			}
			addedItem, _ := added["item"].(map[string]any)
			if getString(addedItem, "type") != "custom_tool_call" || getString(addedItem, "input") != "" || getString(addedItem, "status") != "in_progress" {
				t.Errorf("added item = %#v", addedItem)
			}
			done, ok := byType["response.custom_tool_call_input.done"]
			if !ok {
				t.Fatalf("缺少 custom_tool_call_input.done: %v", events)
			}
			if getString(done, "input") != tc.input {
				t.Errorf("input.done input = %q, want %q", getString(done, "input"), tc.input)
			}
			if tc.wantDelta {
				delta, ok := byType["response.custom_tool_call_input.delta"]
				if !ok || getString(delta, "delta") != tc.input {
					t.Errorf("custom_tool_call_input.delta = %#v", delta)
				}
			} else if _, ok := byType["response.custom_tool_call_input.delta"]; ok {
				t.Errorf("空 input 不应发出 delta 事件")
			}
			itemDone, ok := byType["response.output_item.done"]
			if !ok {
				t.Fatalf("缺少 output_item.done: %v", events)
			}
			item, _ := itemDone["item"].(map[string]any)
			if getString(item, "type") != "custom_tool_call" || getString(item, "input") != tc.input {
				t.Errorf("done item = %#v", item)
			}
			lastSeq := -1
			for _, event := range events {
				payload := byType[event]
				seq := valueIndex(payload["sequence_number"])
				if seq <= lastSeq {
					t.Errorf("sequence_number 非严格递增: %d after %d", seq, lastSeq)
				}
				lastSeq = seq
			}
		})
	}
}

func TestResponsesCustomToolCallReverseConversion(t *testing.T) {
	data := map[string]any{
		"id":     "resp_1",
		"model":  "m",
		"status": "completed",
		"output": []any{map[string]any{
			"type": "custom_tool_call", "id": "ctc_1", "call_id": "call_1",
			"name": "apply_patch", "input": "hello\nworld",
		}},
	}

	t.Run("non streaming to chat", func(t *testing.T) {
		converted, err := ConvertOpenAIResponsesResponseChecked(data, "openai-chat", "m")
		if err != nil {
			t.Fatalf("ConvertOpenAIResponsesResponseChecked: %v", err)
		}
		choice := firstChoice(converted)
		message, _ := choice["message"].(map[string]any)
		calls, _ := message["tool_calls"].([]any)
		if len(calls) != 1 {
			t.Fatalf("tool_calls = %#v", calls)
		}
		call, _ := calls[0].(map[string]any)
		fn, _ := call["function"].(map[string]any)
		if getString(fn, "name") != "apply_patch" {
			t.Errorf("function name = %q", getString(fn, "name"))
		}
		var args map[string]any
		if err := json.Unmarshal([]byte(getString(fn, "arguments")), &args); err != nil {
			t.Fatalf("arguments 不是合法 JSON: %v", err)
		}
		if getString(args, "input") != "hello\nworld" {
			t.Errorf("arguments = %#v", args)
		}
	})

	t.Run("non streaming to anthropic", func(t *testing.T) {
		converted, err := ConvertOpenAIResponsesResponseChecked(data, "anthropic", "m")
		if err != nil {
			t.Fatalf("ConvertOpenAIResponsesResponseChecked: %v", err)
		}
		content, _ := converted["content"].([]any)
		if len(content) != 1 {
			t.Fatalf("content = %#v", content)
		}
		block, _ := content[0].(map[string]any)
		if getString(block, "type") != "tool_use" || getString(block, "name") != "apply_patch" {
			t.Fatalf("block = %#v", block)
		}
		input, _ := block["input"].(map[string]any)
		if getString(input, "input") != "hello\nworld" {
			t.Errorf("input = %#v", input)
		}
		if getString(converted, "stop_reason") != "tool_use" {
			t.Errorf("stop_reason = %q", getString(converted, "stop_reason"))
		}
	})

	streamLines := func(includeDelta bool) []string {
		lines := []string{
			mustDataLine(t, map[string]any{
				"type": "response.output_item.added", "output_index": 0,
				"item": map[string]any{"type": "custom_tool_call", "id": "ctc_1", "call_id": "call_1", "name": "apply_patch", "input": ""},
			}),
		}
		if includeDelta {
			lines = append(lines,
				mustDataLine(t, map[string]any{
					"type": "response.custom_tool_call_input.delta", "output_index": 0, "item_id": "ctc_1", "delta": "hel",
				}),
				mustDataLine(t, map[string]any{
					"type": "response.custom_tool_call_input.delta", "output_index": 0, "item_id": "ctc_1", "delta": "lo",
				}),
				mustDataLine(t, map[string]any{
					"type": "response.custom_tool_call_input.done", "output_index": 0, "item_id": "ctc_1", "input": "hello",
				}),
			)
		}
		lines = append(lines,
			mustDataLine(t, map[string]any{
				"type": "response.output_item.done", "output_index": 0,
				"item": map[string]any{"type": "custom_tool_call", "id": "ctc_1", "call_id": "call_1", "name": "apply_patch", "input": "hello"},
			}),
			mustDataLine(t, map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id": "resp_1", "status": "completed",
					"output": []any{map[string]any{"type": "custom_tool_call", "id": "ctc_1", "call_id": "call_1", "name": "apply_patch", "input": "hello"}},
					"usage":  map[string]any{"input_tokens": 1, "output_tokens": 1},
				},
			}),
		)
		return lines
	}

	for _, includeDelta := range []bool{true, false} {
		name := "streaming with delta events"
		if !includeDelta {
			name = "streaming with item done only"
		}

		t.Run(name+"/chat", func(t *testing.T) {
			transformer := NewStreamTransformer("openai-responses", "openai-chat")
			out := transformAll(t, transformer, streamLines(includeDelta)...)
			if err := StreamError(transformer); err != nil {
				t.Fatalf("stream error: %v", err)
			}
			var arguments strings.Builder
			var finish string
			for _, chunk := range captureChatChunks(t, out) {
				choices, _ := chunk["choices"].([]any)
				for _, rawChoice := range choices {
					choice, _ := rawChoice.(map[string]any)
					delta, _ := choice["delta"].(map[string]any)
					callList, _ := delta["tool_calls"].([]any)
					for _, rawCall := range callList {
						call, _ := rawCall.(map[string]any)
						fn, _ := call["function"].(map[string]any)
						arguments.WriteString(getString(fn, "arguments"))
					}
					if reason, ok := choice["finish_reason"].(string); ok && reason != "" {
						finish = reason
					}
				}
			}
			if arguments.String() != `{"input":"hello"}` {
				t.Errorf("chat tool arguments = %q", arguments.String())
			}
			if finish != "tool_calls" {
				t.Errorf("finish_reason = %q, want tool_calls", finish)
			}
		})

		t.Run(name+"/anthropic", func(t *testing.T) {
			transformer := NewStreamTransformer("openai-responses", "anthropic")
			out := transformAll(t, transformer, streamLines(includeDelta)...)
			if err := StreamError(transformer); err != nil {
				t.Fatalf("stream error: %v", err)
			}
			events := captureEvents(t, out)
			var partial strings.Builder
			var toolName, stopReason string
			for _, ev := range events {
				switch ev.event {
				case "content_block_start":
					block, _ := ev.data["content_block"].(map[string]any)
					if getString(block, "type") == "tool_use" {
						toolName = getString(block, "name")
					}
				case "content_block_delta":
					delta, _ := ev.data["delta"].(map[string]any)
					if getString(delta, "type") == "input_json_delta" {
						partial.WriteString(getString(delta, "partial_json"))
					}
				case "message_delta":
					delta, _ := ev.data["delta"].(map[string]any)
					stopReason = getString(delta, "stop_reason")
				}
			}
			if toolName != "apply_patch" {
				t.Errorf("tool name = %q", toolName)
			}
			if partial.String() != `{"input":"hello"}` {
				t.Errorf("anthropic partial_json = %q", partial.String())
			}
			if stopReason != "tool_use" {
				t.Errorf("stop_reason = %q", stopReason)
			}
		})
	}
}

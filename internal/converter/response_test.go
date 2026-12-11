package converter

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCacheUsageThreeBucketsNonStream(t *testing.T) {
	for _, source := range []string{"openai-chat", "openai-responses"} {
		for _, cacheField := range []string{"details", "cache_read_input_tokens", "prompt_cache_hit_tokens"} {
			t.Run(source+"/"+cacheField, func(t *testing.T) {
				inputKey, outputKey, detailsKey := "prompt_tokens", "completion_tokens", "prompt_tokens_details"
				data := map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": "回答"}}}}
				if source == "openai-responses" {
					inputKey, outputKey, detailsKey = "input_tokens", "output_tokens", "input_tokens_details"
					data = map[string]any{"status": "completed", "output": []any{}}
				}
				usage := map[string]any{inputKey: 100, outputKey: 9, "cache_creation_input_tokens": 20}
				if cacheField == "details" {
					usage[detailsKey] = map[string]any{"cached_tokens": 30}
					usage["cache_read_input_tokens"] = 10
				} else {
					usage[detailsKey] = map[string]any{"cached_tokens": 0}
					usage[cacheField] = 30
				}
				data["usage"] = usage
				var result map[string]any
				var err error
				if source == "openai-chat" {
					result, err = ConvertOpenAIChatResponseChecked(data, "anthropic", "m")
				} else {
					result, err = ConvertOpenAIResponsesResponseChecked(data, "anthropic", "m")
				}
				if err != nil {
					t.Fatal(err)
				}
				got := result["usage"].(map[string]any)
				if got["input_tokens"] != 50 || got["cache_read_input_tokens"] != 30 || got["cache_creation_input_tokens"] != 20 || got["output_tokens"] != 9 {
					t.Fatalf("缓存三桶不守恒：%#v", got)
				}
				for _, target := range []string{"openai-chat", "openai-responses"} {
					restored, err := ConvertAnthropicResponseChecked(result, target, "m")
					if err != nil {
						t.Fatal(err)
					}
					key, details := "prompt_tokens", "prompt_tokens_details"
					if target == "openai-responses" {
						key, details = "input_tokens", "input_tokens_details"
					}
					u := restored["usage"].(map[string]any)
					if u[key] != 100 || u["total_tokens"] != 109 || u[details].(map[string]any)["cached_tokens"] != 30 {
						t.Fatalf("反向用量：%#v", u)
					}
				}
			})
		}
	}
}

func TestNonStreamCacheUsageClampAndCreationOnly(t *testing.T) {
	for _, tc := range []struct{ total, cached, created, fresh int }{
		{100, 0, 20, 80},
		{10, 30, 20, 0},
		{100, 0, 0, 100},
	} {
		usage := openAIUsageToAnthropic(map[string]any{"prompt_tokens": tc.total, "prompt_cache_hit_tokens": tc.cached, "cache_creation_input_tokens": tc.created}, "prompt_tokens", "completion_tokens", "prompt_tokens_details")
		if usage["input_tokens"] != tc.fresh {
			t.Fatalf("新输入下界：%#v", usage)
		}
		_, hasCache := usage["cache_read_input_tokens"]
		_, hasCreation := usage["cache_creation_input_tokens"]
		if hasCache != (tc.cached > 0 || tc.created > 0) || hasCreation != hasCache {
			t.Fatalf("缓存字段存在性：%#v", usage)
		}
	}
}

func TestResponsesIncompleteContentFilter(t *testing.T) {
	for _, reason := range []string{"content_filter", "max_output_tokens", ""} {
		data := map[string]any{"status": "incomplete", "incomplete_details": map[string]any{"reason": reason}, "output": []any{}}
		result, err := responsesToOpenAIChatResponse(data, "m")
		if err != nil {
			t.Fatal(err)
		}
		want := "length"
		if reason == "content_filter" {
			want = reason
		}
		if firstChoice(result)["finish_reason"] != want {
			t.Fatalf("结束原因：%#v", result)
		}
	}
}

func TestChatThirdPartyReasoningNonStream(t *testing.T) {
	for _, tc := range []struct{ content, reasoning, primary, want string }{
		{"回答", "兼容思考", "", "兼容思考"},
		{"回答", "兼容思考", "优先思考", "优先思考"},
		{" \n<think>标签思考</think>回答", "", "", "标签思考"},
		{"<thinking>标签思考</thinking>回答", "", "", "标签思考"},
	} {
		data := map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": tc.content, "reasoning": tc.reasoning, "reasoning_content": tc.primary}}}}
		result, err := openAIChatToResponsesResponse(data, "m")
		if err != nil {
			t.Fatal(err)
		}
		output := result["output"].([]any)
		if responsesSummaryText(output[0].(map[string]any)) != tc.want {
			t.Fatalf("推理内容：%#v", output)
		}
		anthropic, err := openAIChatToAnthropicResponse(data, "m")
		if err != nil {
			t.Fatal(err)
		}
		if text := extractText(anthropic["content"].([]any)); text != "回答" {
			t.Fatalf("正文混入思考：%q", text)
		}
	}
	for _, text := range []string{"正文<think>思考</think>", "<think>未闭合"} {
		if _, answer, ok := splitLeadingThinkBlock(text); ok || answer != text {
			t.Fatalf("错误拆分：%q", text)
		}
	}
	data := map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": "<think>思考</think>", "tool_calls": []any{map[string]any{"id": "c", "type": "function", "function": map[string]any{"name": "f", "arguments": "{}"}}}}}}}
	result, err := openAIChatToAnthropicResponse(data, "m")
	if err != nil {
		t.Fatal(err)
	}
	if content := result["content"].([]any); len(content) != 1 || content[0].(map[string]any)["type"] != "tool_use" {
		t.Fatalf("多余空正文：%#v", content)
	}
}

func TestNonStreamTruncationReasonMappings(t *testing.T) {
	anthropic := map[string]any{
		"model": "claude-upstream", "content": []any{map[string]any{"type": "text", "text": "partial"}},
		"stop_reason": "max_tokens", "usage": map[string]any{"input_tokens": 1, "output_tokens": 2},
	}
	chat := ConvertAnthropicResponse(anthropic, "openai-chat", "client-model")
	if got := firstChoice(chat)["finish_reason"]; got != "length" {
		t.Fatalf("Anthropic max_tokens -> Chat finish_reason = %#v, want length", got)
	}
	assertIncompleteResponse(t, ConvertAnthropicResponse(anthropic, "openai-responses", "client-model"))

	openAI := map[string]any{
		"model": "gpt-upstream",
		"choices": []any{map[string]any{
			"message": map[string]any{"role": "assistant", "content": "partial"}, "finish_reason": "length",
		}},
		"usage": map[string]any{"prompt_tokens": 1, "completion_tokens": 2},
	}
	converted := ConvertOpenAIChatResponse(openAI, "anthropic", "client-model")
	if got := converted["stop_reason"]; got != "max_tokens" {
		t.Fatalf("Chat length -> Anthropic stop_reason = %#v, want max_tokens", got)
	}
	assertIncompleteResponse(t, ConvertOpenAIChatResponse(openAI, "openai-responses", "client-model"))
}

func TestResponsesUpstreamResponseMapsToChatAndAnthropic(t *testing.T) {
	responses := map[string]any{
		"id": "resp_upstream", "created_at": float64(123), "model": "gpt-upstream", "status": "completed",
		"output": []any{
			map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "Checking."}}},
			map[string]any{"type": "function_call", "call_id": "call_weather", "name": "weather", "arguments": `{"city":"Paris"}`},
		},
		"usage": map[string]any{"input_tokens": 3, "output_tokens": 5},
	}
	chat, err := ConvertOpenAIResponsesResponseChecked(responses, "openai-chat", "client-model")
	if err != nil {
		t.Fatal(err)
	}
	choice := firstChoice(chat)
	if choice["finish_reason"] != "tool_calls" {
		t.Fatalf("finish reason = %#v", choice["finish_reason"])
	}
	message, _ := choice["message"].(map[string]any)
	if message["content"] != "Checking." {
		t.Fatalf("chat message = %#v", message)
	}
	calls, _ := message["tool_calls"].([]any)
	call, _ := calls[0].(map[string]any)
	if call["id"] != "call_weather" {
		t.Fatalf("chat tool call = %#v", call)
	}

	anthropic, err := ConvertOpenAIResponsesResponseChecked(responses, "anthropic", "client-model")
	if err != nil {
		t.Fatal(err)
	}
	if anthropic["stop_reason"] != "tool_use" {
		t.Fatalf("anthropic stop reason = %#v", anthropic["stop_reason"])
	}
	content, _ := anthropic["content"].([]any)
	if len(content) != 2 {
		t.Fatalf("anthropic content = %#v", content)
	}
}

func TestResponsesReasoningOutputItemIsIgnored(t *testing.T) {
	responses := map[string]any{
		"id": "resp_upstream", "created_at": float64(123), "model": "gpt-upstream", "status": "completed",
		"output": []any{
			map[string]any{"type": "reasoning", "id": "rs_1", "summary": []any{map[string]any{"type": "summary_text", "text": "内部推理"}}},
			map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "保留的回答"}}},
		},
		"usage": map[string]any{"input_tokens": 3, "output_tokens": 5},
	}

	chat, err := ConvertOpenAIResponsesResponseChecked(responses, "openai-chat", "client-model")
	if err != nil {
		t.Fatalf("转换为 Chat 失败：%v", err)
	}
	message, _ := firstChoice(chat)["message"].(map[string]any)
	if message["content"] != "保留的回答" {
		t.Fatalf("Chat 文本 = %#v", message["content"])
	}
	usage, _ := chat["usage"].(map[string]any)
	if usage["prompt_tokens"] != 3 || usage["completion_tokens"] != 5 {
		t.Fatalf("Chat usage = %#v", usage)
	}

	anthropic, err := ConvertOpenAIResponsesResponseChecked(responses, "anthropic", "client-model")
	if err != nil {
		t.Fatalf("转换为 Anthropic 失败：%v", err)
	}
	content, _ := anthropic["content"].([]any)
	if len(content) != 1 || getString(content[0].(map[string]any), "text") != "保留的回答" {
		t.Fatalf("Anthropic content = %#v", content)
	}
	anthropicUsage, _ := anthropic["usage"].(map[string]any)
	if anthropicUsage["input_tokens"] != 3 || anthropicUsage["output_tokens"] != 5 {
		t.Fatalf("Anthropic usage = %#v", anthropicUsage)
	}
}

func TestResponsesUpstreamIncompleteMapsToLength(t *testing.T) {
	responses := map[string]any{
		"status": "incomplete", "output": []any{map[string]any{
			"type": "message", "content": []any{map[string]any{"type": "output_text", "text": "partial"}},
		}},
	}
	chat, err := ConvertOpenAIResponsesResponseChecked(responses, "openai-chat", "client-model")
	if err != nil {
		t.Fatal(err)
	}
	if got := firstChoice(chat)["finish_reason"]; got != "length" {
		t.Fatalf("finish reason = %#v", got)
	}
	anthropic, err := ConvertOpenAIResponsesResponseChecked(responses, "anthropic", "client-model")
	if err != nil {
		t.Fatal(err)
	}
	if got := anthropic["stop_reason"]; got != "max_tokens" {
		t.Fatalf("stop reason = %#v", got)
	}
}

func TestNonStreamStopReasonMappingsStayWithinTargetEnums(t *testing.T) {
	for _, source := range []string{"stop_sequence", "refusal", "unknown_reason"} {
		converted := ConvertAnthropicResponse(map[string]any{
			"content": []any{map[string]any{"type": "text", "text": "done"}}, "stop_reason": source,
		}, "openai-chat", "client-model")
		if got := firstChoice(converted)["finish_reason"]; got != "stop" {
			t.Fatalf("Anthropic %q -> Chat finish_reason = %#v, want stop", source, got)
		}
	}

	for source, want := range map[string]string{
		"content_filter": "refusal",
		"unknown_reason": "end_turn",
	} {
		converted := ConvertOpenAIChatResponse(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": "done"}, "finish_reason": source}},
		}, "anthropic", "client-model")
		if got := converted["stop_reason"]; got != want {
			t.Fatalf("Chat %q -> Anthropic stop_reason = %#v, want %q", source, got, want)
		}
	}
}

func assertIncompleteResponse(t *testing.T, response map[string]any) {
	t.Helper()
	if response["status"] != "incomplete" {
		t.Fatalf("response status = %#v, want incomplete", response["status"])
	}
	details, _ := response["incomplete_details"].(map[string]any)
	if details["reason"] != "max_output_tokens" {
		t.Fatalf("incomplete_details = %#v", details)
	}
}

func TestAnthropicToolUseResponseToOpenAIChat(t *testing.T) {
	data := map[string]any{
		"model": "claude-upstream",
		"content": []any{
			map[string]any{"type": "text", "text": "Checking."},
			map[string]any{"type": "tool_use", "id": "call_weather", "name": "weather", "input": map[string]any{"city": "Paris"}},
		},
		"stop_reason": "tool_use",
		"usage":       map[string]any{"input_tokens": 4, "output_tokens": 7},
	}

	got := ConvertAnthropicResponse(data, "openai-chat", "client-model")
	choice := firstChoice(got)
	if choice["finish_reason"] != "tool_calls" {
		t.Fatalf("finish_reason = %#v, want tool_calls", choice["finish_reason"])
	}
	message, _ := choice["message"].(map[string]any)
	if message["content"] != "Checking." {
		t.Fatalf("content = %#v", message["content"])
	}
	requireJSONEqual(t, []any{map[string]any{
		"id": "call_weather", "type": "function",
		"function": map[string]any{"name": "weather", "arguments": `{"city":"Paris"}`},
	}}, message["tool_calls"])
}

func TestOpenAIChatToolCallsResponseToAnthropic(t *testing.T) {
	data := map[string]any{
		"model": "gpt-upstream",
		"choices": []any{map[string]any{
			"message": map[string]any{
				"role": "assistant", "content": "Checking.",
				"tool_calls": []any{map[string]any{
					"id": "call_weather", "type": "function",
					"function": map[string]any{"name": "weather", "arguments": `{"city":"Paris"}`},
				}},
			},
			"finish_reason": "tool_calls",
		}},
		"usage": map[string]any{"prompt_tokens": 4, "completion_tokens": 7},
	}

	got := ConvertOpenAIChatResponse(data, "anthropic", "client-model")
	if got["stop_reason"] != "tool_use" {
		t.Fatalf("stop_reason = %#v, want tool_use", got["stop_reason"])
	}
	requireJSONEqual(t, []any{
		map[string]any{"type": "text", "text": "Checking."},
		map[string]any{"type": "tool_use", "id": "call_weather", "name": "weather", "input": map[string]any{"city": "Paris"}},
	}, got["content"])
}

func TestToolCallResponsesContainFunctionCallOutputItems(t *testing.T) {
	inputs := []struct {
		name string
		got  map[string]any
	}{
		{
			name: "anthropic",
			got: ConvertAnthropicResponse(map[string]any{
				"content": []any{
					map[string]any{"type": "text", "text": "Checking."},
					map[string]any{"type": "tool_use", "id": "call_weather", "name": "weather", "input": map[string]any{"city": "Paris"}},
				},
			}, "openai-responses", "client-model"),
		},
		{
			name: "openai-chat",
			got: ConvertOpenAIChatResponse(map[string]any{
				"choices": []any{map[string]any{"message": map[string]any{
					"content": "Checking.",
					"tool_calls": []any{map[string]any{
						"id": "call_weather", "type": "function",
						"function": map[string]any{"name": "weather", "arguments": `{"city":"Paris"}`},
					}},
				}}},
			}, "openai-responses", "client-model"),
		},
	}

	for _, tt := range inputs {
		t.Run(tt.name, func(t *testing.T) {
			output, _ := tt.got["output"].([]any)
			if len(output) != 2 {
				t.Fatalf("output length = %d, want text message and function call: %#v", len(output), output)
			}
			message, _ := output[0].(map[string]any)
			content, _ := message["content"].([]any)
			requireJSONEqual(t, []any{map[string]any{"type": "output_text", "text": "Checking."}}, content)
			functionCall, _ := output[1].(map[string]any)
			if functionCall["type"] != "function_call" || functionCall["call_id"] != "call_weather" || functionCall["name"] != "weather" || functionCall["arguments"] != `{"city":"Paris"}` {
				t.Fatalf("function call = %#v", functionCall)
			}
		})
	}
}

func TestOrdinaryEmptyTextResponsesKeepMessageOutput(t *testing.T) {
	responses := []struct {
		name string
		got  map[string]any
	}{
		{
			name: "anthropic",
			got: ConvertAnthropicResponse(map[string]any{
				"content": []any{map[string]any{"type": "text", "text": ""}},
			}, "openai-responses", "client-model"),
		},
		{
			name: "openai-chat",
			got: ConvertOpenAIChatResponse(map[string]any{
				"choices": []any{map[string]any{"message": map[string]any{"content": ""}}},
			}, "openai-responses", "client-model"),
		},
	}

	for _, tt := range responses {
		t.Run(tt.name, func(t *testing.T) {
			output, _ := tt.got["output"].([]any)
			if len(output) != 1 {
				t.Fatalf("output = %#v, want one empty text message", output)
			}
			message, _ := output[0].(map[string]any)
			requireJSONEqual(t, []any{map[string]any{"type": "output_text", "text": ""}}, message["content"])
		})
	}
}

func TestCheckedResponsesRejectNonObjectFunctionArguments(t *testing.T) {
	tests := []struct {
		name string
		run  func() error
	}{
		{
			name: "chat-malformed-to-anthropic",
			run: func() error {
				_, err := ConvertOpenAIChatResponseChecked(map[string]any{
					"choices": []any{map[string]any{"message": map[string]any{
						"tool_calls": []any{map[string]any{
							"id": "call_bad", "type": "function",
							"function": map[string]any{"name": "bad", "arguments": `{"x":`},
						}},
					}}},
				}, "anthropic", "client-model")
				return err
			},
		},
		{
			name: "chat-array-to-responses",
			run: func() error {
				_, err := ConvertOpenAIChatResponseChecked(map[string]any{
					"choices": []any{map[string]any{"message": map[string]any{
						"tool_calls": []any{map[string]any{
							"id": "call_bad", "type": "function",
							"function": map[string]any{"name": "bad", "arguments": `[]`},
						}},
					}}},
				}, "openai-responses", "client-model")
				return err
			},
		},
		{
			name: "anthropic-array-to-chat",
			run: func() error {
				_, err := ConvertAnthropicResponseChecked(map[string]any{
					"content": []any{map[string]any{
						"type": "tool_use", "id": "call_bad", "name": "bad", "input": []any{},
					}},
				}, "openai-chat", "client-model")
				return err
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.run()
			if err == nil || !strings.Contains(err.Error(), "arguments") || !strings.Contains(err.Error(), "object") {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestCheckedResponsesRejectUnknownContentBlocks(t *testing.T) {
	// 用真正没有映射的块类型。thinking / redacted_thinking 现在是已知且有映射的，
	// 见 TestAnthropicReasoningResponseMapsToReasoningContent。
	data := map[string]any{
		"content": []any{map[string]any{"type": "server_tool_use", "id": "srvtoolu_1"}},
	}
	for _, target := range []string{"openai-chat", "openai-responses"} {
		t.Run("anthropic-to-"+target, func(t *testing.T) {
			_, err := ConvertAnthropicResponseChecked(data, target, "client-model")
			if err == nil || !strings.Contains(err.Error(), "unsupported") || !strings.Contains(err.Error(), "server_tool_use") {
				t.Fatalf("error = %v", err)
			}
			requireJSONEqual(t, data, ConvertAnthropicResponse(data, target, "client-model"))
		})
	}

	chatData := map[string]any{
		"choices": []any{map[string]any{"message": map[string]any{
			"content": []any{map[string]any{"type": "refusal", "refusal": "no"}},
		}}},
	}
	for _, target := range []string{"anthropic", "openai-responses"} {
		t.Run("chat-to-"+target, func(t *testing.T) {
			_, err := ConvertOpenAIChatResponseChecked(chatData, target, "client-model")
			if err == nil || !strings.Contains(err.Error(), "unsupported") || !strings.Contains(err.Error(), "refusal") {
				t.Fatalf("error = %v", err)
			}
			requireJSONEqual(t, chatData, ConvertOpenAIChatResponse(chatData, target, "client-model"))
		})
	}
}

// 关掉 stream 走的是非流式这条路，映射必须与流式一致，否则同一个上游开关流
// 会得到两种结果。
func TestAnthropicReasoningResponseMapsToReasoningContent(t *testing.T) {
	data := map[string]any{
		"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-upstream",
		"content": []any{
			map[string]any{"type": "thinking", "thinking": "先拆解问题。", "signature": "EqQBCgIYAhIk"},
			map[string]any{"type": "text", "text": "答案是 42"},
		},
		"stop_reason": "end_turn",
	}

	t.Run("openai-chat", func(t *testing.T) {
		got, err := ConvertAnthropicResponseChecked(data, "openai-chat", "client-model")
		if err != nil {
			t.Fatalf("error = %v, want nil", err)
		}
		choices, _ := got["choices"].([]any)
		choice, _ := choices[0].(map[string]any)
		message, _ := choice["message"].(map[string]any)
		if got := message["reasoning_content"]; got != "先拆解问题。" {
			t.Fatalf("reasoning_content = %v, want 先拆解问题。", got)
		}
		if got := message["content"]; got != "答案是 42" {
			t.Fatalf("content = %v, want 答案是 42", got)
		}
	})

	t.Run("openai-responses", func(t *testing.T) {
		got, err := ConvertAnthropicResponseChecked(data, "openai-responses", "client-model")
		if err != nil {
			t.Fatalf("error = %v, want nil", err)
		}
		output, _ := got["output"].([]any)
		if len(output) != 2 {
			t.Fatalf("output 长度 = %d, want 2: %#v", len(output), output)
		}
		reasoning, _ := output[0].(map[string]any)
		if reasoning["type"] != "reasoning" {
			t.Fatalf("output[0].type = %v, want reasoning", reasoning["type"])
		}
		summary, _ := reasoning["summary"].([]any)
		entry, _ := summary[0].(map[string]any)
		if entry["type"] != "summary_text" || entry["text"] != "先拆解问题。" {
			t.Fatalf("summary[0] = %#v", entry)
		}
		message, _ := output[1].(map[string]any)
		if message["type"] != "message" {
			t.Fatalf("output[1].type = %v, want message", message["type"])
		}
	})

	// 无思考内容时不写 reasoning_content：空字符串会让客户端以为模型思考了但内容为空。
	t.Run("openai-chat-without-thinking", func(t *testing.T) {
		plain := map[string]any{
			"content":     []any{map[string]any{"type": "text", "text": "答案是 42"}},
			"stop_reason": "end_turn",
		}
		got, err := ConvertAnthropicResponseChecked(plain, "openai-chat", "client-model")
		if err != nil {
			t.Fatalf("error = %v, want nil", err)
		}
		choices, _ := got["choices"].([]any)
		choice, _ := choices[0].(map[string]any)
		message, _ := choice["message"].(map[string]any)
		if _, exists := message["reasoning_content"]; exists {
			t.Fatalf("无思考内容仍写了 reasoning_content: %#v", message)
		}
	})

	t.Run("redacted-thinking-dropped", func(t *testing.T) {
		redacted := map[string]any{
			"content": []any{
				map[string]any{"type": "redacted_thinking", "data": "EroCCkYIAxgCKkBmm"},
				map[string]any{"type": "text", "text": "答案是 42"},
			},
			"stop_reason": "end_turn",
		}
		for _, target := range []string{"openai-chat", "openai-responses"} {
			got, err := ConvertAnthropicResponseChecked(redacted, target, "client-model")
			if err != nil {
				t.Fatalf("%s error = %v, want nil", target, err)
			}
			encoded, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if strings.Contains(string(encoded), "EroCCkYIAxgCKkBmm") {
				t.Fatalf("%s 泄漏了加密 blob: %s", target, encoded)
			}
			if strings.Contains(string(encoded), "reasoning") {
				t.Fatalf("%s 为 redacted_thinking 建出了 reasoning 产物: %s", target, encoded)
			}
		}
	})
}

// 非流式 Responses→Chat 必须与流式一致：reasoning item 落到 reasoning_content。
// Anthropic 目标仍丢弃（signature 无法伪造）。
func TestResponsesReasoningResponseMapsPerTarget(t *testing.T) {
	data := map[string]any{
		"id": "resp_1", "object": "response", "status": "completed", "model": "gpt-upstream",
		"output": []any{
			map[string]any{"type": "reasoning", "id": "rs_1", "summary": []any{
				map[string]any{"type": "summary_text", "text": "先拆解问题。"},
			}},
			map[string]any{"type": "message", "id": "msg_1", "role": "assistant", "status": "completed",
				"content": []any{map[string]any{"type": "output_text", "text": "答案是 42"}}},
		},
	}

	t.Run("openai-chat", func(t *testing.T) {
		got, err := ConvertOpenAIResponsesResponseChecked(data, "openai-chat", "client-model")
		if err != nil {
			t.Fatalf("error = %v, want nil", err)
		}
		choices, _ := got["choices"].([]any)
		choice, _ := choices[0].(map[string]any)
		message, _ := choice["message"].(map[string]any)
		if got := message["reasoning_content"]; got != "先拆解问题。" {
			t.Fatalf("reasoning_content = %v, want 先拆解问题。", got)
		}
		if got := message["content"]; got != "答案是 42" {
			t.Fatalf("content = %v, want 答案是 42", got)
		}
	})

	t.Run("anthropic", func(t *testing.T) {
		got, err := ConvertOpenAIResponsesResponseChecked(data, "anthropic", "client-model")
		if err != nil {
			t.Fatalf("error = %v, want nil", err)
		}
		encoded, err := json.Marshal(got)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if strings.Contains(string(encoded), "先拆解问题。") {
			t.Fatalf("Anthropic 目标不应带出推理内容: %s", encoded)
		}
		if strings.Contains(string(encoded), "thinking") {
			t.Fatalf("Anthropic 目标不应伪造 thinking 块: %s", encoded)
		}
		if !strings.Contains(string(encoded), "答案是 42") {
			t.Fatalf("正文丢失: %s", encoded)
		}
	})
}

// reasoning item 的两套承载方式都要认：summary/summary_text 与
// content/reasoning_text。后者是实测 deepseek-v4-flash 用的形态。
func TestResponsesReasoningTextContentMapsToReasoningContent(t *testing.T) {
	data := map[string]any{
		"id": "resp_1", "object": "response", "status": "completed", "model": "deepseek-v4-flash",
		"output": []any{
			map[string]any{"type": "reasoning", "id": "rs_1", "content": []any{
				map[string]any{"type": "reasoning_text", "text": "先拆解问题。"},
			}},
			map[string]any{"type": "message", "id": "msg_1", "role": "assistant", "status": "completed",
				"content": []any{map[string]any{"type": "output_text", "text": "答案是 42"}}},
		},
	}
	got, err := ConvertOpenAIResponsesResponseChecked(data, "openai-chat", "client-model")
	if err != nil {
		t.Fatalf("error = %v, want nil", err)
	}
	choices, _ := got["choices"].([]any)
	choice, _ := choices[0].(map[string]any)
	message, _ := choice["message"].(map[string]any)
	if got := message["reasoning_content"]; got != "先拆解问题。" {
		t.Fatalf("reasoning_content = %v, want 先拆解问题。", got)
	}
	if got := message["content"]; got != "答案是 42" {
		t.Fatalf("content = %v, want 答案是 42", got)
	}
}

func TestCheckedResponsesRejectTopLevelChatRefusal(t *testing.T) {
	data := map[string]any{
		"choices": []any{map[string]any{"message": map[string]any{
			"role": "assistant", "content": nil, "refusal": "I cannot help with that.",
		}}},
	}
	for _, target := range []string{"anthropic", "openai-responses"} {
		t.Run(target, func(t *testing.T) {
			_, err := ConvertOpenAIChatResponseChecked(data, target, "client-model")
			if err == nil || !strings.Contains(err.Error(), "refusal") {
				t.Fatalf("error = %v", err)
			}
			requireJSONEqual(t, data, ConvertOpenAIChatResponse(data, target, "client-model"))
		})
	}
}

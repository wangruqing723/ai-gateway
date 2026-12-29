package converter

import "encoding/json"

// SynthesizeSSE 将已转换为客户端协议的完整非流式响应合成为合规 SSE 事件序列。
// 当路由候选启用 disableStream 且客户端请求 stream=true 时，由代理层在非流式响应
// 转换与 namespace 还原完成后调用，避免上游流式端点异常影响客户端。
func SynthesizeSSE(resp map[string]any, clientFormat string) []string {
	switch clientFormat {
	case "anthropic":
		return synthesizeAnthropicSSE(resp)
	case "openai-responses":
		return synthesizeResponsesSSE(resp)
	default:
		return synthesizeChatSSE(resp)
	}
}

func synthesizeAnthropicSSE(resp map[string]any) []string {
	id := getString(resp, "id")
	if id == "" {
		id = "msg_" + shortID()
	}
	model := getString(resp, "model")
	role := getString(resp, "role")
	if role == "" {
		role = "assistant"
	}

	startUsage := map[string]any{"input_tokens": 0, "output_tokens": 0}
	if u, ok := resp["usage"].(map[string]any); ok {
		startUsage = make(map[string]any, len(u)+1)
		for k, v := range u {
			startUsage[k] = v
		}
		startUsage["output_tokens"] = 0
	}

	out := []string{
		sseEvent("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id":            id,
				"type":          "message",
				"role":          role,
				"model":         model,
				"content":       []any{},
				"stop_reason":   nil,
				"stop_sequence": nil,
				"usage":         startUsage,
			},
		}),
	}

	for idx, raw := range getSlice(resp, "content") {
		block, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		switch getString(block, "type") {
		case "text":
			out = append(out, sseEvent("content_block_start", map[string]any{
				"type":          "content_block_start",
				"index":         idx,
				"content_block": map[string]any{"type": "text", "text": ""},
			}))
			if text := getString(block, "text"); text != "" {
				out = append(out, sseEvent("content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": idx,
					"delta": map[string]any{"type": "text_delta", "text": text},
				}))
			}
			out = append(out, sseEvent("content_block_stop", map[string]any{
				"type":  "content_block_stop",
				"index": idx,
			}))
		case "thinking":
			out = append(out, sseEvent("content_block_start", map[string]any{
				"type":          "content_block_start",
				"index":         idx,
				"content_block": map[string]any{"type": "thinking", "thinking": ""},
			}))
			if thinking := getString(block, "thinking"); thinking != "" {
				out = append(out, sseEvent("content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": idx,
					"delta": map[string]any{"type": "thinking_delta", "thinking": thinking},
				}))
			}
			if sig := getString(block, "signature"); sig != "" {
				out = append(out, sseEvent("content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": idx,
					"delta": map[string]any{"type": "signature_delta", "signature": sig},
				}))
			}
			out = append(out, sseEvent("content_block_stop", map[string]any{
				"type":  "content_block_stop",
				"index": idx,
			}))
		case "tool_use":
			out = append(out, sseEvent("content_block_start", map[string]any{
				"type":  "content_block_start",
				"index": idx,
				"content_block": map[string]any{
					"type":  "tool_use",
					"id":    getString(block, "id"),
					"name":  getString(block, "name"),
					"input": map[string]any{},
				},
			}))
			inputJSON := "{}"
			if input, exists := block["input"]; exists && input != nil {
				if encoded, err := json.Marshal(input); err == nil {
					inputJSON = string(encoded)
				}
			}
			out = append(out, sseEvent("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": idx,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": inputJSON},
			}))
			out = append(out, sseEvent("content_block_stop", map[string]any{
				"type":  "content_block_stop",
				"index": idx,
			}))
		default:
			// redacted_thinking 或其他未知块类型原样放在 content_block_start 中保底透传。
			out = append(out,
				sseEvent("content_block_start", map[string]any{
					"type":          "content_block_start",
					"index":         idx,
					"content_block": block,
				}),
				sseEvent("content_block_stop", map[string]any{
					"type":  "content_block_stop",
					"index": idx,
				}),
			)
		}
	}

	stopReason := resp["stop_reason"]
	if stopReason == nil || stopReason == "" {
		stopReason = "end_turn"
	}
	deltaEvent := map[string]any{
		"type": "message_delta",
		"delta": map[string]any{
			"stop_reason":   stopReason,
			"stop_sequence": resp["stop_sequence"],
		},
	}
	if u, ok := resp["usage"].(map[string]any); ok {
		deltaEvent["usage"] = u
	} else {
		deltaEvent["usage"] = map[string]any{"output_tokens": 0}
	}
	out = append(out,
		sseEvent("message_delta", deltaEvent),
		sseEvent("message_stop", map[string]any{"type": "message_stop"}),
	)
	return out
}

func synthesizeChatSSE(resp map[string]any) []string {
	id := getString(resp, "id")
	if id == "" {
		id = "chatcmpl-" + shortID()
	}
	model := getString(resp, "model")
	created := resp["created"]
	if created == nil {
		created = nowUnix()
	}
	chunk := func(choices []any, usage any) string {
		payload := map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   model,
			"choices": choices,
		}
		if usage != nil {
			payload["usage"] = usage
		}
		return dataLine(payload)
	}

	choice := firstChoice(resp)
	msg, _ := choice["message"].(map[string]any)
	finishReason := choice["finish_reason"]
	if finishReason == nil || finishReason == "" {
		finishReason = "stop"
	}

	out := []string{
		chunk([]any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant"}, "finish_reason": nil}}, nil),
	}
	if reasoning := getString(msg, "reasoning_content"); reasoning != "" {
		out = append(out, chunk([]any{map[string]any{"index": 0, "delta": map[string]any{"reasoning_content": reasoning}, "finish_reason": nil}}, nil))
	}
	if content, ok := msg["content"].(string); ok && content != "" {
		out = append(out, chunk([]any{map[string]any{"index": 0, "delta": map[string]any{"content": content}, "finish_reason": nil}}, nil))
	}
	if refusal := getString(msg, "refusal"); refusal != "" {
		out = append(out, chunk([]any{map[string]any{"index": 0, "delta": map[string]any{"refusal": refusal}, "finish_reason": nil}}, nil))
	}
	for i, raw := range getSlice(msg, "tool_calls") {
		tc, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		fn, _ := tc["function"].(map[string]any)
		callType := getString(tc, "type")
		if callType == "" {
			callType = "function"
		}
		out = append(out, chunk([]any{map[string]any{
			"index": 0,
			"delta": map[string]any{
				"tool_calls": []any{map[string]any{
					"index": i,
					"id":    getString(tc, "id"),
					"type":  callType,
					"function": map[string]any{
						"name":      getString(fn, "name"),
						"arguments": getString(fn, "arguments"),
					},
				}},
			},
			"finish_reason": nil,
		}}, nil))
	}

	out = append(out, chunk([]any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finishReason}}, nil))
	if usage, ok := resp["usage"]; ok && usage != nil {
		out = append(out, chunk([]any{}, usage))
	}
	out = append(out, "data: [DONE]\n\n")
	return out
}

func synthesizeResponsesSSE(resp map[string]any) []string {
	seq := 0
	emit := func(event string, data map[string]any) string {
		data["sequence_number"] = seq
		seq++
		return sseEvent(event, data)
	}

	inProgress := make(map[string]any, len(resp)+2)
	for k, v := range resp {
		inProgress[k] = v
	}
	if getString(inProgress, "id") == "" {
		inProgress["id"] = "resp_" + shortID()
	}
	if getString(inProgress, "object") == "" {
		inProgress["object"] = "response"
	}
	inProgress["status"] = "in_progress"
	inProgress["output"] = []any{}

	out := []string{
		emit("response.created", map[string]any{"type": "response.created", "response": inProgress}),
		emit("response.in_progress", map[string]any{"type": "response.in_progress", "response": inProgress}),
	}

	for outIdx, rawItem := range getSlice(resp, "output") {
		item, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		itemID := getString(item, "id")
		switch getString(item, "type") {
		case "message":
			added := shallowCopyMap(item)
			added["status"] = "in_progress"
			added["content"] = []any{}
			out = append(out, emit("response.output_item.added", map[string]any{
				"type":         "response.output_item.added",
				"output_index": outIdx,
				"item":         added,
			}))
			for partIdx, rawPart := range getSlice(item, "content") {
				part, ok := rawPart.(map[string]any)
				if !ok {
					continue
				}
				switch getString(part, "type") {
				case "output_text":
					emptyPart := shallowCopyMap(part)
					emptyPart["text"] = ""
					out = append(out, emit("response.content_part.added", map[string]any{
						"type":          "response.content_part.added",
						"item_id":       itemID,
						"output_index":  outIdx,
						"content_index": partIdx,
						"part":          emptyPart,
					}))
					text := getString(part, "text")
					if text != "" {
						out = append(out, emit("response.output_text.delta", map[string]any{
							"type":          "response.output_text.delta",
							"item_id":       itemID,
							"output_index":  outIdx,
							"content_index": partIdx,
							"delta":         text,
						}))
					}
					out = append(out,
						emit("response.output_text.done", map[string]any{
							"type":          "response.output_text.done",
							"item_id":       itemID,
							"output_index":  outIdx,
							"content_index": partIdx,
							"text":          text,
						}),
						emit("response.content_part.done", map[string]any{
							"type":          "response.content_part.done",
							"item_id":       itemID,
							"output_index":  outIdx,
							"content_index": partIdx,
							"part":          part,
						}),
					)
				case "refusal":
					emptyPart := shallowCopyMap(part)
					emptyPart["refusal"] = ""
					out = append(out, emit("response.content_part.added", map[string]any{
						"type":          "response.content_part.added",
						"item_id":       itemID,
						"output_index":  outIdx,
						"content_index": partIdx,
						"part":          emptyPart,
					}))
					refusal := getString(part, "refusal")
					if refusal != "" {
						out = append(out, emit("response.refusal.delta", map[string]any{
							"type":          "response.refusal.delta",
							"item_id":       itemID,
							"output_index":  outIdx,
							"content_index": partIdx,
							"delta":         refusal,
						}))
					}
					out = append(out,
						emit("response.refusal.done", map[string]any{
							"type":          "response.refusal.done",
							"item_id":       itemID,
							"output_index":  outIdx,
							"content_index": partIdx,
							"refusal":       refusal,
						}),
						emit("response.content_part.done", map[string]any{
							"type":          "response.content_part.done",
							"item_id":       itemID,
							"output_index":  outIdx,
							"content_index": partIdx,
							"part":          part,
						}),
					)
				default:
					out = append(out,
						emit("response.content_part.added", map[string]any{
							"type":          "response.content_part.added",
							"item_id":       itemID,
							"output_index":  outIdx,
							"content_index": partIdx,
							"part":          part,
						}),
						emit("response.content_part.done", map[string]any{
							"type":          "response.content_part.done",
							"item_id":       itemID,
							"output_index":  outIdx,
							"content_index": partIdx,
							"part":          part,
						}),
					)
				}
			}
			out = append(out, emit("response.output_item.done", map[string]any{
				"type":         "response.output_item.done",
				"output_index": outIdx,
				"item":         item,
			}))
		case "reasoning":
			added := shallowCopyMap(item)
			added["summary"] = []any{}
			out = append(out, emit("response.output_item.added", map[string]any{
				"type":         "response.output_item.added",
				"output_index": outIdx,
				"item":         added,
			}))
			for sumIdx, rawSum := range getSlice(item, "summary") {
				sumPart, ok := rawSum.(map[string]any)
				if !ok {
					continue
				}
				if getString(sumPart, "type") == "summary_text" {
					emptySum := shallowCopyMap(sumPart)
					emptySum["text"] = ""
					out = append(out, emit("response.reasoning_summary_part.added", map[string]any{
						"type":          "response.reasoning_summary_part.added",
						"item_id":       itemID,
						"output_index":  outIdx,
						"summary_index": sumIdx,
						"part":          emptySum,
					}))
					text := getString(sumPart, "text")
					if text != "" {
						out = append(out, emit("response.reasoning_summary_text.delta", map[string]any{
							"type":          "response.reasoning_summary_text.delta",
							"item_id":       itemID,
							"output_index":  outIdx,
							"summary_index": sumIdx,
							"delta":         text,
						}))
					}
					out = append(out,
						emit("response.reasoning_summary_text.done", map[string]any{
							"type":          "response.reasoning_summary_text.done",
							"item_id":       itemID,
							"output_index":  outIdx,
							"summary_index": sumIdx,
							"text":          text,
						}),
						emit("response.reasoning_summary_part.done", map[string]any{
							"type":          "response.reasoning_summary_part.done",
							"item_id":       itemID,
							"output_index":  outIdx,
							"summary_index": sumIdx,
							"part":          sumPart,
						}),
					)
				}
			}
			out = append(out, emit("response.output_item.done", map[string]any{
				"type":         "response.output_item.done",
				"output_index": outIdx,
				"item":         item,
			}))
		case "function_call":
			added := shallowCopyMap(item)
			added["status"] = "in_progress"
			added["arguments"] = ""
			out = append(out, emit("response.output_item.added", map[string]any{
				"type":         "response.output_item.added",
				"output_index": outIdx,
				"item":         added,
			}))
			args := getString(item, "arguments")
			if args != "" {
				out = append(out, emit("response.function_call_arguments.delta", map[string]any{
					"type":         "response.function_call_arguments.delta",
					"item_id":      itemID,
					"output_index": outIdx,
					"delta":        args,
				}))
			}
			out = append(out,
				emit("response.function_call_arguments.done", map[string]any{
					"type":         "response.function_call_arguments.done",
					"item_id":      itemID,
					"output_index": outIdx,
					"arguments":    args,
				}),
				emit("response.output_item.done", map[string]any{
					"type":         "response.output_item.done",
					"output_index": outIdx,
					"item":         item,
				}),
			)
		case "custom_tool_call":
			added := shallowCopyMap(item)
			added["status"] = "in_progress"
			added["input"] = ""
			out = append(out, emit("response.output_item.added", map[string]any{
				"type":         "response.output_item.added",
				"output_index": outIdx,
				"item":         added,
			}))
			input := getString(item, "input")
			if input != "" {
				out = append(out, emit("response.custom_tool_call_input.delta", map[string]any{
					"type":         "response.custom_tool_call_input.delta",
					"item_id":      itemID,
					"output_index": outIdx,
					"delta":        input,
				}))
			}
			out = append(out,
				emit("response.custom_tool_call_input.done", map[string]any{
					"type":         "response.custom_tool_call_input.done",
					"item_id":      itemID,
					"output_index": outIdx,
					"input":        input,
				}),
				emit("response.output_item.done", map[string]any{
					"type":         "response.output_item.done",
					"output_index": outIdx,
					"item":         item,
				}),
			)
		default:
			out = append(out,
				emit("response.output_item.added", map[string]any{
					"type":         "response.output_item.added",
					"output_index": outIdx,
					"item":         item,
				}),
				emit("response.output_item.done", map[string]any{
					"type":         "response.output_item.done",
					"output_index": outIdx,
					"item":         item,
				}),
			)
		}
	}

	terminalEvent := "response.completed"
	if getString(resp, "status") == "incomplete" {
		terminalEvent = "response.incomplete"
	}
	out = append(out, emit(terminalEvent, map[string]any{
		"type":     terminalEvent,
		"response": resp,
	}))
	return out
}

func shallowCopyMap(src map[string]any) map[string]any {
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

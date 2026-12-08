package converter

import (
	"encoding/json"
	"fmt"
	"strings"
)

// 三条转换路径共用 Gemini 帧解析，但终态与错误始终按客户端协议生成。
type geminiStream struct {
	s         *streamState
	format    string
	usage     map[string]any
	nextBlock int
	nextTool  int
	hasTools  bool
	textOpen  bool
	textBlock int
}
type geminiToChat struct{ *geminiStream }
type geminiToAnthropic struct{ *geminiStream }
type geminiToResponses struct{ *geminiStream }

func (t *geminiStream) Err() error      { return t.s.err }
func (t *geminiStream) Completed() bool { return t.s.completed }
func (t *geminiStream) Failure() []string {
	switch t.format {
	case "anthropic":
		return anthropicStreamFailure(t.s)
	case "openai-responses":
		return responsesStreamFailure(t.s)
	default:
		return chatStreamFailure(t.s)
	}
}
func (t *geminiStream) Abort(kind, message string) []string {
	t.s.abort(kind, message)
	return t.Failure()
}

// Finish 不把缺少 finishReason 的 EOF 伪装成成功；代理现有 EOF 路径也会调用 Abort。
func (t *geminiStream) Finish() []string {
	if t.s.completed || t.s.failureSent {
		return nil
	}
	if t.s.err == nil {
		t.s.abort("upstream_error", "Gemini 上游流在 finishReason 之前结束")
	}
	return t.Failure()
}

func (t *geminiStream) start() []string {
	if t.s.started {
		return nil
	}
	if t.format == "openai-responses" {
		out := ensureResponseStarted(t.s)
		return append(out, responseEvent(t.s, "response.in_progress", map[string]any{"type": "response.in_progress", "response": map[string]any{"id": t.s.respID, "object": "response", "status": "in_progress", "model": t.s.model, "output": []any{}}}))
	}
	t.s.started = true
	if t.format == "anthropic" {
		input, _, _, _ := geminiUsage(t.usage)
		return []string{sseEvent("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": t.s.msgID, "type": "message", "role": "assistant", "model": t.s.model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": map[string]any{"input_tokens": input, "output_tokens": 0}}})}
	}
	return []string{chatDelta(t.s.msgID, t.s.model, map[string]any{"role": "assistant"}, nil)}
}

func (t *geminiStream) Transform(line string) []string {
	if t.s.err != nil || t.s.failureSent || t.s.completed {
		return nil
	}
	if !strings.HasPrefix(line, "data:") {
		return nil
	}
	raw := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
	if raw == "" {
		return nil
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		t.s.addError(fmt.Errorf("Gemini SSE JSON 无效: %w", err))
		return nil
	}
	candidate, err := geminiCandidate(data)
	if err != nil {
		t.s.addError(err)
		return nil
	}
	if model := getString(data, "modelVersion"); model != "" {
		t.s.model = model
	}
	if u, ok := data["usageMetadata"].(map[string]any); ok {
		t.usage = map[string]any{"usageMetadata": u}
	}
	if candidate == nil {
		return nil
	}
	out := t.start()
	content, _ := candidate["content"].(map[string]any)
	for _, v := range getSlice(content, "parts") {
		part, ok := v.(map[string]any)
		if !ok {
			t.s.addError(fmt.Errorf("Gemini SSE part 必须为对象"))
			return out
		}
		if text := getString(part, "text"); text != "" {
			if t.format != "openai-responses" && !t.account(len(text)) {
				return out
			}
			thought := part["thought"] == true
			switch t.format {
			case "openai-responses":
				if thought {
					out = append(out, appendResponseReasoning(t.s, 0, text)...)
				} else {
					out = append(out, appendResponseText(t.s, 0, text)...)
				}
			case "anthropic":
				if !thought {
					// 流式分片不是内容块边界，连续正文必须共享同一块以保留 Markdown。
					if !t.textOpen {
						t.textBlock = t.nextBlock
						t.nextBlock++
						t.textOpen = true
						out = append(out, sseEvent("content_block_start", map[string]any{"type": "content_block_start", "index": t.textBlock, "content_block": map[string]any{"type": "text", "text": ""}}))
					}
					out = append(out, sseEvent("content_block_delta", map[string]any{"type": "content_block_delta", "index": t.textBlock, "delta": map[string]any{"type": "text_delta", "text": text}}))
				}
			default:
				key := "content"
				if thought {
					key = "reasoning_content"
				}
				out = append(out, chatDelta(t.s.msgID, t.s.model, map[string]any{key: text}, nil))
			}
		}
		if _, ok := part["functionCall"]; ok {
			call, err := parseGeminiCall(part, t.format)
			if err != nil {
				t.s.addError(err)
				return out
			}
			t.hasTools = true
			args := marshalFunctionArguments(call.args)
			if t.format != "openai-responses" && !t.account(len(args)) {
				return out
			}
			switch t.format {
			case "openai-responses":
				tool, events := ensureResponseTool(t.s, t.nextTool, call.id, call.name)
				out = append(out, events...)
				out = append(out, appendResponseToolArguments(t.s, tool, args)...)
			case "anthropic":
				out = append(out, t.closeTextBlock()...)
				index := t.nextBlock
				t.nextBlock++
				out = append(out, sseEvent("content_block_start", map[string]any{"type": "content_block_start", "index": index, "content_block": map[string]any{"type": "tool_use", "id": call.id, "name": call.name, "input": map[string]any{}}}), sseEvent("content_block_delta", map[string]any{"type": "content_block_delta", "index": index, "delta": map[string]any{"type": "input_json_delta", "partial_json": args}}), sseEvent("content_block_stop", map[string]any{"type": "content_block_stop", "index": index}))
			default:
				out = append(out, chatDelta(t.s.msgID, t.s.model, map[string]any{"tool_calls": []any{map[string]any{"index": t.nextTool, "id": call.id, "type": "function", "function": map[string]any{"name": call.name, "arguments": args}}}}, nil))
			}
			t.nextTool++
		}
		if t.s.err != nil {
			return out
		}
	}
	if finish := getString(candidate, "finishReason"); finish != "" {
		out = append(out, t.complete(finish)...)
	}
	return out
}

func (t *geminiStream) account(size int) bool {
	if size > maxStreamAggregateBytes-t.s.aggregate {
		t.s.addError(fmt.Errorf("流式响应累计内容超过大小限制 (%d bytes)", maxStreamAggregateBytes))
		return false
	}
	t.s.aggregate += size
	return true
}

func (t *geminiStream) closeTextBlock() []string {
	if !t.textOpen {
		return nil
	}
	t.textOpen = false
	return []string{sseEvent("content_block_stop", map[string]any{"type": "content_block_stop", "index": t.textBlock})}
}

func (t *geminiStream) complete(finish string) []string {
	if t.s.err != nil || t.s.completed {
		return nil
	}
	input, output, thoughts, cached := geminiUsage(t.usage)
	chat, anthropic, status, reason := geminiFinish(finish, t.hasTools)
	var out []string
	switch t.format {
	case "openai-responses":
		out = append(out, finishAllResponseItems(t.s)...)
		if t.s.err != nil {
			return out
		}
		event := "response.completed"
		if status == "incomplete" {
			event = "response.incomplete"
		}
		response := map[string]any{"id": t.s.respID, "object": "response", "model": t.s.model, "status": status, "output": completedResponseOutput(t.s), "usage": geminiResponsesUsage(input, output, thoughts, cached)}
		if reason != "" {
			response["incomplete_details"] = map[string]any{"reason": reason}
		}
		out = append(out, responseEvent(t.s, event, map[string]any{"type": event, "response": response}))
	case "anthropic":
		out = append(out, t.closeTextBlock()...)
		out = append(out, sseEvent("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": anthropic, "stop_sequence": nil}, "usage": map[string]any{"input_tokens": input, "output_tokens": output}}), sseEvent("message_stop", map[string]any{"type": "message_stop"}))
	default:
		out = append(out, chatDelta(t.s.msgID, t.s.model, map[string]any{}, chat), dataLine(map[string]any{"id": t.s.msgID, "object": "chat.completion.chunk", "created": nowUnix(), "model": t.s.model, "choices": []any{}, "usage": geminiChatUsage(input, output, thoughts, cached)}), "data: [DONE]\n\n")
	}
	t.s.completed = true
	return out
}

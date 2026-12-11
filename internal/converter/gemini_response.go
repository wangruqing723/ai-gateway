package converter

import "fmt"

// PromptBlockedError 表示上游内容策略拒绝，不属于服务故障。
type PromptBlockedError struct {
	Reason string
}

func (e *PromptBlockedError) Error() string {
	return fmt.Sprintf("Gemini 上游拦截了请求 (blockReason: %s)", e.Reason)
}

type geminiCall struct {
	id, name string
	args     map[string]any
}

type geminiReply struct {
	text, reasoning, finish string
	calls                   []geminiCall
}

func geminiCandidate(data map[string]any) (map[string]any, error) {
	if err := ParseUpstreamError(data, "gemini"); err != nil {
		return nil, err
	}
	candidates := getSlice(data, "candidates")
	if len(candidates) == 0 {
		feedback, _ := data["promptFeedback"].(map[string]any)
		if reason := getString(feedback, "blockReason"); reason != "" {
			return nil, &PromptBlockedError{Reason: reason}
		}
		return nil, nil
	}
	candidate, ok := candidates[0].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("Gemini candidate 必须为对象")
	}
	if getString(candidate, "finishReason") == "MALFORMED_FUNCTION_CALL" {
		return nil, fmt.Errorf("Gemini 上游返回无效工具调用 (MALFORMED_FUNCTION_CALL)")
	}
	return candidate, nil
}

func parseGeminiCall(part map[string]any, clientFormat string) (geminiCall, error) {
	function, _ := part["functionCall"].(map[string]any)
	id := getString(function, "id")
	if id == "" {
		prefix := "call_"
		if clientFormat == "anthropic" {
			prefix = "toolu_"
		}
		id = prefix + shortID()
	}
	args, _ := function["args"].(map[string]any)
	if function["args"] != nil && args == nil {
		return geminiCall{}, fmt.Errorf("Gemini functionCall %q args 必须为对象", id)
	}
	if args == nil {
		args = map[string]any{}
	}
	if sig := getString(part, "thoughtSignature"); sig != "" {
		RememberThoughtSignature(id, sig)
	}
	return geminiCall{id: id, name: getString(function, "name"), args: args}, nil
}

func geminiUsage(data map[string]any) (input, output, thoughts, cached int) {
	usage, _ := data["usageMetadata"].(map[string]any)
	input = getIntDefault(usage, "promptTokenCount", 0)
	thoughts = getIntDefault(usage, "thoughtsTokenCount", 0)
	cached = getIntDefault(usage, "cachedContentTokenCount", 0)
	if _, ok := usage["candidatesTokenCount"]; ok {
		output = getIntDefault(usage, "candidatesTokenCount", 0) + thoughts
	} else {
		output = getIntDefault(usage, "totalTokenCount", input) - input
	}
	if output < 0 {
		output = 0
	}
	return
}

func geminiFinish(finish string, hasTools bool) (chat, anthropic, status, reason string) {
	switch finish {
	case "MAX_TOKENS":
		return "length", "max_tokens", "incomplete", "max_output_tokens"
	case "SAFETY", "RECITATION", "PROHIBITED_CONTENT", "SPII", "BLOCKLIST":
		return "content_filter", "refusal", "incomplete", "content_filter"
	}
	if hasTools {
		return "tool_calls", "tool_use", "completed", ""
	}
	return "stop", "end_turn", "completed", ""
}

// ConvertGeminiResponseChecked 将 Gemini 原生响应转换为现有客户端协议。
func ConvertGeminiResponseChecked(data map[string]any, clientFormat, originalModel string) (map[string]any, error) {
	candidate, err := geminiCandidate(data)
	if err != nil {
		return nil, err
	}
	if candidate == nil {
		return nil, fmt.Errorf("Gemini 上游响应缺少 candidates")
	}
	parsed := geminiReply{finish: getString(candidate, "finishReason")}
	content, _ := candidate["content"].(map[string]any)
	for _, v := range getSlice(content, "parts") {
		part, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("Gemini response part 必须为对象")
		}
		if _, ok := part["functionCall"]; ok {
			call, err := parseGeminiCall(part, clientFormat)
			if err != nil {
				return nil, err
			}
			parsed.calls = append(parsed.calls, call)
		}
		if text := getString(part, "text"); text != "" {
			if part["thought"] == true {
				parsed.reasoning += text
			} else {
				parsed.text += text
			}
		}
	}
	input, output, thoughts, cached := geminiUsage(data)
	chatFinish, stop, status, reason := geminiFinish(parsed.finish, len(parsed.calls) > 0)
	switch clientFormat {
	case "anthropic":
		blocks := []any{}
		if parsed.text != "" {
			blocks = append(blocks, map[string]any{"type": "text", "text": parsed.text})
		}
		for _, c := range parsed.calls {
			blocks = append(blocks, map[string]any{"type": "tool_use", "id": c.id, "name": c.name, "input": c.args})
		}
		return map[string]any{"id": "msg_" + shortID(), "type": "message", "role": "assistant", "model": originalModel, "content": blocks, "stop_reason": stop, "stop_sequence": nil, "usage": geminiAnthropicUsage(input, output, cached)}, nil
	case "openai-chat":
		message := map[string]any{"role": "assistant", "content": parsed.text}
		if parsed.reasoning != "" {
			message["reasoning_content"] = parsed.reasoning
		}
		calls := []any{}
		for _, c := range parsed.calls {
			calls = append(calls, map[string]any{"id": c.id, "type": "function", "function": map[string]any{"name": c.name, "arguments": marshalFunctionArguments(c.args)}})
		}
		if len(calls) > 0 {
			message["tool_calls"] = calls
			if parsed.text == "" {
				message["content"] = nil
			}
		}
		return map[string]any{"id": "chatcmpl-" + shortID(), "object": "chat.completion", "created": nowUnix(), "model": originalModel, "choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": chatFinish}}, "usage": geminiChatUsage(input, output, thoughts, cached)}, nil
	case "openai-responses":
		calls := []any{}
		for _, c := range parsed.calls {
			calls = append(calls, responsesFunctionCallItem(c.id, c.name, marshalFunctionArguments(c.args)))
		}
		out := responsesOutput(parsed.text, calls, parsed.text != "")
		if parsed.reasoning != "" {
			out = append([]any{responsesReasoningItem(parsed.reasoning)}, out...)
		}
		result := map[string]any{"id": "resp_" + shortID(), "object": "response", "created_at": nowUnix(), "model": originalModel, "status": status, "output": out, "usage": geminiResponsesUsage(input, output, thoughts, cached)}
		if reason != "" {
			result["incomplete_details"] = map[string]any{"reason": reason}
		}
		return result, nil
	default:
		return nil, fmt.Errorf("不支持 Gemini 响应客户端格式 %q", clientFormat)
	}
}

// geminiAnthropicUsage 将包含缓存命中的输入总量拆为 Anthropic 的独立计数桶。
func geminiAnthropicUsage(input, output, cached int) map[string]any {
	freshInput := input - cached
	if freshInput < 0 {
		freshInput = 0
	}
	return map[string]any{"input_tokens": freshInput, "output_tokens": output, "cache_read_input_tokens": cached, "cache_creation_input_tokens": 0}
}

func geminiChatUsage(input, output, thoughts, cached int) map[string]any {
	return map[string]any{"prompt_tokens": input, "completion_tokens": output, "total_tokens": input + output, "prompt_tokens_details": map[string]any{"cached_tokens": cached}, "completion_tokens_details": map[string]any{"reasoning_tokens": thoughts}}
}
func geminiResponsesUsage(input, output, thoughts, cached int) map[string]any {
	return map[string]any{"input_tokens": input, "output_tokens": output, "total_tokens": input + output, "input_tokens_details": map[string]any{"cached_tokens": cached}, "output_tokens_details": map[string]any{"reasoning_tokens": thoughts}}
}

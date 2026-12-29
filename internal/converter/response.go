package converter

import (
	"fmt"
	"strings"
	"time"
)

// nowUnix 返回当前秒级时间戳（对齐 Node 的 Math.floor(Date.now()/1000)）。
func nowUnix() int64 { return time.Now().Unix() }

// ── 非流式响应转换 ────────────────────────────

// ConvertGeminiResponse 保持其他非检查式响应转换器的兼容语义。
func ConvertGeminiResponse(data map[string]any, clientFormat, originalModel string) map[string]any {
	converted, err := ConvertGeminiResponseChecked(data, clientFormat, originalModel)
	if err != nil {
		return data
	}
	return converted
}

// ConvertAnthropicResponse Anthropic 响应 → 指定客户端格式。
// 兼容旧调用方；无法无损转换时原样返回，错误由 Checked 版本提供。
func ConvertAnthropicResponse(data map[string]any, clientFormat, originalModel string) map[string]any {
	converted, err := ConvertAnthropicResponseChecked(data, clientFormat, originalModel)
	if err != nil {
		return data
	}
	return converted
}

// ConvertAnthropicResponseChecked 转换 Anthropic 响应并返回协议转换错误。
func ConvertAnthropicResponseChecked(data map[string]any, clientFormat, originalModel string) (map[string]any, error) {
	switch clientFormat {
	case "anthropic":
		return data, nil
	case "openai-chat":
		return anthropicToOpenAIChatResponse(data, originalModel)
	case "openai-responses":
		return anthropicToResponsesResponse(data, originalModel)
	}
	return data, nil
}

// ConvertOpenAIChatResponse OpenAI Chat 响应 → 指定客户端格式。
// 兼容旧调用方；无法无损转换时原样返回，错误由 Checked 版本提供。
func ConvertOpenAIChatResponse(data map[string]any, clientFormat, originalModel string) map[string]any {
	converted, err := ConvertOpenAIChatResponseChecked(data, clientFormat, originalModel)
	if err != nil {
		return data
	}
	return converted
}

// ConvertOpenAIChatResponseChecked 转换 Chat 响应并返回协议转换错误。
func ConvertOpenAIChatResponseChecked(data map[string]any, clientFormat, originalModel string) (map[string]any, error) {
	switch clientFormat {
	case "openai-chat":
		return data, nil
	case "anthropic":
		return openAIChatToAnthropicResponse(data, originalModel)
	case "openai-responses":
		return openAIChatToResponsesResponse(data, originalModel)
	}
	return data, nil
}

// ConvertOpenAIResponsesResponseChecked 转换 Responses 非流式响应。Responses 的 output
// 是带类型的 item 序列，不能只读取 output_text 便利字段，否则会丢失 function_call。
func ConvertOpenAIResponsesResponseChecked(data map[string]any, clientFormat, originalModel string) (map[string]any, error) {
	switch clientFormat {
	case "openai-responses":
		return data, nil
	case "openai-chat":
		return responsesToOpenAIChatResponse(data, originalModel)
	case "anthropic":
		return responsesToAnthropicResponse(data, originalModel)
	}
	return data, nil
}

func anthropicToOpenAIChatResponse(data map[string]any, model string) (map[string]any, error) {
	usage, _ := data["usage"].(map[string]any)
	stop := getString(data, "stop_reason")
	finish := anthropicStopReasonToChat(stop)
	parsed, err := anthropicContentToOpenAIChat(data["content"])
	if err != nil {
		return nil, err
	}
	message := map[string]any{"role": "assistant", "content": parsed.text}
	if parsed.text == "" && len(parsed.toolCalls) > 0 {
		message["content"] = nil
	}
	// reasoning_content 只在真有思考内容时才写：空字符串会让客户端以为模型思考了
	// 但内容为空，而绝大多数请求根本不带思考。
	if parsed.reasoning != "" {
		message["reasoning_content"] = parsed.reasoning
	}
	if len(parsed.toolCalls) > 0 {
		message["tool_calls"] = parsed.toolCalls
	}
	result := map[string]any{
		"id":      "chatcmpl-" + shortID(),
		"object":  "chat.completion",
		"created": nowUnix(),
		"model":   model,
		"choices": []any{map[string]any{
			"index": 0, "message": message, "finish_reason": finish,
		}},
		"usage": anthropicUsageToOpenAI(usage, "prompt_tokens", "completion_tokens", "prompt_tokens_details"),
	}
	return result, nil
}

func anthropicToResponsesResponse(data map[string]any, model string) (map[string]any, error) {
	usage, _ := data["usage"].(map[string]any)
	output, err := anthropicContentToResponsesOutput(data["content"])
	if err != nil {
		return nil, err
	}
	result := map[string]any{
		"id":         "resp_" + shortID(),
		"object":     "response",
		"created_at": nowUnix(),
		"model":      model,
		"status":     "completed",
		"output":     output,
		"usage":      anthropicUsageToOpenAI(usage, "input_tokens", "output_tokens", "input_tokens_details"),
	}
	if getString(data, "stop_reason") == "max_tokens" {
		markResponseIncomplete(result)
	}
	return result, nil
}

func openAIChatToAnthropicResponse(data map[string]any, model string) (map[string]any, error) {
	choice := firstChoice(data)
	var content []any
	if message, ok := choice["message"].(map[string]any); ok {
		if err := rejectOpenAIChatRefusal(message); err != nil {
			return nil, err
		}
		var err error
		body := message["content"]
		if text, ok := body.(string); ok {
			if _, answer, split := splitLeadingThinkBlock(text); split {
				body = answer
				if answer == "" && message["tool_calls"] != nil {
					body = nil
				}
			}
		}
		content, _, err = normalizeOpenAIResponseContent(body)
		if err != nil {
			return nil, err
		}
		toolUses, err := chatToolUses(message["tool_calls"])
		if err != nil {
			return nil, err
		}
		content = append(content, toolUses...)
	}
	usage, _ := data["usage"].(map[string]any)
	finish := getString(choice, "finish_reason")
	stop := chatFinishReasonToAnthropic(finish)
	result := map[string]any{
		"id":          "msg_" + shortID(),
		"type":        "message",
		"role":        "assistant",
		"model":       model,
		"content":     content,
		"stop_reason": stop,
		"usage":       openAIUsageToAnthropic(usage, "prompt_tokens", "completion_tokens", "prompt_tokens_details"),
	}
	return result, nil
}

func responsesToOpenAIChatResponse(data map[string]any, model string) (map[string]any, error) {
	parsed, err := parseResponsesOutput(data)
	if err != nil {
		return nil, err
	}
	message := map[string]any{"role": "assistant", "content": parsed.text}
	if parsed.refusal != "" {
		message["content"] = nil
		message["refusal"] = parsed.refusal
	}
	if parsed.text == "" && parsed.refusal == "" && len(parsed.toolCalls) > 0 {
		message["content"] = nil
	}
	// 与流式的 responsesToChat 一致：reasoning item 落到 reasoning_content。
	// 空字符串不写，避免客户端以为模型思考了但内容为空。
	if parsed.reasoning != "" {
		message["reasoning_content"] = parsed.reasoning
	}
	if len(parsed.toolCalls) > 0 {
		message["tool_calls"] = parsed.toolCalls
	}
	finish := "stop"
	if parsed.incomplete {
		finish = "length"
		if parsed.incompleteReason == "content_filter" {
			finish = "content_filter"
		}
	} else if len(parsed.toolCalls) > 0 {
		finish = "tool_calls"
	} else if parsed.refusal != "" {
		finish = "content_filter"
	}
	usage := responsesUsageToChat(data["usage"])
	return map[string]any{
		"id":      responseIDForChat(data),
		"object":  "chat.completion",
		"created": responseCreatedAt(data),
		"model":   model,
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}},
		"usage":   usage,
	}, nil
}

func responsesToAnthropicResponse(data map[string]any, model string) (map[string]any, error) {
	parsed, err := parseResponsesOutput(data)
	if err != nil {
		return nil, err
	}
	content := make([]any, 0, 1+len(parsed.toolCalls))
	if parsed.refusal != "" {
		content = append(content, map[string]any{"type": "text", "text": parsed.refusal})
	} else if parsed.text != "" || len(parsed.toolCalls) == 0 {
		content = append(content, map[string]any{"type": "text", "text": parsed.text})
	}
	for _, value := range parsed.toolCalls {
		call, _ := value.(map[string]any)
		function, _ := call["function"].(map[string]any)
		input, err := parseFunctionArguments(function["arguments"])
		if err != nil {
			return nil, fmt.Errorf("responses function call %q arguments: %w", getString(call, "id"), err)
		}
		content = append(content, map[string]any{
			"type": "tool_use", "id": getString(call, "id"), "name": getString(function, "name"), "input": input,
		})
	}
	stop := "end_turn"
	if parsed.incomplete {
		stop = "max_tokens"
	} else if len(parsed.toolCalls) > 0 {
		stop = "tool_use"
	} else if parsed.refusal != "" {
		stop = "refusal"
	}
	usage, _ := data["usage"].(map[string]any)
	return map[string]any{
		"id":          responseIDForAnthropic(data),
		"type":        "message",
		"role":        "assistant",
		"model":       model,
		"content":     content,
		"stop_reason": stop,
		"usage":       openAIUsageToAnthropic(usage, "input_tokens", "output_tokens", "input_tokens_details"),
	}, nil
}

type parsedResponsesOutput struct {
	text string
	// reasoning 是 reasoning item 的 summary 正文。只有 Chat 目标会落地成
	// reasoning_content；Anthropic 目标丢弃，见 parseResponsesOutput 的注释。
	reasoning        string
	refusal          string
	toolCalls        []any
	incomplete       bool
	incompleteReason string
}

func parseResponsesOutput(data map[string]any) (parsedResponsesOutput, error) {
	if getString(data, "status") == "failed" || data["error"] != nil {
		message := "Responses 上游返回失败响应"
		if e, ok := data["error"].(map[string]any); ok && getString(e, "message") != "" {
			message += ": " + getString(e, "message")
		}
		return parsedResponsesOutput{}, fmt.Errorf("%s", message)
	}
	output, ok := data["output"].([]any)
	if !ok {
		return parsedResponsesOutput{}, fmt.Errorf("responses response output must be an array, got %T", data["output"])
	}
	details, _ := data["incomplete_details"].(map[string]any)
	parsed := parsedResponsesOutput{incomplete: getString(data, "status") == "incomplete", incompleteReason: getString(details, "reason")}
	for itemIndex, value := range output {
		item, ok := value.(map[string]any)
		if !ok {
			return parsedResponsesOutput{}, fmt.Errorf("responses output item %d must be an object", itemIndex)
		}
		switch getString(item, "type") {
		case "message":
			content, ok := item["content"].([]any)
			if !ok {
				return parsedResponsesOutput{}, fmt.Errorf("responses message output item %d content must be an array", itemIndex)
			}
			for contentIndex, partValue := range content {
				part, ok := partValue.(map[string]any)
				if !ok {
					return parsedResponsesOutput{}, fmt.Errorf("responses message content %d must be an object", contentIndex)
				}
				switch getString(part, "type") {
				case "output_text":
					parsed.text += getString(part, "text")
				case "refusal":
					parsed.refusal += getString(part, "refusal")
				default:
					return parsedResponsesOutput{}, fmt.Errorf("unsupported responses output message content %q", getString(part, "type"))
				}
			}
		case "function_call":
			arguments, err := functionArgumentString(item["arguments"])
			if err != nil {
				return parsedResponsesOutput{}, fmt.Errorf("responses function call %q arguments: %w", getString(item, "call_id"), err)
			}
			callID := getString(item, "call_id")
			if callID == "" {
				return parsedResponsesOutput{}, fmt.Errorf("responses function call is missing call_id")
			}
			parsed.toolCalls = append(parsed.toolCalls, map[string]any{
				"id": callID, "type": "function",
				"function": map[string]any{"name": getString(item, "name"), "arguments": arguments},
			})
		case "reasoning":
			// 取出 summary 正文，由调用方决定怎么落地：Chat 目标写 reasoning_content，
			// Anthropic 目标丢弃（伪造 thinking 块要编造 signature，客户端把这段
			// 历史回传给 Anthropic 时验签会失败）。这里只负责解析，不做协议决策。
			parsed.reasoning += responsesSummaryText(item)
		case "custom_tool_call":
			callID := getString(item, "call_id")
			if callID == "" {
				return parsedResponsesOutput{}, fmt.Errorf("responses custom tool call is missing call_id")
			}
			arguments := marshalFunctionArguments(map[string]any{"input": getString(item, "input")})
			parsed.toolCalls = append(parsed.toolCalls, map[string]any{
				"id": callID, "type": "function",
				"function": map[string]any{"name": getString(item, "name"), "arguments": arguments},
			})
		default:
			return parsedResponsesOutput{}, fmt.Errorf("unsupported responses output item %q", getString(item, "type"))
		}
	}
	return parsed, nil
}

func responsesUsageToChat(value any) map[string]any {
	usage, _ := value.(map[string]any)
	in := getIntDefault(usage, "input_tokens", 0)
	out := getIntDefault(usage, "output_tokens", 0)
	return map[string]any{"prompt_tokens": in, "completion_tokens": out, "total_tokens": in + out}
}

func responseCreatedAt(data map[string]any) int64 {
	switch v := data["created_at"].(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	}
	return nowUnix()
}

func responseIDForChat(data map[string]any) string {
	if id := getString(data, "id"); id != "" {
		return id
	}
	return "chatcmpl-" + shortID()
}

func responseIDForAnthropic(data map[string]any) string {
	if id := getString(data, "id"); id != "" {
		return id
	}
	return "msg_" + shortID()
}

func markResponseIncomplete(response map[string]any) {
	response["status"] = "incomplete"
	response["incomplete_details"] = map[string]any{"reason": "max_output_tokens"}
}

func anthropicStopReasonToChat(reason string) string {
	switch reason {
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "end_turn", "stop_sequence", "pause_turn", "refusal", "":
		return "stop"
	default:
		return "stop"
	}
}

func chatFinishReasonToAnthropic(reason string) string {
	switch reason {
	case "length":
		return "max_tokens"
	case "tool_calls", "function_call":
		return "tool_use"
	case "content_filter":
		return "refusal"
	case "stop", "":
		return "end_turn"
	default:
		return "end_turn"
	}
}

func openAIChatToResponsesResponse(data map[string]any, model string) (map[string]any, error) {
	choice := firstChoice(data)
	var content any
	var toolCalls any
	var thinking string
	if message, ok := choice["message"].(map[string]any); ok {
		if err := rejectOpenAIChatRefusal(message); err != nil {
			return nil, err
		}
		content = message["content"]
		thinking = chatReasoningText(message)
		if text, ok := content.(string); ok {
			if thought, answer, split := splitLeadingThinkBlock(text); split {
				if thinking == "" {
					thinking = thought
				}
				content = answer
			}
		}
		toolCalls = message["tool_calls"]
	}
	output, err := openAIChatContentToResponsesOutput(content, toolCalls)
	if err != nil {
		return nil, err
	}
	if thinking != "" {
		output = append([]any{responsesReasoningItem(thinking)}, output...)
	}
	usage, _ := data["usage"].(map[string]any)
	result := map[string]any{
		"id":         "resp_" + shortID(),
		"object":     "response",
		"created_at": nowUnix(),
		"model":      model,
		"status":     "completed",
		"output":     output,
		"usage": map[string]any{
			"input_tokens":  getIntDefault(usage, "prompt_tokens", 0),
			"output_tokens": getIntDefault(usage, "completion_tokens", 0),
		},
	}
	if getString(choice, "finish_reason") == "length" {
		markResponseIncomplete(result)
	}
	return result, nil
}

func rejectOpenAIChatRefusal(message map[string]any) error {
	refusal, exists := message["refusal"]
	if !exists || refusal == nil {
		return nil
	}
	text, ok := refusal.(string)
	if !ok {
		return fmt.Errorf("unsupported openai chat refusal value %T", refusal)
	}
	return fmt.Errorf("unsupported openai chat refusal %q", text)
}

// parsedAnthropicContent 是 Anthropic 响应内容拆解后的结果。
type parsedAnthropicContent struct {
	text string
	// reasoning 是 thinking 块的正文，映射到 Chat 的 reasoning_content 或
	// Responses 的 reasoning item。redacted_thinking 不进这里：加密 blob 没有明文。
	reasoning   string
	toolCalls   []any
	textPresent bool
}

func anthropicContentToOpenAIChat(content any) (parsedAnthropicContent, error) {
	blocks, err := checkedAnthropicResponseBlocks(content)
	if err != nil {
		return parsedAnthropicContent{}, err
	}
	var parsed parsedAnthropicContent
	for _, block := range blocks {
		switch blockType := getString(block, "type"); {
		case blockType == "text":
			parsed.textPresent = true
			parsed.text += getString(block, "text")
		case blockType == "thinking":
			parsed.reasoning += getString(block, "thinking")
		case blockType == "tool_use":
			input, ok := block["input"].(map[string]any)
			if !ok {
				return parsedAnthropicContent{}, fmt.Errorf("anthropic tool_use %q arguments must be a JSON object", getString(block, "id"))
			}
			parsed.toolCalls = append(parsed.toolCalls, map[string]any{
				"id": getString(block, "id"), "type": "function",
				"function": map[string]any{
					"name": getString(block, "name"), "arguments": marshalFunctionArguments(input),
				},
			})
		}
	}
	return parsed, nil
}

func anthropicContentToResponsesOutput(content any) ([]any, error) {
	parsed, err := anthropicContentToOpenAIChat(content)
	if err != nil {
		return nil, err
	}
	calls := make([]any, 0, len(parsed.toolCalls))
	for _, value := range parsed.toolCalls {
		call, _ := value.(map[string]any)
		function, _ := call["function"].(map[string]any)
		calls = append(calls, responsesFunctionCallItem(
			getString(call, "id"), getString(function, "name"), getString(function, "arguments"),
		))
	}
	out := responsesOutput(parsed.text, calls, parsed.textPresent)
	if parsed.reasoning == "" {
		return out, nil
	}
	// reasoning item 排在 message / function_call 之前，与上游给出的块顺序一致
	// （Anthropic 总是先思考再回答），也与流式路径按 output_index 的排布一致。
	return append([]any{responsesReasoningItem(parsed.reasoning)}, out...), nil
}

// responsesReasoningItem 组装非流式的 reasoning output item。
// 结构与流式的 streamReasoningItem 保持一致，两条路径产出必须能互换。
func responsesReasoningItem(text string) map[string]any {
	return map[string]any{
		"type": "reasoning", "id": "rs_" + shortID(), "status": "completed",
		"summary": []any{map[string]any{"type": "summary_text", "text": text}},
	}
}

func openAIChatContentToResponsesOutput(content, toolCalls any) ([]any, error) {
	normalized, textPresent, err := normalizeOpenAIResponseContent(content)
	if err != nil {
		return nil, err
	}
	text := extractText(normalized)
	var calls []any
	if toolCalls != nil {
		arr, ok := toolCalls.([]any)
		if !ok {
			return nil, fmt.Errorf("openai chat tool_calls must be an array")
		}
		for _, value := range arr {
			call, ok := value.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("unsupported openai chat tool call %T", value)
			}
			if callType := getString(call, "type"); callType != "" && callType != "function" {
				return nil, fmt.Errorf("unsupported openai chat tool call type %q", callType)
			}
			function, _ := call["function"].(map[string]any)
			arguments, err := functionArgumentString(function["arguments"])
			if err != nil {
				return nil, fmt.Errorf("openai chat tool call %q arguments: %w", getString(call, "id"), err)
			}
			calls = append(calls, responsesFunctionCallItem(getString(call, "id"), getString(function, "name"), arguments))
		}
	}
	return responsesOutput(text, calls, textPresent), nil
}

func responsesOutput(text string, calls []any, textPresent bool) []any {
	out := make([]any, 0, len(calls)+1)
	if textPresent || len(calls) == 0 {
		out = append(out, map[string]any{
			"type":    "message",
			"id":      "msg_" + shortID(),
			"role":    "assistant",
			"status":  "completed",
			"content": []any{map[string]any{"type": "output_text", "text": text}},
		})
	}
	return append(out, calls...)
}

func responsesFunctionCallItem(callID, name, arguments string) map[string]any {
	if callID == "" {
		callID = "call_" + shortID()
	}
	return map[string]any{
		"type": "function_call", "id": "fc_" + shortID(), "call_id": callID,
		"name": name, "arguments": arguments, "status": "completed",
	}
}

func functionArgumentString(arguments any) (string, error) {
	if value, ok := arguments.(string); ok {
		if _, err := parseFunctionArguments(value); err != nil {
			return "", err
		}
		return value, nil
	}
	object, err := parseFunctionArguments(arguments)
	if err != nil {
		return "", err
	}
	return marshalFunctionArguments(object), nil
}

func checkedAnthropicResponseBlocks(content any) ([]map[string]any, error) {
	arr, ok := content.([]any)
	if !ok {
		return nil, fmt.Errorf("anthropic response content must be an array, got %T", content)
	}
	out := make([]map[string]any, 0, len(arr))
	for _, value := range arr {
		block, ok := value.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("unsupported anthropic response content block %T", value)
		}
		switch blockType := getString(block, "type"); {
		case blockType == "text" || blockType == "tool_use" || blockType == "thinking":
			out = append(out, block)
		case blockType == "redacted_thinking":
			// 加密 blob 没有明文可呈现，整块丢弃。放行但不产出字段会更绕：调用方
			// 拿到块还得再判一次类型。
		default:
			return nil, fmt.Errorf("unsupported anthropic response content block %q", blockType)
		}
	}
	return out, nil
}

func normalizeOpenAIResponseContent(content any) ([]any, bool, error) {
	if content == nil {
		return nil, false, nil
	}
	if text, ok := content.(string); ok {
		return []any{map[string]any{"type": "text", "text": text}}, true, nil
	}
	arr, ok := content.([]any)
	if !ok {
		return nil, false, fmt.Errorf("openai chat response content must be a string or array, got %T", content)
	}
	out := make([]any, 0, len(arr))
	for _, value := range arr {
		block, ok := value.(map[string]any)
		if !ok {
			return nil, false, fmt.Errorf("unsupported openai chat response content block %T", value)
		}
		switch blockType := getString(block, "type"); blockType {
		case "text":
			out = append(out, map[string]any{"type": "text", "text": fmt.Sprintf("%v", block["text"])})
		default:
			return nil, false, fmt.Errorf("unsupported openai chat response content block %q", blockType)
		}
	}
	return out, true, nil
}

// splitLeadingThinkBlock 只拆分正文首段完整标签，不猜测截断或正文中的标签。
func splitLeadingThinkBlock(text string) (thinking, answer string, ok bool) {
	leading := strings.TrimLeft(text, " \t\r\n")
	for _, tag := range []string{"think", "thinking"} {
		open, close := "<"+tag+">", "</"+tag+">"
		if strings.HasPrefix(leading, open) {
			if end := strings.Index(leading[len(open):], close); end >= 0 {
				end += len(open)
				return leading[len(open):end], leading[end+len(close):], true
			}
		}
	}
	return "", text, false
}

func chatReasoningText(message map[string]any) string {
	if text := getString(message, "reasoning_content"); text != "" {
		return text
	}
	return getString(message, "reasoning")
}

func anthropicUsageToOpenAI(usage map[string]any, inputKey, outputKey, detailsKey string) map[string]any {
	input := getIntDefault(usage, "input_tokens", 0) + getIntDefault(usage, "cache_read_input_tokens", 0) + getIntDefault(usage, "cache_creation_input_tokens", 0)
	output := getIntDefault(usage, "output_tokens", 0)
	result := map[string]any{inputKey: input, outputKey: output, "total_tokens": input + output}
	if cached := getIntDefault(usage, "cache_read_input_tokens", 0); cached > 0 {
		result[detailsKey] = map[string]any{"cached_tokens": cached}
	}
	return result
}

func openAICacheRead(usage map[string]any, detailsKey string) int {
	details, _ := usage[detailsKey].(map[string]any)
	for _, value := range []int{getIntDefault(details, "cached_tokens", 0), getIntDefault(usage, "cache_read_input_tokens", 0), getIntDefault(usage, "prompt_cache_hit_tokens", 0)} {
		if value > 0 {
			return value
		}
	}
	return 0
}

func openAIUsageToAnthropic(usage map[string]any, inputKey, outputKey, detailsKey string) map[string]any {
	cached := openAICacheRead(usage, detailsKey)
	created := max(0, getIntDefault(usage, "cache_creation_input_tokens", 0))
	result := map[string]any{"input_tokens": max(0, getIntDefault(usage, inputKey, 0)-cached-created), "output_tokens": getIntDefault(usage, outputKey, 0)}
	if cached > 0 || created > 0 {
		result["cache_read_input_tokens"], result["cache_creation_input_tokens"] = cached, created
	}
	return result
}

func firstChoice(data map[string]any) map[string]any {
	choices, ok := data["choices"].([]any)
	if !ok || len(choices) == 0 {
		return map[string]any{}
	}
	choice, _ := choices[0].(map[string]any)
	if choice == nil {
		return map[string]any{}
	}
	return choice
}

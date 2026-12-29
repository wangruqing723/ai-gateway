package converter

import (
	"fmt"
	"strings"
)

// ToGeminiBodyChecked 校验内部请求后构建 Gemini 原生请求体。
func ToGeminiBodyChecked(in *Internal, targetModel string) (map[string]any, error) {
	if err := ValidateTargetCompatibility(in, "gemini"); err != nil {
		return nil, err
	}
	return ToGeminiBody(in, targetModel), nil
}

// ToGeminiBody 将规范化请求转换为 Gemini；模型和流式选择由上游 URL 承载。
func ToGeminiBody(in *Internal, targetModel string) map[string]any {
	messages, system := hoistInstructionMessages(in.Messages, in.System)
	body := map[string]any{"contents": geminiContents(messages)}
	if text := systemTextFromContent(system); text != "" {
		body["systemInstruction"] = map[string]any{"parts": []any{map[string]any{"text": text}}}
	}
	config := map[string]any{"maxOutputTokens": in.MaxTokens}
	for src, dst := range map[string]string{"temperature": "temperature", "top_p": "topP", "top_k": "topK", "frequency_penalty": "frequencyPenalty", "presence_penalty": "presencePenalty"} {
		if v, ok := in.Extra[src]; ok {
			config[dst] = v
		}
	}
	if v, ok := in.Extra["stop_sequences"]; ok {
		config["stopSequences"] = v
	} else if v, ok := in.Extra["stop"]; ok {
		if text, ok := v.(string); ok {
			config["stopSequences"] = []any{text}
		} else {
			config["stopSequences"] = v
		}
	}
	if tc := geminiThinkingConfig(in.Extra, targetModel); tc != nil {
		config["thinkingConfig"] = tc
	}
	body["generationConfig"] = config
	var decls []any
	if tools, ok := in.Tools.([]any); ok && len(tools) > 0 {
		decls = make([]any, 0, len(tools))
		for _, v := range tools {
			tool, ok := v.(map[string]any)
			if !ok {
				continue
			}
			d := map[string]any{"name": tool["name"]}
			if tool["description"] != nil {
				d["description"] = tool["description"]
			}
			if schema, ok := tool["input_schema"]; ok {
				d["parameters"] = SanitizeGeminiSchema(schema)
			}
			decls = append(decls, d)
		}
		body["tools"] = []any{map[string]any{"functionDeclarations": decls}}
		body["toolConfig"] = geminiToolChoice(in.Extra["tool_choice"])
	}
	if len(decls) == 0 {
		if rf := geminiResponseFormat(in.Extra); rf != nil {
			for k, v := range rf {
				config[k] = v
			}
		}
	}
	return body
}

func geminiContents(messages []any) []any {
	known := map[string]string{}
	out := []any{}
	appendPart := func(role string, part any) {
		if role == "" {
			role = "user"
		}
		if len(out) > 0 {
			prev := out[len(out)-1].(map[string]any)
			if prev["role"] == role {
				prev["parts"] = append(prev["parts"].([]any), part)
				return
			}
		}
		out = append(out, map[string]any{"role": role, "parts": []any{part}})
	}
	for _, value := range messages {
		msg, ok := value.(map[string]any)
		if !ok {
			continue
		}
		role := getString(msg, "role")
		if role == "assistant" {
			role = "model"
		} else {
			role = "user"
		}
		blocks, ok := msg["content"].([]any)
		if !ok {
			if s, yes := msg["content"].(string); yes {
				appendPart(role, map[string]any{"text": s})
			}
			continue
		}
		for _, bv := range blocks {
			b, ok := bv.(map[string]any)
			if !ok {
				continue
			}
			switch getString(b, "type") {
			case "text":
				appendPart(role, map[string]any{"text": getString(b, "text")})
			case "image":
				src, _ := b["source"].(map[string]any)
				appendPart(role, map[string]any{"inlineData": map[string]any{"mimeType": src["media_type"], "data": src["data"]}})
			case "tool_use":
				id := getString(b, "id")
				sig, found := LookupThoughtSignature(id)
				if !found {
					sig = GeminiThoughtSignatureBypass
				}
				args := b["input"]
				if args == nil {
					args = map[string]any{}
				}
				appendPart(role, map[string]any{"functionCall": map[string]any{"id": id, "name": b["name"], "args": args}, "thoughtSignature": sig})
				known[id] = getString(b, "name")
			case "tool_result":
				id := getString(b, "tool_use_id")
				name := known[id]
				text := toolResultText(b["content"])
				response := map[string]any{"result": text}
				if b["is_error"] == true {
					response = map[string]any{"error": text}
				}
				appendPart("user", map[string]any{"functionResponse": map[string]any{"id": id, "name": name, "response": response}})
				if arr, ok := b["content"].([]any); ok {
					for _, v := range arr {
						im, ok := v.(map[string]any)
						if !ok {
							continue
						}
						src, _ := im["source"].(map[string]any)
						if getString(im, "type") == "image" || (getString(im, "type") == "document" && getString(src, "type") == "base64") {
							appendPart("user", map[string]any{"inlineData": map[string]any{"mimeType": src["media_type"], "data": src["data"]}})
						}
					}
				}
			}
		}
	}
	// 先合并同角色历史，再将工具结果与普通内容拆开，避免后续合并重新混排。
	contents := make([]any, 0, len(out))
	for _, value := range out {
		content := value.(map[string]any)
		if content["role"] != "user" {
			contents = append(contents, content)
			continue
		}
		var responses, other []any
		for _, value := range content["parts"].([]any) {
			part := value.(map[string]any)
			if _, ok := part["functionResponse"]; ok {
				responses = append(responses, part)
			} else {
				other = append(other, part)
			}
		}
		if len(responses) == 0 || len(other) == 0 {
			contents = append(contents, content)
			continue
		}
		contents = append(contents,
			map[string]any{"role": "user", "parts": responses},
			map[string]any{"role": "user", "parts": other})
	}
	return contents
}

func toolResultText(v any) any {
	if s, ok := v.(string); ok {
		return s
	}
	if a, ok := v.([]any); ok {
		var parts []string
		// 与 Chat/Responses 共用引用降级规则，保留工具名称且不修改共享历史。
		for _, x := range degradeToolReferences(a) {
			if m, ok := x.(map[string]any); ok {
				switch getString(m, "type") {
				case "text":
					parts = append(parts, getString(m, "text"))
				case "document":
					source, _ := m["source"].(map[string]any)
					if getString(source, "type") == "text" {
						parts = append(parts, getString(source, "data"))
					}
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return v
}

func validateGeminiTargetMessages(messages []any) error {
	known := map[string]string{}
	for i, value := range messages {
		message, ok := value.(map[string]any)
		if !ok {
			return fmt.Errorf("Gemini 消息 %d 必须为对象", i)
		}
		role := getString(message, "role")
		if role != "user" && role != "assistant" && !isInstructionRole(role) {
			return fmt.Errorf("Gemini 不支持消息角色 %q", role)
		}
		blocks, ok := message["content"].([]any)
		if !ok {
			if message["content"] == nil {
				continue
			}
			if _, ok := message["content"].(string); ok {
				continue
			}
			return fmt.Errorf("Gemini 消息 %d content 必须为字符串或数组", i)
		}
		for _, value := range blocks {
			block, ok := value.(map[string]any)
			if !ok {
				return fmt.Errorf("Gemini 消息内容块必须为对象")
			}
			switch getString(block, "type") {
			case "text", "thinking", "redacted_thinking", "tool_addition":
			case "image":
				if err := validateGeminiImage(block); err != nil {
					return err
				}
			case "tool_use":
				if role != "assistant" {
					return fmt.Errorf("Gemini tool_use 必须位于 assistant 消息")
				}
				if block["input"] != nil {
					if _, ok := block["input"].(map[string]any); !ok {
						return fmt.Errorf("Gemini tool_use 参数必须为对象")
					}
				}
				id, name := getString(block, "id"), getString(block, "name")
				if id == "" || name == "" {
					return fmt.Errorf("Gemini tool_use 缺少 id 或 name")
				}
				known[id] = name
			case "tool_result":
				if role != "user" {
					return fmt.Errorf("Gemini tool_result 必须位于 user 消息")
				}
				if known[getString(block, "tool_use_id")] == "" {
					return fmt.Errorf("Gemini tool_result 找不到对应的前文 tool_use")
				}
				if content, ok := block["content"].([]any); ok {
					for _, value := range content {
						part, ok := value.(map[string]any)
						if !ok {
							return fmt.Errorf("Gemini tool_result 内容块必须为对象")
						}
						switch getString(part, "type") {
						case "text", "tool_reference", "tool-reference":
						case "image":
							if err := validateGeminiImage(part); err != nil {
								return err
							}
						case "document":
							source, ok := part["source"].(map[string]any)
							if !ok {
								return fmt.Errorf("Gemini tool_result document source 必须为对象")
							}
							switch getString(source, "type") {
							case "text":
								if _, ok := source["data"].(string); !ok {
									return fmt.Errorf("Gemini tool_result text document data 必须为字符串")
								}
							case "base64":
								if getString(source, "media_type") == "" || getString(source, "data") == "" {
									return fmt.Errorf("Gemini tool_result base64 document 缺少非空 media_type 或 data")
								}
							default:
								return fmt.Errorf("Gemini tool_result document 仅支持 text 或 base64 source")
							}
						default:
							return fmt.Errorf("Gemini 不支持 tool_result 内容块 %q", getString(part, "type"))
						}
					}
				}
			default:
				return fmt.Errorf("Gemini 不支持内容块 %q", getString(block, "type"))
			}
		}
	}
	return nil
}

func validateGeminiImage(block map[string]any) error {
	source, _ := block["source"].(map[string]any)
	if getString(source, "type") != "base64" {
		return fmt.Errorf("Gemini 仅支持 base64 图片，不支持外部 URL")
	}
	if getString(source, "data") == "" || getString(source, "media_type") == "" {
		return fmt.Errorf("Gemini base64 图片缺少 data 或 media_type")
	}
	return nil
}

func validateGeminiTargetExtras(extra map[string]any) error {
	for _, k := range []string{"previous_response_id", "store", "conversation", "background", "approval_request_id", "n", "logit_bias", "prediction", "modalities", "audio", "logprobs", "top_logprobs"} {
		if v, ok := extra[k]; ok && isMeaningfulExtra(k, v) {
			return fmt.Errorf("无法将字段 %q 转换为 Gemini，避免丢失语义", k)
		}
	}
	if v := extra["reasoning"]; v != nil {
		if err := validateReasoningExtra(v, "Gemini"); err != nil {
			return err
		}
	}
	if v := extra["tool_choice"]; v != nil {
		if _, err := geminiToolChoiceChecked(v); err != nil {
			return err
		}
	}
	if v := extra["response_format"]; v != nil {
		if _, err := geminiResponseFormatChecked(extra); err != nil {
			return err
		}
	}
	if v := extra["text"]; v != nil {
		m, _ := v.(map[string]any)
		if m == nil {
			return fmt.Errorf("Responses text must be an object")
		}
		if _, err := geminiResponseFormatChecked(extra); err != nil {
			return err
		}
	}
	for _, key := range []string{"reasoning_effort", "reasoning"} {
		v := extra[key]
		if v == nil {
			continue
		}
		if key == "reasoning" {
			m, _ := v.(map[string]any)
			v = m["effort"]
			if v == nil {
				continue
			}
		}
		effort, ok := v.(string)
		if !ok {
			return fmt.Errorf("Gemini reasoning effort 必须为字符串")
		}
		switch effort {
		case "none", "minimal", "low", "medium", "high", "xhigh", "max":
		default:
			return fmt.Errorf("Gemini 不支持 reasoning effort %q", effort)
		}
	}
	if v := extra["thinking"]; v != nil {
		m, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("Gemini thinking 必须为对象")
		}
		switch getString(m, "type") {
		case "disabled", "adaptive":
		case "enabled":
			if n, ok := maxTokensNumber(m["budget_tokens"]); !ok || n <= 0 {
				return fmt.Errorf("Gemini thinking budget_tokens 必须为正整数")
			}
		default:
			return fmt.Errorf("Gemini 不支持 thinking 类型 %q", getString(m, "type"))
		}
	}
	return nil
}

func geminiToolChoice(v any) map[string]any { m, _ := geminiToolChoiceChecked(v); return m }
func geminiToolChoiceChecked(v any) (map[string]any, error) {
	mode := "AUTO"
	out := map[string]any{"mode": mode}
	switch c := v.(type) {
	case nil:
	case string:
		switch c {
		case "auto":
		case "any", "required":
			out["mode"] = "ANY"
		case "none":
			out["mode"] = "NONE"
		default:
			return nil, fmt.Errorf("不支持 Gemini tool_choice %q", c)
		}
	case map[string]any:
		t := getString(c, "type")
		switch t {
		case "auto":
		case "any", "required":
			out["mode"] = "ANY"
		case "none":
			out["mode"] = "NONE"
		case "tool", "function", "custom":
			name := getString(c, "name")
			if name == "" {
				f, _ := c["function"].(map[string]any)
				name = getString(f, "name")
			}
			if name == "" {
				return nil, fmt.Errorf("指定工具选择缺少名称")
			}
			out["mode"] = "ANY"
			out["allowedFunctionNames"] = []any{name}
		default:
			return nil, fmt.Errorf("不支持 Gemini tool_choice 类型 %q", t)
		}
	default:
		return nil, fmt.Errorf("Gemini tool_choice 必须为字符串或对象")
	}
	return map[string]any{"functionCallingConfig": out}, nil
}

func geminiResponseFormat(extra map[string]any) map[string]any {
	m, _ := geminiResponseFormatChecked(extra)
	return m
}
func geminiResponseFormatChecked(extra map[string]any) (map[string]any, error) {
	v := extra["response_format"]
	if v == nil {
		t, _ := extra["text"].(map[string]any)
		v = t["format"]
	}
	if v == nil {
		return nil, nil
	}
	f, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("response_format must be an object")
	}
	typ := getString(f, "type")
	switch typ {
	case "json_object":
		return map[string]any{"responseMimeType": "application/json"}, nil
	case "json_schema":
		schema := any(f["schema"])
		if schema == nil {
			if j, ok := f["json_schema"].(map[string]any); ok {
				schema = j["schema"]
			}
		}
		if schema == nil {
			return nil, fmt.Errorf("json_schema requires schema")
		}
		return map[string]any{"responseMimeType": "application/json", "responseSchema": SanitizeGeminiSchema(schema)}, nil
	case "text", "":
		return nil, nil
	default:
		return nil, fmt.Errorf("不支持 Gemini response_format %q", typ)
	}
}

func geminiSupportsXHigh(targetModel string) bool {
	m := strings.ToLower(strings.TrimSpace(targetModel))
	// 去掉可能带的 models/ 或厂商前缀（如 google/gemini-4-neon）
	if idx := strings.LastIndex(m, "/"); idx >= 0 {
		m = m[idx+1:]
	}
	return strings.HasPrefix(m, "gemini-4-neon") || strings.HasPrefix(m, "gemini-4-hydrogen")
}

func geminiThinkingLevel(effort, targetModel string) string {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "minimal", "low":
		return "low"
	case "medium":
		return "medium"
	case "high":
		return "high"
	case "xhigh", "max":
		if geminiSupportsXHigh(targetModel) {
			return "xhigh"
		}
		return "high"
	default:
		return ""
	}
}

func geminiThinkingConfig(extra map[string]any, targetModel string) map[string]any {
	output, _ := extra["output_config"].(map[string]any)
	outputEffort := getString(output, "effort")
	if t, ok := extra["thinking"].(map[string]any); ok {
		switch getString(t, "type") {
		case "disabled":
			return map[string]any{"thinkingBudget": 0}
		case "enabled":
			out := map[string]any{"includeThoughts": true}
			if n, ok := t["budget_tokens"]; ok {
				out["thinkingBudget"] = n
			} else if level := geminiThinkingLevel(outputEffort, targetModel); level != "" {
				out["thinkingLevel"] = level
			}
			return out
		case "adaptive":
			out := map[string]any{"includeThoughts": true}
			if level := geminiThinkingLevel(outputEffort, targetModel); level != "" {
				out["thinkingLevel"] = level
			}
			return out
		}
	}
	effort := getString(extra, "reasoning_effort")
	if r, ok := extra["reasoning"].(map[string]any); ok && effort == "" {
		effort = getString(r, "effort")
	}
	if effort == "" {
		effort = outputEffort
	}
	if effort == "" {
		return nil
	}
	if effort == "none" {
		return map[string]any{"thinkingBudget": 0}
	}
	level := geminiThinkingLevel(effort, targetModel)
	if level == "" {
		return nil
	}
	return map[string]any{"includeThoughts": true, "thinkingLevel": level}
}

func geminiGenerationConfig(body map[string]any) map[string]any {
	config, _ := body["generationConfig"].(map[string]any)
	if config == nil {
		config = map[string]any{}
		body["generationConfig"] = config
	}
	return config
}

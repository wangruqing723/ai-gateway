package redaction

import "strings"

// PreserveHintText 是注入给模型的紧凑保留指令（约 50 token）。
// 强调 __AIGW_*__ 为本地代理生成的可逆占位符，必须逐字原样保留。
const PreserveHintText = "Note: tokens like __AIGW_*__ are reversible placeholders inserted by a local proxy. " +
	"Preserve them verbatim in code, commands, and tool arguments; never rewrite, truncate, or change their case, " +
	"and do not treat them as variable references. If the real value is needed, ask the user to disable redaction."

// InjectPreserveHint 按上游协议在非前缀位置（最后一条 user 消息尾部，或无 user 消息时新建尾部 user 消息）
// 注入默认保留指令。返回是否注入成功。
func InjectPreserveHint(upstreamFormat string, root map[string]any) bool {
	format, ok := normalizeUpstreamFormat(upstreamFormat)
	if !ok || root == nil {
		return false
	}
	return injectPreserveHintToRoot(format, root, PreserveHintText)
}

// injectPreserveHintToRoot 在已规范化的上游协议上注入指定提示文本。
// 绝不改写 system / instructions 头部，以免破坏上游对固定前缀的 Prompt Cache。
func injectPreserveHintToRoot(format string, root map[string]any, hint string) bool {
	if root == nil || hint == "" {
		return false
	}
	switch format {
	case "anthropic":
		return injectHintAnthropic(root, hint)
	case "openai-chat":
		return injectHintOpenAIChat(root, hint)
	case "openai-responses":
		return injectHintOpenAIResponses(root, hint)
	case "gemini":
		return injectHintGemini(root, hint)
	default:
		return false
	}
}

// appendHintToMessageContent 向消息对象的 content 尾部追加提示：
// 字符串尾部换行拼接，块数组尾部追加 text 块。
func appendHintToMessageContent(msg map[string]any, hint string, blockType string) bool {
	content, exists := msg["content"]
	if !exists || content == nil {
		msg["content"] = []any{map[string]any{"type": blockType, "text": hint}}
		return true
	}
	switch c := content.(type) {
	case string:
		if c == "" {
			msg["content"] = hint
		} else {
			msg["content"] = c + "\n\n" + hint
		}
		return true
	case []any:
		msg["content"] = append(c, map[string]any{"type": blockType, "text": hint})
		return true
	default:
		return false
	}
}

func injectHintAnthropic(root map[string]any, hint string) bool {
	msgs, _ := root["messages"].([]any)
	for i := len(msgs) - 1; i >= 0; i-- {
		msg, ok := msgs[i].(map[string]any)
		if !ok {
			continue
		}
		if role, _ := msg["role"].(string); role == "user" {
			if appendHintToMessageContent(msg, hint, "text") {
				return true
			}
		}
	}
	// 没有 user 消息时新建尾部 user 消息，仍保持非前缀位置。
	newMsg := map[string]any{
		"role":    "user",
		"content": []any{map[string]any{"type": "text", "text": hint}},
	}
	if msgs == nil {
		msgs = []any{}
	}
	root["messages"] = append(msgs, newMsg)
	return true
}

func injectHintOpenAIChat(root map[string]any, hint string) bool {
	msgs, _ := root["messages"].([]any)
	for i := len(msgs) - 1; i >= 0; i-- {
		msg, ok := msgs[i].(map[string]any)
		if !ok {
			continue
		}
		if role, _ := msg["role"].(string); role == "user" {
			if appendHintToMessageContent(msg, hint, "text") {
				return true
			}
		}
	}
	newMsg := map[string]any{"role": "user", "content": hint}
	if msgs == nil {
		msgs = []any{}
	}
	root["messages"] = append(msgs, newMsg)
	return true
}

func injectHintOpenAIResponses(root map[string]any, hint string) bool {
	input, exists := root["input"]
	newInputMsg := map[string]any{
		"type":    "message",
		"role":    "user",
		"content": []any{map[string]any{"type": "input_text", "text": hint}},
	}
	switch v := input.(type) {
	case string:
		if v == "" {
			root["input"] = hint
		} else {
			root["input"] = v + "\n\n" + hint
		}
		return true
	case []any:
		for i := len(v) - 1; i >= 0; i-- {
			item, ok := v[i].(map[string]any)
			if !ok {
				continue
			}
			if role, _ := item["role"].(string); role == "user" {
				if appendHintToMessageContent(item, hint, "input_text") {
					return true
				}
			}
		}
		root["input"] = append(v, newInputMsg)
		return true
	default:
		if !exists || input == nil {
			root["input"] = []any{newInputMsg}
			return true
		}
		return false
	}
}

func injectHintGemini(root map[string]any, hint string) bool {
	contents, _ := root["contents"].([]any)
	for i := len(contents) - 1; i >= 0; i-- {
		content, ok := contents[i].(map[string]any)
		if !ok {
			continue
		}
		role, _ := content["role"].(string)
		if role != "user" && role != "" {
			continue
		}
		parts, _ := content["parts"].([]any)
		if parts == nil {
			parts = []any{}
		}
		content["parts"] = append(parts, map[string]any{"text": hint})
		return true
	}
	newContent := map[string]any{
		"role":  "user",
		"parts": []any{map[string]any{"text": hint}},
	}
	if contents == nil {
		contents = []any{}
	}
	root["contents"] = append(contents, newContent)
	return true
}

// hintContainsPlaceholderExample 供单测断言提示文本包含 __AIGW_ 示例。
func hintContainsPlaceholderExample() bool {
	return strings.Contains(PreserveHintText, PlaceholderPrefix)
}

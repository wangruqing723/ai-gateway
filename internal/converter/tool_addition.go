package converter

// MergeAnthropicToolAdditions 在 Anthropic 同格式透传前把消息中的 tool_addition 块合并激活到顶层 tools。
//
// 典型结构为 role: "system" 消息内包含说明 text 块与若干 {"type": "tool_addition", "tool": {...}} 块，
// 同时在顶层 tools 中为对应工具附带 "defer_loading": true。本函数移除消息中的 tool_addition 块
// （仅当移除后消息 content 为空时丢弃整条消息），并按被引用工具名清除顶层 tools 对应项的 defer_loading；
// 对防御性内联完整工具定义则去重追加且不带 defer_loading。
//
// 严格采用写时拷贝，不修改原始 messages / tools 切片及其子 map，避免污染共享的 rawBody 影响后续候选。
func MergeAnthropicToolAdditions(body map[string]any) {
	if body == nil {
		return
	}
	messages, ok := body["messages"].([]any)
	if !ok || !hasToolAdditionBlock(messages) {
		return
	}

	activatedNames := map[string]struct{}{}
	inlineTools := []map[string]any{}

	newMessages := make([]any, 0, len(messages))
	for _, rawMsg := range messages {
		msg, ok := rawMsg.(map[string]any)
		if !ok {
			newMessages = append(newMessages, rawMsg)
			continue
		}
		content, ok := msg["content"].([]any)
		if !ok || !containsToolAddition(content) {
			newMessages = append(newMessages, rawMsg)
			continue
		}

		filtered := make([]any, 0, len(content))
		for _, rawBlock := range content {
			block, ok := rawBlock.(map[string]any)
			if !ok {
				filtered = append(filtered, rawBlock)
				continue
			}
			if getString(block, "type") != "tool_addition" {
				filtered = append(filtered, rawBlock)
				continue
			}
			tool, ok := block["tool"].(map[string]any)
			if !ok {
				continue
			}
			name := getString(tool, "name")
			if getString(tool, "type") == "tool_reference" {
				if name != "" {
					activatedNames[name] = struct{}{}
				}
				continue
			}
			// 防御性兼容内联完整工具定义（不带 tool_reference 类型）。
			if name != "" {
				activatedNames[name] = struct{}{}
				cloned := shallowCopyMap(tool)
				delete(cloned, "defer_loading")
				inlineTools = append(inlineTools, cloned)
			}
		}

		// 移除 tool_addition 后 content 为空则丢弃整条消息。
		if len(filtered) == 0 {
			continue
		}
		clonedMsg := shallowCopyMap(msg)
		clonedMsg["content"] = filtered
		newMessages = append(newMessages, clonedMsg)
	}
	body["messages"] = newMessages

	if len(activatedNames) == 0 && len(inlineTools) == 0 {
		return
	}

	existingTools, hasTools := body["tools"].([]any)
	existingNames := make(map[string]struct{}, len(existingTools)+len(inlineTools))
	newTools := make([]any, 0, len(existingTools)+len(inlineTools))
	for _, rawTool := range existingTools {
		tool, ok := rawTool.(map[string]any)
		if !ok {
			newTools = append(newTools, rawTool)
			continue
		}
		name := getString(tool, "name")
		existingNames[name] = struct{}{}
		if _, activated := activatedNames[name]; activated {
			if _, hasDefer := tool["defer_loading"]; hasDefer {
				cloned := shallowCopyMap(tool)
				delete(cloned, "defer_loading")
				newTools = append(newTools, cloned)
				continue
			}
		}
		newTools = append(newTools, rawTool)
	}

	for _, tool := range inlineTools {
		name := getString(tool, "name")
		if _, exists := existingNames[name]; exists {
			continue
		}
		newTools = append(newTools, tool)
		existingNames[name] = struct{}{}
	}

	if hasTools || len(newTools) > 0 {
		body["tools"] = newTools
	}
}

// hasToolAdditionBlock 检查 messages 中是否存在任意 type == "tool_addition" 的内容块。
func hasToolAdditionBlock(messages []any) bool {
	for _, rawMsg := range messages {
		msg, ok := rawMsg.(map[string]any)
		if !ok {
			continue
		}
		content, ok := msg["content"].([]any)
		if !ok {
			continue
		}
		if containsToolAddition(content) {
			return true
		}
	}
	return false
}

func containsToolAddition(content []any) bool {
	for _, rawBlock := range content {
		block, ok := rawBlock.(map[string]any)
		if !ok {
			continue
		}
		if getString(block, "type") == "tool_addition" {
			return true
		}
	}
	return false
}

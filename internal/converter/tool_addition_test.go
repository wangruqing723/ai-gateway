package converter

import (
	"reflect"
	"testing"
)

func deepCopyAny(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(tv))
		for k, val := range tv {
			out[k] = deepCopyAny(val)
		}
		return out
	case []any:
		out := make([]any, len(tv))
		for i, val := range tv {
			out[i] = deepCopyAny(val)
		}
		return out
	case []string:
		out := make([]string, len(tv))
		copy(out, tv)
		return out
	default:
		return v
	}
}

func textBlock(text string) map[string]any {
	return map[string]any{"type": "text", "text": text}
}

func toolAdditionRef(name string) map[string]any {
	return map[string]any{
		"type": "tool_addition",
		"tool": map[string]any{"type": "tool_reference", "name": name},
	}
}

func toolAdditionInline(tool map[string]any) map[string]any {
	return map[string]any{"type": "tool_addition", "tool": tool}
}

func TestMergeAnthropicToolAdditions(t *testing.T) {
	t.Run("nil body 直接返回", func(t *testing.T) {
		MergeAnthropicToolAdditions(nil)
	})

	t.Run("无 tool_addition 时完全不修改", func(t *testing.T) {
		rawMessages := []any{
			map[string]any{"role": "user", "content": []any{textBlock("hi")}},
		}
		rawTools := []any{
			map[string]any{"name": "Alpha", "defer_loading": true, "input_schema": map[string]any{"type": "object"}},
			map[string]any{"name": "Beta", "input_schema": map[string]any{"type": "object"}},
		}
		body := map[string]any{"messages": rawMessages, "tools": rawTools}

		MergeAnthropicToolAdditions(body)

		if got := body["messages"].([]any); len(got) != 1 || got[0].(map[string]any)["role"] != "user" {
			t.Fatalf("messages 异常: %#v", got)
		}
		if got := body["tools"].([]any); !reflect.DeepEqual(got, rawTools) {
			t.Fatalf("tools 不应被修改: %#v", got)
		}
		if reflect.ValueOf(body["messages"]).Pointer() != reflect.ValueOf(rawMessages).Pointer() {
			t.Fatalf("无 tool_addition 时不应重建 messages 切片")
		}
		if reflect.ValueOf(body["tools"]).Pointer() != reflect.ValueOf(rawTools).Pointer() {
			t.Fatalf("无 tool_addition 时不应重建 tools 切片")
		}
	})

	t.Run("system 消息保留 text 并激活引用工具", func(t *testing.T) {
		alpha := map[string]any{"name": "Alpha", "defer_loading": true, "input_schema": map[string]any{"type": "object"}}
		placeholder := map[string]any{"name": "DeferredToolPlaceholder", "defer_loading": true}
		body := map[string]any{
			"messages": []any{
				map[string]any{
					"role": "system",
					"content": []any{
						textBlock("以下的延迟工具可按需加载"),
						toolAdditionRef("Alpha"),
						toolAdditionRef("Beta"),
					},
				},
				map[string]any{"role": "user", "content": []any{textBlock("开始")}},
			},
			"tools": []any{alpha, placeholder},
		}

		MergeAnthropicToolAdditions(body)

		messages := body["messages"].([]any)
		if len(messages) != 2 {
			t.Fatalf("应保留 2 条消息，实际 %d", len(messages))
		}
		sys := messages[0].(map[string]any)
		if sys["role"] != "system" {
			t.Fatalf("role 应保持 system，实际 %#v", sys["role"])
		}
		content := sys["content"].([]any)
		if len(content) != 1 || content[0].(map[string]any)["type"] != "text" {
			t.Fatalf("应只保留 text 块，实际 %#v", content)
		}
		if content[0].(map[string]any)["text"] != "以下的延迟工具可按需加载" {
			t.Fatalf("text 内容异常: %#v", content[0])
		}

		tools := body["tools"].([]any)
		if len(tools) != 2 {
			t.Fatalf("tools 数量应保持 2，实际 %d", len(tools))
		}
		alphaTool := tools[0].(map[string]any)
		if _, has := alphaTool["defer_loading"]; has {
			t.Fatalf("被引用的 Alpha 应移除 defer_loading: %#v", alphaTool)
		}
		if alphaTool["input_schema"] == nil {
			t.Fatalf("Alpha 其余字段应保留: %#v", alphaTool)
		}
		placeholderTool := tools[1].(map[string]any)
		if placeholderTool["defer_loading"] != true {
			t.Fatalf("未被引用的延迟工具应保留 defer_loading: %#v", placeholderTool)
		}
	})

	t.Run("仅含 tool_addition 的空消息被移除", func(t *testing.T) {
		body := map[string]any{
			"messages": []any{
				map[string]any{"role": "user", "content": []any{textBlock("hi")}},
				map[string]any{"role": "system", "content": []any{toolAdditionRef("Alpha")}},
			},
			"tools": []any{
				map[string]any{"name": "Alpha", "defer_loading": true},
			},
		}

		MergeAnthropicToolAdditions(body)

		messages := body["messages"].([]any)
		if len(messages) != 1 {
			t.Fatalf("空消息应被移除，剩余 %d 条", len(messages))
		}
		if messages[0].(map[string]any)["role"] != "user" {
			t.Fatalf("应只剩 user 消息: %#v", messages[0])
		}
		alpha := body["tools"].([]any)[0].(map[string]any)
		if _, has := alpha["defer_loading"]; has {
			t.Fatalf("Alpha 应移除 defer_loading: %#v", alpha)
		}
	})

	t.Run("多条消息散布 tool_addition 且引用重复工具名", func(t *testing.T) {
		body := map[string]any{
			"messages": []any{
				map[string]any{"role": "system", "content": []any{textBlock("a"), toolAdditionRef("Alpha")}},
				map[string]any{"role": "user", "content": []any{textBlock("q")}},
				map[string]any{"role": "user", "content": []any{toolAdditionRef("Alpha"), toolAdditionRef("Beta"), textBlock("keep")}},
			},
			"tools": []any{
				map[string]any{"name": "Alpha", "defer_loading": true},
				map[string]any{"name": "Beta", "defer_loading": true},
				map[string]any{"name": "Gamma", "defer_loading": true},
			},
		}

		MergeAnthropicToolAdditions(body)

		messages := body["messages"].([]any)
		if len(messages) != 3 {
			t.Fatalf("消息数应保持 3，实际 %d", len(messages))
		}
		lastContent := messages[2].(map[string]any)["content"].([]any)
		if len(lastContent) != 1 || lastContent[0].(map[string]any)["text"] != "keep" {
			t.Fatalf("第三条消息应只保留 keep 文本块: %#v", lastContent)
		}
		tools := body["tools"].([]any)
		if len(tools) != 3 {
			t.Fatalf("tools 不应因重复引用而增加: %#v", tools)
		}
		if _, has := tools[0].(map[string]any)["defer_loading"]; has {
			t.Fatalf("Alpha 应移除 defer_loading: %#v", tools[0])
		}
		if _, has := tools[1].(map[string]any)["defer_loading"]; has {
			t.Fatalf("Beta 应移除 defer_loading: %#v", tools[1])
		}
		if tools[2].(map[string]any)["defer_loading"] != true {
			t.Fatalf("Gamma 应保留 defer_loading: %#v", tools[2])
		}
	})

	t.Run("内联工具定义补全且去重追加", func(t *testing.T) {
		cases := []struct {
			name          string
			body          map[string]any
			wantToolsLen  int
			wantToolNames []string
		}{
			{
				name: "顶层无同名时追加且移除 defer_loading",
				body: map[string]any{
					"messages": []any{
						map[string]any{
							"role": "system",
							"content": []any{
								textBlock("inline"),
								toolAdditionInline(map[string]any{
									"name":          "InlineTool",
									"description":   "desc",
									"input_schema":  map[string]any{"type": "object"},
									"defer_loading": true,
								}),
							},
						},
					},
					"tools": []any{
						map[string]any{"name": "Other", "defer_loading": true},
					},
				},
				wantToolsLen:  2,
				wantToolNames: []string{"Other", "InlineTool"},
			},
			{
				name: "顶层无 tools 字段时自动创建",
				body: map[string]any{
					"messages": []any{
						map[string]any{
							"role": "system",
							"content": []any{
								textBlock("inline"),
								toolAdditionInline(map[string]any{
									"name":          "InlineTool",
									"description":   "desc",
									"input_schema":  map[string]any{"type": "object"},
									"defer_loading": true,
								}),
							},
						},
					},
				},
				wantToolsLen:  1,
				wantToolNames: []string{"InlineTool"},
			},
			{
				name: "顶层已有同名时清除 defer_loading 且不重复追加",
				body: map[string]any{
					"messages": []any{
						map[string]any{
							"role": "system",
							"content": []any{
								textBlock("inline"),
								toolAdditionInline(map[string]any{
									"name":          "InlineTool",
									"description":   "desc",
									"input_schema":  map[string]any{"type": "object"},
									"defer_loading": true,
								}),
							},
						},
					},
					"tools": []any{
						map[string]any{"name": "InlineTool", "defer_loading": true},
					},
				},
				wantToolsLen:  1,
				wantToolNames: []string{"InlineTool"},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				MergeAnthropicToolAdditions(tc.body)

				messages := tc.body["messages"].([]any)
				if len(messages) != 1 {
					t.Fatalf("应保留 system 消息（带 text 块）: %#v", messages)
				}
				content := messages[0].(map[string]any)["content"].([]any)
				if len(content) != 1 || content[0].(map[string]any)["type"] != "text" {
					t.Fatalf("应只保留 text 块: %#v", content)
				}
				tools := tc.body["tools"].([]any)
				if len(tools) != tc.wantToolsLen {
					t.Fatalf("tools 数量 = %d，期望 %d: %#v", len(tools), tc.wantToolsLen, tools)
				}
				for i, wantName := range tc.wantToolNames {
					tool := tools[i].(map[string]any)
					if tool["name"] != wantName {
						t.Fatalf("tools[%d] 名称 = %#v，期望 %q", i, tool["name"], wantName)
					}
					if wantName == "Other" {
						if tool["defer_loading"] != true {
							t.Fatalf("未引用的 Other 应保留 defer_loading: %#v", tool)
						}
					} else if _, has := tool["defer_loading"]; has {
						t.Fatalf("激活后的工具不应带 defer_loading: %#v", tool)
					}
				}
			})
		}
	})

	t.Run("共享输入不可变性", func(t *testing.T) {
		rawTools := []any{
			map[string]any{"name": "Alpha", "defer_loading": true, "input_schema": map[string]any{"type": "object"}},
			map[string]any{"name": "Placeholder", "defer_loading": true},
		}
		rawInline := map[string]any{
			"name":          "InlineTool",
			"description":   "desc",
			"input_schema":  map[string]any{"type": "object"},
			"defer_loading": true,
		}
		rawMessages := []any{
			map[string]any{
				"role": "system",
				"content": []any{
					textBlock("说明"),
					toolAdditionRef("Alpha"),
					toolAdditionInline(rawInline),
				},
			},
			map[string]any{"role": "user", "content": []any{textBlock("hi")}},
		}
		snapshotTools := deepCopyAny(rawTools)
		snapshotMessages := deepCopyAny(rawMessages)
		snapshotInline := deepCopyAny(rawInline)

		body := map[string]any{"messages": rawMessages, "tools": rawTools}
		MergeAnthropicToolAdditions(body)

		if !reflect.DeepEqual(rawTools, snapshotTools) {
			t.Fatalf("原始 tools 被修改: %#v", rawTools)
		}
		if !reflect.DeepEqual(rawMessages, snapshotMessages) {
			t.Fatalf("原始 messages 被修改: %#v", rawMessages)
		}
		if !reflect.DeepEqual(rawInline, snapshotInline) {
			t.Fatalf("原始内联工具 map 被修改: %#v", rawInline)
		}
		if got := len(rawTools[0].(map[string]any)["input_schema"].(map[string]any)); got == 0 {
			t.Fatalf("嵌套 map 异常")
		}
		if rawTools[0].(map[string]any)["defer_loading"] != true {
			t.Fatalf("原始工具 defer_loading 被污染: %#v", rawTools[0])
		}
		if rawMessages[0].(map[string]any)["content"].([]any) == nil {
			t.Fatalf("原始 content 切片异常")
		}
		if len(rawMessages[0].(map[string]any)["content"].([]any)) != 3 {
			t.Fatalf("原始 content 切片长度被修改: %d", len(rawMessages[0].(map[string]any)["content"].([]any)))
		}
	})
}

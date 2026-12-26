package redaction

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// --- 测试辅助 ---

func jwNewEngine(t *testing.T, spec PolicySpec) (*Engine, *RequestTable) {
	t.Helper()
	eng, _ := newTestEngine(t, spec)
	return eng, NewRequestTable(eng.Vault())
}

func jwMask(t *testing.T, format string, payload any, spec PolicySpec, semantic SemanticDetector) (RequestMaskResult, map[string]any, *RequestTable) {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("编码测试请求失败: %v", err)
	}
	eng, table := jwNewEngine(t, spec)
	res, err := MaskRequestJSON(context.Background(), format, body, eng, table, semantic)
	if err != nil {
		t.Fatalf("MaskRequestJSON 返回错误: %v", err)
	}
	var out map[string]any
	dec := json.NewDecoder(bytes.NewReader(res.Body))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("解析脱敏结果失败: %v\nbody=%s", err, res.Body)
	}
	return res, out, table
}

func jwFindPlaceholder(t *testing.T, table *RequestTable, text, kind, wantRaw string) {
	t.Helper()
	prefix := PlaceholderPrefix + kind + "_"
	idx := strings.Index(text, prefix)
	if idx < 0 {
		t.Fatalf("文本中未找到 %s 类别占位符: %q", kind, text)
	}
	searchFrom := idx + len(prefix)
	end := strings.Index(text[searchFrom:], PlaceholderSuffix)
	if end < 0 {
		t.Fatalf("占位符未闭合: %q", text)
	}
	placeholder := text[idx : searchFrom+end+len(PlaceholderSuffix)]
	raw, ok := table.Lookup(placeholder)
	if !ok {
		t.Fatalf("还原表未找到占位符 %s", placeholder)
	}
	if raw != wantRaw {
		t.Fatalf("占位符 %s 还原 = %q, want %q", placeholder, raw, wantRaw)
	}
}

func jwAsMap(t *testing.T, v any) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("期望对象，实际 %T (%v)", v, v)
	}
	return m
}

func jwAsSlice(t *testing.T, v any) []any {
	t.Helper()
	arr, ok := v.([]any)
	if !ok {
		t.Fatalf("期望数组，实际 %T (%v)", v, v)
	}
	return arr
}

// --- Anthropic ---

func TestMaskRequestJSONAnthropicWhitelist(t *testing.T) {
	payload := map[string]any{
		"model": "claude-sonnet",
		"system": []any{
			map[string]any{
				"type":          "text",
				"text":          "system key sk-abcdefgh12345678",
				"cache_control": map[string]any{"type": "ephemeral"},
			},
		},
		"tools": []any{
			map[string]any{"name": "run", "description": "uses sk-abcdefgh12345678"},
		},
		"messages": []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "text", "text": "my key sk-abcdefgh12345678 at 10.0.1.24"},
					map[string]any{
						"type": "image",
						"source": map[string]any{
							"type": "base64",
							"data": "aW1hZ2Ugc2stYWJjZGVmZ2gxMjM0NTY3OA==",
						},
					},
				},
			},
			map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{
						"type":      "thinking",
						"thinking":  "sk-abcdefgh12345678",
						"signature": "sig-should-stay",
					},
					map[string]any{
						"type": "tool_use",
						"id":   "toolu_123",
						"name": "run_shell",
						"input": map[string]any{
							"cmd":    "curl -H key=sk-abcdefgh12345678",
							"count":  json.Number("3"),
							"flag":   true,
							"nested": map[string]any{"email": "alice@corp.com", "list": []any{"10.0.1.24", "plain"}},
						},
					},
					map[string]any{"type": "text", "text": "done"},
				},
			},
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{
						"type":        "tool_result",
						"tool_use_id": "toolu_123",
						"content": []any{
							map[string]any{"type": "text", "text": "ip=10.0.1.24"},
							map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": "sk-abcdefgh12345678"}},
						},
					},
				},
			},
		},
	}

	res, out, table := jwMask(t, "anthropic", payload, PolicySpec{}, nil)
	if !res.Changed || res.HitCount != 7 {
		t.Fatalf("Changed=%v HitCount=%d, want true/7; matches=%+v", res.Changed, res.HitCount, res.Matches)
	}
	if res.KindCounts[KindAPIKey] != 3 || res.KindCounts[KindIP] != 3 || res.KindCounts[KindEmail] != 1 {
		t.Fatalf("KindCounts 不正确: %+v", res.KindCounts)
	}

	if out["model"] != "claude-sonnet" {
		t.Fatalf("model 被改动: %v", out["model"])
	}
	sys := jwAsSlice(t, out["system"])[0].(map[string]any)
	sysText := sys["text"].(string)
	if strings.Contains(sysText, "sk-abcdefgh12345678") || !strings.Contains(sysText, PlaceholderPrefix) {
		t.Fatalf("system 未脱敏: %q", sysText)
	}
	if _, ok := sys["cache_control"]; !ok {
		t.Fatalf("cache_control 字段丢失")
	}
	tools := jwAsSlice(t, out["tools"])[0].(map[string]any)
	if tools["description"] != "uses sk-abcdefgh12345678" {
		t.Fatalf("tools 定义被触碰: %v", tools["description"])
	}

	msgs := jwAsSlice(t, out["messages"])
	userBlocks := jwAsSlice(t, msgs[0].(map[string]any)["content"])
	userText := userBlocks[0].(map[string]any)["text"].(string)
	if strings.Contains(userText, "sk-abcdefgh12345678") || strings.Contains(userText, "10.0.1.24") {
		t.Fatalf("user text 未脱敏: %q", userText)
	}
	img := userBlocks[1].(map[string]any)["source"].(map[string]any)
	if img["data"] != "aW1hZ2Ugc2stYWJjZGVmZ2gxMjM0NTY3OA==" {
		t.Fatalf("image base64 被改动: %v", img["data"])
	}

	assistantBlocks := jwAsSlice(t, msgs[1].(map[string]any)["content"])
	thinking := assistantBlocks[0].(map[string]any)
	if thinking["thinking"] != "sk-abcdefgh12345678" || thinking["signature"] != "sig-should-stay" {
		t.Fatalf("thinking/signature 被改动: %+v", thinking)
	}
	toolUse := assistantBlocks[1].(map[string]any)
	if toolUse["id"] != "toolu_123" || toolUse["name"] != "run_shell" {
		t.Fatalf("tool_use id/name 被改动: id=%v name=%v", toolUse["id"], toolUse["name"])
	}
	input := jwAsMap(t, toolUse["input"])
	if strings.Contains(input["cmd"].(string), "sk-abcdefgh12345678") || !strings.Contains(input["cmd"].(string), "__AIGW_API_KEY_") {
		t.Fatalf("tool_use.input.cmd 未脱敏: %v", input["cmd"])
	}
	if input["count"] != json.Number("3") {
		t.Fatalf("数字叶子被改动: %#v", input["count"])
	}
	if input["flag"] != true {
		t.Fatalf("布尔叶子被改动: %v", input["flag"])
	}
	nested := jwAsMap(t, input["nested"])
	nestedEmail := nested["email"].(string)
	if strings.Contains(nestedEmail, "alice@corp.com") || !strings.Contains(nestedEmail, PlaceholderPrefix+"EMAIL_") {
		t.Fatalf("nested email 未脱敏: %v", nested["email"])
	}
	if list := jwAsSlice(t, nested["list"]); strings.Contains(list[0].(string), "10.0.1.24") || list[1] != "plain" {
		t.Fatalf("nested list 处理错误: %v", list)
	}

	lastUserMsg := msgs[2].(map[string]any)
	toolResult := jwAsSlice(t, lastUserMsg["content"])[0].(map[string]any)
	if toolResult["tool_use_id"] != "toolu_123" {
		t.Fatalf("tool_use_id 被改动: %v", toolResult["tool_use_id"])
	}
	trBlocks := jwAsSlice(t, toolResult["content"])
	trText := trBlocks[0].(map[string]any)["text"].(string)
	if strings.Contains(trText, "10.0.1.24") {
		t.Fatalf("tool_result text 未脱敏: %q", trText)
	}
	trImage := trBlocks[1].(map[string]any)["source"].(map[string]any)
	if trImage["data"] != "sk-abcdefgh12345678" {
		t.Fatalf("tool_result image 被改动: %v", trImage["data"])
	}

	// 保留指令应追加在最后一条 user 消息尾部，且不进入 system 头部。
	lastUserBlocks := jwAsSlice(t, lastUserMsg["content"])
	tail := lastUserBlocks[len(lastUserBlocks)-1].(map[string]any)
	if tail["text"] != PreserveHintText {
		t.Fatalf("未在最后一条 user 消息尾部注入保留指令: %+v", tail)
	}
	if strings.Contains(sysText, "__AIGW_*__") {
		t.Fatalf("保留指令不应注入 system 前缀: %q", sysText)
	}
	if table.Count() == 0 {
		t.Fatalf("请求还原表为空")
	}
	jwFindPlaceholder(t, table, userText, KindAPIKey, "sk-abcdefgh12345678")
}

func TestMaskRequestJSONAnthropicSkipSystemAndNoUserFallback(t *testing.T) {
	payload := map[string]any{
		"system": "system sk-abcdefgh12345678",
		"messages": []any{
			map[string]any{"role": "assistant", "content": "assistant 10.0.1.24"},
		},
	}
	res, out, _ := jwMask(t, "anthropic", payload, PolicySpec{SkipSystem: true}, nil)
	if !res.Changed {
		t.Fatalf("预期发生脱敏")
	}
	if out["system"] != "system sk-abcdefgh12345678" {
		t.Fatalf("SkipSystem 时 system 不应被改动: %v", out["system"])
	}
	msgs := jwAsSlice(t, out["messages"])
	if len(msgs) != 2 {
		t.Fatalf("无 user 消息时应追加尾部 user 消息，实际消息数 %d", len(msgs))
	}
	newUser := msgs[1].(map[string]any)
	if newUser["role"] != "user" {
		t.Fatalf("新增尾消息角色错误: %v", newUser["role"])
	}
	blocks := jwAsSlice(t, newUser["content"])
	if blocks[len(blocks)-1].(map[string]any)["text"] != PreserveHintText {
		t.Fatalf("新增尾消息未包含保留指令: %+v", blocks)
	}
}

// --- OpenAI Chat ---

func TestMaskRequestJSONOpenAIChatWhitelist(t *testing.T) {
	payload := map[string]any{
		"model": "gpt-4.1",
		"tools": []any{
			map[string]any{"type": "function", "function": map[string]any{"name": "fs", "description": "sk-abcdefgh12345678"}},
		},
		"messages": []any{
			map[string]any{"role": "system", "content": "sys sk-abcdefgh12345678"},
			map[string]any{"role": "developer", "content": []any{map[string]any{"type": "text", "text": "dev sk-abcdefgh12345678"}}},
			map[string]any{"role": "user", "content": "hello sk-abcdefgh12345678"},
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "text", "text": "block ip 10.0.1.24"},
					map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://img/sk-abcdefgh12345678.png"}},
				},
			},
			map[string]any{
				"role":              "assistant",
				"content":           "calling tool",
				"reasoning_content": "reasoning sk-abcdefgh12345678",
				"tool_calls": []any{
					map[string]any{
						"id":           "call_1",
						"type":         "function",
						"tool_call_id": "call_1",
						"function": map[string]any{
							"name":      "fs",
							"arguments": `{"path": "sk-abcdefgh12345678", "n": 2, "ok": true, "deep": ["10.0.1.24", "keep"]}`,
						},
					},
					map[string]any{
						"id":   "call_2",
						"type": "function",
						"function": map[string]any{
							"name":      "fs",
							"arguments": `{"a": 1}`,
						},
					},
					map[string]any{
						"id":   "call_3",
						"type": "function",
						"function": map[string]any{
							"name":      "fs",
							"arguments": `{bad json sk-abcdefgh12345678`,
						},
					},
				},
			},
			map[string]any{"role": "tool", "tool_call_id": "call_1", "content": "output sk-abcdefgh12345678"},
			map[string]any{"role": "function", "name": "legacy", "content": "legacy 10.0.1.24"},
		},
	}

	res, out, table := jwMask(t, "openai-chat", payload, PolicySpec{}, nil)
	if !res.Changed || res.HitCount != 8 {
		t.Fatalf("Changed=%v HitCount=%d, want true/8; matches=%+v", res.Changed, res.HitCount, res.Matches)
	}
	if out["model"] != "gpt-4.1" {
		t.Fatalf("model 被改动: %v", out["model"])
	}
	tools := jwAsSlice(t, out["tools"])[0].(map[string]any)["function"].(map[string]any)
	if tools["description"] != "sk-abcdefgh12345678" {
		t.Fatalf("tools 被触碰: %v", tools["description"])
	}
	msgs := jwAsSlice(t, out["messages"])
	sysContent := msgs[0].(map[string]any)["content"].(string)
	if strings.Contains(sysContent, "sk-abcdefgh12345678") || !strings.Contains(sysContent, PlaceholderPrefix+"API_KEY_") {
		t.Fatalf("system 未按预期脱敏: %v", sysContent)
	}
	devBlock := jwAsSlice(t, msgs[1].(map[string]any)["content"])[0].(map[string]any)
	if strings.Contains(devBlock["text"].(string), "sk-abcdefgh12345678") {
		t.Fatalf("developer 内容未脱敏: %q", devBlock["text"])
	}
	user0 := msgs[2].(map[string]any)["content"].(string)
	if strings.Contains(user0, "sk-abcdefgh12345678") || !strings.Contains(user0, PlaceholderPrefix+"API_KEY_") {
		t.Fatalf("user 字符串内容未脱敏: %q", user0)
	}
	user1Blocks := jwAsSlice(t, msgs[3].(map[string]any)["content"])
	if strings.Contains(user1Blocks[0].(map[string]any)["text"].(string), "10.0.1.24") {
		t.Fatalf("user text 块未脱敏")
	}
	if user1Blocks[1].(map[string]any)["image_url"].(map[string]any)["url"] != "https://img/sk-abcdefgh12345678.png" {
		t.Fatalf("image_url 被改动")
	}
	assistant := msgs[4].(map[string]any)
	if assistant["reasoning_content"] != "reasoning sk-abcdefgh12345678" {
		t.Fatalf("reasoning_content 被改动: %v", assistant["reasoning_content"])
	}
	calls := jwAsSlice(t, assistant["tool_calls"])
	call0 := calls[0].(map[string]any)
	if call0["id"] != "call_1" || call0["tool_call_id"] != "call_1" {
		t.Fatalf("协议 ID 被改动: %+v", call0)
	}
	fn0 := call0["function"].(map[string]any)
	if fn0["name"] != "fs" {
		t.Fatalf("function.name 被改动: %v", fn0["name"])
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(fn0["arguments"].(string)), &args); err != nil {
		t.Fatalf("arguments 重新序列化不是合法 JSON: %v (%v)", err, fn0["arguments"])
	}
	if strings.Contains(args["path"].(string), "sk-abcdefgh12345678") || !strings.Contains(args["path"].(string), "__AIGW_API_KEY_") {
		t.Fatalf("arguments.path 未脱敏: %v", args["path"])
	}
	if args["n"] != float64(2) || args["ok"] != true {
		t.Fatalf("arguments 非字符串叶子被改动: %+v", args)
	}
	deep := jwAsSlice(t, args["deep"])
	if strings.Contains(deep[0].(string), "10.0.1.24") || deep[1] != "keep" {
		t.Fatalf("arguments 嵌套数组处理错误: %v", deep)
	}
	if calls[1].(map[string]any)["function"].(map[string]any)["arguments"] != `{"a": 1}` {
		t.Fatalf("无命中的 arguments 不应被重序列化: %v", calls[1].(map[string]any)["function"].(map[string]any)["arguments"])
	}
	if calls[2].(map[string]any)["function"].(map[string]any)["arguments"] != `{bad json sk-abcdefgh12345678` {
		t.Fatalf("非法 JSON arguments 不应被破坏")
	}
	toolMsg := msgs[5].(map[string]any)
	if toolMsg["tool_call_id"] != "call_1" {
		t.Fatalf("tool_call_id 被改动")
	}
	if strings.Contains(toolMsg["content"].(string), "sk-abcdefgh12345678") {
		t.Fatalf("role=tool content 未脱敏: %q", toolMsg["content"])
	}
	legacy := msgs[6].(map[string]any)
	if strings.Contains(legacy["content"].(string), "10.0.1.24") {
		t.Fatalf("role=function content 未脱敏: %q", legacy["content"])
	}
	// 最后一条 user 消息（index 3）尾部追加 text 块。
	lastUserBlocks := jwAsSlice(t, msgs[3].(map[string]any)["content"])
	tail := lastUserBlocks[len(lastUserBlocks)-1].(map[string]any)
	if tail["type"] != "text" || tail["text"] != PreserveHintText {
		t.Fatalf("chat 保留指令注入位置/内容错误: %+v", tail)
	}
	jwFindPlaceholder(t, table, fn0["arguments"].(string), KindAPIKey, "sk-abcdefgh12345678")
}

func TestMaskRequestJSONOpenAIChatSkipSystem(t *testing.T) {
	payload := map[string]any{
		"messages": []any{
			map[string]any{"role": "system", "content": "sys sk-abcdefgh12345678"},
			map[string]any{"role": "developer", "content": "dev sk-abcdefgh12345678"},
			map[string]any{"role": "user", "content": "user 10.0.1.24"},
		},
	}
	_, out, _ := jwMask(t, "openai-chat", payload, PolicySpec{SkipSystem: true}, nil)
	msgs := jwAsSlice(t, out["messages"])
	if msgs[0].(map[string]any)["content"] != "sys sk-abcdefgh12345678" ||
		msgs[1].(map[string]any)["content"] != "dev sk-abcdefgh12345678" {
		t.Fatalf("SkipSystem 时 system/developer 不应被改动: %+v", msgs[:2])
	}
	if strings.Contains(msgs[2].(map[string]any)["content"].(string), "10.0.1.24") {
		t.Fatalf("user 内容未脱敏")
	}
	if !strings.Contains(msgs[2].(map[string]any)["content"].(string), PreserveHintText) {
		t.Fatalf("user 字符串尾部未注入保留指令: %v", msgs[2].(map[string]any)["content"])
	}
}

// --- OpenAI Responses ---

func TestMaskRequestJSONOpenAIResponsesWhitelist(t *testing.T) {
	payload := map[string]any{
		"model":        "gpt-5",
		"instructions": "inst sk-abcdefgh12345678",
		"reasoning":    map[string]any{"effort": "high", "encrypted_content": "enc sk-abcdefgh12345678"},
		"tools":        []any{map[string]any{"name": "t", "description": "sk-abcdefgh12345678"}},
		"input": []any{
			map[string]any{
				"type":    "message",
				"role":    "developer",
				"content": []any{map[string]any{"type": "input_text", "text": "dev sk-abcdefgh12345678"}},
			},
			map[string]any{
				"type":    "message",
				"role":    "user",
				"content": []any{map[string]any{"type": "input_text", "text": "hello sk-abcdefgh12345678"}},
			},
			map[string]any{"type": "reasoning", "id": "rs_1", "encrypted_content": "enc sk-abcdefgh12345678"},
			map[string]any{
				"type":      "function_call",
				"id":        "fc_1",
				"call_id":   "call_abc",
				"name":      "run",
				"arguments": `{"token":"sk-abcdefgh12345678","n":5}`,
			},
			map[string]any{"type": "function_call_output", "call_id": "call_abc", "output": "result 10.0.1.24"},
			map[string]any{
				"type":    "custom_tool_call_output",
				"call_id": "call_def",
				"output":  []any{map[string]any{"type": "input_text", "text": "mail alice@corp.com"}},
			},
		},
	}

	res, out, table := jwMask(t, "openai-responses", payload, PolicySpec{}, nil)
	if !res.Changed || res.HitCount != 6 {
		t.Fatalf("Changed=%v HitCount=%d, want true/6; matches=%+v", res.Changed, res.HitCount, res.Matches)
	}
	if out["model"] != "gpt-5" {
		t.Fatalf("model 被改动")
	}
	if strings.Contains(out["instructions"].(string), "sk-abcdefgh12345678") {
		t.Fatalf("instructions 未脱敏: %v", out["instructions"])
	}
	reasoning := jwAsMap(t, out["reasoning"])
	if reasoning["encrypted_content"] != "enc sk-abcdefgh12345678" {
		t.Fatalf("reasoning 被改动: %+v", reasoning)
	}
	if jwAsSlice(t, out["tools"])[0].(map[string]any)["description"] != "sk-abcdefgh12345678" {
		t.Fatalf("tools 被改动")
	}
	items := jwAsSlice(t, out["input"])
	devText := jwAsSlice(t, items[0].(map[string]any)["content"])[0].(map[string]any)["text"].(string)
	if strings.Contains(devText, "sk-abcdefgh12345678") {
		t.Fatalf("developer message 未脱敏: %q", devText)
	}
	userText := jwAsSlice(t, items[1].(map[string]any)["content"])[0].(map[string]any)["text"].(string)
	if strings.Contains(userText, "sk-abcdefgh12345678") {
		t.Fatalf("user message 未脱敏: %q", userText)
	}
	rs := items[2].(map[string]any)
	if rs["encrypted_content"] != "enc sk-abcdefgh12345678" || rs["id"] != "rs_1" {
		t.Fatalf("reasoning item 被改动: %+v", rs)
	}
	fc := items[3].(map[string]any)
	if fc["call_id"] != "call_abc" || fc["id"] != "fc_1" || fc["name"] != "run" {
		t.Fatalf("function_call 协议字段被改动: %+v", fc)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(fc["arguments"].(string)), &args); err != nil {
		t.Fatalf("arguments 非法: %v", err)
	}
	if strings.Contains(args["token"].(string), "sk-abcdefgh12345678") || args["n"] != float64(5) {
		t.Fatalf("function_call.arguments 处理错误: %+v", args)
	}
	fco := items[4].(map[string]any)
	if fco["call_id"] != "call_abc" || strings.Contains(fco["output"].(string), "10.0.1.24") {
		t.Fatalf("function_call_output 处理错误: %+v", fco)
	}
	customOut := items[5].(map[string]any)
	if customOut["call_id"] != "call_def" {
		t.Fatalf("custom_tool_call_output.call_id 被改动")
	}
	customBlocks := jwAsSlice(t, customOut["output"])
	if strings.Contains(customBlocks[0].(map[string]any)["text"].(string), "alice@corp.com") {
		t.Fatalf("custom_tool_call_output.output 未脱敏")
	}
	// 保留指令追加到最后一条 user message 尾部。
	userBlocks := jwAsSlice(t, items[1].(map[string]any)["content"])
	if userBlocks[len(userBlocks)-1].(map[string]any)["text"] != PreserveHintText {
		t.Fatalf("responses 保留指令注入位置错误: %+v", userBlocks)
	}
	if strings.Contains(out["instructions"].(string), "__AIGW_*__") {
		t.Fatalf("保留指令不应进入 instructions 头部")
	}
	jwFindPlaceholder(t, table, fc["arguments"].(string), KindAPIKey, "sk-abcdefgh12345678")
}

func TestMaskRequestJSONOpenAIResponsesStringAndSkipSystem(t *testing.T) {
	payload := map[string]any{
		"instructions": "inst sk-abcdefgh12345678",
		"input": []any{
			map[string]any{"type": "message", "role": "developer", "content": "dev sk-abcdefgh12345678"},
			map[string]any{"type": "message", "role": "user", "content": "user 10.0.1.24"},
		},
	}
	_, out, _ := jwMask(t, "openai-responses", payload, PolicySpec{SkipSystem: true}, nil)
	if out["instructions"] != "inst sk-abcdefgh12345678" {
		t.Fatalf("SkipSystem 时 instructions 不应被改动")
	}
	items := jwAsSlice(t, out["input"])
	if items[0].(map[string]any)["content"] != "dev sk-abcdefgh12345678" {
		t.Fatalf("SkipSystem 时 developer 消息不应被改动")
	}
	userContent := items[1].(map[string]any)["content"].(string)
	if strings.Contains(userContent, "10.0.1.24") || !strings.Contains(userContent, PreserveHintText) {
		t.Fatalf("user 字符串内容处理错误: %q", userContent)
	}

	// 顶层 input 为字符串时同样脱敏并在尾部拼接提示。
	stringPayload := map[string]any{"input": "hi 10.0.1.24"}
	_, out2, _ := jwMask(t, "openai-responses", stringPayload, PolicySpec{}, nil)
	inputStr := out2["input"].(string)
	if strings.Contains(inputStr, "10.0.1.24") || !strings.HasSuffix(inputStr, PreserveHintText) {
		t.Fatalf("input 字符串处理错误: %q", inputStr)
	}
}

// --- Gemini ---

func TestMaskRequestJSONGeminiWhitelist(t *testing.T) {
	payload := map[string]any{
		"model": "gemini-2.5-pro",
		"systemInstruction": map[string]any{
			"parts": []any{map[string]any{"text": "sys sk-abcdefgh12345678"}},
		},
		"tools": []any{
			map[string]any{"functionDeclarations": []any{map[string]any{"name": "run", "description": "sk-abcdefgh12345678"}}},
		},
		"contents": []any{
			map[string]any{
				"role": "user",
				"parts": []any{
					map[string]any{"text": "hello sk-abcdefgh12345678 10.0.1.24"},
					map[string]any{"thought": true, "text": "thought sk-abcdefgh12345678"},
					map[string]any{"text": "signed sk-abcdefgh12345678", "thoughtSignature": "sig-1"},
				},
			},
			map[string]any{
				"role": "model",
				"parts": []any{
					map[string]any{
						"functionCall": map[string]any{
							"name": "run",
							"args": map[string]any{
								"token":  "sk-abcdefgh12345678",
								"n":      json.Number("2"),
								"nested": map[string]any{"mail": "alice@corp.com"},
							},
						},
					},
					map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": "sk-abcdefgh12345678"}},
				},
			},
			map[string]any{
				"role": "user",
				"parts": []any{
					map[string]any{
						"functionResponse": map[string]any{
							"name":     "run",
							"response": map[string]any{"result": "10.0.1.24", "ok": true},
						},
					},
				},
			},
		},
	}

	res, out, table := jwMask(t, "gemini", payload, PolicySpec{}, nil)
	if !res.Changed || res.HitCount != 6 {
		t.Fatalf("Changed=%v HitCount=%d, want true/6; matches=%+v", res.Changed, res.HitCount, res.Matches)
	}
	if out["model"] != "gemini-2.5-pro" {
		t.Fatalf("model 被改动")
	}
	sysPart := jwAsSlice(t, jwAsMap(t, out["systemInstruction"])["parts"])[0].(map[string]any)
	if strings.Contains(sysPart["text"].(string), "sk-abcdefgh12345678") {
		t.Fatalf("systemInstruction 未脱敏: %v", sysPart["text"])
	}
	if jwAsSlice(t, out["tools"])[0].(map[string]any)["functionDeclarations"].([]any)[0].(map[string]any)["description"] != "sk-abcdefgh12345678" {
		t.Fatalf("tools 被改动")
	}
	contents := jwAsSlice(t, out["contents"])
	userParts := jwAsSlice(t, contents[0].(map[string]any)["parts"])
	userText := userParts[0].(map[string]any)["text"].(string)
	if strings.Contains(userText, "sk-abcdefgh12345678") || strings.Contains(userText, "10.0.1.24") {
		t.Fatalf("user text 未脱敏: %q", userText)
	}
	if userParts[1].(map[string]any)["text"] != "thought sk-abcdefgh12345678" {
		t.Fatalf("thought part 被改动")
	}
	if userParts[2].(map[string]any)["text"] != "signed sk-abcdefgh12345678" ||
		userParts[2].(map[string]any)["thoughtSignature"] != "sig-1" {
		t.Fatalf("thoughtSignature part 被改动")
	}
	modelParts := jwAsSlice(t, contents[1].(map[string]any)["parts"])
	fc := jwAsMap(t, modelParts[0].(map[string]any)["functionCall"])
	if fc["name"] != "run" {
		t.Fatalf("functionCall.name 被改动: %v", fc["name"])
	}
	args := jwAsMap(t, fc["args"])
	if strings.Contains(args["token"].(string), "sk-abcdefgh12345678") {
		t.Fatalf("functionCall.args 未脱敏: %v", args["token"])
	}
	if args["n"] != json.Number("2") {
		t.Fatalf("args 数字叶子被改动: %#v", args["n"])
	}
	if nested := jwAsMap(t, args["nested"]); strings.Contains(nested["mail"].(string), "alice@corp.com") {
		t.Fatalf("args.nested.mail 未脱敏: %v", nested["mail"])
	}
	if modelParts[1].(map[string]any)["inlineData"].(map[string]any)["data"] != "sk-abcdefgh12345678" {
		t.Fatalf("inlineData 被改动")
	}
	fr := jwAsMap(t, jwAsSlice(t, contents[2].(map[string]any)["parts"])[0].(map[string]any)["functionResponse"])
	if fr["name"] != "run" {
		t.Fatalf("functionResponse.name 被改动")
	}
	respMap := jwAsMap(t, fr["response"])
	if strings.Contains(respMap["result"].(string), "10.0.1.24") || respMap["ok"] != true {
		t.Fatalf("functionResponse.response 处理错误: %+v", respMap)
	}
	lastParts := jwAsSlice(t, contents[2].(map[string]any)["parts"])
	if lastParts[len(lastParts)-1].(map[string]any)["text"] != PreserveHintText {
		t.Fatalf("gemini 保留指令注入位置错误: %+v", lastParts)
	}
	jwFindPlaceholder(t, table, userText, KindIP, "10.0.1.24")
}

func TestMaskRequestJSONGeminiSkipSystemAndSnakeCase(t *testing.T) {
	payload := map[string]any{
		"system_instruction": map[string]any{"parts": []any{map[string]any{"text": "sys sk-abcdefgh12345678"}}},
		"contents": []any{
			map[string]any{
				"role": "user",
				"parts": []any{
					map[string]any{"text": "hello 10.0.1.24"},
					map[string]any{"function_call": map[string]any{"name": "f", "args": map[string]any{"k": "alice@corp.com"}}},
				},
			},
		},
	}
	_, out, _ := jwMask(t, "gemini", payload, PolicySpec{SkipSystem: true}, nil)
	sys := jwAsMap(t, out["system_instruction"])
	part := jwAsSlice(t, sys["parts"])[0].(map[string]any)
	if part["text"] != "sys sk-abcdefgh12345678" {
		t.Fatalf("SkipSystem 时 system_instruction 不应被改动: %v", part["text"])
	}
	parts := jwAsSlice(t, jwAsSlice(t, out["contents"])[0].(map[string]any)["parts"])
	if strings.Contains(parts[0].(map[string]any)["text"].(string), "10.0.1.24") {
		t.Fatalf("content text 未脱敏")
	}
	args := jwAsMap(t, jwAsMap(t, parts[1].(map[string]any)["function_call"])["args"])
	if strings.Contains(args["k"].(string), "alice@corp.com") {
		t.Fatalf("snake_case function_call.args 未脱敏: %v", args["k"])
	}
}

// --- 零改动 / 提示词开关 / 阻断 / 错误 ---

func TestMaskRequestJSONNoChangeZeroCopy(t *testing.T) {
	payload := map[string]any{
		"system":   "clean system",
		"messages": []any{map[string]any{"role": "user", "content": "hello world"}},
	}
	body, _ := json.Marshal(payload)
	eng, table := jwNewEngine(t, PolicySpec{})
	res, err := MaskRequestJSON(context.Background(), "anthropic", body, eng, table, nil)
	if err != nil {
		t.Fatalf("MaskRequestJSON 返回错误: %v", err)
	}
	if res.Changed || res.HitCount != 0 || len(res.Matches) != 0 {
		t.Fatalf("无命中时不应改动: %+v", res)
	}
	if reflect.ValueOf(res.Body).Pointer() != reflect.ValueOf(body).Pointer() {
		t.Fatalf("无改动时应返回原始 body 切片（零拷贝）")
	}
	if len(res.KindCounts) != 0 {
		t.Fatalf("KindCounts 应为空: %+v", res.KindCounts)
	}
}

func TestMaskRequestJSONHintSwitches(t *testing.T) {
	// 显式关闭 injectPreserveHint。
	disabled := false
	payload := map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "key sk-abcdefgh12345678"}},
	}
	_, out, _ := jwMask(t, "openai-chat", payload, PolicySpec{InjectPreserveHint: &disabled}, nil)
	content := jwAsSlice(t, out["messages"])[0].(map[string]any)["content"].(string)
	if strings.Contains(content, PreserveHintText) {
		t.Fatalf("injectPreserveHint=false 时不应注入提示: %q", content)
	}

	// 仅 warn 不产生任何改动，也不注入提示。
	_, outWarn, _ := jwMask(t, "openai-chat", payload, PolicySpec{
		Categories: map[string]Action{CategoryAPIKey: ActionWarn},
	}, nil)
	content = jwAsSlice(t, outWarn["messages"])[0].(map[string]any)["content"].(string)
	if !strings.Contains(content, "sk-abcdefgh12345678") {
		t.Fatalf("warn 应保留原文本")
	}

	// 纯 redact（不可逆）不触发保留指令（只对可逆 mask 触发）。
	redactPayload := map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "ip 10.0.1.24"}},
	}
	res, outRedact, _ := jwMask(t, "openai-chat", redactPayload, PolicySpec{
		Categories: map[string]Action{CategoryIP: ActionRedact},
	}, nil)
	if !res.Changed || res.HitCount != 1 {
		t.Fatalf("redact 应产生改动与命中: %+v", res)
	}
	content = jwAsSlice(t, outRedact["messages"])[0].(map[string]any)["content"].(string)
	if !strings.Contains(content, "__AIGW_REDACTED_IP__") || strings.Contains(content, PreserveHintText) {
		t.Fatalf("redact 场景处理错误: %q", content)
	}
}

func TestMaskRequestJSONBlockedAndStopsImmediately(t *testing.T) {
	payload := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": "first 10.0.1.24"},
			map[string]any{"role": "assistant", "content": "second sk-abcdefgh12345678"},
			map[string]any{"role": "user", "content": "third 10.0.1.24"},
		},
	}
	body, _ := json.Marshal(payload)
	eng, table := jwNewEngine(t, PolicySpec{
		Categories: map[string]Action{CategoryAPIKey: ActionBlock},
	})
	res, err := MaskRequestJSON(context.Background(), "openai-chat", body, eng, table, nil)
	var blockedErr *BlockedError
	if !errors.As(err, &blockedErr) {
		t.Fatalf("预期 *BlockedError，实际 %v", err)
	}
	if blockedErr.Kind != KindAPIKey {
		t.Fatalf("阻断类别错误: %+v", blockedErr)
	}
	if res.Changed {
		t.Fatalf("被阻断请求不应返回已改写 body")
	}
	if !bytes.Equal(res.Body, body) {
		t.Fatalf("被阻断请求应返回原始 body")
	}
	// 第一段 IP 已被扫描（1 次），第二段阻断立即中断，第三段不应被扫描。
	if res.HitCount != 2 {
		t.Fatalf("阻断应立即中断，HitCount=%d want 2; matches=%+v", res.HitCount, res.Matches)
	}
	if res.KindCounts[KindIP] != 1 || res.KindCounts[KindAPIKey] != 1 {
		t.Fatalf("阻断前命中统计错误: %+v", res.KindCounts)
	}
}

func TestMaskRequestJSONErrors(t *testing.T) {
	eng, table := jwNewEngine(t, PolicySpec{})
	body := []byte(`{"messages":[{"role":"user","content":"hi"}]}`)

	if _, err := MaskRequestJSON(context.Background(), "unknown-format", body, eng, table, nil); err == nil {
		t.Fatalf("未知协议应返回错误")
	}
	if _, err := MaskRequestJSON(context.Background(), "anthropic", []byte(`{bad`), eng, table, nil); err == nil {
		t.Fatalf("非法 JSON 应返回错误")
	}
	if _, err := MaskRequestJSON(context.Background(), "anthropic", []byte(`[]`), eng, table, nil); err == nil {
		t.Fatalf("非对象 JSON 应返回错误")
	}
	if _, err := MaskRequestJSON(context.Background(), "anthropic", []byte(`{"a":1} {"b":2}`), eng, table, nil); err == nil {
		t.Fatalf("尾部多余内容应返回错误")
	}
	if _, err := MaskRequestJSON(context.Background(), "anthropic", body, nil, table, nil); err == nil {
		t.Fatalf("引擎为 nil 应返回错误")
	}
	if _, err := MaskRequestJSON(context.Background(), "anthropic", body, &Engine{}, table, nil); err == nil {
		t.Fatalf("未绑定策略的引擎应返回错误")
	}
}

func TestMaskRequestJSONExistingPlaceholderNotDoubleCounted(t *testing.T) {
	payload := map[string]any{
		"messages": []any{map[string]any{
			"role":    "user",
			"content": "already __AIGW_IP_a3f9c1e2__ and new 10.0.1.24",
		}},
	}
	res, _, _ := jwMask(t, "openai-chat", payload, PolicySpec{}, nil)
	if res.HitCount != 1 || res.KindCounts[KindIP] != 1 {
		t.Fatalf("已有占位符不应重复计数: %+v", res.KindCounts)
	}
}

func TestSanitizeOrphanPlaceholdersJSONKeepsResolvableTokens(t *testing.T) {
	vault, table, entries := newRestoreFixture(t)
	valid := entries[KindIP].placeholder
	body, err := json.Marshal(map[string]any{
		"model": "m",
		"messages": []any{map[string]any{
			"role":    "user",
			"content": valid + " __AIGW_API_KEY_deadbeef__ __AIGW_REDACTED_PASSWORD__",
		}},
		"tools": []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "run_" + valid,
				"description": "__AIGW_API_KEY_deadbeef__",
			},
		}},
	})
	if err != nil {
		t.Fatalf("编码请求失败: %v", err)
	}
	out, removed, err := SanitizeOrphanPlaceholdersJSON("openai-chat", body, false, table, vault)
	if err != nil {
		t.Fatalf("清理请求失败: %v", err)
	}
	if removed != 2 {
		t.Fatalf("清理数量 = %d，期望 2", removed)
	}
	if bytes.Equal(out, body) {
		t.Fatal("发生清理时应重序列化请求")
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("解析清理结果失败: %v", err)
	}
	content := got["messages"].([]any)[0].(map[string]any)["content"].(string)
	if !strings.Contains(content, valid) || strings.Contains(content, "__AIGW_API_KEY_deadbeef__") || strings.Contains(content, "__AIGW_REDACTED_PASSWORD__") {
		t.Fatalf("正文应只保留可还原占位符: %q", content)
	}
	if strings.Count(content, removedOrphanText) != 2 || strings.Contains(content, PlaceholderPrefix+"REDACTED") {
		t.Fatalf("正文中性替换不符: %q", content)
	}
	tool := got["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)
	if !strings.Contains(tool["name"].(string), valid) || tool["description"] != "__AIGW_API_KEY_deadbeef__" {
		t.Fatalf("工具定义不应被清理: %#v", tool)
	}
}

// --- 语义检测集成 ---

type fakeSemanticDetector struct {
	fn       func(ctx context.Context, texts []string) ([][]Span, error)
	fallback bool
	calls    int
}

func (f *fakeSemanticDetector) Detect(ctx context.Context, texts []string) ([][]Span, error) {
	f.calls++
	return f.fn(ctx, texts)
}

func (f *fakeSemanticDetector) FallbackToRules() bool { return f.fallback }

func TestMaskRequestJSONSemanticApplied(t *testing.T) {
	payload := map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "my colleague Alice works at Acme"}},
	}
	det := &fakeSemanticDetector{fn: func(_ context.Context, texts []string) ([][]Span, error) {
		if len(texts) != 1 {
			t.Fatalf("期望 1 段文本，实际 %d", len(texts))
		}
		text := texts[0]
		out := make([][]Span, 1)
		if idx := strings.Index(text, "Alice"); idx >= 0 {
			out[0] = append(out[0], Span{Start: idx, End: idx + len("Alice"), Kind: "PERSON"})
		}
		if idx := strings.Index(text, "Acme"); idx >= 0 {
			out[0] = append(out[0], Span{Start: idx, End: idx + len("Acme"), Kind: "ORG"})
		}
		return out, nil
	}}
	res, out, table := jwMask(t, "openai-chat", payload, PolicySpec{}, det)
	if !res.Layer2Used || res.Layer2Fallback {
		t.Fatalf("Layer2 标记错误: used=%v fallback=%v", res.Layer2Used, res.Layer2Fallback)
	}
	if res.HitCount != 2 || res.KindCounts["PERSON"] != 1 || res.KindCounts["ORG"] != 1 {
		t.Fatalf("语义命中统计错误: %+v", res)
	}
	for _, m := range res.Matches {
		if m.Source != "layer2" && !strings.HasPrefix(m.Source, "layer2") {
			t.Fatalf("语义命中来源错误: %+v", m)
		}
		if m.Action != ActionMask {
			t.Fatalf("语义区间默认应为 mask: %+v", m)
		}
	}
	content := jwAsSlice(t, out["messages"])[0].(map[string]any)["content"].(string)
	if strings.Contains(content, "Alice") || strings.Contains(content, "Acme") {
		t.Fatalf("语义实体未替换: %q", content)
	}
	if !strings.Contains(content, "__AIGW_PERSON_") || !strings.Contains(content, "__AIGW_ORG_") {
		t.Fatalf("语义占位符缺失: %q", content)
	}
	if !strings.Contains(content, PreserveHintText) {
		t.Fatalf("语义 mask 命中后应注入保留指令: %q", content)
	}
	jwFindPlaceholder(t, table, content, "PERSON", "Alice")
	jwFindPlaceholder(t, table, content, "ORG", "Acme")
}

func TestMaskRequestJSONSemanticFallbackAndFailClosed(t *testing.T) {
	payload := map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "host 10.0.1.24"}},
	}
	body, _ := json.Marshal(payload)
	semanticErr := errors.New("ner 服务不可用")

	// fallbackToRules=true：降级仅走 Layer 1 并标记。
	eng, table := jwNewEngine(t, PolicySpec{})
	detFallback := &fakeSemanticDetector{
		fallback: true,
		fn: func(context.Context, []string) ([][]Span, error) {
			return nil, semanticErr
		},
	}
	res, err := MaskRequestJSON(context.Background(), "openai-chat", body, eng, table, detFallback)
	if err != nil {
		t.Fatalf("fallbackToRules=true 时不应返回错误: %v", err)
	}
	if !res.Layer2Fallback || res.Layer2Used {
		t.Fatalf("降级标记错误: used=%v fallback=%v", res.Layer2Used, res.Layer2Fallback)
	}
	if !res.Changed || res.HitCount != 1 || res.KindCounts[KindIP] != 1 {
		t.Fatalf("降级后 Layer 1 仍应生效: %+v", res)
	}

	// fallbackToRules=false：Fail-Closed 返回错误，且返回原始 body。
	eng2, table2 := jwNewEngine(t, PolicySpec{})
	detFailClosed := &fakeSemanticDetector{
		fallback: false,
		fn: func(context.Context, []string) ([][]Span, error) {
			return nil, semanticErr
		},
	}
	res2, err2 := MaskRequestJSON(context.Background(), "openai-chat", body, eng2, table2, detFailClosed)
	if err2 == nil || !errors.Is(err2, semanticErr) {
		t.Fatalf("fail-closed 应返回并包装语义错误，实际 %v", err2)
	}
	if res2.Changed || !bytes.Equal(res2.Body, body) {
		t.Fatalf("fail-closed 不应产出改写 body")
	}
	if res2.Layer2Used || res2.Layer2Fallback {
		t.Fatalf("fail-closed 标记错误: %+v", res2)
	}

	// 区间数量不匹配同样按语义失败处理。
	detMismatch := &fakeSemanticDetector{
		fallback: false,
		fn: func(context.Context, []string) ([][]Span, error) {
			return [][]Span{}, nil
		},
	}
	if _, err := MaskRequestJSON(context.Background(), "openai-chat", body, eng2, table2, detMismatch); err == nil {
		t.Fatalf("语义区间数量不匹配应返回错误")
	}
	detMismatch.fallback = true
	res3, err3 := MaskRequestJSON(context.Background(), "openai-chat", body, &Engine{policy: mustCompile(t, PolicySpec{})}, NewRequestTable(), detMismatch)
	if err3 != nil {
		t.Fatalf("区间数量不匹配且允许降级时不应报错: %v", err3)
	}
	if !res3.Layer2Fallback {
		t.Fatalf("区间数量不匹配降级后应设置 Layer2Fallback")
	}
}

func TestInjectPreserveHintFormats(t *testing.T) {
	t.Run("anthropic", func(t *testing.T) {
		root := map[string]any{
			"system":   "sys",
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		}
		if !InjectPreserveHint("anthropic", root) {
			t.Fatalf("注入失败")
		}
		content := jwAsSlice(t, root["messages"])[0].(map[string]any)["content"].(string)
		if !strings.HasSuffix(content, PreserveHintText) || root["system"] != "sys" {
			t.Fatalf("anthropic 注入结果错误: %q system=%v", content, root["system"])
		}
	})
	t.Run("openai-chat-no-user", func(t *testing.T) {
		root := map[string]any{"messages": []any{map[string]any{"role": "assistant", "content": "hello"}}}
		if !InjectPreserveHint("openai-chat", root) {
			t.Fatalf("注入失败")
		}
		msgs := jwAsSlice(t, root["messages"])
		if len(msgs) != 2 || msgs[1].(map[string]any)["role"] != "user" ||
			msgs[1].(map[string]any)["content"] != PreserveHintText {
			t.Fatalf("无 user 消息时应追加尾部 user 消息: %+v", msgs)
		}
	})
	t.Run("responses-no-user", func(t *testing.T) {
		root := map[string]any{"input": []any{map[string]any{"type": "message", "role": "assistant", "content": "hello"}}}
		if !InjectPreserveHint("openai-responses", root) {
			t.Fatalf("注入失败")
		}
		items := jwAsSlice(t, root["input"])
		if len(items) != 2 {
			t.Fatalf("无 user 消息时应追加尾部 user message: %+v", items)
		}
		last := items[1].(map[string]any)
		if last["role"] != "user" {
			t.Fatalf("新增 item 角色错误: %+v", last)
		}
	})
	t.Run("gemini-no-user", func(t *testing.T) {
		root := map[string]any{"contents": []any{map[string]any{"role": "model", "parts": []any{map[string]any{"text": "hello"}}}}}
		if !InjectPreserveHint("gemini", root) {
			t.Fatalf("注入失败")
		}
		contents := jwAsSlice(t, root["contents"])
		if len(contents) != 2 || contents[1].(map[string]any)["role"] != "user" {
			t.Fatalf("无 user 内容时应追加尾部 user content: %+v", contents)
		}
	})
	t.Run("unknown", func(t *testing.T) {
		if InjectPreserveHint("unknown", map[string]any{}) {
			t.Fatalf("未知协议不应注入")
		}
		if InjectPreserveHint("anthropic", nil) {
			t.Fatalf("nil root 不应注入")
		}
	})
	if !hintContainsPlaceholderExample() {
		t.Fatalf("提示文本应包含占位符前缀示例")
	}
	if len(PreserveHintText) > 400 {
		t.Fatalf("保留指令过长: %d 字节", len(PreserveHintText))
	}
}

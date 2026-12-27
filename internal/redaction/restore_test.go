package redaction

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

type restoreFixtureEntry struct {
	kind        string
	raw         string
	placeholder string
	hash        string
}

// newRestoreFixture 创建带固定密钥的还原表测试夹具。
func newRestoreFixture(t *testing.T) (*Vault, *RequestTable, map[string]restoreFixtureEntry) {
	t.Helper()
	vault, err := NewVaultWithSecret([]byte("unit-test-redaction-secret-32b"), 100, time.Minute)
	if err != nil {
		t.Fatalf("NewVaultWithSecret: %v", err)
	}
	table := NewRequestTable(vault)
	raws := map[string]string{
		KindIP:       "10.0.1.24",
		KindAPIKey:   "sk-proj-test-abc123",
		KindPassword: "p@ss\"word\\line\nnext\tcol",
	}
	entries := make(map[string]restoreFixtureEntry, len(raws))
	for kind, raw := range raws {
		ph, hash := vault.Placeholder(kind, raw)
		table.Record(ph, hash, kind, raw)
		entries[kind] = restoreFixtureEntry{kind: kind, raw: raw, placeholder: ph, hash: hash}
	}
	return vault, table, entries
}

func TestRestoreTextExactLenientOrphansAndVaultFallback(t *testing.T) {
	vault, table, entries := newRestoreFixture(t)
	ip := entries[KindIP]

	// 精确 + 大小写宽容 + 边界空格宽容。
	text := strings.Join([]string{
		"exact=" + ip.placeholder,
		"lower=" + strings.ToLower(ip.placeholder),
		"upper=" + strings.ToUpper(ip.placeholder),
		"spaces=__AIGW_IP_ " + ip.hash + " __",
		"orphan=__AIGW_IP_deadbeef__",
		"mask=" + FormatRedactedMask(KindAPIKey),
	}, " | ")
	out, count, orphans := RestoreText(text, table, vault)
	if count != 4 {
		t.Fatalf("restoredCount = %d, want 4; out=%q", count, out)
	}
	if strings.Count(out, ip.raw) != 4 {
		t.Fatalf("还原结果缺少原值 4 次: %q", out)
	}
	if !strings.Contains(out, "__AIGW_IP_deadbeef__") {
		t.Fatalf("孤儿占位符不应被改动: %q", out)
	}
	if !strings.Contains(out, "__AIGW_REDACTED_API_KEY__") {
		t.Fatalf("不可逆掩码不应被改动: %q", out)
	}
	if len(orphans) != 2 {
		t.Fatalf("orphans = %v, want 2 项", orphans)
	}
	if orphans[0] != "__AIGW_IP_deadbeef__" || orphans[1] != "__AIGW_REDACTED_API_KEY__" {
		t.Fatalf("orphans 内容不符: %v", orphans)
	}

	// 无潜在前缀时零改动。
	plain := "pure text without placeholder"
	same, n, orp := RestoreText(plain, table, vault)
	if same != plain || n != 0 || len(orp) != 0 {
		t.Fatalf("普通文本不应改动: %q, %d, %v", same, n, orp)
	}

	// 请求级表优先：同一哈希在 Vault 中放不同明文，必须命 table。
	override := "10.0.1.99"
	vault.Put(ip.hash, KindIP, override)
	got, n, _ := RestoreText(ip.placeholder, table, vault)
	if n != 1 || got != ip.raw {
		t.Fatalf("table 应优先于 vault: got=%q n=%d", got, n)
	}

	// 仅 Vault 兜底（table 为 nil）。
	got, n, _ = RestoreText(strings.ToLower(ip.placeholder), nil, vault)
	if n != 1 || got != override {
		t.Fatalf("vault 兜底失败: got=%q n=%d", got, n)
	}
}

func TestRestoreTextSpecialCharsExact(t *testing.T) {
	vault, table, entries := newRestoreFixture(t)
	pw := entries[KindPassword]
	out, n, orphans := RestoreText("pw="+pw.placeholder+"!", table, vault)
	if n != 1 || len(orphans) != 0 {
		t.Fatalf("n=%d orphans=%v", n, orphans)
	}
	if out != "pw="+pw.raw+"!" {
		t.Fatalf("特殊字符还原不匹配: %q", out)
	}
}

func TestRestoreResponseJSONAnthropic(t *testing.T) {
	vault, table, entries := newRestoreFixture(t)
	ip, pw := entries[KindIP], entries[KindPassword]

	body := map[string]any{
		"id":   "msg_1",
		"type": "message",
		"content": []any{
			map[string]any{"type": "text", "text": "host is " + ip.placeholder},
			map[string]any{
				"type": "tool_use",
				"id":   "toolu_1",
				"name": "run",
				"input": map[string]any{
					"host":  ip.placeholder,
					"pw":    pw.placeholder,
					"count": 3,
				},
			},
		},
	}
	rawBody, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	out, stats, err := RestoreResponseJSON("anthropic", rawBody, table, vault, ResponseRestorePolicy{OrphanToolAction: "block"})
	if err != nil {
		t.Fatalf("RestoreResponseJSON: %v", err)
	}
	if stats.OrphanCount != 0 || stats.OrphanBlocked {
		t.Fatalf("stats = %+v", stats)
	}
	if stats.RestoredCount != 3 {
		t.Fatalf("RestoredCount = %d, want 3", stats.RestoredCount)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("还原后的 JSON 非法: %v\n%s", err, out)
	}
	content := got["content"].([]any)
	textBlock := content[0].(map[string]any)
	if textBlock["text"] != "host is "+ip.raw {
		t.Fatalf("text = %q", textBlock["text"])
	}
	toolBlock := content[1].(map[string]any)
	input := toolBlock["input"].(map[string]any)
	if input["host"] != ip.raw || input["pw"] != pw.raw || input["count"] != float64(3) {
		t.Fatalf("input 不符: %#v", input)
	}
	if !json.Valid(out) {
		t.Fatalf("body 不是合法 JSON")
	}
}

func TestRestoreResponseJSONOpenAIChat(t *testing.T) {
	vault, table, entries := newRestoreFixture(t)
	ip, pw := entries[KindIP], entries[KindPassword]

	args := mustRestoreJSONString(t, map[string]any{"host": ip.placeholder, "pw": pw.placeholder})
	body := map[string]any{
		"id": "chatcmpl-1",
		"choices": []any{map[string]any{
			"index": 0,
			"message": map[string]any{
				"role":    "assistant",
				"content": "hello " + ip.placeholder,
				"tool_calls": []any{map[string]any{
					"id":   "call_1",
					"type": "function",
					"function": map[string]any{
						"name":      "run",
						"arguments": args,
					},
				}},
			},
		}},
	}
	rawBody, _ := json.Marshal(body)
	out, stats, err := RestoreResponseJSON("openai-chat", rawBody, table, vault, ResponseRestorePolicy{})
	if err != nil {
		t.Fatalf("RestoreResponseJSON: %v", err)
	}
	if stats.RestoredCount != 3 || stats.OrphanCount != 0 {
		t.Fatalf("stats = %+v", stats)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("JSON 非法: %v", err)
	}
	msg := got["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "hello "+ip.raw {
		t.Fatalf("content = %q", msg["content"])
	}
	restoredArgs := msg["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)["arguments"].(string)
	if !json.Valid([]byte(restoredArgs)) {
		t.Fatalf("arguments 不是合法 JSON: %q", restoredArgs)
	}
	var argMap map[string]any
	if err := json.Unmarshal([]byte(restoredArgs), &argMap); err != nil {
		t.Fatalf("arguments 解码失败: %v", err)
	}
	if argMap["host"] != ip.raw || argMap["pw"] != pw.raw {
		t.Fatalf("arguments 内容不符: %#v", argMap)
	}
}

func TestRestoreResponseJSONOpenAIResponses(t *testing.T) {
	vault, table, entries := newRestoreFixture(t)
	ip, pw := entries[KindIP], entries[KindPassword]

	args := mustRestoreJSONString(t, map[string]any{"host": ip.placeholder, "pw": pw.placeholder})
	body := map[string]any{
		"id": "resp_1",
		"output": []any{
			map[string]any{
				"type": "message",
				"id":   "msg_1",
				"content": []any{
					map[string]any{"type": "output_text", "text": "see " + ip.placeholder},
				},
			},
			map[string]any{
				"type":      "function_call",
				"id":        "fc_1",
				"call_id":   "call_1",
				"name":      "run",
				"arguments": args,
			},
		},
	}
	rawBody, _ := json.Marshal(body)
	out, stats, err := RestoreResponseJSON("openai-responses", rawBody, table, vault, ResponseRestorePolicy{OrphanToolAction: "block"})
	if err != nil {
		t.Fatalf("RestoreResponseJSON: %v", err)
	}
	if stats.RestoredCount != 3 || stats.OrphanCount != 0 {
		t.Fatalf("stats = %+v", stats)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("JSON 非法: %v", err)
	}
	output := got["output"].([]any)
	msgText := output[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"]
	if msgText != "see "+ip.raw {
		t.Fatalf("message text = %q", msgText)
	}
	fcArgs := output[1].(map[string]any)["arguments"].(string)
	var argMap map[string]any
	if err := json.Unmarshal([]byte(fcArgs), &argMap); err != nil {
		t.Fatalf("function_call arguments 非法: %v", err)
	}
	if argMap["host"] != ip.raw || argMap["pw"] != pw.raw {
		t.Fatalf("function_call arguments 内容不符: %#v", argMap)
	}
}

func TestOrphanPlaceholderErrorDoesNotEchoTokens(t *testing.T) {
	tokens := []string{"__AIGW_API_KEY_deadbeef__", "__AIGW_REDACTED_PASSWORD__"}
	err := newOrphanPlaceholderError(tokens, "run", "call_1", "openai-chat", "orphan_placeholder")
	msg := err.Error()
	for _, want := range []string{"tool=run", "id=call_1", "共 2 个"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("错误缺少 %q: %s", want, msg)
		}
	}
	if strings.Contains(msg, PlaceholderPrefix) || strings.Contains(msg, "tokens=") {
		t.Fatalf("错误不应回显占位符: %s", msg)
	}
	// 模型生成的工具元信息也可能夹带占位符。
	err.ToolName = "run_" + tokens[0]
	err.ToolID = strings.ToLower(tokens[1])
	if msg := err.Error(); strings.Contains(strings.ToUpper(msg), PlaceholderPrefix) {
		t.Fatalf("工具元信息不应回显占位符: %s", msg)
	}
}

func TestRestoreResponseJSONOrphanHandling(t *testing.T) {
	vault, table, entries := newRestoreFixture(t)
	ip, pw := entries[KindIP], entries[KindPassword]
	unknownPlaceholder, _ := vault.Placeholder(KindIP, "never-recorded-value")
	mask := FormatRedactedMask(KindAPIKey)

	buildChat := func(content string, args string) []byte {
		body := map[string]any{
			"choices": []any{map[string]any{
				"index": 0,
				"message": map[string]any{
					"role":    "assistant",
					"content": content,
					"tool_calls": []any{map[string]any{
						"id":   "call_1",
						"type": "function",
						"function": map[string]any{
							"name":      "run",
							"arguments": args,
						},
					}},
				},
			}},
		}
		b, _ := json.Marshal(body)
		return b
	}

	// 普通文本孤儿：仅计数告警，不阻断。
	argsOK := mustRestoreJSONString(t, map[string]any{"ok": ip.placeholder})
	body := buildChat("text has "+unknownPlaceholder+" and "+mask, argsOK)
	out, stats, err := RestoreResponseJSON("openai-chat", body, table, vault, ResponseRestorePolicy{OrphanToolAction: "block"})
	if err != nil {
		t.Fatalf("普通文本孤儿不应阻断: %v", err)
	}
	if stats.OrphanCount != 2 || stats.OrphanBlocked {
		t.Fatalf("stats = %+v", stats)
	}
	if strings.Contains(string(out), unknownPlaceholder) || strings.Contains(string(out), mask) {
		t.Fatalf("普通文本孤儿不应原样保留: %s", out)
	}
	if strings.Count(string(out), orphanTextReplacement) != 2 {
		t.Fatalf("普通文本孤儿应替换为安全提示: %s", out)
	}

	// 工具参数孤儿：block 默认阻断。
	argsOrphan := mustRestoreJSONString(t, map[string]any{"host": unknownPlaceholder, "pw": pw.placeholder})
	body = buildChat("ok", argsOrphan)
	out, stats, err = RestoreResponseJSON("openai-chat", body, table, vault, ResponseRestorePolicy{})
	if err == nil {
		t.Fatalf("工具参数孤儿应阻断")
	}
	if out != nil {
		t.Fatalf("阻断时不应返回响应体，got=%s", out)
	}
	var opErr *OrphanPlaceholderError
	if !errors.As(err, &opErr) {
		t.Fatalf("错误类型应为 *OrphanPlaceholderError，got %T", err)
	}
	if !stats.OrphanBlocked || stats.OrphanCount != 1 {
		t.Fatalf("stats = %+v", stats)
	}
	if len(opErr.Tokens) != 1 || opErr.Tokens[0] != unknownPlaceholder {
		t.Fatalf("opErr.Tokens = %v", opErr.Tokens)
	}
	if opErr.ToolName != "run" || opErr.ToolID != "call_1" {
		t.Fatalf("opErr 工具上下文不符: %+v", opErr)
	}
	if strings.Contains(err.Error(), pw.raw) {
		t.Fatalf("错误信息泄露敏感明文: %s", err.Error())
	}

	// 工具参数不可逆掩码：block 阻断并标记 Masks。
	argsMask := mustRestoreJSONString(t, map[string]any{"key": mask})
	body = buildChat("ok", argsMask)
	_, stats, err = RestoreResponseJSON("openai-chat", body, table, vault, ResponseRestorePolicy{OrphanToolAction: "block"})
	if err == nil {
		t.Fatalf("工具参数不可逆掩码应阻断")
	}
	opErr = nil
	if !errors.As(err, &opErr) {
		t.Fatalf("错误类型应为 *OrphanPlaceholderError，got %T", err)
	}
	if len(opErr.Masks) != 1 || opErr.Masks[0] != mask {
		t.Fatalf("Masks = %v", opErr.Masks)
	}
	if !stats.OrphanBlocked {
		t.Fatalf("stats = %+v", stats)
	}

	// warn 模式：放行并累计 OrphanCount，可还原占位符仍被还原。
	argsMixed := mustRestoreJSONString(t, map[string]any{"host": ip.placeholder, "bad": unknownPlaceholder, "pw": pw.placeholder})
	body = buildChat("ok", argsMixed)
	out, stats, err = RestoreResponseJSON("openai-chat", body, table, vault, ResponseRestorePolicy{OrphanToolAction: "warn"})
	if err != nil {
		t.Fatalf("warn 模式不应阻断: %v", err)
	}
	if stats.OrphanBlocked || stats.OrphanCount != 1 {
		t.Fatalf("stats = %+v", stats)
	}
	if !strings.Contains(string(out), unknownPlaceholder) {
		t.Fatalf("工具参数 warn 模式应保持原参数并记录告警")
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	restoredArgs := got["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)["arguments"].(string)
	var argMap map[string]any
	if err := json.Unmarshal([]byte(restoredArgs), &argMap); err != nil {
		t.Fatalf("warn 模式 arguments 应仍是合法 JSON: %v", err)
	}
	if argMap["host"] != ip.raw || argMap["pw"] != pw.raw {
		t.Fatalf("warn 模式仍应还原有效占位符: %#v", argMap)
	}
}

func TestRestoreResponseJSONUnknownFormatAndMalformed(t *testing.T) {
	vault, table, _ := newRestoreFixture(t)
	if _, _, err := RestoreResponseJSON("anthropic", []byte("not json"), table, vault, ResponseRestorePolicy{OrphanToolAction: "block"}); err == nil {
		t.Fatalf("非法 JSON 应报错")
	}
	if _, _, err := RestoreResponseJSON("unknown-format", []byte(`{}`), table, vault, ResponseRestorePolicy{OrphanToolAction: "block"}); err == nil {
		t.Fatalf("未知格式应报错")
	}
	if _, _, err := RestoreResponseJSON("anthropic", nil, table, vault, ResponseRestorePolicy{OrphanToolAction: "block"}); err == nil {
		t.Fatalf("空响应体应报错")
	}
}

func mustRestoreJSONString(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return string(b)
}

func TestRestoreExplicitStructuredJSON(t *testing.T) {
	vault, table, entries := newRestoreFixture(t)
	pw := entries[KindPassword]
	const orphan = "__AIGW_PASSWORD_deadbeef__"
	for _, tc := range []struct {
		name, text string
		wantOrphan bool
	}{
		{"clean pattern", `{"value":"hello\nworld"}`, false},
		{"restoration with JSON escaping", `{"value":"` + pw.placeholder + `","n":9007199254740993}`, false},
		{"orphan", `{"value":"` + orphan + `"}`, true},
		{"escaped orphan", `{"value":"\u005f` + orphan[1:] + `"}`, true},
		{"orphan before duplicate key", `{"value":"` + orphan + `","value":"safe"}`, true},
		{"orphan key", `{"` + orphan + `":"safe"}`, true},
		{"irreversible mask", `{"value":"` + FormatRedactedMask(KindPassword) + `"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, _ := json.Marshal(map[string]any{"content": []any{map[string]any{"type": "text", "text": tc.text}}})
			out, stats, err := RestoreResponseJSON("anthropic", body, table, vault, ResponseRestorePolicy{OrphanToolAction: "warn", StructuredOutput: true})
			if tc.wantOrphan {
				var orphanErr *OrphanPlaceholderError
				if !errors.As(err, &orphanErr) || orphanErr.Code() != "redaction_orphan_placeholder" || !stats.OrphanBlocked || stats.OrphanCount != 1 || len(out) != 0 || strings.Contains(err.Error(), orphan) {
					t.Fatalf("结构化输出应阻断且不回显占位符: %s %+v %v", out, stats, err)
				}
				return
			}
			var envelope struct{ Content []struct{ Text string } }
			if err != nil || stats.OrphanCount != 0 || json.Unmarshal(out, &envelope) != nil || len(envelope.Content) != 1 {
				t.Fatalf("合法占位符或普通 JSON 应放行: %s %+v %v", out, stats, err)
			}
			text := envelope.Content[0].Text
			if strings.Contains(tc.text, pw.placeholder) {
				value, ok := decodeJSONValue(text)
				obj, _ := value.(map[string]any)
				if !ok || obj["value"] != pw.raw || obj["n"] != json.Number("9007199254740993") || stats.RestoredCount != 1 {
					t.Fatalf("还原改变了 JSON 结构、原始值或数值精度: %q %+v", text, stats)
				}
			} else if text != tc.text {
				t.Fatalf("无命中的结构化文本不应改动: %q", text)
			}
		})
	}
}

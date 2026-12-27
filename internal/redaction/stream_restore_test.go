package redaction

import (
	"bytes"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"testing"
)

type testSSESpec struct {
	event string
	data  string
}

func buildTestSSE(specs ...testSSESpec) []byte {
	var b strings.Builder
	for _, sp := range specs {
		if sp.event != "" {
			b.WriteString("event: ")
			b.WriteString(sp.event)
			b.WriteByte('\n')
		}
		b.WriteString("data: ")
		b.WriteString(sp.data)
		b.WriteString("\n\n")
	}
	return []byte(b.String())
}

type parsedTestEvent struct {
	event   string
	data    map[string]any
	dataRaw string
}

func parseTestSSEOutput(t *testing.T, out []byte) []parsedTestEvent {
	t.Helper()
	var events []parsedTestEvent
	parts := strings.Split(string(out), "\n\n")
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		ev := parsedTestEvent{}
		var dataLines []string
		for _, line := range strings.Split(part, "\n") {
			line = strings.TrimSuffix(line, "\r")
			if strings.HasPrefix(line, "event:") {
				ev.event = strings.TrimSpace(line[len("event:"):])
			} else if strings.HasPrefix(line, "data:") {
				v := line[len("data:"):]
				if strings.HasPrefix(v, " ") {
					v = v[1:]
				}
				dataLines = append(dataLines, v)
			}
		}
		ev.dataRaw = strings.Join(dataLines, "\n")
		if ev.dataRaw == "" || ev.dataRaw == "[DONE]" {
			events = append(events, ev)
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(ev.dataRaw), &m); err != nil {
			t.Fatalf("SSE 事件 data 不是合法 JSON: %v\n%s", err, ev.dataRaw)
		}
		ev.data = m
		if ev.event == "" {
			if typ, ok := m["type"].(string); ok {
				ev.event = typ
			}
		}
		events = append(events, ev)
	}
	return events
}

func feedTestChunks(t *testing.T, sr *StreamRestorer, input []byte, step int) ([]byte, error) {
	t.Helper()
	var out []byte
	for off := 0; off < len(input); off += step {
		end := off + step
		if end > len(input) {
			end = len(input)
		}
		b, err := sr.Feed(input[off:end])
		out = append(out, b...)
		if err != nil {
			return out, err
		}
	}
	b, err := sr.Flush()
	out = append(out, b...)
	return out, err
}

func uniqueSortedCuts(cuts []int, n int) []int {
	sort.Ints(cuts)
	out := make([]int, 0, len(cuts))
	for _, c := range cuts {
		if c <= 0 || c >= n {
			continue
		}
		if len(out) == 0 || out[len(out)-1] != c {
			out = append(out, c)
		}
	}
	return append(append([]int{0}, out...), n)
}

func mustRestoreMap(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("JSON 解码失败: %v\n%s", err, raw)
	}
	return m
}

func TestTextStreamReplacerZeroBufferSplitAndWindow(t *testing.T) {
	vault, table, entries := newRestoreFixture(t)
	ip, pw := entries[KindIP], entries[KindPassword]

	r := &textStreamReplacer{table: table, vault: vault}
	if res := r.Push("hello world"); res.out != "hello world" || res.changed || r.remain != "" {
		t.Fatalf("普通文本应零缓冲直通: %+v remain=%q", res, r.remain)
	}

	// 跨 chunk 切碎占位符。
	ph := ip.placeholder
	chunks := []string{"prefix ", ph[:5], ph[5:12], ph[12:], " suffix"}
	var out strings.Builder
	restored := 0
	for _, c := range chunks {
		res := r.Push(c)
		out.WriteString(res.out)
		restored += res.restored
		if strings.Contains(strings.ToLower(res.out), "__aigw") {
			t.Fatalf("不应输出未闭合的占位符片段: %q", res.out)
		}
		if len(r.remain) > streamTextWindowMax {
			t.Fatalf("remain 超过窗口上限: %d", len(r.remain))
		}
	}
	if rem, has := r.Flush(); has {
		out.WriteString(rem)
	}
	if out.String() != "prefix "+ip.raw+" suffix" || restored != 1 {
		t.Fatalf("切碎占位符还原失败: out=%q restored=%d", out.String(), restored)
	}

	// 宽容大小写与边界空格。
	lower := strings.ToLower(pw.placeholder)
	var out2 strings.Builder
	for _, c := range []string{"a", lower[:4], lower[4:], "b"} {
		res := r.Push(c)
		out2.WriteString(res.out)
		restored += res.restored
	}
	if rem, has := r.Flush(); has {
		out2.WriteString(rem)
	}
	if out2.String() != "a"+pw.raw+"b" {
		t.Fatalf("宽容大小写还原失败: %q", out2.String())
	}
	spaced := "__AIGW_IP_ " + ip.hash + " __"
	res := r.Push("x" + spaced + "y")
	if res.out != "x"+ip.raw+"y" || res.restored != 1 {
		t.Fatalf("边界空格宽容还原失败: %+v", res)
	}

	// 普通文本孤儿占位符与掩码：替换为安全提示并计数。
	unk, _ := vault.Placeholder(KindIP, "never-recorded")
	mask := FormatRedactedMask(KindAPIKey)
	res = r.Push("v=" + unk + " m=" + mask)
	if res.out != "v="+orphanTextReplacement+" m="+orphanTextReplacement || len(res.orphans) != 2 {
		t.Fatalf("孤儿检测失败: %+v", res)
	}

	// 尾部单个下划线与半截前缀需要暂存，并在后续 chunk 拼回。
	r2 := &textStreamReplacer{table: table, vault: vault}
	var out3 strings.Builder
	for _, c := range []string{"abc_", "x"} {
		res := r2.Push(c)
		out3.WriteString(res.out)
	}
	if rem, has := r2.Flush(); has {
		out3.WriteString(rem)
	}
	if out3.String() != "abc_x" {
		t.Fatalf("尾部下划线拼回失败: %q", out3.String())
	}

	// 未闭合前缀超过窗口上限时释放，不能无限暂存。
	r3 := &textStreamReplacer{table: table, vault: vault}
	head := "__AIGW_" + strings.Repeat("A", 50)
	res = r3.Push(head)
	if res.out != "" || r3.remain != head {
		t.Fatalf("窗口内未闭合前缀应暂存: out=%q remainLen=%d", res.out, len(r3.remain))
	}
	more := strings.Repeat("A", 30)
	res = r3.Push(more)
	if r3.remain != "" || res.out != head+more {
		t.Fatalf("超窗后应整体释放: outLen=%d remain=%q", len(res.out), r3.remain)
	}
}

func TestStreamRestorerPlainTextOrphanReplacementAcrossChunks(t *testing.T) {
	vault, table, _ := newRestoreFixture(t)
	orphan := "__AIGW_PASSWORD_deadbeef__"
	replacer := &textStreamReplacer{table: table, vault: vault}
	cut := len(orphan) / 2
	first := replacer.Push("before " + orphan[:cut])
	second := replacer.Push(orphan[cut:] + " after")
	flush, _ := replacer.Flush()
	got := first.out + second.out + flush
	if strings.Contains(got, orphan) || got != "before "+orphanTextReplacement+" after" {
		t.Fatalf("跨 chunk 孤儿占位符未安全替换: %q", got)
	}
	if len(first.orphans)+len(second.orphans) != 1 {
		t.Fatalf("孤儿计数不符: first=%v second=%v", first.orphans, second.orphans)
	}
}

func TestStreamRestorerPlainTextZeroBuffer(t *testing.T) {
	vault, table, _ := newRestoreFixture(t)
	ev := buildTestSSE(testSSESpec{
		event: "content_block_delta",
		data: mustRestoreJSONString(t, map[string]any{
			"type":  "content_block_delta",
			"index": 0,
			"delta": map[string]any{"type": "text_delta", "text": "hello plain world"},
		}),
	})
	sr := NewStreamRestorer("anthropic", table, vault, ResponseRestorePolicy{OrphanToolAction: "block"})
	out, err := sr.Feed(ev)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, ev) {
		t.Fatalf("普通文本事件应原样零缓冲直吐:\nwant=%q\ngot =%q", ev, out)
	}
	rest, err := sr.Flush()
	if err != nil || len(rest) != 0 {
		t.Fatalf("Flush 不应有残留: out=%q err=%v", rest, err)
	}
	if sr.Stats() != (RestoreStats{}) {
		t.Fatalf("stats 应为零值: %+v", sr.Stats())
	}
}

func buildAnthropicToolStream(t *testing.T, argsJSON string, withMessageStop bool) []byte {
	t.Helper()
	cuts := uniqueSortedCuts([]int{len(argsJSON) / 3, 2 * len(argsJSON) / 3}, len(argsJSON))
	specs := []testSSESpec{
		{event: "message_start", data: mustRestoreJSONString(t, map[string]any{
			"type": "message_start", "message": map[string]any{"id": "msg_1", "model": "m"},
		})},
		{event: "content_block_start", data: mustRestoreJSONString(t, map[string]any{
			"type": "content_block_start", "index": 1,
			"content_block": map[string]any{"type": "tool_use", "id": "toolu_1", "name": "run", "input": map[string]any{}},
		})},
	}
	for i := 0; i+1 < len(cuts); i++ {
		specs = append(specs, testSSESpec{
			event: "content_block_delta",
			data: mustRestoreJSONString(t, map[string]any{
				"type":  "content_block_delta",
				"index": 1,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": argsJSON[cuts[i]:cuts[i+1]]},
			}),
		})
	}
	specs = append(specs, testSSESpec{
		event: "content_block_stop",
		data:  mustRestoreJSONString(t, map[string]any{"type": "content_block_stop", "index": 1}),
	})
	if withMessageStop {
		specs = append(specs, testSSESpec{
			event: "message_stop",
			data:  mustRestoreJSONString(t, map[string]any{"type": "message_stop"}),
		})
	}
	return buildTestSSE(specs...)
}

func TestStreamRestorerAnthropicTextAndTool(t *testing.T) {
	vault, table, entries := newRestoreFixture(t)
	ip, pw := entries[KindIP], entries[KindPassword]

	text := "hello " + ip.placeholder + " mid " + pw.placeholder + " end"
	p1 := strings.Index(text, ip.placeholder)
	p2 := strings.Index(text, pw.placeholder)
	textCuts := uniqueSortedCuts([]int{p1 + 6, p2 + 4}, len(text))
	specs := []testSSESpec{
		{event: "message_start", data: mustRestoreJSONString(t, map[string]any{
			"type": "message_start", "message": map[string]any{"id": "msg_1", "model": "m"},
		})},
		{event: "content_block_start", data: mustRestoreJSONString(t, map[string]any{
			"type": "content_block_start", "index": 0,
			"content_block": map[string]any{"type": "text", "text": ""},
		})},
	}
	for i := 0; i+1 < len(textCuts); i++ {
		specs = append(specs, testSSESpec{
			event: "content_block_delta",
			data: mustRestoreJSONString(t, map[string]any{
				"type":  "content_block_delta",
				"index": 0,
				"delta": map[string]any{"type": "text_delta", "text": text[textCuts[i]:textCuts[i+1]]},
			}),
		})
	}
	specs = append(specs, testSSESpec{
		event: "content_block_stop",
		data:  mustRestoreJSONString(t, map[string]any{"type": "content_block_stop", "index": 0}),
	})

	argsJSON := mustRestoreJSONString(t, map[string]any{
		"command": "echo " + ip.placeholder,
		"pw":      pw.placeholder,
	})
	argsCuts := uniqueSortedCuts([]int{
		strings.Index(argsJSON, ip.placeholder) + 5,
		strings.Index(argsJSON, pw.placeholder) + 7,
	}, len(argsJSON))
	specs = append(specs, testSSESpec{
		event: "content_block_start",
		data: mustRestoreJSONString(t, map[string]any{
			"type": "content_block_start", "index": 1,
			"content_block": map[string]any{"type": "tool_use", "id": "toolu_1", "name": "run", "input": map[string]any{}},
		}),
	})
	for i := 0; i+1 < len(argsCuts); i++ {
		specs = append(specs, testSSESpec{
			event: "content_block_delta",
			data: mustRestoreJSONString(t, map[string]any{
				"type":  "content_block_delta",
				"index": 1,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": argsJSON[argsCuts[i]:argsCuts[i+1]]},
			}),
		})
	}
	specs = append(specs,
		testSSESpec{event: "content_block_stop", data: mustRestoreJSONString(t, map[string]any{"type": "content_block_stop", "index": 1})},
		testSSESpec{event: "message_delta", data: mustRestoreJSONString(t, map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "tool_use"}})},
		testSSESpec{event: "message_stop", data: mustRestoreJSONString(t, map[string]any{"type": "message_stop"})},
	)
	input := buildTestSSE(specs...)

	sr := NewStreamRestorer("anthropic", table, vault, ResponseRestorePolicy{OrphanToolAction: "block"})
	out, err := feedTestChunks(t, sr, input, 7)
	if err != nil {
		t.Fatalf("Feed/Flush 失败: %v", err)
	}
	if bytes.Contains(out, []byte("__AIGW_")) {
		t.Fatalf("输出不应泄露占位符:\n%s", out)
	}
	events := parseTestSSEOutput(t, out)

	var textOut strings.Builder
	var toolStart, toolDelta, toolStop bool
	var toolArgs string
	for _, ev := range events {
		if ev.data == nil {
			continue
		}
		typ, _ := ev.data["type"].(string)
		switch typ {
		case "content_block_delta":
			delta, _ := ev.data["delta"].(map[string]any)
			dtype, _ := delta["type"].(string)
			switch dtype {
			case "text_delta":
				if ev.data["index"] == float64(0) {
					textOut.WriteString(delta["text"].(string))
				}
			case "input_json_delta":
				if ev.data["index"] == float64(1) {
					toolDelta = true
					toolArgs += delta["partial_json"].(string)
				}
			}
		case "content_block_start":
			if block, ok := ev.data["content_block"].(map[string]any); ok && block["type"] == "tool_use" {
				toolStart = true
				if inputMap, ok := block["input"].(map[string]any); !ok || len(inputMap) != 0 {
					t.Fatalf("tool_use start 的 input 应为空对象: %#v", block["input"])
				}
			}
		case "content_block_stop":
			if ev.data["index"] == float64(1) {
				toolStop = true
			}
		}
	}
	wantText := "hello " + ip.raw + " mid " + pw.raw + " end"
	if textOut.String() != wantText {
		t.Fatalf("text delta 拼接不符:\nwant=%q\ngot =%q", wantText, textOut.String())
	}
	if !toolStart || !toolDelta || !toolStop {
		t.Fatalf("工具事件不完整: start=%v delta=%v stop=%v", toolStart, toolDelta, toolStop)
	}
	argMap := mustRestoreMap(t, toolArgs)
	if argMap["command"] != "echo "+ip.raw || argMap["pw"] != pw.raw {
		t.Fatalf("工具参数还原不符: %#v", argMap)
	}
	stats := sr.Stats()
	if stats.RestoredCount != 4 || stats.OrphanCount != 0 || stats.OrphanBlocked {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestStreamRestorerAnthropicToolOrphanBlockAndWarn(t *testing.T) {
	vault, table, entries := newRestoreFixture(t)
	ip := entries[KindIP]
	unk, _ := vault.Placeholder(KindIP, "never-recorded")
	mask := FormatRedactedMask(KindAPIKey)

	// block：孤儿占位符。
	args := mustRestoreJSONString(t, map[string]any{"cmd": "echo " + unk})
	sr := NewStreamRestorer("anthropic", table, vault, ResponseRestorePolicy{OrphanToolAction: "block"})
	out, err := feedTestChunks(t, sr, buildAnthropicToolStream(t, args, true), 11)
	if err == nil {
		t.Fatalf("孤儿占位符应阻断")
	}
	var opErr *OrphanPlaceholderError
	if !errors.As(err, &opErr) {
		t.Fatalf("错误类型应为 *OrphanPlaceholderError，got %T", err)
	}
	if bytes.Contains(out, []byte(unk)) || bytes.Contains(out, []byte("tool_use")) || bytes.Contains(out, []byte("partial_json")) {
		t.Fatalf("阻断时不得输出污染工具调用字节:\n%s", out)
	}
	if !sr.Stats().OrphanBlocked || sr.Stats().OrphanCount != 1 {
		t.Fatalf("stats = %+v", sr.Stats())
	}

	// block：不可逆掩码。
	argsMask := mustRestoreJSONString(t, map[string]any{"key": mask})
	sr = NewStreamRestorer("anthropic", table, vault, ResponseRestorePolicy{OrphanToolAction: "block"})
	out, err = feedTestChunks(t, sr, buildAnthropicToolStream(t, argsMask, false), 13)
	if err == nil {
		t.Fatalf("不可逆掩码应阻断")
	}
	opErr = nil
	if !errors.As(err, &opErr) {
		t.Fatalf("错误类型应为 *OrphanPlaceholderError，got %T", err)
	}
	if len(opErr.Masks) != 1 || opErr.Masks[0] != mask {
		t.Fatalf("Masks = %v", opErr.Masks)
	}
	if bytes.Contains(out, []byte(mask)) {
		t.Fatalf("阻断时不得输出污染掩码字节:\n%s", out)
	}

	// warn：放行并累计孤儿计数，有效占位符仍被还原。
	argsWarn := mustRestoreJSONString(t, map[string]any{"cmd": "echo " + unk, "host": ip.placeholder})
	sr = NewStreamRestorer("anthropic", table, vault, ResponseRestorePolicy{OrphanToolAction: "warn"})
	out, err = feedTestChunks(t, sr, buildAnthropicToolStream(t, argsWarn, true), 17)
	if err != nil {
		t.Fatalf("warn 模式不应阻断: %v", err)
	}
	if sr.Stats().OrphanBlocked || sr.Stats().OrphanCount < 1 {
		t.Fatalf("stats = %+v", sr.Stats())
	}
	events := parseTestSSEOutput(t, out)
	var restoredArgs string
	for _, ev := range events {
		if ev.data == nil || ev.data["type"] != "content_block_delta" {
			continue
		}
		delta, _ := ev.data["delta"].(map[string]any)
		if delta["type"] == "input_json_delta" {
			restoredArgs += delta["partial_json"].(string)
		}
	}
	argMap := mustRestoreMap(t, restoredArgs)
	if argMap["cmd"] != "echo "+unk || argMap["host"] != ip.raw {
		t.Fatalf("warn 模式结果不符: %#v", argMap)
	}
}

func TestStreamRestorerAnthropicFlushUnclosedTool(t *testing.T) {
	vault, table, entries := newRestoreFixture(t)
	ip := entries[KindIP]
	args := mustRestoreJSONString(t, map[string]any{"host": ip.placeholder})
	// 不发送 content_block_stop，验证 Flush 能闭合未完成事件。
	cuts := []int{0, len(args) / 2, len(args)}
	specs := []testSSESpec{
		{event: "content_block_start", data: mustRestoreJSONString(t, map[string]any{
			"type": "content_block_start", "index": 0,
			"content_block": map[string]any{"type": "tool_use", "id": "toolu_1", "name": "run", "input": map[string]any{}},
		})},
		{event: "content_block_delta", data: mustRestoreJSONString(t, map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": args[cuts[0]:cuts[1]]},
		})},
		{event: "content_block_delta", data: mustRestoreJSONString(t, map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": args[cuts[1]:cuts[2]]},
		})},
	}
	sr := NewStreamRestorer("anthropic", table, vault, ResponseRestorePolicy{OrphanToolAction: "block"})
	out, err := feedTestChunks(t, sr, buildTestSSE(specs...), 9)
	if err != nil {
		t.Fatalf("Flush 未闭合工具不应报错: %v", err)
	}
	events := parseTestSSEOutput(t, out)
	var partial string
	var sawStop bool
	for _, ev := range events {
		if ev.data == nil {
			continue
		}
		if ev.data["type"] == "content_block_stop" {
			sawStop = true
		}
		if ev.data["type"] == "content_block_delta" {
			delta, _ := ev.data["delta"].(map[string]any)
			if delta["type"] == "input_json_delta" {
				partial += delta["partial_json"].(string)
			}
		}
	}
	if !sawStop {
		t.Fatalf("Flush 应补发 content_block_stop")
	}
	argMap := mustRestoreMap(t, partial)
	if argMap["host"] != ip.raw {
		t.Fatalf("Flush 后参数未还原: %#v", argMap)
	}
}

func buildChatEnvelope(t *testing.T, delta map[string]any, finish any) string {
	t.Helper()
	return mustRestoreJSONString(t, map[string]any{
		"id":      "chatcmpl-1",
		"object":  "chat.completion.chunk",
		"created": 1,
		"model":   "m",
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         delta,
			"finish_reason": finish,
		}},
	})
}

func buildChatToolStream(t *testing.T, content string, argsJSON string) []byte {
	t.Helper()
	specs := []testSSESpec{
		{data: buildChatEnvelope(t, map[string]any{"role": "assistant"}, nil)},
	}
	if content != "" {
		half := len(content) / 2
		for _, part := range []string{content[:half], content[half:]} {
			specs = append(specs, testSSESpec{data: buildChatEnvelope(t, map[string]any{"content": part}, nil)})
		}
	}
	cuts := uniqueSortedCuts([]int{len(argsJSON) / 3, 2 * len(argsJSON) / 3}, len(argsJSON))
	// 第一个工具增量携带 id / name / type，后续只携带 arguments 片段。
	specs = append(specs, testSSESpec{
		data: mustRestoreJSONString(t, map[string]any{
			"id": "chatcmpl-1", "object": "chat.completion.chunk", "created": 1, "model": "m",
			"choices": []any{map[string]any{
				"index": 0,
				"delta": map[string]any{"tool_calls": []any{map[string]any{
					"index": 0, "id": "call_1", "type": "function",
					"function": map[string]any{"name": "run", "arguments": argsJSON[cuts[0]:cuts[1]]},
				}}},
				"finish_reason": nil,
			}},
		}),
	})
	for i := 1; i+1 < len(cuts); i++ {
		specs = append(specs, testSSESpec{
			data: mustRestoreJSONString(t, map[string]any{
				"id": "chatcmpl-1", "object": "chat.completion.chunk", "created": 1, "model": "m",
				"choices": []any{map[string]any{
					"index": 0,
					"delta": map[string]any{"tool_calls": []any{map[string]any{
						"index":    0,
						"function": map[string]any{"arguments": argsJSON[cuts[i]:cuts[i+1]]},
					}}},
					"finish_reason": nil,
				}},
			}),
		})
	}
	specs = append(specs,
		testSSESpec{data: buildChatEnvelope(t, map[string]any{}, "tool_calls")},
		testSSESpec{data: "[DONE]"},
	)
	return buildTestSSE(specs...)
}

func TestStreamRestorerChatTextAndTool(t *testing.T) {
	vault, table, entries := newRestoreFixture(t)
	ip, pw := entries[KindIP], entries[KindPassword]

	content := "answer " + ip.placeholder + " done"
	argsJSON := mustRestoreJSONString(t, map[string]any{
		"cmd": "echo " + ip.placeholder,
		"pw":  pw.placeholder,
	})
	input := buildChatToolStream(t, content, argsJSON)

	sr := NewStreamRestorer("openai-chat", table, vault, ResponseRestorePolicy{OrphanToolAction: "block"})
	out, err := feedTestChunks(t, sr, input, 5)
	if err != nil {
		t.Fatalf("Feed/Flush 失败: %v", err)
	}
	if bytes.Contains(out, []byte("__AIGW_")) {
		t.Fatalf("输出不应泄露占位符:\n%s", out)
	}
	events := parseTestSSEOutput(t, out)
	var textOut strings.Builder
	var toolArgs strings.Builder
	var sawID, sawName bool
	toolEventIdx, finishIdx := -1, -1
	for i, ev := range events {
		if ev.data == nil {
			continue
		}
		choices, _ := ev.data["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		ch := choices[0].(map[string]any)
		delta, _ := ch["delta"].(map[string]any)
		if s, ok := delta["content"].(string); ok {
			textOut.WriteString(s)
		}
		if fin, ok := ch["finish_reason"]; ok && fin != nil {
			finishIdx = i
		}
		if tcs, ok := delta["tool_calls"].([]any); ok {
			for _, rawTC := range tcs {
				tc := rawTC.(map[string]any)
				if tc["id"] == "call_1" {
					sawID = true
				}
				fn, _ := tc["function"].(map[string]any)
				if fn["name"] == "run" {
					sawName = true
				}
				if s, ok := fn["arguments"].(string); ok {
					toolArgs.WriteString(s)
				}
			}
			if toolEventIdx < 0 {
				toolEventIdx = i
			}
		}
	}
	if textOut.String() != "answer "+ip.raw+" done" {
		t.Fatalf("content 拼接不符: %q", textOut.String())
	}
	if !sawID || !sawName {
		t.Fatalf("工具调用元信息缺失: id=%v name=%v", sawID, sawName)
	}
	argMap := mustRestoreMap(t, toolArgs.String())
	if argMap["cmd"] != "echo "+ip.raw || argMap["pw"] != pw.raw {
		t.Fatalf("工具参数还原不符: %#v", argMap)
	}
	if toolEventIdx < 0 || finishIdx < 0 || toolEventIdx >= finishIdx {
		t.Fatalf("合成 tool_calls chunk 应在 finish chunk 之前: tool=%d finish=%d", toolEventIdx, finishIdx)
	}
	stats := sr.Stats()
	if stats.RestoredCount != 3 || stats.OrphanCount != 0 || stats.OrphanBlocked {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestStreamRestorerChatToolOrphanBlockAndWarn(t *testing.T) {
	vault, table, entries := newRestoreFixture(t)
	ip := entries[KindIP]
	unk, _ := vault.Placeholder(KindIP, "never-recorded")

	argsOrphan := mustRestoreJSONString(t, map[string]any{"cmd": "echo " + unk})
	sr := NewStreamRestorer("openai-chat", table, vault, ResponseRestorePolicy{OrphanToolAction: "block"})
	out, err := feedTestChunks(t, sr, buildChatToolStream(t, "ok", argsOrphan), 7)
	if err == nil {
		t.Fatalf("工具参数孤儿应阻断")
	}
	var opErr *OrphanPlaceholderError
	if !errors.As(err, &opErr) {
		t.Fatalf("错误类型应为 *OrphanPlaceholderError，got %T", err)
	}
	if bytes.Contains(out, []byte(unk)) || bytes.Contains(out, []byte("tool_calls")) {
		t.Fatalf("阻断时不得输出污染工具调用字节:\n%s", out)
	}
	if !sr.Stats().OrphanBlocked || sr.Stats().OrphanCount != 1 {
		t.Fatalf("stats = %+v", sr.Stats())
	}

	// warn 模式放行。
	argsWarn := mustRestoreJSONString(t, map[string]any{"cmd": "echo " + unk, "host": ip.placeholder})
	sr = NewStreamRestorer("openai-chat", table, vault, ResponseRestorePolicy{OrphanToolAction: "warn"})
	out, err = feedTestChunks(t, sr, buildChatToolStream(t, "ok", argsWarn), 7)
	if err != nil {
		t.Fatalf("warn 模式不应阻断: %v", err)
	}
	if sr.Stats().OrphanBlocked || sr.Stats().OrphanCount < 1 {
		t.Fatalf("stats = %+v", sr.Stats())
	}
	if !bytes.Contains(out, []byte(unk)) {
		t.Fatalf("warn 模式应放行并保留孤儿占位符")
	}
	events := parseTestSSEOutput(t, out)
	var toolArgs string
	for _, ev := range events {
		if ev.data == nil {
			continue
		}
		choices, _ := ev.data["choices"].([]any)
		for _, rawCh := range choices {
			delta, _ := rawCh.(map[string]any)["delta"].(map[string]any)
			if tcs, ok := delta["tool_calls"].([]any); ok {
				for _, rawTC := range tcs {
					fn, _ := rawTC.(map[string]any)["function"].(map[string]any)
					if s, ok := fn["arguments"].(string); ok {
						toolArgs += s
					}
				}
			}
		}
	}
	argMap := mustRestoreMap(t, toolArgs)
	if argMap["cmd"] != "echo "+unk || argMap["host"] != ip.raw {
		t.Fatalf("warn 模式结果不符: %#v", argMap)
	}
}

func buildResponsesCallStream(t *testing.T, text string, argsJSON string, withCompleted bool) []byte {
	t.Helper()
	var specs []testSSESpec
	add := func(typ string, data map[string]any) {
		data["type"] = typ
		specs = append(specs, testSSESpec{event: typ, data: mustRestoreJSONString(t, data)})
	}
	add("response.created", map[string]any{
		"response": map[string]any{"id": "resp_1", "object": "response", "status": "in_progress", "model": "m", "output": []any{}},
	})
	add("response.output_item.added", map[string]any{
		"output_index": 0,
		"item":         map[string]any{"type": "message", "id": "msg_1", "role": "assistant", "status": "in_progress", "content": []any{}},
	})
	// 文本增量切碎占位符。
	ipPart := strings.Index(text, "__AIGW_")
	cuts := uniqueSortedCuts([]int{ipPart + 5, ipPart + 12}, len(text))
	for i := 0; i+1 < len(cuts); i++ {
		add("response.output_text.delta", map[string]any{
			"item_id": "msg_1", "output_index": 0, "content_index": 0,
			"delta": text[cuts[i]:cuts[i+1]],
		})
	}
	add("response.output_text.done", map[string]any{
		"item_id": "msg_1", "output_index": 0, "content_index": 0, "text": text,
	})
	add("response.content_part.done", map[string]any{
		"item_id": "msg_1", "output_index": 0, "content_index": 0,
		"part": map[string]any{"type": "output_text", "text": text},
	})
	add("response.output_item.done", map[string]any{
		"output_index": 0,
		"item": map[string]any{
			"type": "message", "id": "msg_1", "role": "assistant", "status": "completed",
			"content": []any{map[string]any{"type": "output_text", "text": text}},
		},
	})

	add("response.output_item.added", map[string]any{
		"output_index": 1,
		"item": map[string]any{
			"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "run",
			"arguments": "", "status": "in_progress",
		},
	})
	argPh := strings.Index(argsJSON, "__AIGW_")
	argSecond := strings.LastIndex(argsJSON, "__AIGW_")
	argCuts := uniqueSortedCuts([]int{argPh + 5, argSecond + 7}, len(argsJSON))
	for i := 0; i+1 < len(argCuts); i++ {
		add("response.function_call_arguments.delta", map[string]any{
			"item_id": "fc_1", "output_index": 1,
			"delta": argsJSON[argCuts[i]:argCuts[i+1]],
		})
	}
	add("response.function_call_arguments.done", map[string]any{
		"item_id": "fc_1", "output_index": 1, "name": "run", "arguments": argsJSON,
	})
	add("response.output_item.done", map[string]any{
		"output_index": 1,
		"item": map[string]any{
			"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "run",
			"arguments": argsJSON, "status": "completed",
		},
	})
	if withCompleted {
		add("response.completed", map[string]any{
			"response": map[string]any{
				"id": "resp_1", "object": "response", "status": "completed", "model": "m",
				"output": []any{
					map[string]any{
						"type": "message", "id": "msg_1", "role": "assistant", "status": "completed",
						"content": []any{map[string]any{"type": "output_text", "text": text}},
					},
					map[string]any{
						"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "run",
						"arguments": argsJSON, "status": "completed",
					},
				},
			},
		})
	}
	return buildTestSSE(specs...)
}

func TestStreamRestorerResponsesTextAndTool(t *testing.T) {
	vault, table, entries := newRestoreFixture(t)
	ip, pw := entries[KindIP], entries[KindPassword]

	text := "answer " + ip.placeholder + "!"
	argsJSON := mustRestoreJSONString(t, map[string]any{
		"cmd": "echo " + ip.placeholder,
		"pw":  pw.placeholder,
	})
	input := buildResponsesCallStream(t, text, argsJSON, true)

	sr := NewStreamRestorer("openai-responses", table, vault, ResponseRestorePolicy{OrphanToolAction: "block"})
	out, err := feedTestChunks(t, sr, input, 13)
	if err != nil {
		t.Fatalf("Feed/Flush 失败: %v", err)
	}
	if bytes.Contains(out, []byte("__AIGW_")) {
		t.Fatalf("输出不应泄露占位符:\n%s", out)
	}
	events := parseTestSSEOutput(t, out)

	var textDeltaOut strings.Builder
	var argsDeltaOut strings.Builder
	var doneArgs, itemDoneArgs, completedArgs string
	var doneText, partText, itemDoneText, completedText string
	for _, ev := range events {
		if ev.data == nil {
			continue
		}
		switch ev.data["type"] {
		case "response.output_text.delta":
			textDeltaOut.WriteString(ev.data["delta"].(string))
		case "response.output_text.done":
			doneText, _ = ev.data["text"].(string)
		case "response.content_part.done":
			part, _ := ev.data["part"].(map[string]any)
			partText, _ = part["text"].(string)
		case "response.function_call_arguments.delta":
			argsDeltaOut.WriteString(ev.data["delta"].(string))
		case "response.function_call_arguments.done":
			doneArgs, _ = ev.data["arguments"].(string)
		case "response.output_item.done":
			item, _ := ev.data["item"].(map[string]any)
			switch item["type"] {
			case "message":
				content := item["content"].([]any)
				itemDoneText = content[0].(map[string]any)["text"].(string)
			case "function_call":
				itemDoneArgs, _ = item["arguments"].(string)
			}
		case "response.completed":
			resp := ev.data["response"].(map[string]any)
			output := resp["output"].([]any)
			msg := output[0].(map[string]any)
			completedText = msg["content"].([]any)[0].(map[string]any)["text"].(string)
			fc := output[1].(map[string]any)
			completedArgs, _ = fc["arguments"].(string)
		}
	}
	wantText := "answer " + ip.raw + "!"
	if textDeltaOut.String() != wantText {
		t.Fatalf("text delta 拼接不符: want=%q got=%q", wantText, textDeltaOut.String())
	}
	for name, got := range map[string]string{
		"output_text.done": doneText, "content_part.done": partText,
		"output_item.done(message)": itemDoneText, "completed(message)": completedText,
	} {
		if got != wantText {
			t.Fatalf("%s 文本未还原: %q", name, got)
		}
	}
	wantArgs := map[string]any{"cmd": "echo " + ip.raw, "pw": pw.raw}
	for name, raw := range map[string]string{
		"delta": argsDeltaOut.String(), "arguments.done": doneArgs,
		"output_item.done": itemDoneArgs, "completed": completedArgs,
	} {
		if raw == "" {
			t.Fatalf("%s 缺少工具参数", name)
		}
		got := mustRestoreMap(t, raw)
		if got["cmd"] != wantArgs["cmd"] || got["pw"] != wantArgs["pw"] {
			t.Fatalf("%s 工具参数不符: %#v", name, got)
		}
	}
	stats := sr.Stats()
	if stats.OrphanCount != 0 || stats.OrphanBlocked {
		t.Fatalf("stats = %+v", stats)
	}
	// 文本在 delta + 4 个重复承载字段（done/part/item.done/completed）中共还原 5 次，
	// 工具参数还原 2 次。
	if stats.RestoredCount < 7 {
		t.Fatalf("RestoredCount = %d, want >= 7", stats.RestoredCount)
	}
	if len(events) == 0 {
		t.Fatalf("无输出事件")
	}
}

func TestStreamRestorerResponsesToolOrphanBlockAndWarn(t *testing.T) {
	vault, table, entries := newRestoreFixture(t)
	ip := entries[KindIP]
	unk, _ := vault.Placeholder(KindIP, "never-recorded")
	mask := FormatRedactedMask(KindAPIKey)

	text := "plain"
	argsOrphan := mustRestoreJSONString(t, map[string]any{"cmd": "echo " + unk})
	sr := NewStreamRestorer("openai-responses", table, vault, ResponseRestorePolicy{OrphanToolAction: "block"})
	out, err := feedTestChunks(t, sr, buildResponsesCallStream(t, text, argsOrphan, true), 11)
	if err == nil {
		t.Fatalf("工具参数孤儿应阻断")
	}
	var opErr *OrphanPlaceholderError
	if !errors.As(err, &opErr) {
		t.Fatalf("错误类型应为 *OrphanPlaceholderError，got %T", err)
	}
	if bytes.Contains(out, []byte(unk)) || bytes.Contains(out, []byte(`"function_call"`)) || bytes.Contains(out, []byte("function_call_arguments")) {
		t.Fatalf("阻断时不得输出污染工具调用字节:\n%s", out)
	}
	if !sr.Stats().OrphanBlocked || sr.Stats().OrphanCount != 1 {
		t.Fatalf("stats = %+v", sr.Stats())
	}

	// 不可逆掩码阻断。
	argsMask := mustRestoreJSONString(t, map[string]any{"key": mask})
	sr = NewStreamRestorer("openai-responses", table, vault, ResponseRestorePolicy{OrphanToolAction: "block"})
	out, err = feedTestChunks(t, sr, buildResponsesCallStream(t, text, argsMask, false), 11)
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
	if bytes.Contains(out, []byte(mask)) {
		t.Fatalf("阻断时不得输出污染掩码字节:\n%s", out)
	}

	// warn 模式放行。
	argsWarn := mustRestoreJSONString(t, map[string]any{"cmd": "echo " + unk, "host": ip.placeholder})
	sr = NewStreamRestorer("openai-responses", table, vault, ResponseRestorePolicy{OrphanToolAction: "warn"})
	out, err = feedTestChunks(t, sr, buildResponsesCallStream(t, text, argsWarn, true), 11)
	if err != nil {
		t.Fatalf("warn 模式不应阻断: %v", err)
	}
	if sr.Stats().OrphanBlocked || sr.Stats().OrphanCount < 1 {
		t.Fatalf("stats = %+v", sr.Stats())
	}
	if !bytes.Contains(out, []byte(unk)) {
		t.Fatalf("warn 模式应放行并保留孤儿占位符")
	}
	events := parseTestSSEOutput(t, out)
	var doneArgs string
	for _, ev := range events {
		if ev.data != nil && ev.data["type"] == "response.function_call_arguments.done" {
			doneArgs, _ = ev.data["arguments"].(string)
		}
	}
	argMap := mustRestoreMap(t, doneArgs)
	if argMap["cmd"] != "echo "+unk || argMap["host"] != ip.raw {
		t.Fatalf("warn 模式结果不符: %#v", argMap)
	}
}

func TestStreamRestorerResponsesFlushUnclosedTool(t *testing.T) {
	vault, table, entries := newRestoreFixture(t)
	ip := entries[KindIP]
	args := mustRestoreJSONString(t, map[string]any{"host": ip.placeholder})
	specs := []testSSESpec{
		{event: "response.output_item.added", data: mustRestoreJSONString(t, map[string]any{
			"type": "response.output_item.added", "output_index": 0,
			"item": map[string]any{"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "run", "arguments": ""},
		})},
		{event: "response.function_call_arguments.delta", data: mustRestoreJSONString(t, map[string]any{
			"type": "response.function_call_arguments.delta", "item_id": "fc_1", "output_index": 0,
			"delta": args[:len(args)/2],
		})},
		{event: "response.function_call_arguments.delta", data: mustRestoreJSONString(t, map[string]any{
			"type": "response.function_call_arguments.delta", "item_id": "fc_1", "output_index": 0,
			"delta": args[len(args)/2:],
		})},
	}
	sr := NewStreamRestorer("openai-responses", table, vault, ResponseRestorePolicy{OrphanToolAction: "block"})
	out, err := feedTestChunks(t, sr, buildTestSSE(specs...), 9)
	if err != nil {
		t.Fatalf("Flush 未闭合工具不应报错: %v", err)
	}
	events := parseTestSSEOutput(t, out)
	var deltaArgs, doneArgs, itemDoneArgs string
	var sawAdded bool
	for _, ev := range events {
		if ev.data == nil {
			continue
		}
		switch ev.data["type"] {
		case "response.output_item.added":
			sawAdded = true
		case "response.function_call_arguments.delta":
			deltaArgs += ev.data["delta"].(string)
		case "response.function_call_arguments.done":
			doneArgs, _ = ev.data["arguments"].(string)
		case "response.output_item.done":
			item, _ := ev.data["item"].(map[string]any)
			itemDoneArgs, _ = item["arguments"].(string)
		}
	}
	if !sawAdded {
		t.Fatalf("应输出缓存的 output_item.added")
	}
	for name, raw := range map[string]string{"delta": deltaArgs, "done": doneArgs, "item.done": itemDoneArgs} {
		if raw == "" {
			t.Fatalf("%s 缺少参数", name)
		}
		if mustRestoreMap(t, raw)["host"] != ip.raw {
			t.Fatalf("%s 参数未还原: %s", name, raw)
		}
	}
}

func TestStreamRestorerToolBufferOverflow(t *testing.T) {
	vault, table, _ := newRestoreFixture(t)
	big := strings.Repeat("a", maxToolCallBufferBytes+64)
	argsJSON := `{"data":"` + big + `"}`

	chunkSize := 64 * 1024
	specs := []testSSESpec{
		{event: "content_block_start", data: mustRestoreJSONString(t, map[string]any{
			"type": "content_block_start", "index": 0,
			"content_block": map[string]any{"type": "tool_use", "id": "toolu_big", "name": "run", "input": map[string]any{}},
		})},
	}
	for off := 0; off < len(argsJSON); off += chunkSize {
		end := off + chunkSize
		if end > len(argsJSON) {
			end = len(argsJSON)
		}
		specs = append(specs, testSSESpec{
			event: "content_block_delta",
			data: mustRestoreJSONString(t, map[string]any{
				"type": "content_block_delta", "index": 0,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": argsJSON[off:end]},
			}),
		})
	}
	specs = append(specs, testSSESpec{
		event: "content_block_stop",
		data:  mustRestoreJSONString(t, map[string]any{"type": "content_block_stop", "index": 0}),
	})
	input := buildTestSSE(specs...)

	// block：超限阻断。
	sr := NewStreamRestorer("anthropic", table, vault, ResponseRestorePolicy{OrphanToolAction: "block"})
	out, err := feedTestChunks(t, sr, input, 256*1024)
	if err == nil {
		t.Fatalf("超限参数应阻断")
	}
	var opErr *OrphanPlaceholderError
	if !errors.As(err, &opErr) {
		t.Fatalf("错误类型应为 *OrphanPlaceholderError，got %T", err)
	}
	if opErr.Reason != "tool_arguments_too_large" {
		t.Fatalf("Reason = %q", opErr.Reason)
	}
	if !sr.Stats().OrphanBlocked || sr.Stats().OrphanCount < 1 {
		t.Fatalf("stats = %+v", sr.Stats())
	}
	if bytes.Contains(out, []byte("tool_use")) || bytes.Contains(out, []byte("partial_json")) {
		t.Fatalf("阻断时不得输出超限工具调用字节")
	}

	// warn：放行直通；合成片段与后续原始增量拼接后仍等于完整参数。
	sr = NewStreamRestorer("anthropic", table, vault, ResponseRestorePolicy{OrphanToolAction: "warn"})
	out, err = feedTestChunks(t, sr, input, 256*1024)
	if err != nil {
		t.Fatalf("warn 模式超限不应阻断: %v", err)
	}
	if sr.Stats().OrphanBlocked || sr.Stats().OrphanCount < 1 {
		t.Fatalf("stats = %+v", sr.Stats())
	}
	events := parseTestSSEOutput(t, out)
	var joined strings.Builder
	for _, ev := range events {
		if ev.data == nil || ev.data["type"] != "content_block_delta" {
			continue
		}
		delta, _ := ev.data["delta"].(map[string]any)
		if delta["type"] == "input_json_delta" {
			joined.WriteString(delta["partial_json"].(string))
		}
	}
	if joined.String() != argsJSON {
		t.Fatalf("warn 超限后的参数拼接不完整: gotLen=%d wantLen=%d", joined.Len(), len(argsJSON))
	}
}

func TestStructuredStreamValidatesResponsesSnapshots(t *testing.T) {
	text := `{"value":"\u005f_AIGW_PASSWORD_deadbeef__"}`
	part := map[string]any{"type": "output_text", "text": text}
	item := map[string]any{"id": "msg_test", "type": "message", "content": []any{part}}
	for _, tc := range []struct {
		event string
		data  map[string]any
	}{
		{"response.output_text.done", map[string]any{"text": text}},
		{"response.content_part.added", map[string]any{"part": part}},
		{"response.content_part.done", map[string]any{"part": part}},
		{"response.output_item.added", map[string]any{"item": item}},
		{"response.output_item.done", map[string]any{"item": item}},
		{"response.completed", map[string]any{"response": map[string]any{"output": []any{item}}}},
	} {
		t.Run(tc.event, func(t *testing.T) {
			sr := NewStreamRestorer("openai-responses", nil, nil, ResponseRestorePolicy{StructuredOutput: true})
			out, err := sr.Feed(renderSSEEvent(tc.event, tc.data))
			var orphan *OrphanPlaceholderError
			if !errors.As(err, &orphan) || orphan.Code() != "redaction_orphan_placeholder" || !sr.Stats().OrphanBlocked || len(out) != 0 {
				t.Fatalf("完整副本包含孤儿时不得透传: %s %+v %v", out, sr.Stats(), err)
			}
		})
	}
}

func TestStructuredAnthropicStreamRestoresJSON(t *testing.T) {
	vault, table, entries := newRestoreFixture(t)
	pw := entries[KindPassword]
	sr := NewStreamRestorer("anthropic", table, vault, ResponseRestorePolicy{StructuredOutput: true})
	start := renderSSEEvent("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
	if out, err := sr.Feed(start); err != nil || !bytes.Equal(out, start) {
		t.Fatalf("文本块元信息可以先返回: %s %v", out, err)
	}
	for _, delta := range []string{`{"value":"` + pw.placeholder[:7], pw.placeholder[7:] + `"}`} {
		if out, err := sr.Feed(renderAnthropicTextDelta(0, delta)); err != nil || len(out) != 0 {
			t.Fatalf("完整块校验前不应输出增量: %s %v", out, err)
		}
	}
	out, err := sr.Feed(renderSSEEvent("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0}))
	if err != nil || sr.Stats().RestoredCount != 1 {
		t.Fatalf("已知占位符应还原放行: %s %+v %v", out, sr.Stats(), err)
	}
	events := parseTestSSEOutput(t, out)
	if len(events) != 2 || events[0].event != "content_block_delta" || events[1].event != "content_block_stop" {
		t.Fatalf("还原后的 SSE 顺序有误: %s", out)
	}
	delta, _ := events[0].data["delta"].(map[string]any)
	var got struct{ Value string }
	if err := json.Unmarshal([]byte(jsonMapString(delta, "text")), &got); err != nil || got.Value != pw.raw {
		t.Fatalf("还原破坏了内层 JSON 的转义: %q %v", delta, err)
	}
}

func TestStructuredStreamBufferLimit(t *testing.T) {
	sr := NewStreamRestorer("anthropic", nil, nil, ResponseRestorePolicy{StructuredOutput: true})
	chunk := strings.Repeat("a", maxStructuredTextBytes/2)
	for i := 0; i < 2; i++ {
		if out, err := sr.Feed(renderAnthropicTextDelta(i, chunk)); err != nil || len(out) != 0 {
			t.Fatalf("上限内应暂存且不输出: len=%d %v", len(out), err)
		}
	}
	out, err := sr.Feed(renderAnthropicTextDelta(2, "b"))
	var blocked *OrphanPlaceholderError
	if !errors.As(err, &blocked) || blocked.Code() != "redaction_failed" || len(out) != 0 || sr.Stats().OrphanCount != 0 {
		t.Fatalf("超出累计上限应阻断，但不能记录为已发现孤儿: len=%d %+v %v", len(out), sr.Stats(), err)
	}
}

func TestStructuredResponsesStreamKeepsContentPartsSeparate(t *testing.T) {
	sr := NewStreamRestorer("openai-responses", nil, nil, ResponseRestorePolicy{StructuredOutput: true})
	feed := func(kind string, index int, field, text string) []byte {
		t.Helper()
		out, err := sr.Feed(renderSSEEvent(kind, map[string]any{
			"type": kind, "item_id": "msg_test", "output_index": 0, "content_index": index, field: text,
		}))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for i, text := range []string{`{"first":true}`, `{"second":false}`} {
		if out := feed("response.output_text.delta", i, "delta", text); len(out) != 0 {
			t.Fatalf("不应提前输出: %s", out)
		}
	}
	for i, text := range []string{`{"first":true}`, `{"second":false}`} {
		out := feed("response.output_text.done", i, "text", text)
		events := parseTestSSEOutput(t, out)
		if len(events) != 2 || events[0].event != "response.output_text.delta" || events[0].data["delta"] != text || events[0].data["content_index"] != float64(i) || events[1].event != "response.output_text.done" {
			t.Fatalf("内容块 %d 未在对应的 done 前单独输出: %s", i, out)
		}
	}
}

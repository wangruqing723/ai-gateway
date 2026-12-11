package converter

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestGeminiStreamsCompleteFinalFrame(t *testing.T) {
	for _, format := range []string{"openai-chat", "anthropic", "openai-responses"} {
		t.Run(format, func(t *testing.T) {
			resetThoughtSignatureCacheForTest()
			tr := NewStreamTransformer("gemini", format)
			out := tr.Transform(`data: {"modelVersion":"gemini","candidates":[{"content":{"parts":[{"thought":true,"text":"reason"},{"text":"hello"}]}}]}`)
			if StreamCompleted(tr) {
				t.Fatal("过早完成")
			}
			out = append(out, tr.Transform(`data: {"candidates":[{"content":{"parts":[{"functionCall":{"id":"saved","name":"run","args":{"x":1}},"thoughtSignature":"signature"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":3,"thoughtsTokenCount":2}}`)...)
			if err := StreamError(tr); err != nil {
				t.Fatal(err)
			}
			if !StreamCompleted(tr) {
				t.Fatal("未完成")
			}
			joined := strings.Join(out, "")
			if !strings.Contains(joined, "hello") || !strings.Contains(joined, "run") {
				t.Fatal(joined)
			}
			if sig, ok := LookupThoughtSignature("saved"); !ok || sig != "signature" {
				t.Fatal(sig, ok)
			}
			switch format {
			case "openai-chat":
				if !strings.Contains(joined, `"completion_tokens":5`) || !strings.HasSuffix(joined, "data: [DONE]\n\n") {
					t.Fatal(joined)
				}
			case "anthropic":
				if strings.Contains(joined, "reason") && !strings.Contains(joined, "stop_reason") {
					t.Fatal(joined)
				}
				if !strings.Contains(joined, `"output_tokens":5`) || !strings.Contains(joined, "event: message_stop") {
					t.Fatal(joined)
				}
			case "openai-responses":
				if !strings.Contains(joined, "response.reasoning_summary_text.delta") || !strings.Contains(joined, "response.function_call_arguments.done") || !strings.Contains(joined, "response.completed") {
					t.Fatal(joined)
				}
			}
			if len(tr.Transform(`data: {"candidates":[{"finishReason":"STOP"}]}`)) != 0 {
				t.Fatal("重复终态")
			}
			if len(StreamFailure(tr)) != 0 || len(AbortStream(tr, "timeout", "late")) != 0 {
				t.Fatal("成功后不得失败")
			}
		})
	}
}

func TestGeminiStreamErrorsAndEOF(t *testing.T) {
	for _, format := range []string{"openai-chat", "anthropic", "openai-responses"} {
		for _, frame := range []string{
			`data: {"error":{"code":429,"message":"slow","status":"RESOURCE_EXHAUSTED"}}`,
			`data: {"candidates":[],"promptFeedback":{"blockReason":"SAFETY"}}`,
			`data: {"candidates":[{"finishReason":"MALFORMED_FUNCTION_CALL"}]}`,
			`data: {broken`,
		} {
			tr := NewStreamTransformer("gemini", format)
			tr.Transform(frame)
			if StreamError(tr) == nil {
				t.Fatal("未设置错误", format, frame)
			}
			out := StreamFailure(tr)
			if len(out) == 0 || len(StreamFailure(tr)) != 0 || StreamCompleted(tr) {
				t.Fatal("失败终态必须唯一", format, out)
			}
		}
		tr := NewStreamTransformer("gemini", format)
		tr.Transform(`data: {"candidates":[{"content":{"parts":[{"text":"partial"}]}}]}`)
		finisher, ok := tr.(interface{ Finish() []string })
		if !ok {
			t.Fatal("缺少 Finish")
		}
		if len(finisher.Finish()) == 0 || StreamError(tr) == nil || StreamCompleted(tr) {
			t.Fatal("EOF 不得伪造成功")
		}
	}
}

func TestGeminiStreamFinishReasons(t *testing.T) {
	for _, tc := range []struct{ format, finish, want string }{{"openai-chat", "MAX_TOKENS", `"finish_reason":"length"`}, {"anthropic", "MAX_TOKENS", `"stop_reason":"max_tokens"`}, {"openai-responses", "MAX_TOKENS", `"reason":"max_output_tokens"`}, {"openai-chat", "SAFETY", `"finish_reason":"content_filter"`}, {"anthropic", "SAFETY", `"stop_reason":"refusal"`}, {"openai-responses", "SAFETY", `"reason":"content_filter"`}} {
		tr := NewStreamTransformer("gemini", tc.format)
		out := tr.Transform(`data: {"candidates":[{"content":{"parts":[{"text":"last"}]},"finishReason":"` + tc.finish + `"}],"usageMetadata":{"promptTokenCount":1,"totalTokenCount":4}}`)
		joined := strings.Join(out, "")
		if !strings.Contains(joined, tc.want) || !StreamCompleted(tr) {
			t.Fatal(tc, joined)
		}
		if strings.Index(joined, "last") > strings.LastIndex(joined, tc.want) {
			t.Fatal("终态先于内容", joined)
		}
	}
}

func TestGeminiStreamToolFinishPriority(t *testing.T) {
	for _, finish := range []string{"MAX_TOKENS", "SAFETY", "RECITATION", "PROHIBITED_CONTENT", "SPII", "BLOCKLIST", "STOP"} {
		for _, format := range []string{"openai-chat", "anthropic", "openai-responses"} {
			t.Run(format+"/"+finish, func(t *testing.T) {
				tr := NewStreamTransformer("gemini", format)
				out := tr.Transform(`data: {"candidates":[{"content":{"parts":[{"functionCall":{"id":"priority","name":"run","args":{}}}]}}]}`)
				out = append(out, tr.Transform(`data: {"candidates":[{"finishReason":"`+finish+`"}]}`)...)
				want := map[string]string{"openai-chat": `"finish_reason":"tool_calls"`, "anthropic": `"stop_reason":"tool_use"`, "openai-responses": `"status":"completed"`}[format]
				if finish == "MAX_TOKENS" {
					want = map[string]string{"openai-chat": `"finish_reason":"length"`, "anthropic": `"stop_reason":"max_tokens"`, "openai-responses": `"reason":"max_output_tokens"`}[format]
				} else if finish != "STOP" {
					want = map[string]string{"openai-chat": `"finish_reason":"content_filter"`, "anthropic": `"stop_reason":"refusal"`, "openai-responses": `"reason":"content_filter"`}[format]
				}
				joined := strings.Join(out, "")
				if !strings.Contains(joined, want) || !StreamCompleted(tr) || StreamError(tr) != nil {
					t.Fatal(want, joined, StreamError(tr))
				}
				if format == "openai-responses" && finish != "STOP" && !strings.Contains(joined, `"status":"incomplete"`) {
					t.Fatal(joined)
				}
			})
		}
	}
}

func TestGeminiAnthropicStreamCachedUsage(t *testing.T) {
	for _, tc := range []struct {
		name          string
		initialUsage  bool
		cached, fresh int
	}{
		{"首帧已有缓存用量", true, 4, 6},
		{"末帧补报缓存用量", false, 4, 6},
		{"无缓存", true, 0, 10},
		{"全部缓存", true, 10, 0},
		{"缓存超过输入", true, 12, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := NewStreamTransformer("gemini", "anthropic")
			usage := map[string]any{"promptTokenCount": 10, "candidatesTokenCount": 3, "thoughtsTokenCount": 2, "cachedContentTokenCount": tc.cached}
			first := map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "正文"}}}}}}
			if tc.initialUsage {
				first["usageMetadata"] = usage
			}
			firstJSON, _ := json.Marshal(first)
			out := tr.Transform("data: " + string(firstJSON))
			lastJSON, _ := json.Marshal(map[string]any{"candidates": []any{map[string]any{"finishReason": "STOP"}}, "usageMetadata": usage})
			out = append(out, tr.Transform("data: "+string(lastJSON))...)
			seenStart, seenDelta := false, false
			for _, event := range out {
				for _, line := range strings.Split(event, "\n") {
					if !strings.HasPrefix(line, "data: ") {
						continue
					}
					var payload map[string]any
					if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &payload); err != nil {
						t.Fatal(err)
					}
					var got map[string]any
					fresh, cached, output := tc.fresh, tc.cached, 5
					switch payload["type"] {
					case "message_start":
						seenStart = true
						got = payload["message"].(map[string]any)["usage"].(map[string]any)
						output = 0
						if !tc.initialUsage {
							fresh, cached = 0, 0
						}
					case "message_delta":
						seenDelta = true
						got = payload["usage"].(map[string]any)
					default:
						continue
					}
					if got["input_tokens"] != float64(fresh) || got["cache_read_input_tokens"] != float64(cached) || got["cache_creation_input_tokens"] != float64(0) || got["output_tokens"] != float64(output) {
						t.Fatal(payload)
					}
				}
			}
			if !seenStart || !seenDelta || !StreamCompleted(tr) || StreamError(tr) != nil {
				t.Fatal(seenStart, seenDelta, StreamError(tr))
			}
		})
	}
}

func TestParseGeminiUpstreamError(t *testing.T) {
	e := ParseUpstreamError(map[string]any{"error": map[string]any{"code": 429, "message": "slow", "status": "RESOURCE_EXHAUSTED"}}, "gemini")
	if e == nil || e.Code != "429" || e.Type != "RESOURCE_EXHAUSTED" || e.Message != "slow" {
		t.Fatal(e)
	}
}

type anthropicStreamBlock struct {
	typ  string
	text string
	name string
}

func collectAnthropicStreamBlocks(t *testing.T, events []string) []anthropicStreamBlock {
	t.Helper()
	var blocks []anthropicStreamBlock
	open := map[int]int{}
	for _, raw := range strings.Split(strings.Join(events, ""), "\n\n") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		var dataLine string
		for _, line := range strings.Split(raw, "\n") {
			if strings.HasPrefix(line, "data: ") {
				dataLine = strings.TrimPrefix(line, "data: ")
			}
		}
		if dataLine == "" {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(dataLine), &payload); err != nil {
			t.Fatalf("解析 Anthropic SSE 失败: %v\n%s", err, raw)
		}
		switch getString(payload, "type") {
		case "content_block_start":
			idx := int(payload["index"].(float64))
			cb := payload["content_block"].(map[string]any)
			if _, exists := open[idx]; exists {
				t.Fatalf("重复打开文本块 index=%d", idx)
			}
			if len(open) != 0 || idx != len(blocks) {
				t.Fatalf("块边界重叠或编号不连续: index=%d open=%v", idx, open)
			}
			blocks = append(blocks, anthropicStreamBlock{typ: getString(cb, "type"), name: getString(cb, "name")})
			open[idx] = len(blocks) - 1
		case "content_block_delta":
			idx := int(payload["index"].(float64))
			pos, exists := open[idx]
			if !exists {
				t.Fatalf("delta 指向未打开的块 index=%d", idx)
			}
			delta := payload["delta"].(map[string]any)
			if getString(delta, "type") == "text_delta" {
				blocks[pos].text += getString(delta, "text")
			}
		case "content_block_stop":
			idx := int(payload["index"].(float64))
			if _, exists := open[idx]; !exists {
				t.Fatalf("关闭未打开的块 index=%d", idx)
			}
			delete(open, idx)
		}
	}
	if len(open) != 0 {
		t.Fatalf("存在未关闭的 Anthropic 内容块: %v", open)
	}
	return blocks
}

func TestGeminiToAnthropicCoalescesContiguousTextChunks(t *testing.T) {
	t.Run("contiguous markdown fragments share one text block", func(t *testing.T) {
		tr := NewStreamTransformer("gemini", "anthropic")
		frames := []string{
			`data: {"modelVersion":"gemini-4-carbon","candidates":[{"content":{"parts":[{"text":"已更新 [bin/cpsp_watermark"}]}}]}`,
			`data: {"candidates":[{"content":{"parts":[{"text":"_debug.py](/abs/cpsp_watermark_debug.py)\n\n| 服务 | 环境变量 |\n|---|---|\n| **"}]}}]}`,
			`data: {"candidates":[{"content":{"parts":[{"thought":true,"text":"internal thought"}]}}]}`,
			`data: {"candidates":[{"content":{"parts":[{"text":"水印服务** | ` + "`CPSP_WATERMARK_BASE`" + ` |\n\n` + "```bash\\npython3 " + `"}]}}]}`,
			`data: {"candidates":[{"content":{"parts":[{"text":"bin/cpsp_watermark_debug.py\n` + "```" + `"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":20}}`,
		}
		var out []string
		for _, frame := range frames {
			out = append(out, tr.Transform(frame)...)
		}
		if err := StreamError(tr); err != nil {
			t.Fatal(err)
		}
		if !StreamCompleted(tr) {
			t.Fatal("流未完成")
		}
		blocks := collectAnthropicStreamBlocks(t, out)
		if len(blocks) != 1 || blocks[0].typ != "text" {
			t.Fatalf("连续文本碎片被拆成 %d 个块: %+v", len(blocks), blocks)
		}
		want := "已更新 [bin/cpsp_watermark_debug.py](/abs/cpsp_watermark_debug.py)\n\n| 服务 | 环境变量 |\n|---|---|\n| **水印服务** | `CPSP_WATERMARK_BASE` |\n\n```bash\npython3 bin/cpsp_watermark_debug.py\n```"
		if blocks[0].text != want {
			t.Fatalf("拼接文本不匹配:\ngot:  %q\nwant: %q", blocks[0].text, want)
		}
	})

	t.Run("tool call closes active text block and subsequent text opens new block", func(t *testing.T) {
		resetThoughtSignatureCacheForTest()
		tr := NewStreamTransformer("gemini", "anthropic")
		var out []string
		out = append(out, tr.Transform(`data: {"candidates":[{"content":{"parts":[{"text":"第一段"},{"text":"继续"}]}}]}`)...)
		out = append(out, tr.Transform(`data: {"candidates":[{"content":{"parts":[{"functionCall":{"id":"c1","name":"run","args":{"x":1}},"thoughtSignature":"sig"},{"text":"工具后文本"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":8}}`)...)
		if err := StreamError(tr); err != nil || !StreamCompleted(tr) {
			t.Fatal(err, StreamCompleted(tr))
		}
		blocks := collectAnthropicStreamBlocks(t, out)
		if len(blocks) != 3 {
			t.Fatalf("期望 3 个块 (text, tool_use, text)，实际 %d: %+v", len(blocks), blocks)
		}
		if blocks[0].typ != "text" || blocks[0].text != "第一段继续" || blocks[1].typ != "tool_use" || blocks[1].name != "run" || blocks[2].typ != "text" || blocks[2].text != "工具后文本" {
			t.Fatalf("块序列不符合预期: %+v", blocks)
		}
	})
}

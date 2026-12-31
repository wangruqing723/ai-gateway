package tokenest

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/tiktoken-go/tokenizer/codec"
)

// 词表编入二进制；只做 Count，不构造 token 列表或反向词表。
var o200k = sync.OnceValue(codec.NewO200kBase)

// EstimateO200K 统计候选协议转换后的输入，而非整段传输 JSON（后者会把源码中的
// 换行、引号等转义再次计入）。消息封装、图片和上游隐藏提示仍需留安全余量。
func EstimateO200K(ctx context.Context, body map[string]any) (int, error) {
	c := inputCounter{ctx: ctx}
	for _, key := range []string{"system", "instructions", "systemInstruction", "messages", "input", "contents", "prompt"} {
		c.content(body[key])
	}
	for _, key := range []string{"tools", "functions", "tool_choice", "toolConfig", "response_format"} {
		c.structured(body[key])
	}
	if text, ok := body["text"].(map[string]any); ok {
		c.structured(text["format"])
	}
	if gen, ok := body["generationConfig"].(map[string]any); ok {
		c.structured(gen["responseSchema"])
		c.structured(gen["responseJsonSchema"])
	}
	return c.total, c.err
}

type inputCounter struct {
	ctx   context.Context
	total int
	err   error
}

// 限制单次 BPE 合并的输入长度，避免长串无分隔符数据导致二次方开销。
// 优先按行、其次按词边界切分，保留空格前缀，不能在 UTF-8 字符中间切开。
func (c *inputCounter) text(s string) {
	const chunk = 4096
	for len(s) > 0 && c.err == nil {
		if c.err = c.ctx.Err(); c.err != nil {
			return
		}
		n := len(s)
		if n > chunk {
			n = chunk
			if i := strings.LastIndexByte(s[:n], '\n'); i >= chunk/2 {
				n = i + 1
			} else if i := strings.LastIndexByte(s[:n], ' '); i >= chunk/2 {
				n = i
			} else {
				for !utf8.RuneStart(s[n]) {
					n--
				}
			}
		}
		var count int
		count, c.err = o200k().Count(s[:n])
		c.total += count
		s = s[n:]
	}
}

// 工具定义、结构化参数等整体编码；schema 内的 type:image 不是图片。
func (c *inputCounter) structured(v any) {
	if v == nil || c.err != nil {
		return
	}
	if s, ok := v.(string); ok {
		c.text(s)
		return
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if c.err = enc.Encode(v); c.err == nil {
		c.text(strings.TrimSuffix(buf.String(), "\n"))
	}
}

func (c *inputCounter) content(v any) {
	if v == nil || c.err != nil {
		return
	}
	switch x := v.(type) {
	case string:
		c.text(x)
	case []any:
		for _, item := range x {
			c.content(item)
		}
	case map[string]any:
		kind, _ := x["type"].(string)
		if _, img := imageBlockTypes[kind]; img || x["inlineData"] != nil || x["inline_data"] != nil {
			c.total += perImageTokens
			return
		}
		if x["role"] != nil || kind == "message" {
			c.total += perMessageOverhead
		}
		for k, val := range x {
			switch k {
			case "role", "type", "status", "cache_control": // 协议封装，不是正文
			case "content", "parts", "output", "summary", "tool_calls", "function_call", "function":
				c.content(val)
			default: // 含 text、arguments、input、工具调用 ID、保留的推理项及其他扩展
				c.structured(val)
			}
		}
	default:
		c.structured(v)
	}
}

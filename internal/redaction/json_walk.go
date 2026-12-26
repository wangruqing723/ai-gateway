package redaction

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

// MatchDetail 是请求结构化遍历产生的单条命中明细。
// 与 Match 保持完全一致的字段与 JSON 契约，便于直接回传到试跑 API 与调试控制台。
type MatchDetail = Match

// RequestMaskResult 是单次上游请求 JSON 脱敏的聚合结果。
// 无任何改动时 Body 直接返回调用方传入的原始切片（零重序列化）。
type RequestMaskResult struct {
	Body       []byte
	Changed    bool
	HitCount   int
	KindCounts map[string]int
	Layer2Used bool
	Matches    []MatchDetail
	Duration   time.Duration
	// Layer2Fallback 表示 Layer 2 语义检测失败后按 fallbackToRules 降级为仅 Layer 1。
	Layer2Fallback bool
}

// normalizeUpstreamFormat 规范化上游协议名；兼容历史配置里的 openai 别名。
func normalizeUpstreamFormat(format string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "anthropic":
		return "anthropic", true
	case "openai-chat", "openai":
		return "openai-chat", true
	case "openai-responses":
		return "openai-responses", true
	case "gemini":
		return "gemini", true
	default:
		return "", false
	}
}

// decodeJSONObject 严格解码顶层 JSON 对象，并保留数字原始表示（json.Number）。
func decodeJSONObject(body []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil {
		return nil, fmt.Errorf("解析请求 JSON 失败: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("请求 JSON 尾部存在多余内容")
		}
		return nil, fmt.Errorf("解析请求 JSON 尾部失败: %w", err)
	}
	if root == nil {
		return nil, errors.New("请求 JSON 顶层不是对象")
	}
	return root, nil
}

// marshalCompactJSON 以不转义 HTML 字符的紧凑格式重新编码 JSON。
func marshalCompactJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// textTarget 描述一个白名单文本叶子及其写回函数。
type textTarget struct {
	text string
	set  func(string)
}

// walkCollector 收集待扫描文本叶子与嵌套 JSON 字符串的收尾重序列化函数。
type walkCollector struct {
	targets  []textTarget
	finishes []func()
}

func (c *walkCollector) addLeaf(text string, set func(string)) {
	c.targets = append(c.targets, textTarget{text: text, set: set})
}

// collectValue 递归扫描任意 JSON 值中的字符串叶子。
// 只替换字符串叶子，绝不改动对象键名、数字、布尔值与 null。
func (c *walkCollector) collectValue(v any, set func(any), mark func()) {
	switch x := v.(type) {
	case string:
		c.addLeaf(x, func(ns string) {
			if set != nil {
				set(ns)
			}
			if mark != nil {
				mark()
			}
		})
	case map[string]any:
		for _, key := range sortedJSONKeys(x) {
			k := key
			m := x
			c.collectValue(x[k], func(nv any) { m[k] = nv }, mark)
		}
	case []any:
		for i := range x {
			idx := i
			arr := x
			c.collectValue(x[i], func(nv any) { arr[idx] = nv }, mark)
		}
	}
}

func sortedJSONKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// collectJSONStringArguments 针对 JSON 字符串编码的参数（如 tool_calls[].function.arguments）：
// 仅当原字符串是合法 JSON 时解码并只脱敏其字符串叶子，改动后紧凑重序列化写回；
// 非法 JSON 保持原样，绝不破坏工具参数。
func (c *walkCollector) collectJSONStringArguments(owner map[string]any, key string) {
	raw, ok := owner[key].(string)
	if !ok || strings.TrimSpace(raw) == "" {
		return
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return
	}
	if parsed == nil {
		return
	}
	before := len(c.targets)
	changed := false
	mark := func() { changed = true }
	c.collectValue(parsed, func(nv any) { parsed = nv; changed = true }, mark)
	if len(c.targets) == before {
		return
	}
	ownerMap := owner
	c.finishes = append(c.finishes, func() {
		if !changed {
			return
		}
		data, err := marshalCompactJSON(parsed)
		if err != nil {
			return
		}
		ownerMap[key] = string(data)
	})
}

// --- 各协议白名单收集 ---

func collectForFormat(format string, root map[string]any, skipSystem bool, c *walkCollector) {
	switch format {
	case "anthropic":
		collectAnthropic(root, skipSystem, c)
	case "openai-chat":
		collectOpenAIChat(root, skipSystem, c)
	case "openai-responses":
		collectOpenAIResponses(root, skipSystem, c)
	case "gemini":
		collectGemini(root, skipSystem, c)
	}
}

// collectAnthropic 遍历 Anthropic Messages 请求的白名单文本节点：
// system（可跳过）、messages[].content 的 text 块、tool_use.input 字符串叶子、
// tool_result.content 文本；硬跳过 thinking/redacted_thinking/signature/tools/协议 ID。
func collectAnthropic(root map[string]any, skipSystem bool, c *walkCollector) {
	if !skipSystem {
		if system, ok := root["system"]; ok {
			switch s := system.(type) {
			case string:
				m := root
				c.addLeaf(s, func(ns string) { m["system"] = ns })
			case []any:
				collectAnthropicTextBlocks(s, c)
			}
		}
	}
	msgs, _ := root["messages"].([]any)
	for _, raw := range msgs {
		msg, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		content, ok := msg["content"]
		if !ok {
			continue
		}
		switch v := content.(type) {
		case string:
			m := msg
			c.addLeaf(v, func(ns string) { m["content"] = ns })
		case []any:
			collectAnthropicBlocks(v, c)
		}
	}
}

func collectAnthropicTextBlocks(blocks []any, c *walkCollector) {
	for _, raw := range blocks {
		block, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := block["type"].(string)
		if typ != "text" {
			continue
		}
		text, ok := block["text"].(string)
		if !ok {
			continue
		}
		m := block
		c.addLeaf(text, func(ns string) { m["text"] = ns })
	}
}

func collectAnthropicBlocks(blocks []any, c *walkCollector) {
	for _, raw := range blocks {
		block, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := block["type"].(string)
		switch typ {
		case "text":
			if text, ok := block["text"].(string); ok {
				m := block
				c.addLeaf(text, func(ns string) { m["text"] = ns })
			}
		case "tool_use":
			if input, ok := block["input"]; ok {
				m := block
				c.collectValue(input, func(nv any) { m["input"] = nv }, nil)
			}
		case "tool_result":
			content, ok := block["content"]
			if !ok {
				continue
			}
			switch v := content.(type) {
			case string:
				m := block
				c.addLeaf(v, func(ns string) { m["content"] = ns })
			case []any:
				collectAnthropicTextBlocks(v, c)
			}
		default:
			// thinking / redacted_thinking / image / document 等硬跳过。
		}
	}
}

// collectOpenAIChat 遍历 OpenAI Chat 请求的白名单文本节点：
// messages[].content（system/developer 可跳过）、tool_calls[].function.arguments、
// role=tool/function 的 content；硬跳过 tools、协议 ID、reasoning_content 与 image_url。
func collectOpenAIChat(root map[string]any, skipSystem bool, c *walkCollector) {
	msgs, _ := root["messages"].([]any)
	for _, raw := range msgs {
		msg, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role, _ := msg["role"].(string)
		if skipSystem && (role == "system" || role == "developer") {
			continue
		}
		if content, ok := msg["content"]; ok {
			collectOpenAIChatContent(content, msg, c)
		}
		calls, _ := msg["tool_calls"].([]any)
		for _, rawCall := range calls {
			call, ok := rawCall.(map[string]any)
			if !ok {
				continue
			}
			fn, ok := call["function"].(map[string]any)
			if !ok {
				continue
			}
			c.collectJSONStringArguments(fn, "arguments")
		}
	}
}

func collectOpenAIChatContent(content any, owner map[string]any, c *walkCollector) {
	switch v := content.(type) {
	case string:
		m := owner
		c.addLeaf(v, func(ns string) { m["content"] = ns })
	case []any:
		for _, raw := range v {
			block, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := block["type"].(string)
			if typ != "text" {
				continue
			}
			text, ok := block["text"].(string)
			if !ok {
				continue
			}
			m := block
			c.addLeaf(text, func(ns string) { m["text"] = ns })
		}
	}
}

// collectOpenAIResponses 遍历 OpenAI Responses 请求的白名单文本节点：
// instructions（可跳过）、input 字符串或 message 文本块、function_call.arguments、
// function_call_output.output / custom_tool_call_output.output；
// 硬跳过 reasoning/encrypted_content、tools、call_id、id、model。
func collectOpenAIResponses(root map[string]any, skipSystem bool, c *walkCollector) {
	if !skipSystem {
		if s, ok := root["instructions"].(string); ok {
			m := root
			c.addLeaf(s, func(ns string) { m["instructions"] = ns })
		}
	}
	input, ok := root["input"]
	if !ok {
		return
	}
	switch v := input.(type) {
	case string:
		m := root
		c.addLeaf(v, func(ns string) { m["input"] = ns })
	case []any:
		for i, raw := range v {
			switch item := raw.(type) {
			case string:
				arr := v
				idx := i
				c.addLeaf(item, func(ns string) { arr[idx] = ns })
			case map[string]any:
				collectOpenAIResponsesItem(item, skipSystem, c)
			}
		}
	}
}

func collectOpenAIResponsesItem(item map[string]any, skipSystem bool, c *walkCollector) {
	typ, _ := item["type"].(string)
	role, _ := item["role"].(string)
	if typ == "" && role != "" {
		typ = "message"
	}
	switch typ {
	case "message":
		if skipSystem && (role == "system" || role == "developer") {
			return
		}
		if content, ok := item["content"]; ok {
			collectOpenAIResponsesContent(content, item, c)
		}
	case "function_call":
		c.collectJSONStringArguments(item, "arguments")
	case "function_call_output", "custom_tool_call_output":
		if output, ok := item["output"]; ok {
			collectOpenAIResponsesOutput(output, item, c)
		}
	default:
		// reasoning / web_search_call / custom_tool_call 等不在白名单。
	}
}

func collectOpenAIResponsesContent(content any, owner map[string]any, c *walkCollector) {
	switch v := content.(type) {
	case string:
		m := owner
		c.addLeaf(v, func(ns string) { m["content"] = ns })
	case []any:
		for _, raw := range v {
			block, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := block["type"].(string)
			if typ != "input_text" && typ != "output_text" && typ != "text" {
				continue
			}
			text, ok := block["text"].(string)
			if !ok {
				continue
			}
			m := block
			c.addLeaf(text, func(ns string) { m["text"] = ns })
		}
	}
}

func collectOpenAIResponsesOutput(output any, owner map[string]any, c *walkCollector) {
	switch v := output.(type) {
	case string:
		m := owner
		c.addLeaf(v, func(ns string) { m["output"] = ns })
	case []any:
		for i, raw := range v {
			switch item := raw.(type) {
			case string:
				arr := v
				idx := i
				c.addLeaf(item, func(ns string) { arr[idx] = ns })
			case map[string]any:
				typ, _ := item["type"].(string)
				if typ != "input_text" && typ != "output_text" && typ != "text" {
					continue
				}
				text, ok := item["text"].(string)
				if !ok {
					continue
				}
				m := item
				c.addLeaf(text, func(ns string) { m["text"] = ns })
			}
		}
	case map[string]any:
		if text, ok := v["text"].(string); ok {
			m := v
			c.addLeaf(text, func(ns string) { m["text"] = ns })
		}
	}
}

// collectGemini 遍历 Gemini Developer API 请求的白名单文本节点：
// systemInstruction/system_instruction 的 parts[].text（可跳过）、contents[].parts[].text、
// functionCall.args 字符串叶子与 functionResponse.response 字符串叶子；
// 硬跳过含 thought:true / thoughtSignature / inlineData 的 part 及 tools 定义。
func collectGemini(root map[string]any, skipSystem bool, c *walkCollector) {
	if !skipSystem {
		for _, key := range []string{"systemInstruction", "system_instruction"} {
			sys, ok := root[key].(map[string]any)
			if !ok {
				continue
			}
			parts, _ := sys["parts"].([]any)
			collectGeminiParts(parts, c)
		}
	}
	contents, _ := root["contents"].([]any)
	for _, raw := range contents {
		content, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		parts, _ := content["parts"].([]any)
		collectGeminiParts(parts, c)
	}
}

func geminiPartSkipped(part map[string]any) bool {
	if thought, ok := part["thought"].(bool); ok && thought {
		return true
	}
	for _, key := range []string{
		"thoughtSignature", "thought_signature",
		"inlineData", "inline_data",
		"fileData", "file_data",
	} {
		if _, exists := part[key]; exists {
			return true
		}
	}
	return false
}

func collectGeminiParts(parts []any, c *walkCollector) {
	for _, raw := range parts {
		part, ok := raw.(map[string]any)
		if !ok || geminiPartSkipped(part) {
			continue
		}
		if text, ok := part["text"].(string); ok {
			m := part
			c.addLeaf(text, func(ns string) { m["text"] = ns })
		}
		for _, callKey := range []string{"functionCall", "function_call"} {
			fc, ok := part[callKey].(map[string]any)
			if !ok {
				continue
			}
			if args, exists := fc["args"]; exists {
				m := fc
				c.collectValue(args, func(nv any) { m["args"] = nv }, nil)
			}
		}
		for _, respKey := range []string{"functionResponse", "function_response"} {
			fr, ok := part[respKey].(map[string]any)
			if !ok {
				continue
			}
			if resp, exists := fr["response"]; exists {
				m := fr
				c.collectValue(resp, func(nv any) { m["response"] = nv }, nil)
			}
		}
	}
}

// 使用键值检测器已识别的模板形式，避免 password=... 中的说明再次被当成密码。
const removedOrphanText = "<已移除无效脱敏占位符>"

// sanitizeOrphanText 只查映射是否存在，绝不把明文写回发给模型的请求。
func sanitizeOrphanText(text string, table *RequestTable, vault *Vault) (string, int) {
	var b strings.Builder
	last, removed := 0, 0
	for _, span := range scanExistingPlaceholders(text) {
		token := text[span.start:span.end]
		cls := classifyPlaceholderToken(token)
		if cls.parsed && !cls.isMask {
			if _, ok := LookupRestore(token, table, vault); ok {
				continue
			}
		}
		b.WriteString(text[last:span.start])
		b.WriteString(removedOrphanText)
		last = span.end
		removed++
	}
	if removed == 0 {
		return text, 0
	}
	b.WriteString(text[last:])
	return b.String(), removed
}

// SanitizeOrphanPlaceholdersJSON 在新一轮脱敏前清理历史孤儿占位符和不可逆掩码。
// 与脱敏共用协议白名单和嵌套工具参数写回逻辑，未替换时返回原始切片。
func SanitizeOrphanPlaceholdersJSON(upstreamFormat string, body []byte, skipSystem bool, table *RequestTable, vault *Vault) ([]byte, int, error) {
	// 大多数请求不含标记，避免额外解码。嵌套 JSON 中的下划线也可能被转义。
	if !bytes.Contains(body, []byte("__")) && !bytes.Contains(body, []byte(`\u00`)) {
		return body, 0, nil
	}
	format, ok := normalizeUpstreamFormat(upstreamFormat)
	if !ok {
		return body, 0, fmt.Errorf("redaction: 不支持的上游协议 %q", upstreamFormat)
	}
	root, err := decodeJSONObject(body)
	if err != nil {
		return body, 0, fmt.Errorf("redaction: %w", err)
	}
	var collector walkCollector
	collectForFormat(format, root, skipSystem, &collector)
	removed := 0
	for _, target := range collector.targets {
		if text, n := sanitizeOrphanText(target.text, table, vault); n > 0 {
			target.set(text)
			removed += n
		}
	}
	if removed == 0 {
		return body, 0, nil
	}
	for _, finish := range collector.finishes {
		finish()
	}
	out, err := marshalCompactJSON(root)
	if err != nil {
		return body, 0, fmt.Errorf("redaction: 重序列化清理后的请求 JSON 失败: %w", err)
	}
	return out, removed, nil
}

// MaskRequestJSON 按四种上游协议的白名单文本节点结构化脱敏请求 JSON。
//
//   - 无命中、无提示词注入时直接返回原始 body 切片，Changed=false；
//   - 命中 block 动作立即返回 *BlockedError，不产出改写后的请求体；
//   - Layer 2 语义检测失败时，若检测器声明 FallbackToRules 则仅降级走 Layer 1 并标记，
//     否则返回错误（Fail-Closed）。
func MaskRequestJSON(ctx context.Context, upstreamFormat string, body []byte, eng *Engine, table *RequestTable, semantic SemanticDetector) (result RequestMaskResult, err error) {
	start := time.Now()
	result = RequestMaskResult{Body: body, KindCounts: make(map[string]int)}
	defer func() { result.Duration = time.Since(start) }()

	if ctx == nil {
		ctx = context.Background()
	}
	format, ok := normalizeUpstreamFormat(upstreamFormat)
	if !ok {
		return result, fmt.Errorf("redaction: 不支持的上游协议 %q", upstreamFormat)
	}
	if eng == nil || eng.Policy() == nil {
		return result, errNoPolicy
	}
	root, err := decodeJSONObject(body)
	if err != nil {
		return result, fmt.Errorf("redaction: %w", err)
	}

	skipSystem := eng.Policy().SkipSystem()
	collector := &walkCollector{}
	collectForFormat(format, root, skipSystem, collector)

	// 仅把非空文本交给 Layer 2，并把结果对齐回原始叶子位置。
	layer2Spans := make([][]Span, len(collector.targets))
	semTexts := make([]string, 0, len(collector.targets))
	semIndexes := make([]int, 0, len(collector.targets))
	for i, target := range collector.targets {
		if target.text == "" {
			continue
		}
		semTexts = append(semTexts, target.text)
		semIndexes = append(semIndexes, i)
	}
	if semantic != nil && len(semTexts) > 0 {
		semSpans, semErr := semantic.Detect(ctx, semTexts)
		if semErr == nil && len(semSpans) != len(semTexts) {
			semErr = fmt.Errorf("redaction: 语义检测器返回区间数量不匹配（期望 %d，实际 %d）", len(semTexts), len(semSpans))
		}
		if semErr != nil {
			if !semanticAllowsFallback(semantic) {
				return result, fmt.Errorf("redaction: Layer 2 语义检测失败: %w", semErr)
			}
			result.Layer2Fallback = true
		} else {
			result.Layer2Used = true
			for j, idx := range semIndexes {
				layer2Spans[idx] = semSpans[j]
			}
		}
	}

	changed := false
	maskHits := 0
	for i, target := range collector.targets {
		textResult, redactErr := eng.RedactText(target.text, table, layer2Spans[i])
		if redactErr != nil {
			var blockedErr *BlockedError
			if errors.As(redactErr, &blockedErr) {
				for _, hit := range textResult.Hits {
					result.Matches = append(result.Matches, hit)
					result.HitCount++
					result.KindCounts[normalizeKind(hit.Kind)]++
				}
				result.Changed = false
				result.Body = body
				return result, blockedErr
			}
			return result, fmt.Errorf("redaction: 脱敏文本失败: %w", redactErr)
		}
		for _, hit := range textResult.Hits {
			result.Matches = append(result.Matches, hit)
			result.HitCount++
			result.KindCounts[normalizeKind(hit.Kind)]++
			if hit.Action == ActionMask {
				maskHits++
			}
		}
		if textResult.Text != target.text {
			target.set(textResult.Text)
			changed = true
		}
	}
	for _, finish := range collector.finishes {
		finish()
	}
	if !changed {
		return result, nil
	}

	// 仅当确实发生可逆替换时，才在非前缀位置注入简短保留指令以保护上游 Prompt Cache。
	if eng.Policy().InjectPreserveHint() && maskHits > 0 && (table == nil || table.Count() > 0) {
		if injectPreserveHintToRoot(format, root, PreserveHintText) {
			changed = true
		}
	}

	out, err := marshalCompactJSON(root)
	if err != nil {
		return result, fmt.Errorf("redaction: 重序列化请求 JSON 失败: %w", err)
	}
	result.Body = out
	result.Changed = changed
	return result, nil
}

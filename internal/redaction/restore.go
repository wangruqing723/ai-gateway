package redaction

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// ErrOrphanPlaceholder 是工具调用参数或结构化输出无法安全还原时的
// 类型化错误（与设计文档及 TASKS.md 中的命名保持一致）。
//
// 错误只携带占位符 token 本身、工具名称/ID 等安全上下文，绝不包含任何敏感明文。
type OrphanPlaceholderError struct {
	// Tokens 是未能还原的占位符/掩码 token 原文（仅 __AIGW_*__ 形态的安全文本）。
	Tokens []string
	// Masks 是其中属于不可逆掩码（__AIGW_REDACTED_<KIND>__）的 token。
	Masks []string
	// ToolName / ToolID 是所在工具调用的元信息，便于排障而不泄露参数内容。
	ToolName     string
	ToolID       string
	ClientFormat string
	// Reason 说明是孤儿占位符还是无法安全完成校验（例如缓冲超限）。
	Reason string
}

// ErrOrphanPlaceholder 是 OrphanPlaceholderError 的兼容别名。
type ErrOrphanPlaceholder = OrphanPlaceholderError

// Code 区分发现孤儿占位符与无法完成结构化校验，不把后者记为孤儿命中。
func (e *OrphanPlaceholderError) Code() string {
	if e != nil && (e.Reason == structuredTooLarge || e.Reason == structuredUncertain) {
		return "redaction_failed"
	}
	return "redaction_orphan_placeholder"
}

// Error 同时用于客户端错误和日志。只展示数量和安全的工具元信息，避免客户端把
// 出错的占位符原文带回下一轮上下文，导致模型反复生成同一条无效工具调用。
func (e *OrphanPlaceholderError) Error() string {
	if e == nil {
		return "redaction: 工具调用参数包含孤儿占位符或不可逆掩码"
	}
	switch e.Reason {
	case structuredOrphan, structuredTooLarge, structuredUncertain:
		return structuredErrorMessage(e.Reason, len(e.Tokens))
	}
	var b strings.Builder
	b.WriteString("redaction: 工具调用参数包含不可还原的占位符/掩码")
	if e.ToolName != "" && indexFoldASCII(e.ToolName, PlaceholderPrefix, 0) < 0 {
		b.WriteString("（tool=")
		b.WriteString(e.ToolName)
		if e.ToolID != "" && indexFoldASCII(e.ToolID, PlaceholderPrefix, 0) < 0 {
			b.WriteString(", id=")
			b.WriteString(e.ToolID)
		}
		b.WriteString("）")
	}
	if e.Reason == "tool_arguments_too_large" {
		b.WriteString("：参数超过单次工具调用缓冲上限")
	}
	if len(e.Tokens) > 0 {
		fmt.Fprintf(&b, "，共 %d 个", len(e.Tokens))
	}
	return b.String()
}

// RestoreStats 汇总一次响应还原过程中的累计计数。
type RestoreStats struct {
	RestoredCount int  `json:"restoredCount"`
	OrphanCount   int  `json:"orphanCount"`
	OrphanBlocked bool `json:"orphanBlocked"`
}

// parsedPlaceholderToken 是单个占位符 token 的分类结果。
type parsedPlaceholderToken struct {
	kind             string
	hash8            string
	isMask           bool
	parsed           bool // 是否通过严格或宽容解析（可进入还原表查找）
	placeholderShape bool // 是否形似占位符/不可逆掩码（用于孤儿识别）
}

// asciiLowerByte 返回 ASCII 字符的小写形式；非字母原样返回。
func asciiLowerByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

// asciiEqualFold 比较单个 ASCII 字节（忽略大小写）。
func asciiEqualFold(a, b byte) bool {
	return asciiLowerByte(a) == asciiLowerByte(b)
}

// indexFoldASCII 在 s 的 from 之后查找 needle（忽略 ASCII 大小写）。
// needle 必须为 ASCII 小写，调用方保证。
func indexFoldASCII(s, needle string, from int) int {
	if needle == "" {
		if from < 0 {
			return 0
		}
		if from > len(s) {
			return -1
		}
		return from
	}
	if from < 0 {
		from = 0
	}
	n := len(needle)
	if n > len(s)-from {
		return -1
	}
	firstLower := asciiLowerByte(needle[0])
	for i := from; i+n <= len(s); i++ {
		if asciiLowerByte(s[i]) != firstLower {
			continue
		}
		ok := true
		for j := 1; j < n; j++ {
			if !asciiEqualFold(s[i+j], needle[j]) {
				ok = false
				break
			}
		}
		if ok {
			return i
		}
	}
	return -1
}

// matchPlaceholderTokenAt 从 idx（大小写不敏感匹配 PlaceholderPrefix 的起点）尝试
// 匹配一个完整闭合的 __AIGW_...__ token。
// 仅接受内部字符为 [A-Za-z0-9_ ] 且长度不超过 PlaceholderMaxLen 的 token。
func matchPlaceholderTokenAt(s string, idx int) (end int, token string, ok bool) {
	if idx < 0 || idx+len(PlaceholderPrefix) >= len(s) {
		return 0, "", false
	}
	innerStart := idx + len(PlaceholderPrefix)
	limit := innerStart + PlaceholderMaxLen
	if limit > len(s) {
		limit = len(s)
	}
	for j := innerStart; j+1 < limit; j++ {
		c := s[j]
		if !(isASCIIAlnum(c) || c == '_' || c == ' ') {
			return 0, "", false
		}
		if c == '_' && s[j+1] == '_' {
			if j == innerStart {
				return 0, "", false
			}
			return j + 2, s[idx : j+2], true
		}
	}
	return 0, "", false
}

// classifyPlaceholderToken 判断 token 是严格/宽容可还原占位符、不可逆掩码，
// 或仅是形似占位符但无法解析的孤儿文本。
func classifyPlaceholderToken(token string) parsedPlaceholderToken {
	if kind, ok := ParseRedactedMaskLenient(token); ok {
		return parsedPlaceholderToken{kind: kind, isMask: true, placeholderShape: true}
	}
	if kind, hash8, ok := ParsePlaceholderLenient(token); ok {
		return parsedPlaceholderToken{kind: kind, hash8: hash8, parsed: true, placeholderShape: true}
	}
	if len(token) < len(PlaceholderPrefix)+len(PlaceholderSuffix)+2 {
		return parsedPlaceholderToken{}
	}
	inner := token[len(PlaceholderPrefix) : len(token)-len(PlaceholderSuffix)]
	trimmed := strings.TrimSpace(inner)
	// 不可逆掩码形态（大小写/边界空格走样等）。
	if len(trimmed) > len("REDACTED_") && strings.EqualFold(trimmed[:len("REDACTED_")], "REDACTED_") {
		kind := strings.ToUpper(strings.TrimSpace(trimmed[len("REDACTED_"):]))
		if isValidKind(kind) {
			return parsedPlaceholderToken{kind: kind, isMask: true, placeholderShape: true}
		}
	}
	// 可逆占位符形态：<KIND>_<非空字母数字>（哈希可能被模型截断或写成非 hex）。
	idx := strings.LastIndexByte(trimmed, '_')
	if idx <= 0 || idx >= len(trimmed)-1 {
		return parsedPlaceholderToken{}
	}
	kindPart := strings.ToUpper(strings.TrimSpace(trimmed[:idx]))
	hashPart := strings.TrimSpace(trimmed[idx+1:])
	if !isValidKind(kindPart) || len(hashPart) == 0 || len(hashPart) > 16 {
		return parsedPlaceholderToken{}
	}
	for i := 0; i < len(hashPart); i++ {
		if !isASCIIAlnum(hashPart[i]) {
			return parsedPlaceholderToken{}
		}
	}
	return parsedPlaceholderToken{kind: kindPart, hash8: strings.ToLower(hashPart), placeholderShape: true}
}

// RestoreText 在普通文本中还原占位符。
//
// 行为：
//   - 精确匹配 __AIGW_<KIND>_<HASH8>__ 与宽容形态（大小写走样、边界多余空格）；
//   - 先查请求级 table，再回退查 vault，仅哈希精确命中才还原；
//   - 未命中的占位符形态与不可逆掩码记入 orphans；调用方可选择替换或原样保留；
//   - 文本中没有任何潜在前缀时零拷贝直接返回原字符串。
func RestoreText(text string, table *RequestTable, vault *Vault) (restored string, restoredCount int, orphans []string) {
	return restoreText(text, table, vault, false)
}

const orphanTextReplacement = "[无法还原的脱敏内容]"

// restoreResponseText 还原普通响应文本，并把不可还原的占位符替换为安全提示。
// 工具参数继续使用 RestoreText，由结构化路径对孤儿占位符执行阻断策略。
func restoreResponseText(text string, table *RequestTable, vault *Vault) (restored string, restoredCount int, orphans []string) {
	return restoreText(text, table, vault, true)
}

func restoreText(text string, table *RequestTable, vault *Vault, replaceOrphans bool) (restored string, restoredCount int, orphans []string) {
	if len(text) < len(PlaceholderPrefix) || indexFoldASCII(text, PlaceholderPrefix, 0) < 0 {
		return text, 0, nil
	}
	var b strings.Builder
	last := 0
	search := 0
	for {
		idx := indexFoldASCII(text, PlaceholderPrefix, search)
		if idx < 0 {
			break
		}
		end, token, ok := matchPlaceholderTokenAt(text, idx)
		if !ok {
			search = idx + len(PlaceholderPrefix)
			continue
		}
		cls := classifyPlaceholderToken(token)
		if cls.parsed && !cls.isMask {
			if raw, found := LookupRestore(token, table, vault); found {
				if b.Len() == 0 {
					b.Grow(len(text) + 16)
				}
				b.WriteString(text[last:idx])
				b.WriteString(raw)
				last = end
				restoredCount++
				search = end
				continue
			}
		}
		if cls.placeholderShape {
			orphans = append(orphans, token)
			if replaceOrphans {
				if b.Len() == 0 {
					b.Grow(len(text) + len(orphanTextReplacement))
				}
				b.WriteString(text[last:idx])
				b.WriteString(orphanTextReplacement)
				last = end
			}
		}
		search = end
	}
	if restoredCount == 0 && (!replaceOrphans || len(orphans) == 0) {
		return text, 0, orphans
	}
	b.WriteString(text[last:])
	return b.String(), restoredCount, orphans
}

// findResidualOrphans 扫描文本中仍然残留的占位符形态 token 或不可逆掩码。
// 用于工具参数还原之后的残余校验。
func findResidualOrphans(text string) []string {
	if len(text) < len(PlaceholderPrefix) || indexFoldASCII(text, PlaceholderPrefix, 0) < 0 {
		return nil
	}
	var out []string
	search := 0
	for {
		idx := indexFoldASCII(text, PlaceholderPrefix, search)
		if idx < 0 {
			break
		}
		end, token, ok := matchPlaceholderTokenAt(text, idx)
		if !ok {
			search = idx + len(PlaceholderPrefix)
			continue
		}
		if classifyPlaceholderToken(token).placeholderShape {
			out = append(out, token)
		}
		search = end
	}
	return out
}

// decodeJSONValue 使用 json.Number 解码单个 JSON 值，保留原始数字字面量。
func decodeJSONValue(raw string) (any, bool) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, false
	}
	return v, true
}

// marshalJSONNoHTML 以紧凑格式序列化 JSON，并关闭 HTML 字符转义。
func marshalJSONNoHTML(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// restoreJSONValue 递归还原 JSON 结构中的字符串叶子值（不触碰对象键名与数字/布尔）。
func restoreJSONValue(v any, table *RequestTable, vault *Vault) (any, int) {
	switch val := v.(type) {
	case string:
		out, n, _ := RestoreText(val, table, vault)
		if n > 0 {
			return out, n
		}
		return val, 0
	case map[string]any:
		total := 0
		for k, child := range val {
			nv, n := restoreJSONValue(child, table, vault)
			if n > 0 {
				val[k] = nv
				total += n
			}
		}
		return val, total
	case []any:
		total := 0
		for i, child := range val {
			nv, n := restoreJSONValue(child, table, vault)
			if n > 0 {
				val[i] = nv
				total += n
			}
		}
		return val, total
	default:
		return v, 0
	}
}

// restoreToolArgumentsString 还原工具参数字符串中的占位符并做残余扫描。
//
// 工具参数本身是一个 JSON 文本（字符串形式）。优先把参数解析成结构化 JSON，
// 只还原字符串叶子值中的占位符，再通过 JSON 编解码重新序列化——这样原值里的
// 引号、反斜杠、换行等字符会被正确转义，保证输出 JSON 绝对合法。
// 若参数不是合法 JSON（例如上游截断），退回对原始文本做文本还原。
//
// 返回的 orphans 是还原后仍然残留的孤儿占位符/不可逆掩码 token 列表。
func restoreToolArgumentsString(raw string, table *RequestTable, vault *Vault) (string, int, []string) {
	if raw == "" {
		return "", 0, nil
	}
	if v, ok := decodeJSONValue(raw); ok {
		restoredVal, count := restoreJSONValue(v, table, vault)
		if count == 0 {
			return raw, 0, findResidualOrphans(raw)
		}
		out, err := marshalJSONNoHTML(restoredVal)
		if err != nil {
			fallback, n, _ := RestoreText(raw, table, vault)
			return fallback, n, findResidualOrphans(fallback)
		}
		s := string(out)
		return s, count, findResidualOrphans(s)
	}
	out, count, _ := RestoreText(raw, table, vault)
	return out, count, findResidualOrphans(out)
}

// normalizeRestoreClientFormat 归一化客户端响应格式名称。
func normalizeRestoreClientFormat(clientFormat string) string {
	switch strings.ToLower(strings.TrimSpace(clientFormat)) {
	case "anthropic":
		return "anthropic"
	case "openai-chat", "openai", "chat":
		return "openai-chat"
	case "openai-responses", "responses":
		return "openai-responses"
	}
	return strings.ToLower(strings.TrimSpace(clientFormat))
}

// orphanActionBlocks 判断工具参数残余是否应该阻断：默认（空/未知）为 block，
// 仅显式 "warn" 时放行告警。
func orphanActionBlocks(action string) bool {
	return !strings.EqualFold(strings.TrimSpace(action), "warn")
}

// ResponseRestorePolicy 区分工具参数和显式结构化文本的响应还原策略。
type ResponseRestorePolicy struct {
	OrphanToolAction string
	StructuredOutput bool
}

// restoreContext 是一次响应还原过程中的可变上下文。
type restoreContext struct {
	table                   *RequestTable
	vault                   *Vault
	block                   bool
	structured              bool
	structuredRestoredBytes int
	stats                   RestoreStats
}

func (c *restoreContext) restoreTextKey(obj map[string]any, key string, output bool) (bool, error) {
	text, ok := obj[key].(string)
	if !ok || text == "" {
		return false, nil
	}
	var out string
	if c.structured && output {
		var err error
		out, err = c.restoreStructuredText(text)
		if err != nil {
			return false, err
		}
	} else {
		var n int
		var orphans []string
		out, n, orphans = restoreResponseText(text, c.table, c.vault)
		c.stats.RestoredCount += n
		c.stats.OrphanCount += len(orphans)
	}
	if out != text {
		obj[key] = out
		return true, nil
	}
	return false, nil
}

func (c *restoreContext) restoreToolArgString(raw, toolName, toolID string) (string, bool, error) {
	out, n, orphans := restoreToolArgumentsString(raw, c.table, c.vault)
	c.stats.RestoredCount += n
	if len(orphans) > 0 {
		c.stats.OrphanCount += len(orphans)
		if c.block {
			c.stats.OrphanBlocked = true
			return "", false, newOrphanPlaceholderError(orphans, toolName, toolID, "", "orphan_placeholder")
		}
	}
	return out, out != raw, nil
}

func (c *restoreContext) restoreToolArgValue(v any, toolName, toolID string) (any, bool, error) {
	raw, err := marshalJSONNoHTML(v)
	if err != nil {
		return v, false, fmt.Errorf("redaction: 序列化工具参数失败: %w", err)
	}
	out, changed, err := c.restoreToolArgString(string(raw), toolName, toolID)
	if err != nil {
		return v, false, err
	}
	if !changed {
		return v, false, nil
	}
	nv, ok := decodeJSONValue(out)
	if !ok {
		// 理论上不会发生（out 来自合法 JSON 的重新序列化）；退化保留原结构。
		return v, true, nil
	}
	return nv, true, nil
}

// newOrphanPlaceholderError 构造类型化错误，并分离不可逆掩码 token。
func newOrphanPlaceholderError(tokens []string, toolName, toolID, clientFormat, reason string) *OrphanPlaceholderError {
	err := &OrphanPlaceholderError{
		Tokens:       append([]string(nil), tokens...),
		ToolName:     toolName,
		ToolID:       toolID,
		ClientFormat: clientFormat,
		Reason:       reason,
	}
	for _, tk := range tokens {
		if _, ok := ParseRedactedMaskLenient(tk); ok {
			err.Masks = append(err.Masks, tk)
		}
	}
	return err
}

// jsonMapString 读取 map 中的字符串字段。
func jsonMapString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if s, ok := m[key].(string); ok {
		return s
	}
	return ""
}

// RestoreResponseJSON 对非流式响应体执行安全还原与残余检测。
//
// 支持三种客户端响应格式：
//   - anthropic：content[].text 与 content[].type=="tool_use" 的 input；
//   - openai-chat：choices[].message.content（字符串或分片）、refusal 与 tool_calls[].function.arguments；
//   - openai-responses：output[].type=="message" 的 content[].text 与 type=="function_call" 的 arguments。
//
// 普通文本的孤儿替换放行；工具参数按策略处理；显式结构化文本始终校验。
// 阻断时返回 *OrphanPlaceholderError。
// 未发生任何还原改动时原样返回 body。
func RestoreResponseJSON(clientFormat string, body []byte, table *RequestTable, vault *Vault, policy ResponseRestorePolicy) ([]byte, RestoreStats, error) {
	ctx := &restoreContext{
		table:      table,
		vault:      vault,
		block:      orphanActionBlocks(policy.OrphanToolAction),
		structured: policy.StructuredOutput,
	}
	format := normalizeRestoreClientFormat(clientFormat)
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, ctx.stats, fmt.Errorf("redaction: 响应体为空")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return nil, ctx.stats, fmt.Errorf("redaction: 解析响应 JSON 失败: %w", err)
	}
	obj, ok := root.(map[string]any)
	if !ok {
		return body, ctx.stats, nil
	}

	var (
		modified bool
		err      error
	)
	switch format {
	case "anthropic":
		modified, err = ctx.restoreAnthropicResponse(obj)
	case "openai-chat":
		modified, err = ctx.restoreOpenAIChatResponse(obj)
	case "openai-responses":
		modified, err = ctx.restoreOpenAIResponsesResponse(obj)
	default:
		return nil, ctx.stats, fmt.Errorf("redaction: 不支持的客户端响应格式 %q", clientFormat)
	}
	if err != nil {
		return nil, ctx.stats, err
	}
	if !modified {
		return body, ctx.stats, nil
	}
	out, err := marshalJSONNoHTML(obj)
	if err != nil {
		return nil, ctx.stats, fmt.Errorf("redaction: 序列化还原后的响应失败: %w", err)
	}
	return out, ctx.stats, nil
}

func (c *restoreContext) restoreAnthropicResponse(obj map[string]any) (bool, error) {
	content, _ := obj["content"].([]any)
	modified := false
	for _, blk := range content {
		block, ok := blk.(map[string]any)
		if !ok {
			continue
		}
		switch jsonMapString(block, "type") {
		case "text":
			changed, err := c.restoreTextKey(block, "text", true)
			if err != nil {
				return false, err
			}
			modified = modified || changed
		case "tool_use":
			name := jsonMapString(block, "name")
			id := jsonMapString(block, "id")
			if input, exists := block["input"]; exists {
				nv, changed, err := c.restoreToolArgValue(input, name, id)
				if err != nil {
					return false, err
				}
				if changed {
					block["input"] = nv
					modified = true
				}
			}
		}
	}
	return modified, nil
}

func (c *restoreContext) restoreOpenAIChatResponse(obj map[string]any) (bool, error) {
	choices, _ := obj["choices"].([]any)
	modified := false
	for _, ch := range choices {
		choice, ok := ch.(map[string]any)
		if !ok {
			continue
		}
		message, ok := choice["message"].(map[string]any)
		if !ok {
			continue
		}
		changed, err := c.restoreMessageText(message)
		if err != nil {
			return false, err
		}
		modified = modified || changed
		if c.structured && changed && choice["logprobs"] != nil {
			// 还原后 token 及其概率不再对应输出，也不应在副本里留下被替换的占位符。
			choice["logprobs"] = nil
		}
		if toolCalls, ok := message["tool_calls"].([]any); ok {
			for _, tc := range toolCalls {
				tm, ok := tc.(map[string]any)
				if !ok {
					continue
				}
				fn, ok := tm["function"].(map[string]any)
				if !ok {
					continue
				}
				if raw, ok := fn["arguments"].(string); ok {
					out, changed, err := c.restoreToolArgString(raw, jsonMapString(fn, "name"), jsonMapString(tm, "id"))
					if err != nil {
						return false, err
					}
					if changed {
						fn["arguments"] = out
						modified = true
					}
				}
			}
		}
		// 兼容旧式 function_call 字段。
		if fc, ok := message["function_call"].(map[string]any); ok {
			if raw, ok := fc["arguments"].(string); ok {
				out, changed, err := c.restoreToolArgString(raw, jsonMapString(fc, "name"), jsonMapString(message, "id"))
				if err != nil {
					return false, err
				}
				if changed {
					fc["arguments"] = out
					modified = true
				}
			}
		}
	}
	return modified, nil
}

func (c *restoreContext) restoreOpenAIResponsesResponse(obj map[string]any) (bool, error) {
	output, _ := obj["output"].([]any)
	modified := false
	for _, it := range output {
		item, ok := it.(map[string]any)
		if !ok {
			continue
		}
		switch jsonMapString(item, "type") {
		case "message":
			changed, err := c.restoreMessageText(item)
			if err != nil {
				return false, err
			}
			modified = modified || changed
		case "function_call":
			raw, ok := item["arguments"].(string)
			if !ok {
				continue
			}
			id := jsonMapString(item, "call_id")
			if id == "" {
				id = jsonMapString(item, "id")
			}
			out, changed, err := c.restoreToolArgString(raw, jsonMapString(item, "name"), id)
			if err != nil {
				return false, err
			}
			if changed {
				item["arguments"] = out
				modified = true
			}
		}
	}
	return modified, nil
}

// restoreMessageText 还原 Chat/Responses 消息中的输出文本与普通拒答文本。
func (c *restoreContext) restoreMessageText(item map[string]any) (bool, error) {
	modified, _ := c.restoreTextKey(item, "refusal", false)
	switch content := item["content"].(type) {
	case string:
		changed, err := c.restoreTextKey(item, "content", true)
		return modified || changed, err
	case []any:
		for _, part := range content {
			pm, ok := part.(map[string]any)
			if !ok {
				continue
			}
			changed, err := c.restoreTextKey(pm, "text", jsonMapString(pm, "type") != "refusal")
			if err != nil {
				return false, err
			}
			refusalChanged, _ := c.restoreTextKey(pm, "refusal", false)
			modified = modified || changed || refusalChanged
		}
	}
	return modified, nil
}

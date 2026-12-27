package redaction

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// 流式还原器常量。
const (
	// maxToolCallBufferBytes 是单个工具调用参数的缓冲上限（4 MiB），
	// 超过后按 orphanToolAction 处理（block 阻断 / warn 放行），防止恶意大包 OOM。
	maxToolCallBufferBytes = 4 << 20
	// SSE 事件包含对 JSON 文本二次转义以及元信息；限制无边界事件的累计大小。
	maxStructuredSSEEventBytes = 8 << 20
	// 限制同时打开的选项/内容块，避免大量极短增量绕过字节上限。
	maxStructuredTextParts = 256
	// streamTextWindowMax 是普通文本前缀滑动窗口暂存尾部的最长字节数。
	streamTextWindowMax = 64
)

// jsonMapInt 读取 map 中的整数字段（兼容 json.Number / float64 / int）。
func jsonMapInt(m map[string]any, key string) (int, bool) {
	if m == nil {
		return 0, false
	}
	v, exists := m[key]
	if !exists || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i), true
		}
		if f, err := n.Float64(); err == nil {
			return int(f), true
		}
	case float64:
		return int(n), true
	case int:
		return n, true
	}
	return 0, false
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// ── 普通文本前缀滑动窗口 ─────────────────────────

// textStreamReplacer 在普通文本流上维护一个尾部前缀窗口：
//   - 文本中不出现 `_` / 潜在 `__AIGW_` 前缀时零缓冲直接返回；
//   - 仅当尾部可能是不完整占位符或前缀片段时暂存（上限 streamTextWindowMax=64 字节），
//     待下一个 chunk 拼齐后还原再吐出；
//   - 还原结果直接作为文本返回，由调用方用 JSON 编解码写回事件字段，保证转义安全。
type textStreamReplacer struct {
	table      *RequestTable
	vault      *Vault
	remain     string
	structured strings.Builder
}

type textPushResult struct {
	out      string
	changed  bool
	restored int
	orphans  []string
}

// isPartialPlaceholderToken 判断以 `__AIGW_` 开头的 tail 是否仍可能随更多字节
// 演化成一个完整 token。已出现非法字符、已有闭合 `__` 或长度超过窗口上限时返回 false。
func isPartialPlaceholderToken(tail string) bool {
	if len(tail) < len(PlaceholderPrefix) {
		return len(tail) < streamTextWindowMax
	}
	if len(tail) > streamTextWindowMax {
		return false
	}
	innerStart := len(PlaceholderPrefix)
	for j := innerStart; j < len(tail); j++ {
		c := tail[j]
		if !(isASCIIAlnum(c) || c == '_' || c == ' ') {
			return false
		}
		if c == '_' && j+1 < len(tail) && tail[j+1] == '_' {
			// 已出现闭合但 matchPlaceholderTokenAt 未通过，说明形态非法。
			return false
		}
	}
	return true
}

// partialPrefixSuffix 在 s[from:] 的尾部查找最长的、可作为 PlaceholderPrefix 前缀的
// 后缀，返回其在 s 中的起点。
func partialPrefixSuffix(s string, from int) (int, bool) {
	if from < 0 {
		from = 0
	}
	if from > len(s) {
		return 0, false
	}
	maxK := len(PlaceholderPrefix) - 1
	if rem := len(s) - from; rem < maxK {
		maxK = rem
	}
	for k := maxK; k >= 1; k-- {
		start := len(s) - k
		ok := true
		for j := 0; j < k; j++ {
			if !asciiEqualFold(s[start+j], PlaceholderPrefix[j]) {
				ok = false
				break
			}
		}
		if ok {
			return start, true
		}
	}
	return 0, false
}

// Push 喂入一段新的文本 delta，返回本次可安全输出的文本。
func (r *textStreamReplacer) Push(s string) textPushResult {
	if r == nil {
		return textPushResult{out: s}
	}
	if r.remain == "" {
		if strings.IndexByte(s, '_') < 0 {
			return textPushResult{out: s}
		}
		if !strings.Contains(s, "__") && !strings.HasSuffix(s, "_") {
			return textPushResult{out: s}
		}
	}
	buf := r.remain + s
	r.remain = ""

	var b strings.Builder
	b.Grow(len(buf))
	restored := 0
	var orphans []string
	last := 0
	tailFrom := 0
	holdStart := -1
	i := 0
	for {
		idx := indexFoldASCII(buf, PlaceholderPrefix, i)
		if idx < 0 {
			break
		}
		end, token, ok := matchPlaceholderTokenAt(buf, idx)
		if !ok {
			if isPartialPlaceholderToken(buf[idx:]) {
				holdStart = idx
				break
			}
			i = idx + len(PlaceholderPrefix)
			continue
		}
		tailFrom = end
		cls := classifyPlaceholderToken(token)
		if cls.parsed && !cls.isMask {
			if raw, found := LookupRestore(token, r.table, r.vault); found {
				b.WriteString(buf[last:idx])
				b.WriteString(raw)
				last = end
				i = end
				restored++
				continue
			}
		}
		if cls.placeholderShape {
			orphans = append(orphans, token)
			b.WriteString(buf[last:idx])
			b.WriteString(orphanTextReplacement)
			last = end
		}
		i = end
	}
	if holdStart >= 0 {
		b.WriteString(buf[last:holdStart])
		r.remain = buf[holdStart:]
	} else if pos, found := partialPrefixSuffix(buf, maxInt(last, tailFrom)); found {
		b.WriteString(buf[last:pos])
		r.remain = buf[pos:]
	} else {
		b.WriteString(buf[last:])
	}
	out := b.String()
	return textPushResult{out: out, changed: out != s, restored: restored, orphans: orphans}
}

// Flush 在流结束时吐出仍暂存在窗口中的文本（此时已不可能再拼成完整占位符）。
func (r *textStreamReplacer) Flush() (string, bool) {
	if r == nil || r.remain == "" {
		return "", false
	}
	out := r.remain
	r.remain = ""
	return out, true
}

// ── SSE 解析与渲染 ───────────────────────────────

type parsedSSEEvent struct {
	raw        []byte
	hasEvent   bool
	eventName  string
	dataLines  []string
	otherLines []string
}

func parseSSEEvent(raw []byte) *parsedSSEEvent {
	e := &parsedSSEEvent{raw: raw}
	s := string(raw)
	for len(s) > 0 {
		var line string
		if idx := strings.IndexByte(s, '\n'); idx >= 0 {
			line = s[:idx]
			s = s[idx+1:]
		} else {
			line = s
			s = ""
		}
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "event:"):
			val := strings.TrimSpace(line[len("event:"):])
			if !e.hasEvent {
				e.hasEvent = true
				e.eventName = val
			}
		case strings.HasPrefix(line, "data:"):
			val := line[len("data:"):]
			if strings.HasPrefix(val, " ") {
				val = val[1:]
			}
			e.dataLines = append(e.dataLines, val)
		default:
			e.otherLines = append(e.otherLines, line)
		}
	}
	return e
}

func renderSSEEventLines(hasEvent bool, eventName string, otherLines []string, data any) []byte {
	body, err := marshalJSONNoHTML(data)
	if err != nil {
		return nil
	}
	var buf bytes.Buffer
	if hasEvent && eventName != "" {
		buf.WriteString("event: ")
		buf.WriteString(eventName)
		buf.WriteByte('\n')
	}
	for _, l := range otherLines {
		buf.WriteString(l)
		buf.WriteByte('\n')
	}
	buf.WriteString("data: ")
	buf.Write(body)
	buf.WriteString("\n\n")
	return buf.Bytes()
}

func renderSSEEvent(eventName string, data any) []byte {
	return renderSSEEventLines(eventName != "", eventName, nil, data)
}

func (e *parsedSSEEvent) render(data any) []byte {
	return renderSSEEventLines(e.hasEvent, e.eventName, e.otherLines, data)
}

// findSSEEventBoundary 查找下一个 SSE 事件边界（空行），返回起始下标与分隔符长度。
func findSSEEventBoundary(p []byte) (int, int) {
	i1 := bytes.Index(p, []byte("\n\n"))
	i2 := bytes.Index(p, []byte("\r\n\r\n"))
	switch {
	case i1 < 0 && i2 < 0:
		return -1, 0
	case i1 < 0:
		return i2, 4
	case i2 < 0:
		return i1, 2
	case i1 < i2:
		return i1, 2
	default:
		return i2, 4
	}
}

// ── 协议缓冲数据结构 ─────────────────────────────

type textStreamMeta struct {
	anthropicIndex int
	chatChoice     int
	respItemID     string
	respOutputIdx  int
	respContentIdx int
}

type anthropicToolBuffer struct {
	index           int
	id              string
	name            string
	startData       map[string]any
	startHasEvent   bool
	startEventName  string
	initialInput    any
	hasInitialInput bool
	args            strings.Builder
	hasDeltas       bool
	released        bool
}

type chatToolCall struct {
	index int
	id    string
	typ   string
	name  string
	args  strings.Builder
}

type chatChoiceState struct {
	calls    map[int]*chatToolCall
	order    []int
	role     string
	released bool
}

type responsesToolBuffer struct {
	outputIndex    int
	hasOutputIndex bool
	itemID         string
	callID         string
	name           string
	args           strings.Builder
	hasDeltas      bool
	addedData      map[string]any
	addedHasEvent  bool
	addedEventName string
	released       bool
}

type responsesTextMeta struct {
	itemID          string
	outputIndex     int
	hasOutputIndex  bool
	contentIndex    int
	hasContentIndex bool
	hasLogProbs     bool
}

// StreamRestorer 是响应 SSE 字节流的还原器。
//
// 使用方式：
//
//   - 每读到上游/转换器产出的一段 SSE 字节，调用 Feed(chunk) 并把返回的 out 写出并 Flush；
//   - 流结束时调用 Flush() 处理残留前缀窗口与未闭合事件；
//   - 若 Feed/Flush 返回 *OrphanPlaceholderError，未通过校验的工具参数或结构化文本
//     会被丢弃，调用方应写出协议合规的 SSE error 事件并中止流；
//   - 原子文本 delta 在无潜在前缀时零缓冲原样透传，跨 chunk 切碎的占位符会被无缝还原。
type StreamRestorer struct {
	clientFormat            string
	table                   *RequestTable
	vault                   *Vault
	block                   bool
	structured              bool
	structuredBytes         int
	structuredRestoredBytes int

	pending []byte
	stats   RestoreStats

	textReplacers map[string]*textStreamReplacer
	textMeta      map[string]textStreamMeta
	textOrder     []string

	// Anthropic 状态。
	anthTools map[int]*anthropicToolBuffer

	// OpenAI Chat 状态。
	chatEnvelope map[string]any
	chatStates   map[int]*chatChoiceState
	chatOrder    []int

	// OpenAI Responses 状态。
	respTools    map[string]*responsesToolBuffer
	respOrder    []string
	respRestored map[string]string
	respTextMeta map[string]responsesTextMeta
}

// NewStreamRestorer 创建流式响应还原器。
// clientFormat 取 anthropic / openai-chat / openai-responses；
// 工具参数按策略处理，显式结构化文本始终先缓冲校验。
func NewStreamRestorer(clientFormat string, table *RequestTable, vault *Vault, policy ResponseRestorePolicy) *StreamRestorer {
	return &StreamRestorer{
		clientFormat:  normalizeRestoreClientFormat(clientFormat),
		table:         table,
		vault:         vault,
		block:         orphanActionBlocks(policy.OrphanToolAction),
		structured:    policy.StructuredOutput,
		textReplacers: make(map[string]*textStreamReplacer),
		textMeta:      make(map[string]textStreamMeta),
		respTextMeta:  make(map[string]responsesTextMeta),
		anthTools:     make(map[int]*anthropicToolBuffer),
		chatStates:    make(map[int]*chatChoiceState),
		respTools:     make(map[string]*responsesToolBuffer),
		respRestored:  make(map[string]string),
	}
}

// Stats 返回当前累计的还原统计快照。
func (s *StreamRestorer) Stats() RestoreStats {
	if s == nil {
		return RestoreStats{}
	}
	return s.stats
}

// Feed 喂入一段 SSE 字节流，返回可直接写出并 Flush 给客户端的安全 SSE 字节。
func (s *StreamRestorer) Feed(chunk []byte) ([]byte, error) {
	if s == nil || len(chunk) == 0 {
		return nil, nil
	}
	s.pending = append(s.pending, chunk...)
	return s.drain(false)
}

// Flush 在流结束时冲刷残留前缀窗口与缓冲中的未闭合事件。
func (s *StreamRestorer) Flush() ([]byte, error) {
	if s == nil {
		return nil, nil
	}
	out, err := s.drain(true)
	if err != nil {
		return out, err
	}
	var more []byte
	switch s.clientFormat {
	case "anthropic":
		more, err = s.finalizeAnthropic()
	case "openai-chat":
		more, err = s.finalizeChat()
	case "openai-responses":
		more, err = s.finalizeResponses()
	default:
		more, err = s.flushAllText()
	}
	if len(more) > 0 {
		out = append(out, more...)
	}
	return out, err
}

func (s *StreamRestorer) drain(final bool) ([]byte, error) {
	var out []byte
	for {
		idx, delimLen := findSSEEventBoundary(s.pending)
		if idx < 0 {
			if s.structured && len(s.pending) > maxStructuredSSEEventBytes {
				return out, structuredRestoreError(&s.stats, nil, structuredTooLarge)
			}
			if !final || len(s.pending) == 0 {
				break
			}
			raw := s.pending
			s.pending = nil
			if !bytes.HasSuffix(raw, []byte("\n\n")) {
				raw = append(raw, '\n', '\n')
			}
			b, err := s.processEvent(raw)
			out = append(out, b...)
			if err != nil {
				return out, err
			}
			continue
		}
		raw := s.pending[:idx+delimLen]
		s.pending = s.pending[idx+delimLen:]
		b, err := s.processEvent(raw)
		out = append(out, b...)
		if err != nil {
			return out, err
		}
	}
	if len(s.pending) == 0 {
		s.pending = nil
	}
	return out, nil
}

func (s *StreamRestorer) processEvent(raw []byte) ([]byte, error) {
	if s.structured && len(raw) > maxStructuredSSEEventBytes {
		return nil, structuredRestoreError(&s.stats, nil, structuredTooLarge)
	}
	e := parseSSEEvent(raw)
	if len(e.dataLines) == 0 {
		return raw, nil
	}
	dataStr := strings.Join(e.dataLines, "\n")
	if strings.TrimSpace(dataStr) == "[DONE]" {
		if s.clientFormat == "openai-chat" {
			out, err := s.handleChatDone(e)
			if err != nil {
				return out, err
			}
			if out == nil {
				return raw, nil
			}
			return out, nil
		}
		return raw, nil
	}
	dec := json.NewDecoder(strings.NewReader(dataStr))
	dec.UseNumber()
	var data map[string]any
	if err := dec.Decode(&data); err != nil || data == nil {
		if s.structured {
			return nil, structuredRestoreError(&s.stats, nil, structuredUncertain)
		}
		return raw, nil
	}
	var (
		out     []byte
		handled bool
		err     error
	)
	switch s.clientFormat {
	case "anthropic":
		out, handled, err = s.handleAnthropicEvent(e, data)
	case "openai-chat":
		out, handled, err = s.handleChatEvent(e, data)
	case "openai-responses":
		out, handled, err = s.handleResponsesEvent(e, data)
	default:
		return raw, nil
	}
	if err != nil {
		// 阻断或异常终止时丢弃尚未闭合的缓冲，避免后续 Flush 再次输出半截工具调用。
		s.dropOpenState()
		return out, err
	}
	if !handled {
		return raw, nil
	}
	return out, nil
}

// ── 通用文本工具 ─────────────────────────────────

func anthropicTextKey(idx int) string { return fmt.Sprintf("a:%d", idx) }
func chatTextKey(ci int) string       { return fmt.Sprintf("c:%d", ci) }

func responsesTextKey(itemID string, outIdx int, contentIdx int) string {
	if itemID != "" {
		return fmt.Sprintf("r:item:%s:%d", itemID, contentIdx)
	}
	return fmt.Sprintf("r:idx:%d:%d", outIdx, contentIdx)
}

func (s *StreamRestorer) setTextMeta(key string, meta textStreamMeta) {
	if s.textMeta == nil {
		s.textMeta = make(map[string]textStreamMeta)
	}
	s.textMeta[key] = meta
}

func (s *StreamRestorer) getTextReplacer(key string) *textStreamReplacer {
	if s.textReplacers == nil {
		s.textReplacers = make(map[string]*textStreamReplacer)
	}
	if s.textMeta == nil {
		s.textMeta = make(map[string]textStreamMeta)
	}
	r := s.textReplacers[key]
	if r == nil {
		r = &textStreamReplacer{table: s.table, vault: s.vault}
		s.textReplacers[key] = r
		if len(s.textOrder) > 2*len(s.textReplacers)+32 {
			order := s.textOrder[:0]
			for _, oldKey := range s.textOrder {
				if oldKey != key && s.textReplacers[oldKey] != nil {
					order = append(order, oldKey)
				}
			}
			clear(s.textOrder[len(order):])
			s.textOrder = order
		}
		s.textOrder = append(s.textOrder, key)
	}
	return r
}

func (s *StreamRestorer) pushText(key, text string) (string, error) {
	if s.structured {
		if len(text) > maxStructuredTextBytes-s.structuredBytes ||
			(s.textReplacers[key] == nil && len(s.textReplacers) >= maxStructuredTextParts) {
			return "", structuredRestoreError(&s.stats, nil, structuredTooLarge)
		}
		s.getTextReplacer(key).structured.WriteString(text)
		s.structuredBytes += len(text)
		return "", nil
	}
	res := s.getTextReplacer(key).Push(text)
	s.stats.RestoredCount += res.restored
	s.stats.OrphanCount += len(res.orphans)
	return res.out, nil
}

func (s *StreamRestorer) restoreSnapshot(restore func(*restoreContext) (bool, error)) (bool, error) {
	ctx := restoreContext{
		table: s.table, vault: s.vault, structured: s.structured, stats: s.stats,
		structuredRestoredBytes: s.structuredRestoredBytes,
	}
	changed, err := restore(&ctx)
	s.stats = ctx.stats
	s.structuredRestoredBytes = ctx.structuredRestoredBytes
	return changed, err
}

func (s *StreamRestorer) flushText(key string) (string, error) {
	r := s.textReplacers[key]
	if r == nil {
		return "", nil
	}
	delete(s.textReplacers, key)
	delete(s.textMeta, key)
	delete(s.respTextMeta, key)
	if !s.structured {
		rem, _ := r.Flush()
		return rem, nil
	}
	text := r.structured.String()
	s.structuredBytes -= len(text)
	var out string
	_, err := s.restoreSnapshot(func(ctx *restoreContext) (bool, error) {
		var restoreErr error
		out, restoreErr = ctx.restoreStructuredText(text)
		return out != text, restoreErr
	})
	return out, err
}

func (s *StreamRestorer) restoreToolArgs(raw, toolName, toolID string) (string, error) {
	out, n, orphans := restoreToolArgumentsString(raw, s.table, s.vault)
	s.stats.RestoredCount += n
	if len(orphans) > 0 {
		s.stats.OrphanCount += len(orphans)
		if s.block {
			s.stats.OrphanBlocked = true
			return "", newOrphanPlaceholderError(orphans, toolName, toolID, s.clientFormat, "orphan_placeholder")
		}
	}
	return out, nil
}

func (s *StreamRestorer) handleBufferOverflow(toolName, toolID string) error {
	if s.block {
		s.stats.OrphanCount++
		s.stats.OrphanBlocked = true
		return newOrphanPlaceholderError(nil, toolName, toolID, s.clientFormat, "tool_arguments_too_large")
	}
	s.stats.OrphanCount++
	return nil
}

func (s *StreamRestorer) flushAllText() ([]byte, error) {
	if len(s.textReplacers) == 0 {
		return nil, nil
	}
	var out []byte
	for _, key := range s.textOrder {
		meta := s.textMeta[key]
		respMeta, hasRespMeta := s.respTextMeta[key]
		rem, err := s.flushText(key)
		if err != nil {
			return nil, err
		}
		if rem == "" {
			continue
		}
		switch s.clientFormat {
		case "anthropic":
			out = append(out, renderAnthropicTextDelta(meta.anthropicIndex, rem)...)
		case "openai-chat":
			out = append(out, s.renderChatContentChunk(meta.chatChoice, rem)...)
		case "openai-responses":
			if hasRespMeta {
				out = append(out, renderResponsesTextDelta(respMeta, rem)...)
			} else {
				out = append(out, renderResponsesTextDelta(contentsMetaFromText(meta), rem)...)
			}
		}
	}
	s.textOrder = s.textOrder[:0]
	return out, nil
}

func contentsMetaFromText(meta textStreamMeta) responsesTextMeta {
	return responsesTextMeta{
		itemID:          meta.respItemID,
		outputIndex:     meta.respOutputIdx,
		hasOutputIndex:  true,
		contentIndex:    meta.respContentIdx,
		hasContentIndex: true,
	}
}

func renderAnthropicTextDelta(index int, text string) []byte {
	return renderSSEEvent("content_block_delta", map[string]any{
		"type":  "content_block_delta",
		"index": index,
		"delta": map[string]any{"type": "text_delta", "text": text},
	})
}

func renderResponsesTextDelta(meta responsesTextMeta, text string) []byte {
	data := map[string]any{
		"type":  "response.output_text.delta",
		"delta": text,
	}
	if meta.itemID != "" {
		data["item_id"] = meta.itemID
	}
	if meta.hasOutputIndex {
		data["output_index"] = meta.outputIndex
	}
	if meta.hasContentIndex {
		data["content_index"] = meta.contentIndex
	}
	if meta.hasLogProbs {
		data["logprobs"] = []any{}
	}
	return renderSSEEvent("response.output_text.delta", data)
}

func (s *StreamRestorer) captureChatEnvelope(data map[string]any) {
	if s.chatEnvelope == nil {
		s.chatEnvelope = make(map[string]any)
	}
	for _, key := range []string{"id", "object", "created", "model", "system_fingerprint"} {
		if v, ok := data[key]; ok {
			s.chatEnvelope[key] = v
		}
	}
}

func (s *StreamRestorer) makeChatChunk(choiceIndex int, delta map[string]any, finish any) map[string]any {
	chunk := make(map[string]any)
	for k, v := range s.chatEnvelope {
		chunk[k] = v
	}
	if _, ok := chunk["object"]; !ok {
		chunk["object"] = "chat.completion.chunk"
	}
	chunk["choices"] = []any{map[string]any{
		"index":         choiceIndex,
		"delta":         delta,
		"finish_reason": finish,
	}}
	return chunk
}

func (s *StreamRestorer) renderChatContentChunk(choiceIndex int, content string) []byte {
	return renderSSEEvent("", s.makeChatChunk(choiceIndex, map[string]any{"content": content}, nil))
}

// ── Anthropic 流式处理 ───────────────────────────

func (s *StreamRestorer) handleAnthropicEvent(e *parsedSSEEvent, data map[string]any) ([]byte, bool, error) {
	typ := jsonMapString(data, "type")
	if typ == "" {
		typ = e.eventName
	}
	switch typ {
	case "content_block_start":
		return s.handleAnthropicBlockStart(e, data)
	case "content_block_delta":
		return s.handleAnthropicBlockDelta(e, data)
	case "content_block_stop":
		return s.handleAnthropicBlockStop(e, data)
	case "message_stop":
		var out []byte
		more, err := s.finalizeAnthropicTools()
		if err != nil {
			return more, true, err
		}
		out = append(out, more...)
		text, err := s.flushAllText()
		if err != nil {
			return nil, true, err
		}
		out = append(out, text...)
		if len(out) == 0 {
			return nil, false, nil
		}
		out = append(out, e.raw...)
		return out, true, nil
	case "message_delta":
		return nil, false, nil
	case "error":
		s.dropOpenState()
		return nil, false, nil
	default:
		return nil, false, nil
	}
}

func (s *StreamRestorer) handleAnthropicBlockStart(e *parsedSSEEvent, data map[string]any) ([]byte, bool, error) {
	idx, _ := jsonMapInt(data, "index")
	block, _ := data["content_block"].(map[string]any)
	bt := jsonMapString(block, "type")
	switch bt {
	case "tool_use":
		if s.anthTools == nil {
			s.anthTools = make(map[int]*anthropicToolBuffer)
		}
		if block == nil {
			block = map[string]any{}
		}
		initial, hasInitial := block["input"]
		buf := &anthropicToolBuffer{
			index:           idx,
			id:              jsonMapString(block, "id"),
			name:            jsonMapString(block, "name"),
			startData:       data,
			startHasEvent:   e.hasEvent,
			startEventName:  e.eventName,
			initialInput:    initial,
			hasInitialInput: hasInitial,
		}
		s.anthTools[idx] = buf
		return nil, true, nil
	case "text":
		if txt, ok := block["text"].(string); ok && txt != "" {
			key := anthropicTextKey(idx)
			s.setTextMeta(key, textStreamMeta{anthropicIndex: idx})
			out, err := s.pushText(key, txt)
			if err != nil {
				return nil, true, err
			}
			if out != txt {
				block["text"] = out
				return e.render(data), true, nil
			}
		}
		return nil, false, nil
	default:
		return nil, false, nil
	}
}

func (s *StreamRestorer) handleAnthropicBlockDelta(e *parsedSSEEvent, data map[string]any) ([]byte, bool, error) {
	idx, _ := jsonMapInt(data, "index")
	delta, _ := data["delta"].(map[string]any)
	if delta == nil {
		return nil, false, nil
	}
	switch jsonMapString(delta, "type") {
	case "text_delta":
		txt, ok := delta["text"].(string)
		if !ok || (s.structured && txt == "") {
			return nil, false, nil
		}
		key := anthropicTextKey(idx)
		s.setTextMeta(key, textStreamMeta{anthropicIndex: idx})
		out, err := s.pushText(key, txt)
		if err != nil {
			return nil, true, err
		}
		if s.structured {
			return nil, true, nil
		}
		if out != txt {
			delta["text"] = out
			return e.render(data), true, nil
		}
		return nil, false, nil
	case "input_json_delta":
		buf := s.anthTools[idx]
		if buf == nil || buf.released {
			return nil, false, nil
		}
		partial := jsonMapString(delta, "partial_json")
		buf.hasDeltas = true
		if partial != "" {
			buf.args.WriteString(partial)
		}
		if buf.args.Len() > maxToolCallBufferBytes {
			if err := s.handleBufferOverflow(buf.name, buf.id); err != nil {
				delete(s.anthTools, idx)
				return nil, true, err
			}
			// warn：放出已缓冲内容的尽力还原结果，后续增量直通。
			restored, err := s.restoreToolArgs(buf.args.String(), buf.name, buf.id)
			if err != nil {
				delete(s.anthTools, idx)
				return nil, true, err
			}
			var out []byte
			out = append(out, s.renderAnthropicToolStart(buf)...)
			out = append(out, renderAnthropicToolDelta(buf.index, restored)...)
			buf.released = true
			buf.args.Reset()
			return out, true, nil
		}
		return nil, true, nil
	default:
		return nil, false, nil
	}
}

func (s *StreamRestorer) handleAnthropicBlockStop(e *parsedSSEEvent, data map[string]any) ([]byte, bool, error) {
	idx, _ := jsonMapInt(data, "index")
	if buf := s.anthTools[idx]; buf != nil {
		delete(s.anthTools, idx)
		if buf.released {
			return nil, false, nil
		}
		out, err := s.finishAnthropicTool(buf, e, data)
		if err != nil {
			return nil, true, err
		}
		return out, true, nil
	}
	rem, err := s.flushText(anthropicTextKey(idx))
	if err != nil {
		return nil, true, err
	}
	if rem != "" {
		var out []byte
		out = append(out, renderAnthropicTextDelta(idx, rem)...)
		out = append(out, e.raw...)
		return out, true, nil
	}
	return nil, false, nil
}

func (s *StreamRestorer) renderAnthropicToolStart(buf *anthropicToolBuffer) []byte {
	if buf == nil || buf.startData == nil {
		return nil
	}
	if block, ok := buf.startData["content_block"].(map[string]any); ok {
		block["input"] = map[string]any{}
	}
	return renderSSEEventLines(buf.startHasEvent, buf.startEventName, nil, buf.startData)
}

func renderAnthropicToolDelta(index int, partialJSON string) []byte {
	return renderSSEEvent("content_block_delta", map[string]any{
		"type":  "content_block_delta",
		"index": index,
		"delta": map[string]any{
			"type":         "input_json_delta",
			"partial_json": partialJSON,
		},
	})
}

func renderAnthropicToolStop(index int) []byte {
	return renderSSEEvent("content_block_stop", map[string]any{
		"type":  "content_block_stop",
		"index": index,
	})
}

func (s *StreamRestorer) anthropicToolRawArgs(buf *anthropicToolBuffer) string {
	if buf.hasDeltas && buf.args.Len() > 0 {
		return buf.args.String()
	}
	if buf.args.Len() > 0 {
		return buf.args.String()
	}
	if buf.hasInitialInput {
		if raw, err := marshalJSONNoHTML(buf.initialInput); err == nil {
			if len(raw) > 0 {
				return string(raw)
			}
		}
	}
	return "{}"
}

func (s *StreamRestorer) finishAnthropicTool(buf *anthropicToolBuffer, e *parsedSSEEvent, stopData map[string]any) ([]byte, error) {
	rawArgs := s.anthropicToolRawArgs(buf)
	restored, err := s.restoreToolArgs(rawArgs, buf.name, buf.id)
	if err != nil {
		return nil, err
	}
	var out []byte
	out = append(out, s.renderAnthropicToolStart(buf)...)
	out = append(out, renderAnthropicToolDelta(buf.index, restored)...)
	if e != nil && stopData != nil {
		stopData["type"] = "content_block_stop"
		out = append(out, e.render(stopData)...)
	} else {
		out = append(out, renderAnthropicToolStop(buf.index)...)
	}
	return out, nil
}

func (s *StreamRestorer) finalizeAnthropic() ([]byte, error) {
	out, err := s.finalizeAnthropicTools()
	if err != nil {
		return out, err
	}
	text, err := s.flushAllText()
	return append(out, text...), err
}

func (s *StreamRestorer) finalizeAnthropicTools() ([]byte, error) {
	if len(s.anthTools) == 0 {
		return nil, nil
	}
	idxs := make([]int, 0, len(s.anthTools))
	for idx := range s.anthTools {
		idxs = append(idxs, idx)
	}
	sort.Ints(idxs)
	var out []byte
	for _, idx := range idxs {
		buf := s.anthTools[idx]
		delete(s.anthTools, idx)
		if buf == nil || buf.released {
			continue
		}
		part, err := s.finishAnthropicTool(buf, nil, nil)
		if err != nil {
			return out, err
		}
		out = append(out, part...)
	}
	return out, nil
}

// ── OpenAI Chat 流式处理 ─────────────────────────

func chatDeltaHasNonToolPayload(delta map[string]any) bool {
	for k, v := range delta {
		if k == "tool_calls" || k == "role" {
			continue
		}
		switch k {
		case "content", "refusal", "reasoning_content":
			if s, ok := v.(string); ok && s != "" {
				return true
			}
		default:
			if v != nil {
				return true
			}
		}
	}
	return false
}

func (s *StreamRestorer) handleChatDone(e *parsedSSEEvent) ([]byte, error) {
	var out []byte
	more, err := s.finalizeChat()
	if err != nil {
		return out, err
	}
	out = append(out, more...)
	out = append(out, e.raw...)
	return out, nil
}

func (s *StreamRestorer) handleChatEvent(e *parsedSSEEvent, data map[string]any) ([]byte, bool, error) {
	choices, _ := data["choices"].([]any)
	if len(choices) == 0 {
		if _, hasErr := data["error"]; hasErr {
			s.dropOpenState()
		}
		return nil, false, nil
	}
	s.captureChatEnvelope(data)

	var pre []byte
	modified := false
	filtered := make([]any, 0, len(choices))

	for _, ch := range choices {
		cm, ok := ch.(map[string]any)
		if !ok {
			filtered = append(filtered, ch)
			continue
		}
		ci, hasIdx := jsonMapInt(cm, "index")
		if !hasIdx {
			ci = 0
		}
		delta, _ := cm["delta"].(map[string]any)
		if delta == nil {
			delta = map[string]any{}
			cm["delta"] = delta
		}
		finish, hasFinishKey := cm["finish_reason"]
		hasFinish := hasFinishKey && finish != nil

		state := s.chatStates[ci]
		hasToolCalls := false
		if tcs, ok := delta["tool_calls"].([]any); ok && len(tcs) > 0 {
			hasToolCalls = true
		}
		toolKeptRaw := false

		if hasToolCalls {
			if state != nil && state.released {
				toolKeptRaw = true
			} else {
				if state == nil {
					state = &chatChoiceState{calls: make(map[int]*chatToolCall)}
					if s.chatStates == nil {
						s.chatStates = make(map[int]*chatChoiceState)
					}
					s.chatStates[ci] = state
					s.chatOrder = append(s.chatOrder, ci)
				}
				if role := jsonMapString(delta, "role"); role != "" && state.role == "" {
					state.role = role
				}
				tcs := delta["tool_calls"].([]any)
				overflowed := false
				for _, rawTC := range tcs {
					tcm, ok := rawTC.(map[string]any)
					if !ok {
						continue
					}
					tcIdx, hasTCIdx := jsonMapInt(tcm, "index")
					if !hasTCIdx {
						tcIdx = 0
					}
					call := state.calls[tcIdx]
					if call == nil {
						call = &chatToolCall{index: tcIdx}
						state.calls[tcIdx] = call
						state.order = append(state.order, tcIdx)
					}
					if id := jsonMapString(tcm, "id"); id != "" && call.id == "" {
						call.id = id
					}
					if typ := jsonMapString(tcm, "type"); typ != "" && call.typ == "" {
						call.typ = typ
					}
					if fn, ok := tcm["function"].(map[string]any); ok {
						if name := jsonMapString(fn, "name"); name != "" {
							// 名称通常只在首个增量出现，但兼容被切碎成多段的上游。
							if call.name == "" {
								call.name = name
							} else if name != call.name && !strings.HasPrefix(call.name, name) {
								call.name += name
							}
						}
						if args, ok := fn["arguments"].(string); ok && args != "" {
							call.args.WriteString(args)
						}
					}
					if call.args.Len() > maxToolCallBufferBytes {
						if err := s.handleBufferOverflow(call.name, call.id); err != nil {
							return pre, true, err
						}
						overflowed = true
						break
					}
				}
				if overflowed {
					// warn 模式：输出已缓冲部分的尽力还原结果，并转入直通状态。
					flushed, err := s.flushChatState(ci, state)
					if err != nil {
						return pre, true, err
					}
					pre = append(pre, flushed...)
					state.released = true
					state.calls = make(map[int]*chatToolCall)
					state.order = nil
					state.role = ""
					delete(delta, "tool_calls")
					modified = true
				} else {
					delete(delta, "tool_calls")
					modified = true
				}
				_ = toolKeptRaw
			}
		}

		// 工具缓冲存在且当前 chunk 结束时（finish_reason 或非工具内容），先闭合校验并写出。
		if state != nil && !state.released && len(state.order) > 0 && (hasFinish || chatDeltaHasNonToolPayload(delta)) {
			flushed, err := s.flushChatState(ci, state)
			if err != nil {
				return pre, true, err
			}
			pre = append(pre, flushed...)
			delete(s.chatStates, ci)
			state = nil
		}

		// 普通文本走前缀窗口；结构化文本待选项结束后校验再输出。
		if contentStr, ok := delta["content"].(string); ok && contentStr != "" {
			key := chatTextKey(ci)
			s.setTextMeta(key, textStreamMeta{chatChoice: ci})
			out, err := s.pushText(key, contentStr)
			if err != nil {
				return pre, true, err
			}
			if s.structured {
				delete(delta, "content")
				// 原始 token 的 logprobs 与缓冲后的文本不再对应，也可能带有占位符。
				delete(cm, "logprobs")
				modified = true
			} else if out != contentStr {
				delta["content"] = out
				modified = true
			}
		}

		if hasFinish {
			rem, err := s.flushText(chatTextKey(ci))
			if err != nil {
				return nil, true, err
			}
			if rem != "" {
				pre = append(pre, s.renderChatContentChunk(ci, rem)...)
			}
			if st := s.chatStates[ci]; st != nil {
				delete(s.chatStates, ci)
				state = nil
				_ = st
			}
		}

		// 判断当前 choice 是否还有需要写出的内容。
		dropChoice := len(delta) == 0 && !hasFinish
		if dropChoice {
			for k, v := range cm {
				if k == "index" || k == "delta" || k == "finish_reason" || k == "logprobs" {
					continue
				}
				if v != nil {
					dropChoice = false
					break
				}
			}
		}
		if dropChoice {
			modified = true
			continue
		}
		filtered = append(filtered, cm)
	}

	if len(filtered) == 0 {
		if len(pre) > 0 {
			return pre, true, nil
		}
		if !modified {
			return nil, false, nil
		}
		if _, hasUsage := data["usage"]; hasUsage {
			data["choices"] = []any{}
			return e.render(data), true, nil
		}
		return nil, true, nil
	}

	if !modified && len(pre) == 0 {
		return nil, false, nil
	}
	var out []byte
	out = append(out, pre...)
	if modified {
		data["choices"] = filtered
		out = append(out, e.render(data)...)
	} else {
		out = append(out, e.raw...)
	}
	return out, true, nil
}

func (s *StreamRestorer) flushChatState(ci int, state *chatChoiceState) ([]byte, error) {
	if state == nil || state.released || len(state.order) == 0 {
		return nil, nil
	}
	calls := make([]any, 0, len(state.order))
	for _, idx := range state.order {
		call := state.calls[idx]
		if call == nil {
			continue
		}
		rawArgs := call.args.String()
		restored, err := s.restoreToolArgs(rawArgs, call.name, call.id)
		if err != nil {
			return nil, err
		}
		tc := map[string]any{
			"index": idx,
		}
		if call.id != "" {
			tc["id"] = call.id
		}
		typ := call.typ
		if typ == "" {
			typ = "function"
		}
		tc["type"] = typ
		fn := map[string]any{"arguments": restored}
		if call.name != "" {
			fn["name"] = call.name
		}
		tc["function"] = fn
		calls = append(calls, tc)
	}
	if len(calls) == 0 {
		return nil, nil
	}
	delta := map[string]any{"tool_calls": calls}
	if state.role != "" {
		delta["role"] = state.role
	}
	chunk := s.makeChatChunk(ci, delta, nil)
	return renderSSEEvent("", chunk), nil
}

func (s *StreamRestorer) finalizeChat() ([]byte, error) {
	var out []byte
	if len(s.chatStates) > 0 {
		for _, ci := range s.chatOrder {
			state := s.chatStates[ci]
			if state == nil {
				continue
			}
			delete(s.chatStates, ci)
			if state.released {
				continue
			}
			chunk, err := s.flushChatState(ci, state)
			if err != nil {
				return out, err
			}
			out = append(out, chunk...)
		}
	}
	text, err := s.flushAllText()
	return append(out, text...), err
}

// ── OpenAI Responses 流式处理 ────────────────────

func responsesToolKey(itemID string, outIdx int, hasOut bool) string {
	if itemID != "" {
		return "item:" + itemID
	}
	if hasOut {
		return fmt.Sprintf("idx:%d", outIdx)
	}
	return "idx:0"
}

func (s *StreamRestorer) findResponsesTool(itemID string, outIdx int, hasOut bool) (*responsesToolBuffer, string) {
	if itemID != "" {
		if buf := s.respTools["item:"+itemID]; buf != nil {
			return buf, "item:" + itemID
		}
	}
	if hasOut {
		for _, key := range s.respOrder {
			buf := s.respTools[key]
			if buf != nil && buf.hasOutputIndex && buf.outputIndex == outIdx {
				return buf, key
			}
		}
	}
	return nil, ""
}

func (s *StreamRestorer) deleteResponsesTool(key string) {
	if s.respTools != nil {
		delete(s.respTools, key)
	}
}

func (s *StreamRestorer) rememberResponsesRestored(buf *responsesToolBuffer, restored string) {
	if buf == nil {
		return
	}
	if s.respRestored == nil {
		s.respRestored = make(map[string]string)
	}
	if buf.itemID != "" {
		s.respRestored["item:"+buf.itemID] = restored
	}
	if buf.hasOutputIndex {
		s.respRestored[fmt.Sprintf("idx:%d", buf.outputIndex)] = restored
	}
}

func (s *StreamRestorer) lookupResponsesRestored(itemID string, outIdx int, hasOut bool) (string, bool) {
	if s.respRestored == nil {
		return "", false
	}
	if itemID != "" {
		if v, ok := s.respRestored["item:"+itemID]; ok {
			return v, true
		}
	}
	if hasOut {
		if v, ok := s.respRestored[fmt.Sprintf("idx:%d", outIdx)]; ok {
			return v, true
		}
	}
	return "", false
}

func (s *StreamRestorer) renderResponsesToolAdded(buf *responsesToolBuffer) []byte {
	if buf == nil || buf.addedData == nil {
		return nil
	}
	if item, ok := buf.addedData["item"].(map[string]any); ok {
		item["arguments"] = ""
	}
	return renderSSEEventLines(buf.addedHasEvent, buf.addedEventName, nil, buf.addedData)
}

func (s *StreamRestorer) renderResponsesArgsDelta(buf *responsesToolBuffer, restored string) []byte {
	if buf == nil || restored == "" {
		return nil
	}
	data := map[string]any{
		"type":  "response.function_call_arguments.delta",
		"delta": restored,
	}
	if buf.itemID != "" {
		data["item_id"] = buf.itemID
	}
	if buf.hasOutputIndex {
		data["output_index"] = buf.outputIndex
	}
	return renderSSEEvent("response.function_call_arguments.delta", data)
}

func (s *StreamRestorer) handleResponsesEvent(e *parsedSSEEvent, data map[string]any) ([]byte, bool, error) {
	typ := jsonMapString(data, "type")
	if typ == "" {
		typ = e.eventName
	}
	switch typ {
	case "response.output_text.delta":
		return s.handleResponsesTextDelta(e, data)
	case "response.output_text.done":
		return s.handleResponsesTextDone(e, data)
	case "response.content_part.added", "response.content_part.done":
		return s.handleResponsesContentPart(e, data)
	case "response.output_item.added":
		return s.handleResponsesItemAdded(e, data)
	case "response.function_call_arguments.delta":
		return s.handleResponsesArgsDelta(e, data)
	case "response.function_call_arguments.done":
		return s.handleResponsesArgsDone(e, data)
	case "response.output_item.done":
		return s.handleResponsesItemDone(e, data)
	case "response.completed", "response.incomplete":
		return s.handleResponsesCompleted(e, data)
	case "response.failed", "error":
		s.dropOpenState()
		return nil, false, nil
	default:
		return nil, false, nil
	}
}

func (s *StreamRestorer) responsesTextMetaFromEvent(data map[string]any, prior responsesTextMeta) responsesTextMeta {
	meta := prior
	if v := jsonMapString(data, "item_id"); v != "" {
		meta.itemID = v
	}
	if idx, ok := jsonMapInt(data, "output_index"); ok {
		meta.outputIndex = idx
		meta.hasOutputIndex = true
	}
	if idx, ok := jsonMapInt(data, "content_index"); ok {
		meta.contentIndex = idx
		meta.hasContentIndex = true
	}
	return meta
}

func (s *StreamRestorer) handleResponsesTextDelta(e *parsedSSEEvent, data map[string]any) ([]byte, bool, error) {
	orig, _ := data["delta"].(string)
	if s.structured && orig == "" {
		return nil, true, nil
	}
	itemID := jsonMapString(data, "item_id")
	outIdx, _ := jsonMapInt(data, "output_index")
	contentIdx, _ := jsonMapInt(data, "content_index")
	key := responsesTextKey(itemID, outIdx, contentIdx)

	meta := responsesTextMeta{}
	if s.textMeta == nil {
		s.textMeta = make(map[string]textStreamMeta)
	}
	if s.respTextMeta == nil {
		s.respTextMeta = make(map[string]responsesTextMeta)
	}
	if prior, ok := s.respTextMeta[key]; ok {
		meta = prior
	}
	meta = s.responsesTextMetaFromEvent(data, meta)
	if _, exists := data["logprobs"]; s.structured && exists {
		meta.hasLogProbs = true
	}
	s.respTextMeta[key] = meta
	s.setTextMeta(key, textStreamMeta{
		respItemID:     meta.itemID,
		respOutputIdx:  meta.outputIndex,
		respContentIdx: meta.contentIndex,
	})

	out, err := s.pushText(key, orig)
	if err != nil {
		return nil, true, err
	}
	if s.structured {
		return nil, true, nil
	}
	if out != orig {
		data["delta"] = out
		return e.render(data), true, nil
	}
	return nil, false, nil
}

func (s *StreamRestorer) handleResponsesTextDone(e *parsedSSEEvent, data map[string]any) ([]byte, bool, error) {
	itemID := jsonMapString(data, "item_id")
	outIdx, hasOut := jsonMapInt(data, "output_index")
	contentIdx, hasContent := jsonMapInt(data, "content_index")
	prefix, err := s.flushResponsesTextMatching(itemID, outIdx, hasOut, contentIdx, hasContent)
	if err != nil {
		return nil, true, err
	}
	modified, err := s.restoreSnapshot(func(ctx *restoreContext) (bool, error) {
		return ctx.restoreTextKey(data, "text", true)
	})
	if err != nil {
		return nil, true, err
	}
	if s.structured {
		if _, exists := data["logprobs"]; exists {
			data["logprobs"] = []any{}
			modified = true
		}
	}
	if len(prefix) == 0 && !modified {
		return nil, false, nil
	}
	var out []byte
	out = append(out, prefix...)
	if modified {
		out = append(out, e.render(data)...)
	} else {
		out = append(out, e.raw...)
	}
	return out, true, nil
}

func (s *StreamRestorer) handleResponsesContentPart(e *parsedSSEEvent, data map[string]any) ([]byte, bool, error) {
	itemID := jsonMapString(data, "item_id")
	outIdx, hasOut := jsonMapInt(data, "output_index")
	contentIdx, hasContent := jsonMapInt(data, "content_index")
	var prefix []byte
	if jsonMapString(data, "type") == "response.content_part.done" || e.eventName == "response.content_part.done" {
		var err error
		prefix, err = s.flushResponsesTextMatching(itemID, outIdx, hasOut, contentIdx, hasContent)
		if err != nil {
			return nil, true, err
		}
	}
	part, _ := data["part"].(map[string]any)
	modified, err := s.restoreSnapshot(func(ctx *restoreContext) (bool, error) {
		changed, err := ctx.restoreTextKey(part, "text", jsonMapString(part, "type") != "refusal")
		refusalChanged, _ := ctx.restoreTextKey(part, "refusal", false)
		return changed || refusalChanged, err
	})
	if err != nil {
		return nil, true, err
	}
	if len(prefix) == 0 && !modified {
		return nil, false, nil
	}
	var out []byte
	out = append(out, prefix...)
	if modified {
		out = append(out, e.render(data)...)
	} else {
		out = append(out, e.raw...)
	}
	return out, true, nil
}

func (s *StreamRestorer) handleResponsesItemAdded(e *parsedSSEEvent, data map[string]any) ([]byte, bool, error) {
	item, ok := data["item"].(map[string]any)
	if !ok {
		return nil, false, nil
	}
	if itemType := jsonMapString(item, "type"); itemType != "function_call" {
		if s.structured && itemType == "message" {
			modified, err := s.restoreSnapshot(func(ctx *restoreContext) (bool, error) { return ctx.restoreMessageText(item) })
			if err != nil {
				return nil, true, err
			}
			if modified {
				return e.render(data), true, nil
			}
		}
		return nil, false, nil
	}
	itemID := jsonMapString(item, "id")
	outIdx, hasOut := jsonMapInt(data, "output_index")
	if !hasOut {
		outIdx, hasOut = jsonMapInt(item, "output_index")
	}
	callID := jsonMapString(item, "call_id")
	if callID == "" {
		callID = jsonMapString(item, "id")
	}
	if s.respTools == nil {
		s.respTools = make(map[string]*responsesToolBuffer)
	}
	buf := &responsesToolBuffer{
		outputIndex:    outIdx,
		hasOutputIndex: hasOut,
		itemID:         itemID,
		callID:         callID,
		name:           jsonMapString(item, "name"),
		addedData:      data,
		addedHasEvent:  e.hasEvent,
		addedEventName: e.eventName,
	}
	if args := jsonMapString(item, "arguments"); args != "" {
		buf.args.WriteString(args)
	}
	key := responsesToolKey(itemID, outIdx, hasOut)
	s.respTools[key] = buf
	s.respOrder = append(s.respOrder, key)
	return nil, true, nil
}

func (s *StreamRestorer) handleResponsesArgsDelta(e *parsedSSEEvent, data map[string]any) ([]byte, bool, error) {
	itemID := jsonMapString(data, "item_id")
	outIdx, hasOut := jsonMapInt(data, "output_index")
	buf, key := s.findResponsesTool(itemID, outIdx, hasOut)
	if buf == nil {
		if s.respTools == nil {
			s.respTools = make(map[string]*responsesToolBuffer)
		}
		buf = &responsesToolBuffer{
			outputIndex:    outIdx,
			hasOutputIndex: hasOut,
			itemID:         itemID,
			name:           jsonMapString(data, "name"),
		}
		key = responsesToolKey(itemID, outIdx, hasOut)
		s.respTools[key] = buf
		s.respOrder = append(s.respOrder, key)
	}
	if buf.itemID == "" && itemID != "" {
		buf.itemID = itemID
	}
	if !buf.hasOutputIndex && hasOut {
		buf.outputIndex = outIdx
		buf.hasOutputIndex = true
	}
	if buf.name == "" {
		buf.name = jsonMapString(data, "name")
	}
	if buf.released {
		return nil, false, nil
	}
	partial := jsonMapString(data, "delta")
	if partial != "" {
		buf.args.WriteString(partial)
		buf.hasDeltas = true
	}
	if buf.args.Len() > maxToolCallBufferBytes {
		if err := s.handleBufferOverflow(buf.name, buf.callID); err != nil {
			s.deleteResponsesTool(key)
			return nil, true, err
		}
		restored, err := s.restoreToolArgs(buf.args.String(), buf.name, buf.callID)
		if err != nil {
			s.deleteResponsesTool(key)
			return nil, true, err
		}
		var out []byte
		if buf.addedData != nil {
			out = append(out, s.renderResponsesToolAdded(buf)...)
		}
		out = append(out, s.renderResponsesArgsDelta(buf, restored)...)
		buf.released = true
		buf.args.Reset()
		return out, true, nil
	}
	return nil, true, nil
}

func (s *StreamRestorer) handleResponsesArgsDone(e *parsedSSEEvent, data map[string]any) ([]byte, bool, error) {
	itemID := jsonMapString(data, "item_id")
	outIdx, hasOut := jsonMapInt(data, "output_index")
	buf, key := s.findResponsesTool(itemID, outIdx, hasOut)

	if buf == nil {
		raw := jsonMapString(data, "arguments")
		callID := jsonMapString(data, "call_id")
		if callID == "" {
			callID = itemID
		}
		name := jsonMapString(data, "name")
		restored, err := s.restoreToolArgs(raw, name, callID)
		if err != nil {
			return nil, true, err
		}
		tmp := &responsesToolBuffer{
			outputIndex:    outIdx,
			hasOutputIndex: hasOut,
			itemID:         itemID,
			callID:         callID,
			name:           name,
		}
		s.rememberResponsesRestored(tmp, restored)
		if restored != raw {
			data["arguments"] = restored
			return e.render(data), true, nil
		}
		return nil, false, nil
	}
	if buf.released {
		s.deleteResponsesTool(key)
		return nil, false, nil
	}
	if buf.itemID == "" && itemID != "" {
		buf.itemID = itemID
	}
	if !buf.hasOutputIndex && hasOut {
		buf.outputIndex = outIdx
		buf.hasOutputIndex = true
	}
	if buf.callID == "" {
		buf.callID = jsonMapString(data, "call_id")
		if buf.callID == "" {
			buf.callID = buf.itemID
		}
	}
	if buf.name == "" {
		buf.name = jsonMapString(data, "name")
	}
	raw := jsonMapString(data, "arguments")
	if raw == "" {
		raw = buf.args.String()
	}
	restored, err := s.restoreToolArgs(raw, buf.name, buf.callID)
	if err != nil {
		s.deleteResponsesTool(key)
		return nil, true, err
	}
	var out []byte
	if buf.addedData != nil {
		out = append(out, s.renderResponsesToolAdded(buf)...)
	}
	out = append(out, s.renderResponsesArgsDelta(buf, restored)...)
	data["arguments"] = restored
	out = append(out, e.render(data)...)
	s.rememberResponsesRestored(buf, restored)
	s.deleteResponsesTool(key)
	return out, true, nil
}

func (s *StreamRestorer) handleResponsesItemDone(e *parsedSSEEvent, data map[string]any) ([]byte, bool, error) {
	item, ok := data["item"].(map[string]any)
	if !ok {
		return nil, false, nil
	}
	switch jsonMapString(item, "type") {
	case "message":
		itemID := jsonMapString(item, "id")
		outIdx, hasOut := jsonMapInt(data, "output_index")
		prefix, err := s.flushResponsesTextMatching(itemID, outIdx, hasOut, 0, false)
		if err != nil {
			return nil, true, err
		}
		modified, err := s.restoreSnapshot(func(ctx *restoreContext) (bool, error) { return ctx.restoreMessageText(item) })
		if err != nil {
			return nil, true, err
		}
		if len(prefix) == 0 && !modified {
			return nil, false, nil
		}
		var out []byte
		out = append(out, prefix...)
		if modified {
			out = append(out, e.render(data)...)
		} else {
			out = append(out, e.raw...)
		}
		return out, true, nil

	case "function_call":
		itemID := jsonMapString(item, "id")
		outIdx, hasOut := jsonMapInt(data, "output_index")
		if !hasOut {
			outIdx, hasOut = jsonMapInt(item, "output_index")
		}
		if buf, key := s.findResponsesTool(itemID, outIdx, hasOut); buf != nil {
			if buf.released {
				s.deleteResponsesTool(key)
				return nil, false, nil
			}
			if buf.itemID == "" && itemID != "" {
				buf.itemID = itemID
			}
			if !buf.hasOutputIndex && hasOut {
				buf.outputIndex = outIdx
				buf.hasOutputIndex = true
			}
			if buf.callID == "" {
				buf.callID = jsonMapString(item, "call_id")
				if buf.callID == "" {
					buf.callID = buf.itemID
				}
			}
			if buf.name == "" {
				buf.name = jsonMapString(item, "name")
			}
			raw := jsonMapString(item, "arguments")
			if raw == "" {
				raw = buf.args.String()
			}
			restored, err := s.restoreToolArgs(raw, buf.name, buf.callID)
			if err != nil {
				s.deleteResponsesTool(key)
				return nil, true, err
			}
			item["arguments"] = restored
			var out []byte
			if buf.addedData != nil {
				out = append(out, s.renderResponsesToolAdded(buf)...)
			}
			out = append(out, s.renderResponsesArgsDelta(buf, restored)...)
			out = append(out, e.render(data)...)
			s.rememberResponsesRestored(buf, restored)
			s.deleteResponsesTool(key)
			return out, true, nil
		}
		callID := jsonMapString(item, "call_id")
		if callID == "" {
			callID = jsonMapString(item, "id")
		}
		if restored, ok := s.lookupResponsesRestored(itemID, outIdx, hasOut); ok {
			if cur, _ := item["arguments"].(string); cur == restored {
				return nil, false, nil
			}
			item["arguments"] = restored
			return e.render(data), true, nil
		}
		raw, ok := item["arguments"].(string)
		if !ok || raw == "" {
			return nil, false, nil
		}
		restored, err := s.restoreToolArgs(raw, jsonMapString(item, "name"), callID)
		if err != nil {
			return nil, true, err
		}
		if restored != raw {
			item["arguments"] = restored
			tmp := &responsesToolBuffer{
				outputIndex:    outIdx,
				hasOutputIndex: hasOut,
				itemID:         itemID,
			}
			s.rememberResponsesRestored(tmp, restored)
			return e.render(data), true, nil
		}
		return nil, false, nil
	default:
		return nil, false, nil
	}
}

func (s *StreamRestorer) handleResponsesCompleted(e *parsedSSEEvent, data map[string]any) ([]byte, bool, error) {
	// 正常情况下工具调用已在 arguments.done / output_item.done 闭合；
	// 若上游只给增量就发 completed，这里先闭合缓冲，避免残留到 Flush 之后才输出。
	prefix, err := s.finalizeOpenResponsesTools(false)
	if err != nil {
		return prefix, true, err
	}
	text, err := s.flushAllText()
	if err != nil {
		return nil, true, err
	}
	prefix = append(prefix, text...)
	modified := false
	if respMap, ok := data["response"].(map[string]any); ok {
		if output, ok := respMap["output"].([]any); ok {
			for i, rawItem := range output {
				item, ok := rawItem.(map[string]any)
				if !ok {
					continue
				}
				switch jsonMapString(item, "type") {
				case "message":
					changed, err := s.restoreSnapshot(func(ctx *restoreContext) (bool, error) { return ctx.restoreMessageText(item) })
					if err != nil {
						return nil, true, err
					}
					modified = modified || changed
				case "function_call":
					itemID := jsonMapString(item, "id")
					outIdx, hasOut := jsonMapInt(item, "output_index")
					if !hasOut {
						outIdx, hasOut = i, true
					}
					if restored, ok := s.lookupResponsesRestored(itemID, outIdx, hasOut); ok {
						if cur, _ := item["arguments"].(string); cur != restored {
							item["arguments"] = restored
							modified = true
						}
						continue
					}
					raw, ok := item["arguments"].(string)
					if !ok {
						continue
					}
					callID := jsonMapString(item, "call_id")
					if callID == "" {
						callID = itemID
					}
					restored, err := s.restoreToolArgs(raw, jsonMapString(item, "name"), callID)
					if err != nil {
						return prefix, true, err
					}
					tmp := &responsesToolBuffer{
						outputIndex:    outIdx,
						hasOutputIndex: hasOut,
						itemID:         itemID,
					}
					s.rememberResponsesRestored(tmp, restored)
					if restored != raw {
						item["arguments"] = restored
						modified = true
					}
				}
			}
		}
	}
	if len(prefix) == 0 && !modified {
		return nil, false, nil
	}
	var out []byte
	out = append(out, prefix...)
	if modified {
		out = append(out, e.render(data)...)
	} else {
		out = append(out, e.raw...)
	}
	return out, true, nil
}

// flushResponsesTextMatching 冲刷匹配指定 item/output_index 的所有普通文本窗口。
func (s *StreamRestorer) flushResponsesTextMatching(itemID string, outIdx int, hasOut bool, contentIdx int, hasContent bool) ([]byte, error) {
	if len(s.textReplacers) == 0 {
		return nil, nil
	}
	var out []byte
	for _, key := range s.textOrder {
		meta, ok := s.respTextMeta[key]
		if !ok {
			continue
		}
		match := false
		if itemID != "" && meta.itemID != "" {
			match = meta.itemID == itemID
		} else if hasOut && meta.hasOutputIndex {
			match = meta.outputIndex == outIdx
		} else if itemID != "" {
			match = meta.itemID == itemID
		}
		if !match || (hasContent && meta.hasContentIndex && meta.contentIndex != contentIdx) {
			continue
		}
		rem, err := s.flushText(key)
		if err != nil {
			return nil, err
		}
		if rem != "" {
			out = append(out, renderResponsesTextDelta(meta, rem)...)
		}
	}
	return out, nil
}

func (s *StreamRestorer) finalizeOpenResponsesTools(includeItemDone bool) ([]byte, error) {
	var out []byte
	if len(s.respTools) == 0 {
		return nil, nil
	}
	for _, key := range s.respOrder {
		buf := s.respTools[key]
		if buf == nil {
			continue
		}
		delete(s.respTools, key)
		if buf.released {
			continue
		}
		raw := buf.args.String()
		restored, err := s.restoreToolArgs(raw, buf.name, buf.callID)
		if err != nil {
			return out, err
		}
		if buf.addedData != nil {
			out = append(out, s.renderResponsesToolAdded(buf)...)
		} else {
			item := map[string]any{
				"type":      "function_call",
				"id":        buf.itemID,
				"call_id":   buf.callID,
				"name":      buf.name,
				"arguments": "",
				"status":    "in_progress",
			}
			added := map[string]any{
				"type": "response.output_item.added",
				"item": item,
			}
			if buf.hasOutputIndex {
				added["output_index"] = buf.outputIndex
			}
			out = append(out, renderSSEEvent("response.output_item.added", added)...)
		}
		out = append(out, s.renderResponsesArgsDelta(buf, restored)...)
		done := map[string]any{
			"type":      "response.function_call_arguments.done",
			"arguments": restored,
		}
		if buf.itemID != "" {
			done["item_id"] = buf.itemID
		}
		if buf.hasOutputIndex {
			done["output_index"] = buf.outputIndex
		}
		if buf.name != "" {
			done["name"] = buf.name
		}
		out = append(out, renderSSEEvent("response.function_call_arguments.done", done)...)
		if includeItemDone {
			itemDone := map[string]any{
				"type":      "function_call",
				"id":        buf.itemID,
				"call_id":   buf.callID,
				"name":      buf.name,
				"arguments": restored,
				"status":    "completed",
			}
			od := map[string]any{
				"type": "response.output_item.done",
				"item": itemDone,
			}
			if buf.hasOutputIndex {
				od["output_index"] = buf.outputIndex
			}
			out = append(out, renderSSEEvent("response.output_item.done", od)...)
		}
		s.rememberResponsesRestored(buf, restored)
	}
	return out, nil
}

func (s *StreamRestorer) finalizeResponses() ([]byte, error) {
	out, err := s.finalizeOpenResponsesTools(true)
	if err != nil {
		return out, err
	}
	text, err := s.flushAllText()
	return append(out, text...), err
}

// dropOpenState 在终止性错误之后丢弃未校验的输出，不在 Flush 时补发。
func (s *StreamRestorer) dropOpenState() {
	if s.anthTools != nil {
		s.anthTools = make(map[int]*anthropicToolBuffer)
	}
	if s.chatStates != nil {
		s.chatStates = make(map[int]*chatChoiceState)
	}
	if s.respTools != nil {
		s.respTools = make(map[string]*responsesToolBuffer)
	}
	if s.textReplacers != nil {
		s.textReplacers = make(map[string]*textStreamReplacer)
	}
	if s.textMeta != nil {
		s.textMeta = make(map[string]textStreamMeta)
	}
	if s.respTextMeta != nil {
		s.respTextMeta = make(map[string]responsesTextMeta)
	}
	s.textOrder = nil
	s.structuredBytes = 0
}

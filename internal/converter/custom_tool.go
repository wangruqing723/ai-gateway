package converter

import (
	"encoding/json"
	"strings"
)

// Responses custom 工具（自由文本入参）的跨协议还原支持。
//
// custom 工具在请求侧被规范化成只含 input 字符串字段的普通工具，跨格式上游返回的
// 是普通 function_call（arguments 为 {"input":"..."}）。当客户端本身是
// openai-responses 时，需要把 function_call 还原回 custom_tool_call 并解包 input，
// 否则 Codex 等客户端认不出自己的自定义工具调用。

// unpackCustomToolInput 从上游 function_call 的 arguments JSON 中解出 custom 工具的
// 自由文本 input。
//
// 优先取对象里的 "input" 字符串字段；若模型没按 schema 输出，但对象恰好只有一个
// 字符串字段，也取其值；其他情况（非法 JSON、字段类型不对、多字段但无 input）兜底
// 保留原始 arguments 字符串，避免因上游偶发不守 schema 导致整条响应作废。
func unpackCustomToolInput(arguments string) string {
	var parsed map[string]any
	if err := json.Unmarshal([]byte(arguments), &parsed); err != nil || parsed == nil {
		return arguments
	}
	if value, exists := parsed["input"]; exists {
		if text, ok := value.(string); ok {
			return text
		}
	}
	if len(parsed) == 1 {
		for _, value := range parsed {
			if text, ok := value.(string); ok {
				return text
			}
		}
	}
	return arguments
}

// RestoreCustomToolCalls 递归改写响应中命中 customTools 的 function_call item：
// 改成 custom_tool_call、把 arguments 解包为 input 字符串并删除 arguments 字段。
// 返回是否发生了改动。
//
// 执行顺序必须在 RestoreNamespacedCalls 之前：此时 item 的 name 仍是展平名，与
// customTools 里记录的规范化名一致。
func RestoreCustomToolCalls(value any, customTools map[string]bool) bool {
	if len(customTools) == 0 {
		return false
	}
	changed := false
	switch node := value.(type) {
	case []any:
		for _, item := range node {
			if RestoreCustomToolCalls(item, customTools) {
				changed = true
			}
		}
	case map[string]any:
		if getString(node, "type") == "function_call" && customTools[getString(node, "name")] {
			node["type"] = "custom_tool_call"
			node["input"] = unpackCustomToolInput(getString(node, "arguments"))
			delete(node, "arguments")
			changed = true
		}
		for _, child := range node {
			if RestoreCustomToolCalls(child, customTools) {
				changed = true
			}
		}
	}
	return changed
}

// customToolItem 追踪一个命中 custom 工具的输出项在流式过程中的状态。
type customToolItem struct {
	itemID      string
	outputIndex int
	name        string
	// buffer 累积 function_call_arguments.delta 的原始 JSON 片段，done 时统一解包，
	// 避免 JSON 转义字符跨 chunk 切分导致逐块解包出错。
	buffer strings.Builder
	// inputDone 表示已经发出过 custom_tool_call_input.delta/done 事件。
	inputDone bool
	// unpacked 是 inputDone 时解包得到的完整自由文本。
	unpacked string
}

// customToolRestorer 在跨格式转换输出之外，把命中 custom 工具的 function_call 事件
// 流式改写为 custom_tool_call 系列事件。
type customToolRestorer struct {
	inner       StreamTransformer
	customTools map[string]bool
	items       map[string]*customToolItem
	byIndex     map[int]*customToolItem
	// seqOffset 记录拆分事件后额外增加的 sequence_number 偏移，保证后续透传事件的
	// 序号仍然单调递增且不重复。
	seqOffset int
}

// WithCustomToolRestore 在 inner 之外套一层 custom 工具还原；customTools 为空时原样
// 返回 inner，不引入任何额外解析开销。
func WithCustomToolRestore(inner StreamTransformer, customTools map[string]bool) StreamTransformer {
	if len(customTools) == 0 {
		return inner
	}
	return &customToolRestorer{
		inner:       inner,
		customTools: customTools,
		items:       make(map[string]*customToolItem),
		byIndex:     make(map[int]*customToolItem),
	}
}

func (t *customToolRestorer) Transform(line string) []string {
	out := t.inner.Transform(line)
	if len(out) == 0 {
		return out
	}
	return t.rewriteChunks(out)
}

func (t *customToolRestorer) Err() error      { return StreamError(t.inner) }
func (t *customToolRestorer) Completed() bool { return StreamCompleted(t.inner) }

func (t *customToolRestorer) Failure() []string {
	return t.rewriteChunks(StreamFailure(t.inner))
}

func (t *customToolRestorer) Abort(errType, message string) []string {
	return t.rewriteChunks(AbortStream(t.inner, errType, message))
}

func (t *customToolRestorer) rewriteChunks(chunks []string) []string {
	var result []string
	for _, chunk := range chunks {
		result = append(result, t.rewriteChunk(chunk)...)
	}
	return result
}

// parseCustomToolChunk 从单个 SSE chunk 中解析事件名与 data 对象。
// 解析失败或 [DONE] 返回 ok=false，调用方应原样透传。
func parseCustomToolChunk(chunk string) (string, map[string]any, bool) {
	var event string
	var raw string
	for _, line := range strings.Split(chunk, "\n") {
		switch {
		case strings.HasPrefix(line, "event: "):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event: "))
		case strings.HasPrefix(line, "data: "):
			raw = strings.TrimPrefix(line, "data: ")
		}
	}
	if raw == "" || raw == "[DONE]" {
		return "", nil, false
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		return "", nil, false
	}
	if event == "" {
		event = getString(data, "type")
	}
	return event, data, true
}

// sequenceNumber 返回事件里的 sequence_number，缺失时 ok=false。
func sequenceNumber(data map[string]any) (int, bool) {
	value, exists := data["sequence_number"]
	if !exists || value == nil {
		return 0, false
	}
	return valueIndex(value), true
}

// eventBaseSeq 计算当前事件在应用已有偏移后的基准序号。
func (t *customToolRestorer) eventBaseSeq(data map[string]any) (int, bool) {
	seq, ok := sequenceNumber(data)
	if !ok {
		return 0, false
	}
	return seq + t.seqOffset, true
}

func (t *customToolRestorer) lookup(itemID string, outputIndex int, hasIndex bool) *customToolItem {
	if itemID != "" {
		if item := t.items[itemID]; item != nil {
			return item
		}
	}
	if hasIndex {
		return t.byIndex[outputIndex]
	}
	return nil
}

func (t *customToolRestorer) register(item map[string]any, outputIndex int, hasIndex bool) *customToolItem {
	itemID := getString(item, "id")
	name := getString(item, "name")
	state := &customToolItem{itemID: itemID, outputIndex: outputIndex, name: name}
	if itemID != "" {
		t.items[itemID] = state
	}
	if hasIndex {
		t.byIndex[outputIndex] = state
	}
	return state
}

func eventOutputIndex(data map[string]any) (int, bool) {
	value, exists := data["output_index"]
	if !exists || value == nil {
		return 0, false
	}
	return valueIndex(value), true
}

func (t *customToolRestorer) rewriteChunk(chunk string) []string {
	event, data, ok := parseCustomToolChunk(chunk)
	if !ok {
		return []string{chunk}
	}
	eventType := getString(data, "type")
	if eventType == "" {
		eventType = event
	}
	switch eventType {
	case "response.output_item.added":
		return t.handleOutputItemAdded(chunk, event, eventType, data)
	case "response.function_call_arguments.delta":
		return t.handleArgumentsDelta(chunk, event, eventType, data)
	case "response.function_call_arguments.done":
		return t.handleArgumentsDone(chunk, event, eventType, data)
	case "response.output_item.done":
		return t.handleOutputItemDone(chunk, event, eventType, data)
	case "response.completed", "response.incomplete":
		if RestoreCustomToolCalls(data, t.customTools) {
			return []string{t.encodeChunk(eventType, data, nil)}
		}
		return t.passThrough(chunk, event, eventType, data)
	default:
		return t.passThrough(chunk, event, eventType, data)
	}
}

// passThrough 在发生过事件拆分（seqOffset>0）时校正序号后重新编码，否则原样输出，
// 避免对无关事件做无意义的 JSON 重排。
func (t *customToolRestorer) passThrough(original, event, eventType string, data map[string]any) []string {
	if t.seqOffset == 0 {
		return []string{original}
	}
	if value, ok := sequenceNumber(data); ok {
		data["sequence_number"] = value + t.seqOffset
		return []string{sseEvent(eventTypeOrDefault(eventType, event), data)}
	}
	return []string{original}
}

func eventTypeOrDefault(eventType, event string) string {
	if eventType != "" {
		return eventType
	}
	return event
}

// encodeChunk 把事件编码为 SSE。seq 非 nil 时写入 sequence_number；若为 nil 且
// seqOffset 生效，则把已有 sequence_number 加上偏移。
func (t *customToolRestorer) encodeChunk(event string, data map[string]any, seq *int) string {
	if event == "" {
		event = getString(data, "type")
	}
	if seq != nil {
		data["sequence_number"] = *seq
	} else if t.seqOffset != 0 {
		if value, ok := sequenceNumber(data); ok {
			data["sequence_number"] = value + t.seqOffset
		}
	}
	return sseEvent(event, data)
}

func (t *customToolRestorer) handleOutputItemAdded(original, event, eventType string, data map[string]any) []string {
	item, _ := data["item"].(map[string]any)
	if item == nil || getString(item, "type") != "function_call" || !t.customTools[getString(item, "name")] {
		return t.passThrough(original, event, eventType, data)
	}
	outputIndex, hasIndex := eventOutputIndex(data)
	state := t.register(item, outputIndex, hasIndex)
	state.inputDone = false
	item["type"] = "custom_tool_call"
	item["input"] = ""
	delete(item, "arguments")
	return []string{t.encodeChunk(eventType, data, nil)}
}

func (t *customToolRestorer) handleArgumentsDelta(original, event, eventType string, data map[string]any) []string {
	itemID := getString(data, "item_id")
	outputIndex, hasIndex := eventOutputIndex(data)
	state := t.lookup(itemID, outputIndex, hasIndex)
	if state == nil {
		return t.passThrough(original, event, eventType, data)
	}
	if state.itemID == "" && itemID != "" {
		state.itemID = itemID
	}
	state.buffer.WriteString(getString(data, "delta"))
	// 原始 JSON 片段已缓冲，等 arguments.done 时统一解包，不向客户端泄露 function_call
	// 形状的 arguments 增量事件。
	return nil
}

func (t *customToolRestorer) handleArgumentsDone(original, event, eventType string, data map[string]any) []string {
	itemID := getString(data, "item_id")
	outputIndex, hasIndex := eventOutputIndex(data)
	state := t.lookup(itemID, outputIndex, hasIndex)
	if state == nil {
		return t.passThrough(original, event, eventType, data)
	}
	if state.itemID == "" && itemID != "" {
		state.itemID = itemID
	}
	arguments := getString(data, "arguments")
	if arguments == "" {
		arguments = state.buffer.String()
	}
	input := unpackCustomToolInput(arguments)
	state.unpacked = input
	state.inputDone = true
	baseSeq, hasSeq := t.eventBaseSeq(data)
	chunks := t.customInputEvents(state, outputIndex, hasIndex, input, baseSeq, hasSeq)
	if hasSeq && len(chunks) > 0 {
		// 原来 1 个事件被拆成 len(chunks) 个，后续事件序号顺延。
		t.seqOffset += len(chunks) - 1
	}
	return chunks
}

// customInputEvents 生成 custom_tool_call_input.delta（非空时）与 done 事件。
func (t *customToolRestorer) customInputEvents(state *customToolItem, outputIndex int, hasIndex bool, input string, baseSeq int, hasSeq bool) []string {
	itemID := state.itemID
	index := outputIndex
	if !hasIndex {
		index = state.outputIndex
	}
	var chunks []string
	nextSeq := baseSeq
	emit := func(eventType string, payload map[string]any) {
		payload["type"] = eventType
		payload["item_id"] = itemID
		payload["output_index"] = index
		if hasSeq {
			seq := nextSeq
			nextSeq++
			chunks = append(chunks, t.encodeChunk(eventType, payload, &seq))
		} else {
			chunks = append(chunks, sseEvent(eventType, payload))
		}
	}
	if input != "" {
		emit("response.custom_tool_call_input.delta", map[string]any{"delta": input})
	}
	emit("response.custom_tool_call_input.done", map[string]any{"input": input})
	return chunks
}

func (t *customToolRestorer) handleOutputItemDone(original, event, eventType string, data map[string]any) []string {
	item, _ := data["item"].(map[string]any)
	if item == nil || getString(item, "type") != "function_call" {
		return t.passThrough(original, event, eventType, data)
	}
	outputIndex, hasIndex := eventOutputIndex(data)
	itemID := getString(item, "id")
	state := t.lookup(itemID, outputIndex, hasIndex)
	isCustom := state != nil || t.customTools[getString(item, "name")]
	if !isCustom {
		return t.passThrough(original, event, eventType, data)
	}
	if state == nil {
		state = t.register(item, outputIndex, hasIndex)
	}
	if state.itemID == "" && itemID != "" {
		state.itemID = itemID
	}
	alreadyEmitted := state.inputDone
	input := ""
	if alreadyEmitted {
		input = state.unpacked
	} else {
		arguments := getString(item, "arguments")
		if arguments == "" {
			arguments = state.buffer.String()
		}
		input = unpackCustomToolInput(arguments)
		state.unpacked = input
		state.inputDone = true
	}
	baseSeq, hasSeq := t.eventBaseSeq(data)
	var chunks []string
	extra := 0
	if !alreadyEmitted {
		// 未经过 arguments.done（例如只来了 delta 或直接 done）：在 output_item.done
		// 之前补发 custom input delta/done，保证客户端收到完整生命周期。
		pending := t.customInputEvents(state, outputIndex, hasIndex, input, baseSeq, hasSeq)
		chunks = append(chunks, pending...)
		extra = len(pending)
	}
	item["type"] = "custom_tool_call"
	item["input"] = input
	delete(item, "arguments")
	var seqPtr *int
	if hasSeq {
		seq := baseSeq + extra
		seqPtr = &seq
	}
	chunks = append(chunks, t.encodeChunk(eventType, data, seqPtr))
	if hasSeq {
		t.seqOffset += extra
	}
	return chunks
}

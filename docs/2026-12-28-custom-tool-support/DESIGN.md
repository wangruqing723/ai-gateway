# 设计文档：Responses `custom` 工具与 `custom_tool_call` 跨协议双向转换

## 1. 背景与根因

在 `r00293`–`r00298` 线上日志中，客户端以 `openai-responses` 协议发送携带多轮 `custom_tool_call` / `custom_tool_call_output` 历史的流式请求（典型如 Codex CLI 的 `apply_patch` 自由文本工具）。当前面 4 个 `openai-responses` 候选 503/限流/熔断后，故障转移到 `znrx`（`format: anthropic`）时，在构建阶段 0ms 报错：

```text
request normalization failed: unsupported responses input item "custom_tool_call"
unsupported responses input item "custom_tool_call_output"
```

根因是：
1. `normalizeResponsesTools` 已放行 `type: "custom"` 工具声明，但未补齐 `input_schema`，且未记录哪些工具属于 `custom` 类型；
2. `FromOpenAIResponses` 未处理 `custom_tool_call` 和 `custom_tool_call_output` 历史项，落入 `default` 分支写入 `internal.Err`；
3. 同格式透传路径忽略 `internal.Err`，但跨格式候选（Anthropic / OpenAI Chat / Gemini）在 `ValidateTargetCompatibility` 中会因 `internal.Err != nil` 直接 `build_error`。

## 2. 双向映射设计

### 2.1 工具声明规范化（`normalizeResponsesTools`）
- 遇到 `type: "custom"` 工具时：
  - 记录其规范化名称到 `Internal.CustomTools map[string]bool`（无 `custom` 工具时保持 `nil`，零开销）。
  - 若原声明无 `parameters`，自动生成 `input_schema`：
    ```json
    {
      "type": "object",
      "properties": {
        "input": {
          "type": "string",
          "description": "The raw text input for this custom tool."
        }
      },
      "required": ["input"]
    }
    ```
  - 保留原有 `name`、`description`（确保 Anthropic / OpenAI Chat / Gemini 上游都收到合法的对象 schema，不因缺失 `input_schema` 被 400 拒绝）。
- `tool_choice` 为 `{"type": "custom", "name": "..."}` 时，在 `toolChoiceToAnthropic`、`toolChoiceToOpenAIChat`、`toolChoiceToResponses`、`geminiToolChoiceChecked` 中同步支持，映射到目标协议的指定工具选择。

### 2.2 请求历史项解析（`FromOpenAIResponses`）
- **`custom_tool_call` → canonical `tool_use`**：
  - 支持可选 `namespace` 字段按 `owners` 展平为扁平名（与 `function_call` 同口径）。
  - `input` 字段：若为 `string`（Responses 规范标准类型），包装为 `map[string]any{"input": text}`；若缺失/nil，包装为 `map[string]any{"input": ""}`；若已为 `map[string]any`，原样保留。
  - 追加为 assistant 消息中的 `{"type": "tool_use", "id": call_id, "name": name, "input": ...}`。
- **`custom_tool_call_output` → canonical `tool_result`**：
  - 复用 `normalizeResponsesToolOutput(item["output"])` 处理 string 或内容块数组。
  - 追加为 user 消息中的 `{"type": "tool_result", "tool_use_id": call_id, "content": content}`。

### 2.3 响应侧还原（跨协议上游 → `openai-responses` 客户端）
仅在**跨格式转换**（`!IsPassthrough(providerFormat, clientFormat)`）且 `clientFormat == "openai-responses"` 且 `len(CustomTools) > 0` 时启用，同格式透传不介入。

- **解包规则 (`unpackCustomToolInput`)**：
  - 解析 `arguments` JSON 字符串：若为 JSON 对象且含字符串字段 `"input"`，取该字符串；否则若对象仅有一个字符串字段，取该值；其他情况兜底保留原始 `arguments` 字符串，避免因上游模型偶尔不守 schema 导致整条响应作废。
- **非流式还原 (`RestoreCustomToolCalls(value any, customTools map[string]bool) bool`)**：
  - 递归查找 `type == "function_call"` 且 `customTools[name]` 命中的 item，原地改写为：
    - `type: "custom_tool_call"`
    - `input: <解包后的字符串>`
    - 删除 `arguments` 字段
  - 执行顺序：在 `RestoreNamespacedCalls` **之前**调用（此时 `name` 仍为扁平名），且 `RestoreNamespacedCalls` 同步支持 `type == "custom_tool_call"`。
  - `SynthesizeSSE`（用于 `ForceNonStream` 合成 SSE）新增 `case "custom_tool_call"`，产出 `response.output_item.added` → `response.custom_tool_call_input.delta` → `response.custom_tool_call_input.done` → `response.output_item.done`。
- **流式还原 (`WithCustomToolRestore(inner StreamTransformer, customTools map[string]bool) StreamTransformer`)**：
  - 装饰器位于 `WithNamespaceRestore` 内层（`WithNamespaceRestore(WithCustomToolRestore(transform, opts.CustomTools), opts.ToolNamespaces)`）。
  - 对命中 `customTools[name]` 的 `function_call` 输出项：
    1. `response.output_item.added`：改写为 `type: "custom_tool_call"`、`input: ""`（删 `arguments`）并下发，登记该 `item_id` / `output_index`。
    2. `response.function_call_arguments.delta`：缓冲原始 JSON 片段，避免转义字符跨 chunk 切分出错。
    3. `response.function_call_arguments.done`：解包完整 `input`，输出 `response.custom_tool_call_input.delta`（非空时）与 `response.custom_tool_call_input.done`。
    4. `response.output_item.done` 与 `response.completed` / `response.incomplete`：改写对应 item 为 `custom_tool_call` + `input`（删 `arguments`）。
  - 完整转发 `Err()` / `Completed()` / `Failure()` / `Abort()`，并在 `IsPassthroughTransformer` 中支持剥开装饰器。

### 2.4 反向兼容（`openai-responses` 上游 → Anthropic / OpenAI Chat 客户端）
- 非流式 `parseResponsesOutput` 新增 `case "custom_tool_call"`，将自由文本 `input` 包装为 `{"input": ...}` JSON 字符串写入 `toolCalls`。
- 流式 `responsesToChat` 与 `responsesToAnthropic` 新增对 `custom_tool_call` 项及 `response.custom_tool_call_input.delta` / `response.custom_tool_call_input.done` 的支持，在 `output_item.done` 或 `input.done` 时以合法 JSON 对象 `{"input": ...}` 输出参数。

## 3. 模块与接口边界

| 模块 | 导出/改动点 |
|---|---|
| `internal/converter/converter.go` | `Internal.CustomTools map[string]bool`；`normalizeResponsesTools`；`FromOpenAIResponses`；`toolChoiceTo*` |
| `internal/converter/custom_tool.go` | `RestoreCustomToolCalls`、`WithCustomToolRestore`、`unpackCustomToolInput` |
| `internal/converter/namespace.go` | `rewriteNamespacedCalls` / `RestoreNamespacedCalls` 同步支持 `custom_tool_call` |
| `internal/converter/gemini.go` | `geminiToolChoiceChecked` 支持 `type: "custom"` |
| `internal/converter/response.go` / `stream.go` / `synthesize_sse.go` | 反向解析与 SSE 合成支持 `custom_tool_call` |
| `internal/proxy/proxy.go` | `Options.CustomTools`；非流式与流式跨格式路径接入还原 |
| `cmd/gateway/main.go` | `forwardAttempt` 透传 `CustomTools: in.internal.CustomTools` |

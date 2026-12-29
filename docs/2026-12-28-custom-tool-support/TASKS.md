> 实现方：Claude（文档模式）

# 任务清单：支持 Responses `custom` 工具与 `custom_tool_call` 跨协议双向转换

> 设计说明见同目录 `DESIGN.md`。
> 2026-12-29 调整说明：修正实现方头部为文档模式，并将设计补全为跨协议（Anthropic / OpenAI Chat / Gemini）完整双向支持与流式/非流式还原，覆盖 `r00293`–`r00298` 故障转移到 `znrx`（`anthropic`）的真实场景。

## 验收记录

2026-12-29 本机 Go 工具链实跑全绿：
- `gofmt -l ./cmd ./internal`：无未格式化文件；
- `git diff --check`：exit=0；
- `go vet ./...`：exit=0；
- `go test -count=1 ./...`：全部测试包通过；
- `go test -race ./internal/converter ./internal/proxy ./cmd/gateway`：3 个核心改动包竞态检测全部通过。

## Wave 1：核心转换与代理接线（T1 与 T2 按约定接口并行）

- [x] **T1 converter 请求解析、工具 schema 包装、响应还原与反向兼容** | P0 | 0.8h | 无
  - 涉及文件：`internal/converter/converter.go`、`internal/converter/custom_tool.go`、`internal/converter/namespace.go`、`internal/converter/gemini.go`、`internal/converter/response.go`、`internal/converter/stream.go`、`internal/converter/synthesize_sse.go`、`internal/converter/custom_tool_test.go`
  - 要点：
    1. `Internal` 新增 `CustomTools map[string]bool`；`normalizeResponsesTools` 为 `type: "custom"` 补齐 `input_schema`（`{"type":"object","properties":{"input":{"type":"string",...}},"required":["input"]}`）并记录工具名集合；
    2. `FromOpenAIResponses` 解析 `custom_tool_call`（包装 `input` 字符串为 `{"input": ...}`，支持 `namespace` 展平）与 `custom_tool_call_output`（复用 `normalizeResponsesToolOutput`）；
    3. `toolChoiceToAnthropic` / `toolChoiceToOpenAIChat` / `toolChoiceToResponses` / `geminiToolChoiceChecked` 支持 `{"type": "custom", "name": "..."}`；
    4. 新增 `internal/converter/custom_tool.go`，实现 `RestoreCustomToolCalls` 与 `WithCustomToolRestore` 装饰器（含 `Err/Completed/Failure/Abort` 转发与 `IsPassthroughTransformer` 解包）；`RestoreNamespacedCalls` / `rewriteNamespacedCalls` 同步支持 `custom_tool_call`；`SynthesizeSSE` 支持 `custom_tool_call`；
    5. 反向路径 `parseResponsesOutput`、`responsesToChat`、`responsesToAnthropic` 支持 `custom_tool_call` 与 `response.custom_tool_call_input.delta/.done`；
    6. 新增 `internal/converter/custom_tool_test.go` 覆盖上述全部单元场景。

- [x] **T2 proxy / gateway 接线与端到端故障转移回归测试** | P0 | 0.5h | 接口契约对齐 T1
  - 涉及文件：`internal/proxy/proxy.go`、`cmd/gateway/main.go`、`cmd/gateway/failover_test.go`
  - 要点：
    1. `proxy.Options` 新增 `CustomTools map[string]bool`，`cmd/gateway/main.go` 透传 `in.internal.CustomTools`；
    2. `proxy.go` 在跨格式转换且 `ClientFormat == "openai-responses"` 时，非流式调用 `converter.RestoreCustomToolCalls`（在 `RestoreNamespacedCalls` 之前），流式套用 `converter.WithCustomToolRestore`（在 `WithNamespaceRestore` 内层）；同格式透传不介入；
    3. 在 `cmd/gateway/failover_test.go` 新增端到端测试：复现 `r00293` 场景（Responses 客户端携带 `custom` 工具及多轮 `custom_tool_call` / `custom_tool_call_output` 历史，候选 1 同格式 503 后故障转移到 Anthropic 候选），同时覆盖流式与非流式响应中 `custom_tool_call` 还原。

## Wave 2：全量验证与收尾

- [x] **T3 本机 Go 全量验证与代码复核** | P0 | 0.2h | T1, T2
  - 要点：运行 `gofmt -l ./cmd ./internal`、`go vet ./...`、`go test ./...`、`go test -race ./internal/converter ./internal/proxy ./cmd/gateway`，确认全部通过并更新本清单勾选状态。

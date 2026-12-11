> 实现方：Claude（文档模式）

# 任务清单：四协议互转兼容性加固（Chat / Responses / Anthropic / Gemini）

> 设计说明见同目录 `DESIGN.md`；P2 远期项已登记在 `TODO-review.md` 与 `DESIGN.md` 第 5 节，不纳入本轮实现范围。

## 验收记录

2026-12-12 主控在 `ai-gateway-dev-verify` 容器实跑：
- `golang:1.27-alpine`：`gofmt -w ./cmd ./internal`、`go vet ./...`、`go test ./...` 全量 19 个测试包 exit=0；
- `golang:1.27`：`go test -race ./internal/converter ./internal/proxy ./cmd/gateway` exit=0；
- 调整记录：`FromOpenAIChat` 同步改为仅提升开头连续 `system` 消息以与 `hoistInstructionMessages` 一致；`gemini_schema_regression_test.go` 的 `TestGeminiSchemaRefSiblingProperties` 拆分为两次调用分别验证 `tools` 与无 `tools` 时的 `responseSchema`（对齐 T3-2 互斥约束）。

## Wave 1：P0 核心请求与响应兼容性修复

- [x] **T1 Chat / Responses 工具与参数 P0 修复** | P0 | 0.5h | 无
  - 涉及文件：`internal/converter/converter.go`、`internal/converter/converter_test.go`
  - 要点：
    1. `canonicalToolsToOpenAIResponses` 在源工具未显式声明 `strict` 时默认补写 `"strict": false`，保留显式值；
    2. `FromOpenAIChat` 在 `max_tokens` 缺失时回退读取 `max_completion_tokens`；
    3. `ToOpenAIChatBody` 补齐 `tool_choice`（含 Anthropic `any→required`、`tool→function` 及 Responses 扁平 `function`）与 `parallel_tool_calls`（含 `disable_parallel_tool_use`）映射，并在 `validateOpenAIChatTargetExtras` 校验。

- [x] **T2 Anthropic 请求规范化与 Prompt Cache 前缀保护** | P0 | 0.6h | 无
  - 涉及文件：`internal/converter/converter.go`、`internal/converter/gemini.go`、`internal/converter/converter_test.go`、`internal/converter/gemini_test.go`
  - 要点：
    1. `hoistInstructionMessages` 改为仅提升开头连续 `system`/`developer` 消息；中途指令消息在 Chat 原位保留为 `system`，在 Anthropic/Gemini 原位降级为 `user` 消息；
    2. `ToAnthropicBody` 剥离空 `{"type":"text","text":""}` 块并合并相邻同角色消息，避免 Anthropic 400。

- [x] **T3 Gemini 请求/响应 P0 兼容修复** | P0 | 0.7h | T2
  - 涉及文件：`internal/converter/gemini.go`、`internal/converter/gemini_response.go`、`internal/converter/gemini_test.go`、`internal/converter/gemini_stream_test.go`
  - 要点：
    1. `geminiContents` 将 `user` 消息里与 `functionResponse` 混排的普通 `text`/媒体拆分为独立后续 `user` content；
    2. `ToGeminiBody` 在存在 `tools` 时跳过 `responseMimeType`/`responseSchema`，并清理 `validateGeminiTargetExtras` 重复的 `extra["text"]` 校验；
    3. `validateGeminiTargetMessages` 与 `geminiContents` 支持 `tool_result` 中的 `document` 块（`text` 提取文本，base64 如 PDF 作为同级 `inlineData`）；
    4. `geminiFinish` 优先判断 `MAX_TOKENS` 与安全拦截，不再被 `hasTools` 覆盖。

## Wave 2：P1 思考档位、Usage 守恒与错误码对齐

- [x] **T4 四协议双向思考 / 推理档位映射** | P1 | 0.7h | T1, T3
  - 涉及文件：`internal/converter/converter.go`、`internal/converter/gemini.go`、`internal/converter/converter_test.go`、`internal/converter/gemini_test.go`
  - 要点：
    1. Anthropic `thinking`（`disabled`/`enabled`/`adaptive`）+ `output_config.effort` → Chat `reasoning_effort` 与 Responses `reasoning.effort`（`disabled→none`、`max→xhigh`）；
    2. Chat `reasoning_effort` / Responses `reasoning.effort` → Anthropic `thinking` + `output_config.effort`（`none→disabled`、`xhigh→max`、`minimal→low`）；
    3. Gemini 放行 `xhigh`/`max` 并降级映射到 `thinkingLevel: "HIGH"`。

- [x] **T5 全链路 Usage 缓存三桶守恒** | P1 | 0.6h | 无
  - 涉及文件：`internal/converter/response.go`、`internal/converter/stream.go`、`internal/converter/gemini_response.go`、`internal/converter/gemini_stream.go` 及对应 `*_test.go`
  - 要点：
    1. 非流式 Chat/Responses/Gemini → Anthropic 与流式 Gemini → Anthropic：从 `input_tokens` 扣除缓存命中（含 DeepSeek `prompt_cache_hit_tokens` 兜底），写入 `cache_read_input_tokens` / `cache_creation_input_tokens`；
    2. 非流式与流式 Anthropic → Chat/Responses：将 `cache_read_input_tokens + cache_creation_input_tokens` 加回 `prompt_tokens` / `input_tokens`，并写入 `*_tokens_details.cached_tokens`。

- [x] **T6 第三方 Chat 思考形态、Responses `content_filter` 与错误码归一化** | P1 | 0.6h | T5
  - 涉及文件：`internal/converter/response.go`、`internal/converter/stream.go`、`internal/converter/upstream_error.go`、`internal/proxy/preread.go` 及对应 `*_test.go`
  - 要点：
    1. 非流式 Responses → Chat 按 `incomplete_details.reason == "content_filter"` 输出 `finish_reason: "content_filter"`；
    2. Chat 响应兼容 `reasoning` 字段与首段 `<think>`/`<thinking>` 标签拆分；
    3. Gemini 上下文超限错误（`"input token count exceeds the maximum number of tokens allowed"`）归一化错误码为 `context_length_exceeded`（HTTP 400）。

## Wave 3：全量验证

- [x] **T7 容器内全量验证（gofmt / go vet / go test / go test -race）** | P0 | 0.3h | T1–T6
  - 要点：在 Docker 容器 `ai-gateway-dev-verify` 中运行 `gofmt`、`go vet ./...`、`go test ./...`（`golang:1.27-alpine`）及 `go test -race ./...`（`golang:1.27`），确认全绿后更新本清单验收记录与勾选状态。

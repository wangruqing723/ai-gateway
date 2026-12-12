# 设计说明：路由候选独立关闭上游流式（`Target.disableStream`）

## 1. 背景与目标

部分上游中转站的流式端点存在协议缺陷（例如 `anyrouter` 的 Gemini `:streamGenerateContent` 返回 `HTTP 200` 但响应体为 0 字节空流），而同一模型的非流式端点（`:generateContent`）完全正常。

目标：在路由候选（`Target`）上新增两态配置 `disableStream`（默认 `false`，省略即跟随客户端）。当客户端发起 `stream: true` 请求且命中的候选配置了 `disableStream: true` 时：
- 网关向上游发出**非流式请求**；
- 收到完整上游 JSON 并完成既有协议转换与 namespace 还原后，由网关**合成为合规的 SSE 事件流**回写给客户端；
- 客户端无感知，不触发流断重发；同时上游响应未完成前尚未向客户端提交响应头，上游报错仍可正常参与 `failover` / `localRetry`。

## 2. 配置模型与校验

### 2.1 字段定义（`internal/config/config.go`）

- `Target` 新增：
  ```go
  // DisableStream 为 true 时，该候选向上游强制发起非流式请求；
  // 客户端为 stream=true 时由网关将完整 JSON 响应合成为合规 SSE 回写。
  // 省略/false 表示跟随客户端请求（默认）。
  DisableStream bool `yaml:"disableStream,omitempty" json:"disableStream,omitempty"`
  ```
- 零值语义：`false` 与省略等价，`yaml:"disableStream,omitempty"` 确保未配置时不污染既有配置文件。
- 校验规则（`validate` 遍历 `route.Targets` 处）：
  - 若目标 `provider.AuthType == "chatgptOAuth"` 且 `t.DisableStream == true`，校验直接报错拒绝（ChatGPT Codex 端点上游只接受流式请求，不可与强制非流式同用）。
- `config.example.yaml`：在多候选 `targets` 示例中补充 `disableStream` 说明注释。

### 2.2 路由候选传递（`internal/router/router.go`）

- `router.Candidate` 新增 `DisableStream bool`。
- `buildCandidate` 将 `target.DisableStream` 透传到 `Candidate.DisableStream`。

## 3. 请求构建与转发语义

### 3.1 上游流式开关与超时（`cmd/gateway/main.go`）

在 `forwardAttempt` 中区分两个布尔量：
- `clientStreaming := in.internal.Stream`（客户端期望的响应形态）
- `upstreamStreaming := clientStreaming && !in.candidate.DisableStream`（实际发往上游的请求形态）

行为变化：
1. **上游请求体**：
   - 当 `clientStreaming && !upstreamStreaming`（即强制非流式生效）时：
     - 对 `anthropic` / `openai` / `openai-responses`（含同格式透传与跨格式转换）：在序列化前将 `upstreamMap["stream"] = false`；
     - 对 `gemini`：请求体本身不含 `stream` 字段，由 `proxy.Forward` 根据 `UpstreamStreaming=false` 选择 `:generateContent` 端点。
2. **超时档位**：
   - `forwardAttemptTimeoutsForMode` 按 `upstreamStreaming` 选择超时（即强制非流式时使用非流式整体超时 `Timeout` / `DirectTimeoutNoStream`，并同样遵守候选的 `timeoutMode: client`）。
3. **传给 `proxy.Forward` 的 `Options`**：
   - 保留 `IsStreaming: clientStreaming`（或新增 `UpstreamStreaming *bool` / `ForceNonStream bool` 字段）。为避免改动现有 60+ 处 `proxy.Options{IsStreaming: ...}` 调用点，采用 **`ForceNonStream bool`**（默认 `false`）：
     - 上游实际是否走流式：`upstreamStreaming := opts.IsStreaming && !opts.ForceNonStream`；
     - 客户端是否需要 SSE：`opts.IsStreaming`。
4. **首字耗时与日志**：
   - `reqLog.Stream` 继续记录客户端请求是否为流式（`in.internal.Stream`）；
   - 合成 SSE 写出时同样触发 `OnResponseStarted` 与 `OnFirstByte`，指标口径保持一致。

### 3.2 代理层响应回写（`internal/proxy/proxy.go`）

- `Forward` 中分支判断改用 `upstreamStreaming := opts.IsStreaming && !opts.ForceNonStream`：
  - `upstreamStreaming == true`：沿用现有流式 URL、Header 超时与 `handleStream`。
  - `upstreamStreaming == false`：走现有非流式 URL（如 Gemini `:generateContent`）、整体超时与 `handleResponse`。
- `handleResponse` 在完成上游 JSON 读取、解析、格式转换（`Convert*ResponseChecked`）与 `RestoreNamespacedCalls` 之后：
  - 若 `!opts.IsStreaming`：维持原有 JSON 响应回写。
  - 若 `opts.IsStreaming`（即 `ForceNonStream == true` 导致的「上游非流式 → 客户端流式」）：
    - 调用 `converter.SynthesizeSSE(result, opts.ClientFormat)` 生成完整 SSE 事件序列；
    - 设置标准 SSE 响应头（`Content-Type: text/event-stream; charset=utf-8`、`Cache-Control: no-cache`、`Connection: keep-alive`、`X-Accel-Buffering: no`）；
    - `markResponseStarted(opts)` → 写入 `200 OK` → 按块写出事件并 `Flush` → 触发 `OnFirstByte`、`opts.responseCompleted = true`。

### 3.3 非流式响应合成 SSE（`internal/converter/synthesize_sse.go`）

新增纯函数 `SynthesizeSSE(resp map[string]any, clientFormat string) []string`，覆盖三种客户端协议：

1. **Anthropic (`anthropic`)**
   - `message_start`（`content: []`、`stop_reason: nil`、携带输入/缓存 usage，output 置 0）
   - 遍历 `resp["content"]`（每个块按 index 递增）：
     - `text`：`content_block_start` → `content_block_delta` (`text_delta`) → `content_block_stop`
     - `thinking`：`content_block_start`（`thinking: ""`）→ 若有 `thinking` 文本发 `thinking_delta` → 若有 `signature` 发 `signature_delta` → `content_block_stop`
     - `redacted_thinking`：`content_block_start`（保留 `data`）→ `content_block_stop`
     - `tool_use`：`content_block_start`（`id`/`name`/`input: {}`）→ `content_block_delta` (`input_json_delta`，JSON 序列化 `input`) → `content_block_stop`
     - 其他未知块类型：保底 `content_block_start`（原样块）→ `content_block_stop`
   - `message_delta`（`stop_reason`、`stop_sequence`、`usage`）
   - `message_stop`

2. **OpenAI Chat (`openai-chat`)**
   - 从 `choices[0]` 读取 `message` 与 `finish_reason`；
   - 首帧 role chunk（`delta: {"role": "assistant"}`）；
   - 若有 `reasoning_content` / `reasoning`：发 `delta: {"reasoning_content": ...}`；
   - 若有非空 `content` 字符串：发 `delta: {"content": ...}`；
   - 若有 `tool_calls`：逐项发 `delta: {"tool_calls": [{"index": i, "id": ..., "type": "function", "function": {"name": ..., "arguments": ...}}]}`；
   - 终态帧：`delta: {}` + `finish_reason`；
   - 若有 `usage`：发带 `usage`、`choices: []` 的 chunk；
   - `data: [DONE]\n\n`。

3. **OpenAI Responses (`openai-responses`)**
   - 按递增 `sequence_number` 发出：
     - `response.created`（`status: "in_progress"`, `output: []`）
     - `response.in_progress`
     - 遍历 `resp["output"]`（按 `output_index`）：
       - `message`：`response.output_item.added` → 遍历 `content` 发 `response.content_part.added` / `response.output_text.delta` / `response.output_text.done` / `response.content_part.done` → `response.output_item.done`
       - `reasoning`：`response.output_item.added` → 若有 summary 文本发 `response.reasoning_summary_part.added` / `response.reasoning_summary_text.delta` / `response.reasoning_summary_text.done` / `response.reasoning_summary_part.done` → `response.output_item.done`
       - `function_call`：`response.output_item.added` → `response.function_call_arguments.delta` → `response.function_call_arguments.done` → `response.output_item.done`
       - 其他 item：`response.output_item.added` → `response.output_item.done`
     - 终态事件：按 `resp["status"]` 发 `response.completed` 或 `response.incomplete`（携带完整 `resp` 对象）。

## 4. 前端管理界面（`cmd/gateway/web/src/`）

沿用 `inheritProviderHeaders` / `inheritProviderBody` 的目标级字段接入方式，保证单目标/多目标编辑、浮动快捷编辑面板、配置规范化、保存 payload、YAML 预览五处完全一致：

1. `00-state.js.part`：`candidatePopover` 新增 `disableStream: false`。
2. `02-config-normalize.js.part`：规范化 `target.disableStream`（仅 `=== true` 时保留）。
3. `10-preview-yaml.js.part`：仅 `t.disableStream` 为真时输出 `disableStream: true`。
4. `12-routes.js.part`：
   - `newRouteTarget`、路由编辑初始化/复制、保存 payload 接入 `disableStream`；
   - `flattenTarget` 判定增加 `&& !targets[0].disableStream`（避免单目标配置了 `disableStream: true` 时被扁平化成 `provider + model` 而丢字段）；
   - 浮动快捷编辑面板（`candidatePopover` 打开/重置/提交）同步接入 `disableStream`；
   - 若所选 Provider 为 `chatgptOAuth`，前端禁用该勾选框并给出提示文案，提交时自动置 `false`。
5. `src/index.template.html`：
   - 路由编辑弹窗的候选配置区 + 浮动快捷编辑面板中新增「强制非流式（上游关闭流式）」勾选框与简明说明；
   - 候选卡片摘要处当 `disableStream === true` 时展示轻量徽章（如 `非流式`），方便一眼识别。
6. 运行 `go run ./cmd/webbuild` 重建 `cmd/gateway/web/index.html` 并执行 `-check` 校验。

# 新增谷歌 Gemini 上游协议设计文档

> 日期：2026-12-02  
> 关联领域术语：[CONTEXT.md](../../CONTEXT.md)  
> 关联 ADR：[0002-gemini-thought-signature-caching.md](../adr/0002-gemini-thought-signature-caching.md)、[0003-gemini-tool-parameters-sanitization.md](../adr/0003-gemini-tool-parameters-sanitization.md)

## 1. 背景与目标

`ai-gateway` 当前支持三种上游 Provider 协议：`anthropic`、`openai`、`openai-responses`。本次新增第四种上游 Provider 协议 `gemini`，面向 **Gemini Developer API**（Google AI Studio 形态及同形态第三方中转），让现有三大客户端入口（`/v1/messages`、`/v1/chat/completions`、`/v1/responses`）均可透明路由并转换转发到 Gemini 原生上游。

### 范围边界

- **纳入范围**：
  - `providers.<name>.format: gemini` 及全套配置校验、热重载、迁移兼容；
  - 3×1 跨协议请求/非流式响应/流式 SSE 转换（Anthropic / OpenAI Chat / OpenAI Responses ↔ Gemini Developer API）；
  - Gemini 原生 URL 拼装、`x-goog-api-key` 鉴权、多 Key 切换、熔断、队列、上下文窗口与 `maxTokens` 裁决、流式预读与错误溯源；
  - 配套设施：`GET /api/providers/models` 分页拉取与过滤、`internal/providerhealth` 健康检测、`route.vision` 原生识图、顶层 `globalUserAgent` / `globalUserAgentEnabled` / `globalUpstreamExtras` 的 `gemini` 分栏、Web 配置界面与调试控制台。
- **明确排除**：
  - 不新增 Gemini 客户端入口端点（不提供 `/v1beta/models/...` 接入，不实现 Gemini→Anthropic/OpenAI 反向转换）；
  - 不纳入 Vertex AI（GCP OAuth2 / project / location）。

## 2. 协议与端点规范

### 2.1 BaseURL 与端点拼装

新增导出函数 `proxy.BuildGeminiBaseURL(baseURL string) string`，供 `proxy`、`providerhealth`、`vision`、`cmd/gateway` 统一调用：

1. 若 `baseURL` 不以 `http://` 或 `https://` 开头，补 `https://`；
2. 去掉末尾全部 `/`；
3. 若末尾已包含 `/v1`、`/v1beta` 或 `/v1alpha`（精确后缀段匹配，不误伤 `/v10` 等），原样保留；否则追加 `/v1beta`。

各出网路径基于 `geminiBase := proxy.BuildGeminiBaseURL(p.BaseURL)` 拼接：
- **非流式转发**：`POST {geminiBase}/models/{escapedModel}:generateContent`
- **流式转发**：`POST {geminiBase}/models/{escapedModel}:streamGenerateContent?alt=sse`
- **模型列表查询**：`GET {geminiBase}/models`（翻页带 `?pageToken=...`，单次调用上限 5 页，共用 10s 预算）
- **健康检测**：`GET {geminiBase}/models?pageSize=1`
- **视觉识图**：`POST {geminiBase}/models/{escapedModel}:generateContent`

模型名规范化：若 `targetModel` 已带 `models/` 前缀，自动 `strings.TrimPrefix(targetModel, "models/")` 后再做 `url.PathEscape`，避免拼出 `models/models/...`。

### 2.2 鉴权与脱敏

- `proxy.SetUpstreamAuthHeaders(h, "gemini", apiKey)`：**仅设置 `x-goog-api-key: <apiKey>`**（当 `apiKey != ""` 时写入，绝不写入 `Authorization: Bearer`，避免被 Google 官方当作无效 OAuth2 Token 拒收；也不拼入 URL query `?key=`，避免密钥泄露进日志/调试台 URL）。
- 单值模式 `provider.apiKey` 留空时，沿用 `router.ResolveAPIKey` 从客户端 `x-api-key` 或 `Authorization: Bearer` 提取密钥后写入上游 `x-goog-api-key`。
- `internal/config`：`extraHeaderBlocklist` 新增 `"x-goog-api-key"`；
- `cmd/gateway/debug_console.go` 与 `internal/proxy/diagnostic.go` / `cmd/gateway/main.go`：将 `x-goog-api-key` 纳入敏感头脱敏清单。

## 3. 配置与扩展合并

### 3.1 `internal/config`

- `Provider.Format` 合法值扩展为：`anthropic`、`openai`、`openai-responses`、`gemini`；
- `Provider.AuthType == "chatgptOAuth"` 仍严格限定仅允许 `openai-responses`；
- `GlobalUserAgents`、`GlobalUserAgentEnablement`、`GlobalUpstreamExtras` 均新增 `Gemini` 字段（yaml/json 标签均为 `"gemini,omitempty"`）；
  - `GlobalUserAgents.UnmarshalYAML` 保留旧单字符串迁移逻辑（同步填 4 个格式字段）并接受 `gemini` 键；
- `extraHeaderBlocklist` 新增 `"x-goog-api-key"`；
- `extraBodyBlocklist` 新增 `"contents"`；
- 新增嵌套保护校验：在 `validateExtraBody` 中，若键为 `generationConfig` 且值为 map，拦截其中的 `maxOutputTokens`（大小写不敏感匹配 `maxoutputtokens`），禁止绕过网关的 `maxTokens` / `contextWindow` 裁决。

### 3.2 `ApplyExtraBody` 对 `generationConfig` 的合并

`proxy.ApplyExtraBody(body, extra)` 保持原有顶层浅合并语义，并增加一条确定性规则：
- 当键为 `generationConfig` 且 `extra["generationConfig"]` 为 `map[string]any` 时：
  - 若 `body["generationConfig"]` 已是 `map[string]any`，拷贝/复用该 map 做**键级浅合并**（只追加或覆盖指定子键，不覆盖网关已生成的其他键如 `maxOutputTokens`、`temperature`）；
  - 合并时跳过受保护子键 `maxOutputTokens`（大小写不敏感）；
  - 若 `body["generationConfig"]` 不存在则新建 map 后写入非保护子键。

### 3.3 `maxTokens` 与 `contextWindow`

`internal/converter` 中的 `OverrideMaxTokens`、`EnsureMaxTokens`、`LimitMaxTokens` 对 `"gemini"` 统一读写 `body["generationConfig"].(map[string]any)["maxOutputTokens"]`（若 `generationConfig` 尚未创建则自动初始化）。

## 4. 协议转换设计（`internal/converter`）

### 4.1 兼容校验（`ValidateTargetCompatibility(in, "gemini")`）

沿用严格无损边界：
- 拒绝 Responses 会话状态字段：`previous_response_id`、`store`（真值）、`conversation`、`background`、`approval_request_id`；
- 拒绝 Gemini 无法等价表达的采样/输出字段：`n`（非 1）、`logit_bias`、`prediction`、`modalities`、`audio`、`logprobs`、`top_logprobs`；
- 校验 `messages` 中的块类型（文本、base64 图片、tool_use、tool_result、thinking 忽略；拒绝含 `url` 图片块在对话透传中无法表达时报明确错误，除非已由 `route.vision` 翻译为文本；拒绝未知/服务端内置工具块）；
- 校验 `reasoning`、`text`/`response_format`、`tool_choice` 合法性；
- 安全忽略无损辅助字段：`metadata`、`parallel_tool_calls`、`user`。

### 4.2 请求转换（`ToGeminiBody` / `ToGeminiBodyChecked`）

- **System**：`hoistInstructionMessages(in.Messages, in.System)` 合并 `system`/`developer` 文本 → `systemInstruction: {"parts": [{"text": ...}]}`。
- **Contents**：
  - `user` → role `"user"`；`assistant` → role `"model"`；
  - `text` 块 → `{"text": ...}`；
  - `image` 块（`source.type == "base64"`）→ `{"inlineData": {"mimeType": ..., "data": ...}}`；
  - `assistant` 中的 `tool_use` 块 → `{"functionCall": {"id": id, "name": name, "args": input}, "thoughtSignature": sig}`；
    - `sig` 查找策略：优先按 `tool_use.id` 从进程内 `ThoughtSignatureCache` 取出原签名；未命中时统一填 `GeminiThoughtSignatureBypass`（`"context_engineering_is_the_way_to_go"`）；
  - `user` 中的 `tool_result` 块 → `{"functionResponse": {"id": tool_use_id, "name": resolvedName, "response": {"result": contentOrError}}}`；
    - `resolvedName` 通过扫描前文 `assistant` 的 `tool_use` 建立 `tool_use_id → name` 映射反查；
    - 若 `tool_result.is_error == true`，以 `{"error": text}` 包装（否则 `{"result": text}`，若正文是 JSON 对象可直接按对象封装到 `response` 字段，避免二次转义）；
    - 若 `tool_result.content` 含 `image` 块，文本放 `functionResponse.response`，附带图片追加为同一 `user` content 的相邻 `inlineData` part（或同轮 user parts）；
  - 相邻同 role 的 `contents` 自动合并 `parts`，满足 Gemini 交替轮次要求。
- **Tools & ToolConfig**：
  - `in.Tools`（function 定义）→ `tools: [{"functionDeclarations": [{"name", "description", "parameters": SanitizeGeminiSchema(input_schema)}]}]`；
  - 仅当 `in.Tools != nil` 且非空时输出 `toolConfig`：
    - `auto` → `mode: "AUTO"`；
    - `required` / `any` → `mode: "ANY"`；
    - `none` → `mode: "NONE"`；
    - 指定函数名 → `mode: "ANY", allowedFunctionNames: [name]`。
- **GenerationConfig**：
  - `maxOutputTokens`: `in.MaxTokens`；
  - `temperature`、`topP`（`top_p`）、`topK`（`top_k`）、`stopSequences`（`stop_sequences` / `stop`）、`frequencyPenalty`（`frequency_penalty`）、`presencePenalty`（`presence_penalty`）；
  - 结构化输出：OpenAI `response_format` / Responses `text.format`：
    - `json_object` → `responseMimeType: "application/json"`；
    - `json_schema` → `responseMimeType: "application/json"`, `responseSchema: SanitizeGeminiSchema(schema)`；
  - 思考配置（`thinkingConfig`）：
    - Anthropic `thinking`: `{type: "enabled", budget_tokens: N}` → `thinkingConfig: {"includeThoughts": true, "thinkingBudget": N}`；`{type: "disabled"}` → `thinkingConfig: {"thinkingBudget": 0}`；`{type: "adaptive"}` → `thinkingConfig: {"includeThoughts": true}`；
    - OpenAI `reasoning_effort` / Responses `reasoning.effort`（`minimal`/`low`/`medium`/`high`）→ 映射为 `thinkingConfig: {"includeThoughts": true, "thinkingLevel": strings.ToUpper(effort)}`（其中 `minimal` 映射为 `"LOW"`，或 `none` 映射为 `thinkingBudget: 0`）。

### 4.3 Schema 清洗（`internal/converter/gemini_schema.go`）

`SanitizeGeminiSchema(raw any) map[string]any`：
1. 若存在顶层 `$defs` / `definitions`，建立局部定义表并递归展开内部 `#/$defs/...` / `#/definitions/...` 引用（带访问栈防循环递归）；
2. 将可空类型数组 `["string", "null"]` 规范化为 `type: "string", nullable: true`；
3. 将 `anyOf` / `oneOf` 中仅由 `[T, {type: "null"}]` 构成的分支化简为 `T + nullable: true`；
4. 保留 Gemini `Schema` 白名单关键字：`type`、`description`、`enum`、`nullable`、`format`（仅白名单兼容值如 `enum`/`date-time`）、`properties`、`required`、`items`、`minimum`、`maximum`、`minItems`、`maxItems`、`minLength`、`maxLength`、`anyOf`；
5. 移除 `$schema`、`$id`、`$defs`、`definitions`、`$ref`、`additionalProperties`、`const`（转为单元素 `enum`）、`default`、`title`、`examples`、`exclusiveMinimum`、`exclusiveMaximum`、`propertyNames`、`patternProperties` 等；
6. 若 `type == "object"` 且缺少 `properties`，补空对象 `{}` 或安全保留空声明（确保 `required` 仅保留在 `properties` 中存在的键）。

### 4.4 思维签名缓存（`internal/converter/thought_sig.go`）

- 导出常量 `GeminiThoughtSignatureBypass = "context_engineering_is_the_way_to_go"`；
- 进程内默认缓存实例 `defaultThoughtSigCache`（并发安全 `sync.Mutex` + 双向链表 LRU，容量 4096 条，TTL 2 小时）；
- 提供 `RememberThoughtSignature(callID, sig string)` 与 `LookupThoughtSignature(callID string) (string, bool)`（及包内测试辅助重置方法）；
- 响应与流式转换器在产出每个 `functionCall` 并确定客户端 `callID` 后，若该 part 带有非空 `thoughtSignature`，立即写入缓存；请求转换器在构造 `functionCall` 时优先查缓存，未命中则回填 `GeminiThoughtSignatureBypass`。

### 4.5 非流式响应转换（`internal/converter/gemini_response.go`）

`ConvertGeminiResponseChecked(data map[string]any, clientFormat, originalModel string) (map[string]any, error)`：
- 顶层含 `error` 对象 → 返回协议转换错误（附上游消息）；
- `candidates` 为空且 `promptFeedback.blockReason` 非空 → 返回明确错误（如 `Gemini 上游拦截了请求 (blockReason: SAFETY)`），不伪造空成功回答；
- 解析 `candidates[0]`：
  - `finishReason == "MALFORMED_FUNCTION_CALL"` → 返回上游响应异常错误；
  - 遍历 `content.parts`：
    - `part.thought == true` 的 `text` → 聚合为 `reasoning`；
    - 普通 `text` → 聚合为 `text`；
    - `functionCall` → 优先取 `functionCall.id`，为空时生成 `"call_" + shortID()`（Anthropic 侧转 `"toolu_" + shortID()`），将其 `thoughtSignature` 写入缓存；
  - 用量解析：`usageMetadata.promptTokenCount` → 输入 token，`candidatesTokenCount + thoughtsTokenCount`（若 `candidatesTokenCount` 缺省则用 `totalTokenCount - promptTokenCount`）→ 输出 token；
  - 终态映射：
    - 有 `functionCall` → Chat `tool_calls` / Anthropic `tool_use` / Responses `completed`；
    - `MAX_TOKENS` → Chat `length` / Anthropic `max_tokens` / Responses `incomplete`（`max_output_tokens`）；
    - `SAFETY` / `RECITATION` / `PROHIBITED_CONTENT` / `SPII` / `BLOCKLIST` → Chat `content_filter` / Anthropic `refusal` / Responses `incomplete`（`content_filter`）；
    - `STOP` 或其他 → Chat `stop` / Anthropic `end_turn` / Responses `completed`；
  - 思考输出策略：
    - OpenAI Chat → 非空时写 `message.reasoning_content`；
    - OpenAI Responses → 非空时生成 `{"type": "reasoning", "summary": [{"type": "summary_text", "text": ...}]}` output item；
    - Anthropic → 丢弃思考块，不伪造带假签名的 `thinking` 块。

### 4.6 流式响应转换（`internal/converter/gemini_stream.go`）

`NewStreamTransformer("gemini", clientFormat)` 返回对应的逐行 SSE 转换器：
- `geminiToChat`（输出 OpenAI Chat SSE chunks + `[DONE]`）
- `geminiToAnthropic`（输出 `message_start` / `content_block_*` / `message_delta` / `message_stop`）
- `geminiToResponses`（输出 `response.created` / `response.in_progress` / `response.output_item.*` / `response.content_part.*` / `response.output_text.delta` / `response.reasoning_summary_text.delta` / `response.function_call_arguments.*` / `response.completed` 或 `response.incomplete`）

流式关键细节：
- Gemini SSE 每帧以 `data: {...}` 推送，不含 `event:` 行也不含 `[DONE]`；最后一个带 `finishReason` 的帧同时携带最终 `usageMetadata`；
- `gemini` 转换器同样实现 `StreamError`、`StreamCompleted`、`StreamFailure`、`AbortStream` 接口，以及 `Finish()`（在流正常 EOF 但未收到 `finishReason` 时补发合规收尾或按异常中止处理）；
- 收到顶层 `error`、`promptFeedback.blockReason`（空 candidates）或 `finishReason == "MALFORMED_FUNCTION_CALL"` 时记录错误并通过 `Failure()` 输出客户端格式的流内错误事件；
- `functionCall` 到达时生成/保留 `callID`，记住 `thoughtSignature`，并一次性发射工具调用与序列化后的 `arguments`/`input`。

### 4.7 错误解析（`internal/converter/upstream_error.go`）

`ParseUpstreamError(data, "gemini")`：
- 识别 `{"error": {"code": 429, "message": "...", "status": "RESOURCE_EXHAUSTED"}}`；
- 当 `Type` 为空时取 `status` 字符串，`Code` 兼容字符串或整数转字符串，`Message` 取 `message`。

## 5. 转发、预读、健康检测与视觉识图

### 5.1 `internal/proxy`

- `Options` 新增 `TargetModel string`；
- `buildUpstreamURL(p, targetModel, isStreaming)` 根据 `p.Format == "gemini"` 使用 `BuildGeminiBaseURL` 拼装路径；
- `preread.go` 新增 `case "gemini"`：
  - 顶层 `error` 对象 → `geminiStreamError(obj, raw)`，优先按整数 `error.code`（400..599）设 `Status`，否则按 `error.status` 映射（`RESOURCE_EXHAUSTED`→429、`UNAVAILABLE`→503、`DEADLINE_EXCEEDED`→504、`INTERNAL`→500、`UNAUTHENTICATED`→401、`PERMISSION_DENIED`→403，其余默认 502）；
  - 若存在 `promptFeedback.blockReason` 且 `candidates` 为空 → 立即提交（交由流式转换器向客户端报告策略拦截，不触发故障转移或熔断）；
  - 仅当 `candidates` 含非空文本（含 `thought`）、`functionCall` 或 `finishReason` 时立即提交；否则暂留预读缓冲等待后续帧；
- `handleResponse` 新增 `opts.Provider.Format == "gemini"` 分支调用 `converter.ConvertGeminiResponseChecked`。

### 5.2 `internal/providerhealth`

- `modelsEndpointForProvider(p *config.Provider)`：当 `p.Format == "gemini"` 时返回 `proxy.BuildGeminiBaseURL(p.BaseURL) + "/models?pageSize=1"`；其余格式保持原有 `/v1/models`；
- 鉴权复用 `proxy.SetUpstreamAuthHeaders(req.Header, p.Format, p.APIKey)`，自动带 `x-goog-api-key`。

### 5.3 `internal/vision`

- `doRecognizeRequest` 按 `vision.Format` 分支：
  - `vision.Format == "gemini"`：
    - 仅接受 `source.type == "base64"` 图片块；收到 `url` 类型返回明确错误 `"Gemini 视觉接口不支持外部图片 URL，仅支持 base64 图片"`（由 `ClassifyFailure` 归类到 `图片格式/来源` 并触发软降级）；
    - 构建 Gemini `generateContent` 请求体：`contents` 含 `inlineData` + `visionPrompt`，`generationConfig: {"maxOutputTokens": 3000}`，合并 `extras.GlobalBody`（经 `proxy.ApplyExtraBody` 保护 `contents` / `maxOutputTokens`）；
    - URL 为 `proxy.BuildGeminiBaseURL(vision.BaseURL) + "/models/" + url.PathEscape(strings.TrimPrefix(visionModel, "models/")) + ":generateContent"`；
    - 鉴权头使用 `proxy.SetUpstreamAuthHeaders(req.Header, "gemini", apiKey)`；
    - 响应解析优先拼接 `candidates[0].content.parts` 中非 `thought` 文本，若全为思考块则兜底拼接 `thought` 文本；
  - 其余格式保持原有 OpenAI Chat 行为不变。
- `cmd/gateway/main.go` 调用 `s.translator.Translate` 时，根据 `vp.Format == "gemini"` 选择 `gemini` 的全局 UA/Headers/Body，其余仍选择 `openai`。

### 5.4 模型列表查询（`cmd/gateway/main.go`）

- `fetchUpstreamModelsOnce` 当 `p.Format == "gemini"` 时：
  - 请求 `GET {geminiBase}/models`（含 `x-goog-api-key`、UA、`extraHeaders`）；
  - 解析 `{"models": [{"name": "models/...", "supportedGenerationMethods": [...]}], "nextPageToken": "..."}`；
  - 过滤仅保留 `supportedGenerationMethods` 包含 `"generateContent"` 的模型，并剥离 `models/` 前缀；
  - 若 `nextPageToken` 非空，在共享 10s `ctx` 预算内继续翻页，最多 5 页，去重后返回。

## 6. Web 前端与调试控制台

- `cmd/gateway/web/src/app/00-state.js.part`、`02-config-normalize.js.part`、`07-nav-payload.js.part`、`10-preview-yaml.js.part`、`11-providers.js.part`、`cmd/gateway/web/src/index.template.html`：
  - 所有上游格式枚举数组扩展为 `['anthropic', 'openai', 'openai-responses', 'gemini']`；
  - Provider 列表快捷切换、Provider 弹窗格式选择新增 `Gemini`（`gemini`），徽标展示 `GEM`；
  - 选择 `gemini` 时 `baseUrl` placeholder 提示 `https://generativelanguage.googleapis.com`（可选带 `/v1beta`），认证方式不允许 `chatgptOAuth`；
  - 全局 UA、全局 UA 开关与全局上游扩展页签新增 `Gemini` 分栏；
  - 自定义请求头受保护提示与前端校验同步包含 `x-goog-api-key`；自定义请求体受保护提示与校验同步包含 `contents` 与 `generationConfig.maxOutputTokens`；
- 调试控制台后端 `cmd/gateway/debug_console.go` 的 `redactHeaders` 加入 `"x-goog-api-key"`；
- 使用 `go run ./cmd/webbuild` 重建 `cmd/gateway/web/index.html` 并以 `webbuild -check` 校验。

## 7. 验证策略

- 单元测试：覆盖 `internal/config`、`internal/converter`（请求、Schema 清洗、思维签名缓存与哨兵兜底、非流式响应、三路流式转换、安全拦截、错误解析）、`internal/proxy`（URL、鉴权头、`ApplyExtraBody`、`preread`、`Forward`）、`internal/providerhealth`、`internal/vision`；
- 集成测试（`cmd/gateway`）：端到端覆盖 3 种客户端格式流式/非流式转发到 Gemini mock 上游、多轮工具调用签名缓存与兜底、流内 429 切 Key / 故障转移、`models` 分页拉取与过滤、健康检测、调试控制台脱敏、视觉识图及 URL 软降级；
- 容器内全量验证：`gofmt`、`go vet ./...`、`go test ./...`、`go test -race ./...`、`webbuild -check`。

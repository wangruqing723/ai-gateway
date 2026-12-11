# 四协议互转兼容性加固设计（Chat / Responses / Anthropic / Gemini）

> 日期：2026-12-11
> 参考来源：OpenAI / Anthropic / Google Gemini 官方 API 文档，以及 `wei-shaw/sub2api`、`farion1231/cc-switch`、`yetone/magpie` 三个开源项目实践。

---

## 1. 背景与目标

`ai-gateway` 当前支持三种客户端入口（OpenAI Chat、OpenAI Responses、Anthropic Messages）与四种上游协议（含 Google Gemini Developer API）。排查 `r00253`–`r00255` 后，系统梳理了 4 协议互转矩阵中仍然存在的兼容性缺口。

本轮目标：
- **P0（消除 400 / 误判 / 工具调用破坏）**：修复工具 strict 严格化、`max_completion_tokens` 漏读、Anthropic 连续同角色与空文本块、Gemini `functionResponse` 混合 turn、`tools` 与 `responseMimeType` 冲突、`geminiFinish` 截断优先级、Gemini `tool_result` 中 `document` 支持。
- **P1（消除语义静默丢失与统计失真）**：补齐 `ToOpenAIChatBody` 的 `tool_choice`/`parallel_tool_calls`、四协议双向思考/推理档位映射、全链路（含非流式与 Gemini 流式）`usage` 缓存三桶守恒、仅提升开头连续 `system` 消息以保住 Prompt Cache、第三方 Chat 思考形态（`reasoning` 字段与首段 `<think>` 标签）、非流式 Responses `content_filter` 区分、以及跨协议错误码映射（含 Gemini 上下文超限映射为 `context_length_exceeded`）。
- **P2（暂不实现，记入待办）**：跨协议加密信封保留 Reasoning/Signature 状态、无状态上游模拟 `previous_response_id`、内置工具/grounding 映射、Gemini 客户端入口。已登记在 `TODO-review.md` 与本文第 5 节。

---

## 2. 关键设计决策

### 2.1 请求侧转换（`internal/converter/converter.go`、`gemini.go`）

1. **Responses 工具默认 `"strict": false`**
   - OpenAI Responses API 在省略 `strict` 时会尝试把 schema 规范化为 strict 模式，导致 Anthropic / 普通 Chat 工具的可选参数被强制要求输出。
   - 在 `canonicalToolsToOpenAIResponses` 中，若源工具未显式声明 `strict`，统一补写 `"strict": false`；显式声明了 `true`/`false` 则原样保留。

2. **`FromOpenAIChat` 兼容 `max_completion_tokens`**
   - 当 `body["max_tokens"]` 缺失时，回退读取 `body["max_completion_tokens"]`，再回退 `DefaultMaxTokens`。

3. **Anthropic 请求规范化：相邻同角色合并 + 空 `text` 块清洗**
   - `ToAnthropicBody` 产出 `messages` 前：
     - 剥离内容为空字符串的 `{"type":"text","text":""}` 块（若某条消息剥离后无任何有效块，丢弃该空消息；若整条消息列表为空仍保留原行为）；
     - 合并相邻相同 `role`（`user`+`user`、`assistant`+`assistant`）的消息块数组，满足 Anthropic 严格的角色交替要求。

4. **仅提升开头连续 `system`/`developer` 消息，保护 Prompt Cache**
   - 调整 `hoistInstructionMessages`：只提取位于消息序列**开头**的连续 `system`/`developer` 消息到顶层 `system` / `systemInstruction`。
   - 对话中途出现的 `system`/`developer` 消息留在原位：
     - **OpenAI Chat**：原位保留（转 `role: "system"`）；
     - **OpenAI Responses**：本就不走 hoist，继续原位转为 `role: "developer"`；
     - **Anthropic / Gemini**：原生不接受中途 `system`，在原位降级为 `role: "user"` 文本块（与相邻 `user` 消息按各自规则合并），避免改写顶层系统前缀破坏上游 Prompt Cache。

5. **`ToOpenAIChatBody` 补齐 `tool_choice` 与 `parallel_tool_calls`**
   - 新增 `toolChoiceToOpenAIChat`：将 Anthropic 的 `auto`/`any`/`none`/`{"type":"tool","name":x}` 及 Responses 的 `{"type":"function","name":x}` 统一映射为 Chat 格式（`auto`/`required`/`none`/`{"type":"function","function":{"name":x}}`），并在 `validateOpenAIChatTargetExtras` 校验合法性。
   - 仅在 `in.Tools != nil` 时写入 `tool_choice` 与 `parallel_tool_calls`（Anthropic 的 `tool_choice.disable_parallel_tool_use == true` 映射为 `parallel_tool_calls: false`）。

6. **四协议双向思考 / 推理档位映射**
   - **Anthropic → Chat / Responses**：
     - `thinking.type == "disabled"` → Chat `reasoning_effort: "none"` / Responses `reasoning: {"effort": "none"}`；
     - `thinking.type == "enabled"` 或 `"adaptive"`：优先读 `output_config.effort`（`max → xhigh`，`low/medium/high` 原样保留）；无 `output_config.effort` 时若 `enabled` 按 `budget_tokens` 映射档位（`<= 4096 → low`，`<= 16384 → medium`，`> 16384 → high`），`adaptive` 映射 `medium`。
   - **Chat / Responses → Anthropic**：
     - `reasoning_effort` / `reasoning.effort`：
       - `"none"` → `thinking: {"type": "disabled"}`；
       - `"minimal"` / `"low"` / `"medium"` / `"high"` / `"xhigh"` / `"max"` → `thinking: {"type": "adaptive"}` + `output_config: {"effort": <low|medium|high|max>}`（`minimal → low`，`xhigh → max`）。
   - **Chat / Responses → Gemini**：
     - `validateGeminiTargetExtras` 与 `geminiThinkingConfig` 放行 `"xhigh"` / `"max"` 并降级映射为 Gemini 的 `thinkingLevel: "HIGH"`（不直接报 400 拒绝）。

7. **Gemini 专项兼容修复（`internal/converter/gemini.go`）**
   - **`functionResponse` 独立 turn 拆分**：`user` 消息同时包含 `functionResponse` 与后续普通 `text` / 媒体时，先输出只含 `functionResponse` 的 `user` content，再将剩余 `text`/`inlineData` 拆成下一条 `user` content。
   - **有 `tools` 时不写 `responseMimeType` / `responseSchema`**：当 `ToGeminiBody` 中 `len(tools) > 0` 时跳过 `geminiResponseFormat`，避免 Gemini 400 冲突；同步删除 `validateGeminiTargetExtras` 中重复的 `extra["text"]` 检查。
   - **`tool_result` 支持 `document` 块**：`validateGeminiTargetMessages` 放行 `document`（`source.type == "text"` 或 `source.type == "base64"` 且非空 `media_type`/`data`）；`geminiContents` 将 `text` 文档拼接到 `functionResponse.response`，将 base64 文档（如 `application/pdf`）作为同级 `inlineData` 附在后续拆分 part 中。

### 2.2 响应与流式转换（`internal/converter/response.go`、`stream.go`、`gemini_response.go`、`gemini_stream.go`）

1. **全链路 `usage` 缓存三桶守恒**
   - 统一公式：`OpenAI/Gemini total_input == Anthropic(input_tokens + cache_read_input_tokens + cache_creation_input_tokens)`。
   - **非流式 Chat/Responses/Gemini → Anthropic** & **流式 Gemini → Anthropic**：扣除 `cached_tokens`（及 DeepSeek 的 `prompt_cache_hit_tokens` 兜底），写入 `cache_read_input_tokens` 与 `cache_creation_input_tokens`。
   - **非流式 & 流式 Anthropic → Chat/Responses**：将 `cache_read_input_tokens + cache_creation_input_tokens` 加回 `prompt_tokens` / `input_tokens`，并在 `prompt_tokens_details.cached_tokens` / `input_tokens_details.cached_tokens` 写入 `cache_read_input_tokens`。

2. **Gemini `geminiFinish` 截断优先级**
   - 先判 `MAX_TOKENS`（`length` / `max_tokens` / `incomplete:max_output_tokens`）与安全拦截（`SAFETY` 等 → `content_filter` / `refusal` / `incomplete:content_filter`），仅在正常结束（`STOP` / 空 / 其他）且 `hasTools` 时返回 `tool_calls` / `tool_use` / `completed`。

3. **非流式 Responses → Chat 区分 `content_filter`**
   - `parseResponsesOutput` 记录 `incompleteReason`（取自 `incomplete_details.reason`）；`responsesToOpenAIChatResponse` 当 `incompleteReason == "content_filter"` 时返回 `finish_reason: "content_filter"`，其余 `incomplete` 返回 `"length"`。

4. **第三方 Chat 上游思考形态兼容**
   - `openAIChatToAnthropicResponse` / `openAIChatToResponsesResponse` / 流式 `openAIToAnthropic` / `openAIToResponses`：
     - 除 `reasoning_content` 外，兼容 `message.reasoning` / `delta.reasoning` 文本字段；
     - 非流式正文首段若以 `<think>...</think>` 或 `<thinking>...</thinking>` 包裹，按目标协议拆分（Responses 进 `reasoning` item；Anthropic 剥离或丢弃避免无签名报错，保留后续回答正文）。

5. **跨协议错误码归一化（`internal/proxy/preread.go`、`internal/converter/upstream_error.go`）**
   - Gemini 上游报错信息包含 `"input token count exceeds the maximum number of tokens allowed"` 时，归一化错误码为 `context_length_exceeded`（HTTP 400），使 Codex 等客户端可触发自动压缩（compaction）。

---

## 3. 边界与不改动范围

- 同格式透传路径（`IsPassthrough == true`）保持零改写原则，不介入上述跨协议规范化逻辑。
- 不改变既有 `config.yaml` 配置结构与前端 UI。
- 不实现 P2 项（不引入持久化会话存储、加密信封或新客户端端点）。

---

## 4. 验证策略

- 所有改动补齐 table-driven 单元测试（覆盖请求、非流式响应、流式 SSE 三层）。
- 在 `ai-gateway-dev-verify` Docker 容器内运行：
  - `gofmt -w ./cmd ./internal`
  - `go vet ./...`
  - `go test ./...`（`golang:1.27-alpine`）
  - `go test -race ./...`（`golang:1.27`）

---

## 5. P2 远期待办（本次不实现，已同步至 `TODO-review.md`）

1. **跨协议无损保留 Reasoning / Signature 状态**：参考 Magpie `#1445` / `#6540`，通过带认证网关信封承载跨协议原生思考状态，并确保出站 Gemini `thoughtSignature` 恒为合法标准 Base64。
2. **无状态上游模拟 `previous_response_id`**：参考 Sub2API `#9278`，按 `response.id` 缓存历史 `input + output`，在 Anthropic / Gemini / Chat 上游上支持有状态 Responses 回放。
3. **内置工具与搜索引用映射**：Anthropic `web_search` ↔ Responses `web_search`，以及 Gemini `groundingMetadata` → Anthropic `citations` / Responses `annotations`。
4. **Gemini 客户端入口**：新增 `/v1beta/models/{model}:generateContent` / `:streamGenerateContent` 客户端协议支持（`FromGemini` 及反向响应转换）。

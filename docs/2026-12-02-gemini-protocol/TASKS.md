> 实现方：Claude（文档模式）

# 任务清单：新增谷歌 Gemini 上游协议

## 验收记录

主控在 `ai-gateway-dev-verify` 容器实跑：`go test ./...`、`go vet ./...`、`go run ./cmd/webbuild -check` 均 exit=0（golang:1.27-alpine）；`go test -race ./...` exit=0（golang:1.27）。已格式化，`git diff --check` 通过。端到端验证使用本地 mock 上游，未使用真实 Google 凭据调用，未进行浏览器交互验收，未提交或部署。

实现调整：Prompt 拦截新增 `converter.PromptBlockedError`，代理保留错误类型、返回 502 content_blocked 或流内错误，主入口通过 errors.As 忽略其熔断结果，不再使用错误文本匹配。配置了 vision 时，Gemini 图片兼容性检查延后至视觉转换完成，避免 URL 图片在软降级前被拒绝。

## Wave 1：基础契约与前端界面（并行）

- [x] **T1 配置层支持 `gemini` 格式与扩展保护** | P0 | 0.5h | 无
  - 涉及文件：`internal/config/config.go`、`config.example.yaml`、`internal/config/*_test.go`
  - 要点：`Provider.Format` 放行 `gemini`；`GlobalUserAgents` / `GlobalUserAgentEnablement` / `GlobalUpstreamExtras` 新增 `Gemini` 字段与校验/normalize/UnmarshalYAML；`extraHeaderBlocklist` 增加 `x-goog-api-key`；`extraBodyBlocklist` 增加 `contents` 并拦截 `generationConfig.maxOutputTokens`；同步更新配置模板与单测。

- [x] **T2 协议转换器、Schema 清洗与思维签名缓存** | P0 | 1.5h | 无
  - 涉及文件：`internal/converter/converter.go`、`internal/converter/response.go`、`internal/converter/stream.go`、`internal/converter/upstream_error.go`，新增 `gemini.go`、`gemini_schema.go`、`thought_sig.go`、`gemini_response.go`、`gemini_stream.go` 及 `*_test.go`
  - 要点：实现 `ToGeminiBody` / `ToGeminiBodyChecked`、`ValidateTargetCompatibility(..., "gemini")`、`OverrideMaxTokens`/`EnsureMaxTokens`/`LimitMaxTokens` 对 `generationConfig.maxOutputTokens` 的支持、`SanitizeGeminiSchema`、`ThoughtSignatureCache`（LRU+TTL + 兜底哨兵值 `context_engineering_is_the_way_to_go`）、`ConvertGeminiResponseChecked`、`NewStreamTransformer("gemini", ...)` 三条流式转换器及 `ParseUpstreamError`。

- [x] **T5 Web 配置界面支持 `gemini` 并重建前端产物** | P1 | 0.5h | 无
  - 涉及文件：`cmd/gateway/web/src/app/00-state.js.part`、`02-config-normalize.js.part`、`07-nav-payload.js.part`、`10-preview-yaml.js.part`、`11-providers.js.part`、`cmd/gateway/web/src/index.template.html`、`cmd/gateway/web/index.html`
  - 要点：Provider 表单与列表增加 `gemini` 选项、`GEM` 徽标与 `baseUrl` 提示；全局 UA/扩展新增 `Gemini` 分栏；更新请求头/请求体受保护字段校验与提示；重建 `index.html`。

## Wave 2：转发、预读、健康检测与视觉识图（并行，依赖 Wave 1）

- [x] **T3 代理层适配 Gemini URL、鉴权、预读与 `generationConfig` 合并** | P0 | 0.8h | T1, T2
  - 涉及文件：`internal/proxy/upstream.go`、`internal/proxy/proxy.go`、`internal/proxy/preread.go`、`internal/proxy/diagnostic.go` 及 `*_test.go`
  - 要点：导出 `BuildGeminiBaseURL`；`Options` 新增 `TargetModel`；`buildUpstreamURL` 拼装 `:generateContent` / `:streamGenerateContent?alt=sse`；`SetUpstreamAuthHeaders` 仅发 `x-goog-api-key`；`ApplyExtraBody` 支持 `generationConfig` 键级合并并保护 `maxOutputTokens`；`preread.go` 识别 Gemini 流内 `error`（HTTP/RPC 码映射）与 `promptFeedback.blockReason`；`handleResponse` 接入 `ConvertGeminiResponseChecked`；`diagnostic.go` 放行 `gemini` 并脱敏 `x-goog-api-key`。

- [x] **T4 健康检测与 `route.vision` 适配 Gemini 原生协议** | P1 | 0.6h | T1, T3
  - 涉及文件：`internal/providerhealth/health.go`、`internal/vision/vision.go` 及 `*_test.go`
  - 要点：`providerhealth` 对 `gemini` 探测 `{geminiBase}/models?pageSize=1`；`vision` 对 `format: gemini` 构造 `generateContent` + `inlineData` 识图请求，仅接受 base64（遇外部 URL 返回图片格式/来源错误走软降级），解析非 `thought` 文本（兜底 `thought` 文本）。

## Wave 3：网关主入口组装与端到端集成测试（依赖 Wave 2）

- [x] **T6 网关路由转发、模型分页拉取、调试脱敏与集成测试** | P0 | 0.8h | T1, T2, T3, T4
  - 涉及文件：`cmd/gateway/main.go`、`cmd/gateway/debug_console.go`、`cmd/gateway/error_provenance.go`，新增 `cmd/gateway/gemini_test.go`
  - 要点：主转发链路接通 `gemini` 构建分支与 `TargetModel` 传参；`vision.Translate` 按 `vp.Format` 选择全局 `gemini`/`openai` 扩展；`fetchUpstreamModelsOnce` 实现 Gemini `/models` 分页（上限 5 页）、去 `models/` 前缀与过滤 `generateContent`；`debug_console.go` 及诊断日志脱敏 `x-goog-api-key`；编写全链路集成测试。

## Wave 4：全量验证与文档同步（依赖全部任务）

- [x] **T7 容器内全量验证（格式化、vet、单测、race、前端产物校验）** | P0 | 0.3h | T1–T6
  - 要点：在 Docker 容器 `ai-gateway-dev-verify` 中运行 `gofmt`、`go vet ./...`、`go test ./...`、`go test -race ./...` 及 `webbuild -check`，确认全部通过并更新 `CLAUDE.md` 必要说明与本清单勾选状态。

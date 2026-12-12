> 实现方：Claude（文档模式）

# 任务清单：思考强度上限裁剪（`maxReasoningEffort`）

- [x] T1. 配置层与路由合成 | P0 | 15m | 无
  - `internal/config/config.go`：`Provider` 与 `Target` 新增 `MaxReasoningEffort string` 及枚举校验（空 / `minimal` / `low` / `medium` / `high` / `xhigh`），零值不物化。
  - `config.example.yaml`：补充 `maxReasoningEffort` 字段注释示例。
  - `internal/router/router.go`：`Candidate` 新增 `MaxReasoningEffort`，`buildCandidate` 按 `target > provider` 解析。
  - 单元测试：`internal/config/` 校验与迁移序列化测试、`internal/router/` 覆盖优先级与 `CandidateForProvider` 测试。

- [x] T2. 跨协议与透传裁剪实现 | P0 | 20m | T1
  - `internal/converter/` 新增 `ClampReasoningEffort(body map[string]any, providerFormat, maxEffort string)`，覆盖 `openai`、`openai-responses`、`gemini`、`anthropic`，确保嵌套 map 浅拷贝不污染 `rawBody`；`gemini`/`anthropic` 下 `minimal` 落为 `low`。
  - `cmd/gateway/main.go`：`forwardAttempt` 在 `ApplyExtraBody` 之后、`json.Marshal` 之前调用 `ClampReasoningEffort`。
  - 单元测试：`internal/converter/` 覆盖四协议裁剪、只降不升、未知值不动、不污染原 map；`cmd/gateway/` 端到端测试覆盖跨格式（Anthropic `xhigh` → Responses `high`）、同格式透传、候选覆盖提供商。

- [x] T3. 前端表单、YAML 预览与构建校验 | P1 | 25m | T1
  - `cmd/gateway/web/src/`：在 Provider 表单、Route 候选表单与浮动快捷编辑面板接入 `maxReasoningEffort` 下拉选择；更新 `02-config-normalize.js.part`、`10-preview-yaml.js.part`、`11-providers.js.part`、`12-routes.js.part`（含 `flattenTarget` 保护）；候选胶囊内展示紧凑上限标识。
  - 同步构建 `cmd/gateway/web/index.html`，通过 `go run ./cmd/webbuild -check`、`go test ./internal/webbuild` 与前端单测（`scripts/test-inline-target-refresh.mjs` 等）。

- [x] T4. 全量验证与回归检查 | P0 | 10m | T1, T2, T3
  - 在 `ai-gateway-dev-verify` 容器内执行 `gofmt`、`go vet ./...`、`go test ./...`，确认全部通过。

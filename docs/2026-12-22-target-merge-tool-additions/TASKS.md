> 实现方：Claude（文档模式）

# 任务清单：路由候选合并 Anthropic `tool_addition`（`Target.mergeToolAdditions`）

> 设计说明见同目录 `DESIGN.md`。

## 验收记录

2026-12-22 本机 Go 工具链与 Node 实跑全绿：
- `gofmt -w ./cmd ./internal`、`go vet ./...`：exit=0；
- `go run ./cmd/webbuild -check`：`cmd/gateway/web/index.html 与源码一致（1339195 字节）` exit=0；
- `go test ./...`：全部测试包通过；
- `go test -race ./internal/config ./internal/router ./internal/converter ./cmd/gateway`：4 个核心改动包竞态检测通过；
- `node --test scripts/test-inline-target-refresh.mjs`：22/22 通过；
- `node --test --test-name-pattern='route timeout and retry|config transfer' scripts/test-timeout-retry-config.mjs`：2/2 通过。

## Wave 1：后端配置、转换器与转发接入（T1 / T2 可并行，T3 依赖 T1, T2）

- [x] **T1 配置模型、严格校验、路由传递与单测** | P0 | 0.4h | 无
  - 涉及文件：`internal/config/config.go`、`internal/config/provider_inheritance_test.go`、`internal/router/router.go`、`internal/router/router_test.go`、`config.example.yaml`
  - 要点：
    1. `config.Target` 新增 `MergeToolAdditions bool`（`yaml:"mergeToolAdditions,omitempty" json:"mergeToolAdditions,omitempty"`）；
    2. `validateRouteTargets` 严格校验：仅当候选有效上游协议（`target.format` 覆盖值或 `provider.format`）为 `anthropic` 时允许设为 `true`，否则报错拒绝；
    3. `router.Candidate` 新增 `MergeToolAdditions bool` 并由 `buildCandidate` 透传；
    4. 补充配置零值不物化、非 `anthropic`（含 provider 默认非 `anthropic`、target 覆盖为非 `anthropic`、provider 非 `anthropic` 但 target 覆盖为 `anthropic`）严格校验、迁移保留及路由透传单测；更新 `config.example.yaml`。

- [x] **T2 Anthropic `tool_addition` 合并转换函数与表驱动单测** | P0 | 0.5h | 无
  - 涉及文件：`internal/converter/tool_addition.go`、`internal/converter/tool_addition_test.go`
  - 要点：
    1. 实现 `MergeAnthropicToolAdditions(body map[string]any)`：
       - 无 `tool_addition` 时快速返回，零改动；
       - 移除消息中的 `tool_addition` 块，保留同消息内其他块（如 `role: "system"` 中的 `text`），仅在移除后 `content` 为空时删整条消息；
       - 将 `tool_reference` 命中的顶层 `tools` 清除 `defer_loading`，未命中的延迟工具保持 `defer_loading: true`；
       - 防御性兼容内联工具定义（非 `tool_reference` 且带 `name`），去重追加至顶层 `tools` 且不带 `defer_loading`；
       - 严格写时拷贝，不修改原始 `messages`/`tools` 切片或子 map；
    2. 补充表驱动单测覆盖上述全部场景与共享输入不可变性。

- [x] **T3 网关转发接入与端到端单测** | P0 | 0.4h | T1, T2
  - 涉及文件：`cmd/gateway/main.go`、`cmd/gateway/failover_test.go`
  - 要点：
    1. `forwardAttempt` 在 `isPassthrough && p.Format == "anthropic" && in.candidate.MergeToolAdditions` 时调用 `converter.MergeAnthropicToolAdditions(upstreamMap)`（位于 vision 合并之后）；
    2. 补充端到端测试：
       - `mergeToolAdditions: true` 候选收到移除 `tool_addition`、保留同消息 `text`、激活对应 `tools`（清除 `defer_loading`）、未引用工具保留 `defer_loading` 的请求体；
       - 多候选 failover：候选 1（`mergeToolAdditions: true`）失败后切到候选 2（`mergeToolAdditions: false`），候选 2 仍收到未经修改的原始 `tool_addition` 与 `defer_loading: true`。

## Wave 2：前端管理界面接入与单测（可与 T2/T3 并行）

- [x] **T4 前端路由编辑、快捷浮窗、预览、单测与产物重建** | P0 | 0.5h | T1
  - 涉及文件：`cmd/gateway/web/src/app/00-state.js.part`、`cmd/gateway/web/src/app/02-config-normalize.js.part`、`cmd/gateway/web/src/app/10-preview-yaml.js.part`、`cmd/gateway/web/src/app/12-routes.js.part`、`cmd/gateway/web/src/index.template.html`、`cmd/gateway/web/index.html`、`scripts/test-inline-target-refresh.mjs`、`scripts/test-timeout-retry-config.mjs`
  - 要点：
    1. 规范化、YAML 预览、路由编辑器（含 `flattenTarget` 保护）、候选快捷浮窗全部接入 `mergeToolAdditions`；
    2. 候选有效协议非 `anthropic` 时禁用勾选框并在切换 Provider/协议时自动清零；
    3. 候选卡片摘要增加 `合并工具` 徽章，路由编辑摘要增加说明行；
    4. 补充 Node 前端测试覆盖表单、浮窗、协议切换清零、YAML 预览与导入导出，运行 `go run ./cmd/webbuild` 重建 `cmd/gateway/web/index.html`。

## Wave 3：全量验证

- [x] **T5 本机 Go + 前端全量验证** | P0 | 0.2h | T1, T2, T3, T4
  - 要点：运行 `gofmt -w ./cmd ./internal`、`go vet ./...`、`go test ./...`、`go test -race ./internal/config ./internal/router ./internal/converter ./cmd/gateway`、`go run ./cmd/webbuild -check` 与相关 `node --test` 脚本，确认全绿后更新本清单勾选状态。

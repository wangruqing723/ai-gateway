> 实现方：Codex（协作模式）

# 任务清单：放开故障转移尝试次数与路由候选上限 + 支持路由候选级禁用

> 设计说明见同目录 `DESIGN.md`。

## 验收记录

2026-12-29 主会话本机实跑验收通过：
- `gofmt -l ./cmd ./internal`：无输出，exit=0；
- `go vet ./...`：exit=0；
- `go run ./cmd/webbuild -check`：`cmd/gateway/web/index.html 与源码一致（1474877 字节）`，exit=0；
- `go test ./...`：全仓库通过；
- `go test -count=1 ./internal/config ./internal/router ./cmd/gateway`：3 个改动包非缓存实跑全部通过；
- `go test -race -count=1 ./internal/config ./internal/router ./cmd/gateway`：3 个改动包竞态检测全部通过；
- `node --test scripts/test-inline-target-refresh.mjs`：27/27 通过；
- `node --test scripts/test-debug-console.mjs`：18/18 通过；
- `node --test scripts/test-timeout-retry-config.mjs`：纯逻辑 2/2 通过（第 3 项为 macOS Chrome CDP 用例，本机未在 `PATH` 中检测到 `google-chrome`/`chromium`）。

## Wave 1：后端配置、路由、转发与调试控制台（T1 → T2）

- [x] **T1 配置模型与校验：放开 `maxAttempts` / 路由候选上限，新增 `Target.Enabled`** | P0 | 0.4h | 无
  - 涉及文件：`internal/config/config.go`、`internal/config/failover_test.go`、`internal/config/config_test.go`、`config.example.yaml`
  - 要点：
    1. 移除 `maxFailoverAttempts`（原 6）与 `maxRouteTargets`（原 6）上限常量及校验分支；
    2. `validateFailover` 仅校验 `f.AttemptLimit() < 1` 报错，保留未配置默认 `2`、显式 `0` / 负数报错；
    3. `config.Target` 新增 `Enabled *bool`（`yaml:"enabled,omitempty" json:"enabled,omitempty"`）与 `IsEnabled() bool`（nil 默认 `true`）；全禁用候选路由允许保存通过校验；
    4. 更新 `config.example.yaml` 注释，补充/更新 `failover_test.go` 与 `config_test.go` 单测（覆盖 `maxAttempts > 6`、>6 候选、`Target.Enabled` 零值不物化、显式 `false` 编解码与全禁用路由校验）。

- [x] **T2 路由透传、转发循环跳过、启动摘要与调试控制台适配** | P0 | 0.5h | T1
  - 涉及文件：`internal/router/router.go`、`internal/router/router_test.go`、`cmd/gateway/main.go`、`cmd/gateway/helpers.go`、`cmd/gateway/debug_console.go`、`cmd/gateway/main_test.go`、`cmd/gateway/failover_test.go`、`cmd/gateway/debug_console_test.go`
  - 要点：
    1. `router.Candidate` 新增 `Disabled bool`，`buildCandidate` 透传 `!target.IsEnabled()`；`MatchRouteIndex` 不剔除禁用候选，保留下标对应关系；
    2. `cmd/gateway/main.go` 候选循环开头优先判断 `candidate.Disabled`：直接跳过，不消耗 `maxAttempts`、不调用 `breaker`，记录 `trail`（`<provider>:target_disabled`）与 `AttemptDetail`（`Kind: "target_disabled"`, `Outcome: "skipped"`, `Reason: "target_disabled"`）；全候选不可用时沿用 `503 all_candidates_disabled` 并细化中文提示；
    3. `cmd/gateway/helpers.go` 启动摘要在禁用候选后标 `(已禁用)`，并在全部候选被候选级/Provider 级禁用时输出 `⚠️ 全部候选已禁用`；
    4. `cmd/gateway/debug_console.go` 的 `makeDebugMeta` 将 `Enabled` 设为 `candidate.Provider.IsEnabled() && !candidate.Disabled`；
    5. 补充路由透传、候选跳过不占 `maxAttempts`/不进熔断、全禁用 503、>6 候选与 `maxAttempts > 6` 故障转移、以及调试控制台单测。

## Wave 2：前端管理界面适配、测试与产物重建（依赖 T1）

- [x] **T3 前端全局设置、路由候选上限放开与候选级启停交互** | P0 | 0.8h | T1
  - 涉及文件：`cmd/gateway/web/src/app/00-state.js.part`、`cmd/gateway/web/src/app/02-config-normalize.js.part`、`cmd/gateway/web/src/app/10-preview-yaml.js.part`、`cmd/gateway/web/src/app/12-routes.js.part`、`cmd/gateway/web/src/app/18-debug-console.js.part`、`cmd/gateway/web/src/index.template.html`、`cmd/gateway/web/index.html`、`scripts/test-inline-target-refresh.mjs`
  - 要点：
    1. 全局设置 `maxAttempts` 输入框移除 `max="6"`，更新 tooltip 说明；
    2. 移除前后端 `maxRouteTargets: 6` 限制（状态、添加按钮禁用条件与提示文案）；
    3. 接入 `target.enabled`：规范化（仅 `false` 保留）、YAML 预览（仅 `false` 输出）、路由编辑器表单（`newRouteTarget`、`saveRoute`、`flattenTarget` 保护）、候选快捷浮窗（单目标禁用时自动升级为 `targets`）、路由列表卡片一键启停按钮与禁用置灰/「已禁用」标识、路由卡片健康摘要跳过禁用候选；
    4. 调试控制台 `target` 模式候选下拉标注「已禁用」；
    5. 运行 `go run ./cmd/webbuild` 重建 `cmd/gateway/web/index.html`（如新增 Tailwind 类则先执行 `make web-css`），确保 `go run ./cmd/webbuild -check` 通过；补充前端 Node 单测覆盖上述逻辑。

## Wave 3：本机全量验证（依赖 T1, T2, T3）

- [x] **T4 全量回归测试与产物一致性验收** | P0 | 0.2h | T1, T2, T3
  - 要点：
    1. `gofmt -w ./cmd ./internal`
    2. `go vet ./...`
    3. `go test ./...`
    4. `go test -race ./internal/config ./internal/router ./cmd/gateway`
    5. `go run ./cmd/webbuild -check`
    6. 运行相关 `node --test` 前端单测脚本
    7. 若运行中遇到阻塞或架构疑问，记录到 `docs/2026-12-29-failover-limits-and-target-disable/KNOWN_ISSUES.md`，不得擅自更改设计边界。

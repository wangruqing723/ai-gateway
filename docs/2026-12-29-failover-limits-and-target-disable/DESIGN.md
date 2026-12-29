# 设计文档：放开故障转移尝试次数与路由候选上限 + 支持路由候选级禁用

## 1. 背景与目标

当前网关在多候选故障转移与路由维护上存在两处不便：

1. **尝试次数与候选数被硬编码限制为 6**：
   - `failover.maxAttempts` 后端硬上限 `maxFailoverAttempts = 6`（`internal/config/config.go:52`），前端输入框硬编码 `max="6"`（`cmd/gateway/web/src/index.template.html:1386`）。
   - 单条路由的候选数硬上限 `maxRouteTargets = 6`（`internal/config/config.go:43`、`00-state.js.part:520`）。当路由需要配置较多备用候选（尤其是其中部分候选处于临时停用状态）时，6 个上限会直接卡死配置保存与添加按钮。
2. **缺少路由候选级别的启用/禁用开关**：
   - 现有体系仅支持「Provider 级停用（全局影响所有引用该 Provider 的路由）」与「路由级停用（整条规则不参与匹配）」，无法在单条路由内临时停用某个候选（保留其模型名、协议覆盖、重试/超时/脱敏等配置以便随时恢复），只能先删掉回头再重配。

本次改动目标：
- **放开 `failover.maxAttempts` 上限**：后端取消 `maxFailoverAttempts` 上限，仅校验 `>= 1`（留空默认 `2`，显式写 `0` 或负数报错）；前端移除 `max="6"` 限制，支持自由输入任意正整数。
- **放开单条路由候选数量上限**：前后端取消 `maxRouteTargets = 6` 上限，允许单条路由按需配置超过 6 个候选。
- **新增路由候选级禁用（`Target.enabled`）**：支持在多候选路由中停用指定候选，转发时直接跳过，不消耗 `maxAttempts`、不进熔断、保留所有候选配置；前后端、调试控制台、日志轨迹与启动摘要保持语义一致。

---

## 2. 配置模型与校验设计

### 2.1 `failover.maxAttempts` 与路由候选数上限

1. **`internal/config/config.go`**：
   - 移除 `maxFailoverAttempts` 与 `maxRouteTargets` 两个常量及相关上限校验分支。
   - `validateFailover`：`attempts := f.AttemptLimit(); if attempts < 1` 返回 `failover.maxAttempts 必须大于等于 1`（保留零值指针语义：未写时 `applyDefaults` 填 `2`，显式写 `0` 或负数报错）。
   - `validateRouteTargets`：移除 `len(r.Targets) > maxRouteTargets` 检查；其余规则不变（`targets` 非空、无重复 `(provider, model)`、`strategy` / `quotaAware` 单候选校验等）。
   - 注释同步更新：`Failover.MaxAttempts` 注释改为「含首次尝试的总次数上限，须 >= 1，不设上限；默认 2」。
2. **`config.example.yaml`**：
   - 同步更新 `failover.maxAttempts`、`routes[].targets` 与 `targets[].enabled` 的注释说明。

### 2.2 `Target.Enabled` 字段语义

1. **结构体定义**（`internal/config/config.go`）：
   ```go
   type Target struct {
       // Enabled 控制该候选是否参与路由转发。nil 表示启用，便于兼容既有配置与精简落盘。
       Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
       ...
   }

   // IsEnabled 返回该候选是否启用。未配置时默认启用，false 时转发循环直接跳过。
   func (t Target) IsEnabled() bool {
       return BoolOr(t.Enabled, true)
   }
   ```
2. **为什么用 `*bool` 且仅在停用时写入 `enabled: false`**：
   - 与 `Route.Enabled`、`Provider.Enabled` 保持完全一致的零值兼容语义：存量配置无 `enabled` 字段即为启用，启用态不物化到 YAML，避免污染既有配置文件。
3. **单目标写法与多目标写法边界**：
   - 单目标路由（`provider + model`）已有路由级 `route.enabled` 开关，不需要额外字段。
   - 仅 `targets` 列表内的 `Target` 支持 `enabled` 字段；若某 `targets` 路由只有 1 个候选且显式设 `enabled: false`，属于合法配置（前端 `flattenTarget` 保护：当 `targets[0].enabled === false` 时不得折回单目标 `provider/model`，否则会丢失禁用状态）。
   - `validateRouteTargets` **不拦截**「全部候选均被禁用」或「启用候选少于 2 个但配了 `strategy` / `quotaAware`」：禁用是运行时软停用，任何时候都不应阻碍配置保存或网关启动（与 Provider 停用保持一致的 A2 原则）。

---

## 3. 路由匹配、转发循环与终态设计

### 3.1 `internal/router`

- `router.Candidate` 新增 `Disabled bool`（或 `Enabled bool`，建议与 `Provider.IsEnabled()` 风格一致，使用 `Disabled bool` 或 `Enabled bool` 均可；为避免零值构造 `Candidate{}` 误判为禁用，**推荐 `Disabled bool`**，零值 `false` 即启用，`buildCandidate` 中写入 `Disabled: !target.IsEnabled()`）。
- `MatchRouteIndex` **不剔除**被禁用的候选：
  - 理由与被禁用的 Provider 完全相同（见 `internal/router/router.go:84-87`）：保留在 `Match.Candidates` 中交由 `cmd/gateway/main.go` 候选循环过滤，才能记录 `AttemptDetail` / `AttemptTrail` 并统一收口为 `503 all_candidates_disabled`，而不会静默穿透到下一条 catch-all 路由。
  - 同时保持 `Match.Candidates` 下标与 `route.TargetList()` 严格一一对应，不破坏 `debug_console.go` 的 `TargetIndex` 定位。

### 3.2 `cmd/gateway/main.go` 候选循环过滤

1. **跳过位置与优先级**：
   - 紧接在候选循环开头、与 `provider_disabled` 同处第一道人工过滤关口（优先于 OAuth 账户检查、密钥池检查、熔断 `breaker.Allow`、`contextWindow` 裁决）：
     - 若 `candidate.Disabled` 为 `true`：
       - `disabledSkips++`、`targetDisabledSkips++`（用于区分文案）
       - `trail.Add(name + ":target_disabled")`
       - 追加 `metrics.AttemptDetail`：`Kind: "target_disabled"`, `Outcome: "skipped"`, `Reason: "target_disabled"`，记录 `Provider`、`TargetModel`、`ProviderFormat`、`StartedAt`、`DurationMs`
       - 日志输出 `候选 %s/%s 已禁用，跳过`
       - `continue`（不消耗 `attempts` / `maxAttempts`，不调用 `breaker.Report`，不排队）
     - 若候选未禁用，但 Provider 不可用或 `!candidate.Provider.IsEnabled()`：沿用既有 `provider_disabled` 逻辑。
   - **判断顺序**：`candidate.Disabled` 优先于 `provider_disabled`（即便 Provider 启用，只要候选在当前路由被禁用就报 `target_disabled`；若两者同时停用，候选级停用更贴近当前路由的直接配置原因）。
2. **全禁用终态收口**（`cmd/gateway/main.go:2037-2052`）：
   - `attempts == 0 && (disabledSkips > 0 || pausedSkips > 0)` 分支继续返回 `503 Service Unavailable`，`errorType` 仍为 `"all_candidates_disabled"`（仅纯账户暂停时为 `"all_candidates_paused"`），不破坏既有客户端与测试约定。
   - 错误消息按实际跳过组合细化（例如同时存在停用 Provider 与停用候选、仅存在停用候选等），确保排查清晰。
3. **启动日志摘要**（`cmd/gateway/helpers.go:290-320`）：
   - 打印路由目标列表时，若 `!t.IsEnabled()`，在对应目标后附 `(已禁用)` 标记。
   - 计算 `allDisabled` 时，仅当 `t.IsEnabled() && p != nil && p.IsEnabled()` 才视为存在可用候选；若全部候选均被候选级或 Provider 级禁用，输出 `⚠️ 全部候选已禁用`。

### 3.3 调试控制台（`cmd/gateway/debug_console.go`）

- `makeDebugMeta` 中 `debugMetaCandidate.Enabled` 改为 `candidate.Provider.IsEnabled() && !candidate.Disabled`（保留字段结构，准确反映该候选是否处于可转发启用态）。
- `target` 定向调试与 `route` 调试均走真实 `handleInference` 链路：
  - `route` 模式：自动跳过被禁用候选，与线上行为完全一致。
  - `target` 模式：若用户选中了已禁用候选，真实链路将其按 `target_disabled` 跳过并返回 `503 all_candidates_disabled`（与选中已停用 Provider 的既有行为一致）。

---

## 4. 前端管理界面设计

涉及源码目录 `cmd/gateway/web/src/`（修改后必须通过 `go run ./cmd/webbuild` 重新生成 `cmd/gateway/web/index.html` 并确认 `go run ./cmd/webbuild -check` exit=0；若新增了 Tailwind 工具类，需同步跑 `make web-css`）。

### 4.1 全局设置：放开 `failover.maxAttempts` 上限

- `cmd/gateway/web/src/index.template.html:1383-1386`：
  - 移除 `<input>` 上的 `max="6"` 属性（保留 `min="1"`）。
  - Tooltip 文案从 `含首次尝试（1–6）。...` 更新为 `含首次尝试（须 ≥ 1，不设上限）。熔断跳过、已禁用候选跳过与超过 Retry-After 上限的限流跳过均不消耗额度。`

### 4.2 放开路由候选数上限

- `cmd/gateway/web/src/app/00-state.js.part`：移除 `maxRouteTargets: 6` 硬上限（或仅保留无限制逻辑）。
- `cmd/gateway/web/src/app/12-routes.js.part`：移除 `addRouteTarget`、`startInlineCandidateAdd`、快捷浮窗新增候选等处对 `this.maxRouteTargets` 的拦截。
- `cmd/gateway/web/src/index.template.html`：
  - 路由列表「添加候选」按钮移除 `routeTargets(route).length >= maxRouteTargets` 禁用条件与上限提示文案。
  - 路由编辑弹窗底部按钮改为 `添加候选`，移除 `routeForm.targets.length >= maxRouteTargets` 禁用条件与 `（最多 6 个）` 文案。

### 4.3 路由候选级禁用交互

1. **状态与配置规范化**：
   - `02-config-normalize.js.part`：规范化 `targets[]` 时，若 `pick(t, 'enabled', 'Enabled') === false`，保留 `tgt.enabled = false`；默认启用时不写入该键。
   - `10-preview-yaml.js.part`：序列化 `targets[]` 时，若 `t.enabled === false`，输出 `enabled: false`。
   - `00-state.js.part` / `12-routes.js.part`：
     - `newRouteTarget(...)` 支持 `enabled = true`（布尔值，默认 `true`）。
     - `saveRoute()` 构造 `targets` 时，仅在 `t.enabled === false` 时写入 `out.enabled = false`。
     - `flattenTarget` 条件补充 `targets[0].enabled !== false`：单候选若被禁用则保留为 `targets` 形态，不折回单目标写法。
     - 新增 `routeTargetEnabled(target)` 辅助方法（`target?.enabled !== false`）与 `toggleRouteTargetEnabled(routeIndex, targetIndex)` 一键启停方法（即时持久化，失败自动回滚，逻辑对齐 `toggleRouteEnabled`；仅对 `targets` 列表生效，若单目标路由误触发则安全跳过）。
2. **路由列表卡片**：
   - 仅当路由存在 `targets`（多候选或已使用 `targets` 写法）时，在每个候选条目操作区（快捷编辑按钮旁）提供一键启停图标/按钮：
     - 启用态：提示「停用此候选（转发时跳过）」，点击后设为 `enabled: false` 并保存。
     - 禁用态：该候选整行/文本置灰（`opacity-55` + 划线或「已禁用」徽章），按钮切为「启用」，点击后删除 `enabled` 并保存。
   - 路由卡片健康摘要（`12-routes.js.part:1645`）：挑选首个可用候选时同时跳过 `target.enabled === false` 的候选，避免把已禁用候选当成活跃主候选展示。
3. **候选快捷编辑浮窗 & 路由编辑弹窗**：
   - 快捷编辑浮窗（`candidatePopover`）新增「启用此候选」开关（仅非单目标折回场景或统一在多候选/已禁用单候选时展示），保存时同步写回 `enabled: false` / 删除 `enabled`；若在单目标路由上编辑并关掉「启用此候选」，自动升级为 `targets` 形态保存（同 `disableStream` / `mergeToolAdditions` 的升级路径）。
   - 路由编辑弹窗（`routeForm.targets`）每个候选卡片头部新增启停切换（checkbox 或按钮），禁用时在摘要区显示「已禁用」标签。
4. **调试控制台**（`18-debug-console.js.part`、`index.template.html:2510`）：
   - `target` 模式下候选下拉选项文案中，若候选 `enabled === false`（或对应 Provider 已停用），附带 `（已禁用）` 标识，提示用户该候选在真实转发中会被跳过。

---

## 5. 测试与验收计划

1. **后端配置单测**（`internal/config/failover_test.go`、`internal/config/config_test.go`）：
   - `failover.maxAttempts`：`7`、`20`、`100` 等大于 6 的正整数全部合法；`0` 与 `-1` 仍报错；未写默认 `2`。
   - `routes[].targets`：超过 6 个候选（如 8 个）合法。
   - `Target.Enabled`：默认启用且序列化不输出 `enabled`；`enabled: false` 正确解码、序列化与配置迁移保留；全禁用候选路由允许通过校验；非法非布尔值拒绝。
2. **路由与网关端到端单测**（`internal/router/router_test.go`、`cmd/gateway/main_test.go`、`cmd/gateway/failover_test.go`、`cmd/gateway/debug_console_test.go`）：
   - `MatchRoute` 保留被禁用候选并设置 `Candidate.Disabled = true`。
   - 多候选路由中候选 1 `enabled: false`、候选 2 启用：直接跳过候选 1 命中候选 2，不消耗 `maxAttempts`、不调用熔断、`AttemptTrail` 含 `target_disabled`、`AttemptDetail` 记 `Kind="target_disabled"` / `Outcome="skipped"`。
   - 多候选路由全部候选均 `enabled: false`：返回 `503 all_candidates_disabled`，`Attempts == 0`。
   - 混合场景（部分候选禁用 + 部分 Provider 停用）：返回 `503 all_candidates_disabled`。
   - `maxAttempts > 6`（如 8 个候选、`maxAttempts: 8`）真实故障转移可完整尝试超过 6 次。
   - 调试控制台 `route` / `target` 模式对已禁用候选的 `debugMeta.candidates[].enabled` 与跳过行为。
3. **前端单测与产物一致性**：
   - 补充 Node 测试脚本覆盖：`maxAttempts` > 6 规范化与 YAML 预览、超过 6 个候选添加、候选 `enabled: false` 列表一键启停 / 浮窗编辑 / 弹窗保存 / `flattenTarget` 保护 / YAML 预览。
   - 运行 `go run ./cmd/webbuild` 重建 `cmd/gateway/web/index.html`（若有新增 CSS 类，先跑 `make web-css`），确认 `go run ./cmd/webbuild -check` exit=0。
4. **全量本机验证**：
   - `gofmt -w ./cmd ./internal`
   - `go vet ./...`
   - `go test ./...`
   - `go test -race ./internal/config ./internal/router ./cmd/gateway`
   - `go run ./cmd/webbuild -check`
   - 相关 `node --test scripts/...`

# 设计说明：4xx 本地重试独立开关（`failover.localRetryOnClientError`）

## 1. 背景与目标

在 `r00026` 排查中发现：当全局开启 `failover.onClientError: true` 且候选配置了 `localRetry.maxRetries > 0` 时，上游返回确定性 `400`（如 `anyrouter` 缺 `thought_signature` 拒收）会在同一候选上原地重复 `localRetry` 多次，白白消耗数百秒后才切换下一个候选。

核心原因：当前有限次 `localRetry` 直接复用了 `failover` 的状态码开关，没有区分「同密钥原地重试」「同提供商换密钥」「换路由候选」三层语义。

目标：新增全局配置项 `failover.localRetryOnClientError`（默认 `false`），在不影响多密钥换 Key 与跨候选故障转移的前提下，默认阻止非 `429`/非 `408` 的 `4xx` 进行同候选原地 `localRetry`，同时允许用户按需在配置与前端界面中显式开启。

## 2. 语义与边界

### 2.1 三层机制正交关系

| 上游返回 | 多密钥换 Key（优先） | 同候选原地 `localRetry` | 跨候选 `failover` |
|---|---|---|---|
| `401` / `403` | 保持不变（优先换下一把可用 Key） | 仅 `localRetryOnClientError=true` 且非多密钥模式时允许；默认禁止 | 按 `onAuthError` |
| `402` | 保持不变（优先换下一把可用 Key） | 仅 `localRetryOnClientError=true` 且非多密钥模式时允许；默认禁止 | 按 `onClientError` |
| `400` / `404` / `413` / `422` 等普通 `4xx` | 不换 Key | 仅 `localRetryOnClientError=true` 时允许；**默认禁止** | 按 `onClientError` |
| `408`（Request Timeout） | 不换 Key | 视为瞬时超时，按 `onClientError` 允许 | 按 `onClientError` |
| `429`（限流） | 保持不变（优先换 Key；单 Key 按既有短暂限流逻辑） | 按 `onRateLimit` 允许 | 按 `onRateLimit` |
| `5xx` / 传输错误 / 队列超时 / 响应头超时 | 不换 Key | 按对应 `failover` 开关允许 | 按对应 `failover` 开关 |

- `untilDisconnect` 持续重试模式继续由 `continuousFailureRetryable` 约束（已排除所有非 `429` 的 `4xx`），不受新开关放宽。
- 流式预读阶段（`preread.go`）换算出的等效 `4xx` 状态码同样经 `ShouldRetry` 统一判定，行为与非流式一致。

### 2.2 配置模型与默认值

- `internal/config/config.go`：
  - `Failover` 结构体新增 `LocalRetryOnClientError *bool`（`yaml:"localRetryOnClientError" json:"localRetryOnClientError,omitempty"`）。
  - 新增 accessor：`func (f *Failover) RetryLocallyOnClientError() bool { return BoolOr(f.LocalRetryOnClientError, false) }`。
  - `applyFailoverDefaults`：`if f.LocalRetryOnClientError == nil { f.LocalRetryOnClientError = boolPtr(false) }`。
- `config.example.yaml`：在 `failover` 块补充 `localRetryOnClientError: false` 与中文注释。

### 2.3 转发判定单一事实来源（`cmd/gateway/main.go`）

- 新增辅助函数 `localRetryAllowedByStatus(f *config.Failover, upstreamCode int) bool`：
  - `upstreamCode < 400 || upstreamCode >= 500` → `true`
  - `upstreamCode == http.StatusTooManyRequests || upstreamCode == http.StatusRequestTimeout` → `true`
  - 其余 `4xx` → `f.RetryLocallyOnClientError()`
- 在 `forwardAttempt` 的 `ShouldRetry` 中：
  - 多密钥切换判定（`isKeyRelatedFailure`）继续位于最前，完全不受影响。
  - 有限次 `localOK` 计算增加 `&& localRetryAllowedByStatus(&cfg.Failover, upstreamCode)`。
  - 回调通过局部变量 `abandonLocalRetry = localOK` 写入 `forwardAttemptOutcome.allowLocalRetry`（队列超时分支同样写入 `localOK`）。
- 在外层候选循环（`willLocalRetry` 与本地重试退出条件）中直接读取 `outcome.allowLocalRetry`，确保 `failoverOK=true && localOK=false` 时**立即跳出本地重试循环并进入下一个候选**，而不是消耗 `localRetriesRemaining`。

### 2.4 前端管理界面（`cmd/gateway/web/src/`）

- `00-state.js.part`、`02-config-normalize.js.part`、`07-nav-payload.js.part`、`10-preview-yaml.js.part`：接入 `failover.localRetryOnClientError`（默认 `false`）。
- `src/index.template.html`：在全局「故障转移」面板中紧挨 `onClientError` 增加勾选框，文案明确说明「普通 4xx 本地重试（默认关闭，400/401/403/404 等直接切换候选，不影响多密钥切换）」。
- 通过 `go run ./cmd/webbuild` 重建 `cmd/gateway/web/index.html` 并用 `-check` 校验一致。

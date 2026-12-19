# ChatGPT OAuth Provider 多账户绑定接口与配置契约

## 1. 配置文件契约（YAML / `/api/config` JSON）

### 1.1 `providers.<name>`

```yaml
providers:
  # 单账户（既有写法，完全兼容）
  codex-single:
    baseUrl: "https://chatgpt.com/backend-api/codex"
    format: openai-responses
    authType: chatgptOAuth
    accountId: "acc_01"

  # 多账户（新增，按列表顺序耗尽式使用）
  codex-pool:
    baseUrl: "https://chatgpt.com/backend-api/codex"
    format: openai-responses
    authType: chatgptOAuth
    accountIds:
      - "acc_01"
      - "acc_02"
      - "acc_03"
```

字段约束：

| 字段 | 类型 | 规则 |
|---|---|---|
| `accountId` | `string` | 仅限 `authType: chatgptOAuth`，与 `accountIds` 互斥。 |
| `accountIds` | `string[]` | 仅限 `authType: chatgptOAuth`，与 `accountId` 互斥；长度 1–100；元素非空、无前后空白、单 Provider 内禁止重复。 |
| 启用态约束 | — | `enabled != false` 时 `accountId` 与 `accountIds` 必须配置其一；`enabled: false` 时允许均为空。 |
| 保存存在性校验 | — | `PUT /api/config` 及热重载保存时，所有非空 `accountId` / `accountIds` 均须在账户管理器中存在，否则返回 `400 config_validation_error`。 |

### 1.2 `chatgptAccountLimits`

```yaml
chatgptAccountLimits:
  maxConcurrent: 2   # 可选，1-100
  maxPerSecond: 0    # 可选，0-100
  # sharedCooldown 兼容旧配置解析，但不再关闭账户冷却（所有 ChatGPT OAuth 账户常开冷却）
```

## 2. 账户与准入接口

### 2.1 `GET /api/chatgpt/accounts`（`AccountView` 增量字段）

每个账户对象在冷却未到期时包含以下字段（到期或未冷却时省略）：

```json
{
  "id": "acc_01",
  "email": "user@example.invalid",
  "providers": ["codex-pool"],
  "enabled": true,
  "cooldownUntil": "2026-12-19T15:30:00Z",
  "cooldownReason": "usage_limit",
  "cooldownStatus": 429
}
```

- `cooldownReason` 枚举：`"usage_limit"` | `"quota"` | `"auth"` | `"rate_limit"` | `"refresh"`。
- `cooldownStatus`：触发冷却的 HTTP 状态码（`429` / `402` / `401` / `403`）；`refresh` 类为 `0`（省略）。
- `providers`：同时统计通过 `accountId` 和 `accountIds` 引用该账户的全部 Provider 名称（按字典序排序、去重）。

### 2.2 `GET /api/chatgpt/accounts/{id}/stats`（`admission` 增量字段）

```json
{
  "admission": {
    "limited": true,
    "running": 0,
    "queued": 0,
    "maxConcurrent": 2,
    "sharedCooldown": true,
    "cooldownUntil": "2026-12-19T15:30:00Z",
    "cooldownReason": "usage_limit",
    "cooldownStatus": 429
  }
}
```

- `sharedCooldown` 恒为 `true`。

### 2.3 `DELETE /api/chatgpt/accounts/{id}/cooldown`

保持既有路径与响应结构，手动解除指定账户的任意类别冷却并抬高请求序号下限：

```json
{
  "data": {
    "account": { "...AccountView..." },
    "changed": true
  }
}
```

### 2.4 绑定与解绑接口

#### `PUT /api/chatgpt/accounts/{id}/bindings/{provider}`

将目标 OAuth Provider 与账户 `{id}` 建立绑定（同源校验 + 配置串行事务，返回新 `ETag`）：

- 若 `{provider}` 已包含 `{id}`（在 `accountId` 或 `accountIds` 中）：幂等返回 `200`，`{"status":"bound","provider":"...","accountId":"...","mode":"unchanged"}`。
- 若 `{provider}` 当前使用 `accountIds`（长度 ≥ 2）或请求带 `?mode=append`：
  - 将 `{id}` **追加到 `accountIds` 末尾**（若原为单值 `accountId` 则转为 `[oldId, id]`）；
  - 超出 100 上限返回 `400 config_validation_error`；
  - 若 `{provider}` 原为禁用态，绑定后自动启用（`enabled: nil`）；
  - 返回 `200`：`{"status":"bound","provider":"...","accountId":"...","mode":"appended","accountIds":[...]}`。
- 若 `{provider}` 当前未绑定或为单值 `accountId` 且未带 `mode=append`：
  - 沿用既有行为：设置 `accountId = id`（原为禁用态则自动启用）；
  - 返回 `200`：`{"status":"bound","provider":"...","accountId":"...","mode":"replaced"}`。

#### `DELETE /api/chatgpt/accounts/{id}/bindings/{provider}`

从 `{provider}` 移除账户 `{id}`：

- 若 `{provider}` 当前未绑定 `{id}`：返回 `409 binding_not_found`。
- 若 `{provider}` 原为单值 `accountId == id`，或 `accountIds` 移除 `{id}` 后为空：
  - 清空绑定并自动禁用 Provider（`enabled: false`）；
  - 返回 `200`：`{"status":"unbound","provider":"...","enabled":false,"remainingAccounts":0}`。
- 若 `accountIds` 移除 `{id}` 后仍剩余账户：
  - **保持 Provider 原启停状态不变**（不自动禁用）；
  - 剩余 1 个时归一回单值 `accountId`（清空 `accountIds`），剩余 ≥ 2 个时保留 `accountIds`；
  - 返回 `200`：`{"status":"unbound","provider":"...","enabled":true,"remainingAccounts":2}`（`enabled` 反映当前实际启停状态）。

#### `DELETE /api/chatgpt/accounts/{id}`

校验全部 Provider 的 `accountId` 与 `accountIds`：任一 Provider 引用该账户即返回 `409 account_in_use`，`providers` 列出全部引用方名称。

## 3. 推理终态错误与日志观测契约

### 3.1 无真实请求发出时的终态错误

| 场景 | HTTP 状态码 | `error.type` | `Retry-After` 头 |
|---|---|---|---|
| 全部候选 Provider 停用 | 503 | `all_candidates_disabled` | 无 |
| 全部候选账户人工暂停（无冷却、无重授权阻断） | 503 | `all_candidates_paused` | 无 |
| 存在冷却中的 OAuth 账户且无其他可试候选 | 429 | `account_usage_limited` | 所有冷却账户最早恢复秒数（向上取整，≥1） |
| 无冷却账户，但存在需重授权或缺失的 OAuth 账户且无其他可试候选 | 503 | `account_reauth_required` | 无 |

### 3.2 对外响应头

- `x-ai-gateway-provider`：保持不变（最终承接请求的 Provider 名称）。
- `x-ai-gateway-attempts`：保持不变（路由候选级真实尝试次数；候选内 **账户切换** 不递增此值）。
- 不新增暴露内部 `accountId` 或邮箱的 HTTP 响应头。

### 3.3 请求日志 `AttemptDetail`（`GET /api/logs`）

- `accountId`：记录本次尝试/跳过实际使用的本地账户 ID。
- `kind`：新增 `"account_auth_skip"`（无可选账户且原因含需重授权/缺失），沿用 `"request"`、`"account_paused"`、`"account_cooldown"`。
- `outcome`：新增 `"account_switched"`（候选内切往下一个账户）。
- `reason`：切换原因采用稳定枚举：
  - `"429/usage_limit"`
  - `"429/account_rate_limit"`
  - `"401/account_auth"` / `"403/account_auth"`
  - `"402/account_quota"`
  - `"account_refresh_failed"`
  - `"account_reauth_required"`
- `AttemptTrail`：多账户尝试记为 `<provider>#<accountId>:<status/reason>`（单账户沿用 `<provider>:<status/reason>`），便于直接看出切换路径。

### 3.4 运行事件流（`GET /api/metrics` / `GET /api/chatgpt/accounts/events`）

| `kind` | 触发条件 | `recovered` |
|---|---|---|
| `account_cooldown` | 账户首次进入非普通限流冷却（`usage_limit` / `quota` / `auth`），延长已有冷却不重复触发；普通 `rate_limit` 不触发 | `false` |
| `account_cooldown_cleared` | 手动解除任意类别冷却 | `false` |
| `account_recovered` | 曾因非普通限流冷却或凭据异常受阻的账户，在之后新发起的真实调用（`seq > abnormalSeq`）首次成功时触发 | `true` |
| `account_binding_changed` | Provider 绑定账户增删或改绑，支持多账户 `accountIds` 列表 | `false` |

## 4. 附属接口契约

### 4.1 `GET /api/providers/models?provider=<name>`

- 多账户 OAuth Provider 按配置顺序尝试可选择账户，遇鉴权/付费/限流/令牌错误切换下一账户，共享 10s 预算，不写冷却。
- 若全部绑定账户均不可选，返回 `503 no_selectable_provider_account`（或相应凭据错误码）。

### 4.2 `GET /health` & `POST /api/providers/health`

`providerHealth.<name>` 沿用既有 `Status` 结构：

- 存在可选择账户时：`status` 依可选账户在该 Provider 下的调用状态聚合为 `"ok"` / `"unverified"` / `"warn"` / `"error"`；多账户 Provider 的 `message` 包含可选计数摘要（如 `2/3 个账户可选；最近一次真实调用成功`）。
- 全部账户冷却中：`status: "warn"`，提示全部账户处于冷却中及最早恢复时间。
- 无可选且无冷却、存在需重授权/缺失：`status: "error"`。
- 全部暂停或未绑定：`status: "unchecked"`。

### 4.3 `POST /api/config/transfer/preview` & `apply`

- `TransferProviderEntry` 新增 `sourceAccountIds: string[]`（单账户也填入单元素数组，同时保留 `sourceAccountId` 兼容）。
- 当同一多账户 Provider 内多个源账户被 `accountMappings` 映射到同一个目标账户 ID 时，在 `blockers` 返回：
  ```json
  {
    "code": "duplicate_account_mapping",
    "message": "多个源账户不能映射到同一个目标账户",
    "provider": "codex-pool",
    "field": "accountIds"
  }
  ```

### 4.4 `POST /api/chatgpt/accounts/{id}/diagnose`

- `mode: "provider"` 时只要目标 OAuth Provider 的 `BoundAccountIDs()` 包含 `{id}` 即允许诊断，且本次推理严格锁定 `{id}`、不触发账户切换。

# ChatGPT OAuth Provider 多账户绑定与候选内账户切换设计

> 相关领域术语见 [CONTEXT.md](../../CONTEXT.md)、[GLOSSARY.md](../../GLOSSARY.md)；核心架构取舍见 [ADR 0004](../adr/0004-chatgpt-multi-account-shared-cooldown.md)。

## 1. 背景与目标

当前一个 `authType: chatgptOAuth` 的 **Provider** 只能通过单值 `accountId` 绑定 1 个 **ChatGPT OAuth 账户**。要把多个 ChatGPT 账户排在一起实现「一个账户额度用完就自动用下一个，直到最后一个用完」，用户只能把每个账户复制成一个独立 Provider，再全部塞进同一条路由的 `targets` 里，既占满路由候选上限（6 个）与 `failover.maxAttempts` 额度，又增加重复配置维护成本。

本需求参照 **Provider 多密钥（`apiKeys`）与 Key 切换** 的使用体验，同时尊重 **ChatGPT OAuth 账户** 作为全局独立实体的领域边界，实现：

1. **单 Provider 有序多账户绑定**：通过 `accountIds`（与 `accountId` 互斥，上限 100 个、禁止重复）绑定多个账户，老配置零迁移兼容。
2. **候选内按序耗尽与自动切换**：严格按配置顺序选用首个 **可选择账户**；响应提交前遇到额度耗尽、限流、鉴权/付费拒绝或本地令牌刷新失败时，在同一路由候选内立即切换下一账户，不消耗 `failover.maxAttempts` 与 `localRetry.maxRetries`，也不误触发 Provider 熔断。
3. **全局常开账户冷却**：**账户冷却** 对所有 ChatGPT OAuth 账户常开且跨 Provider 共享，复用上游精准重置时间与与多密钥对齐的默认冷却时长，并在账户管理页与运行异常区完整可见、可手动解除。
4. **全链路一致适配**：调度（`untilDisconnect` / `quotaAware` / 会话粘性）、附属路径（模型目录、健康检测、调试控制台、账户诊断、配置迁移）与 Web 管理界面全部适配多账户模型。

## 2. 不变约束与边界

- **单事实来源**：账户启停统一走账户全局暂停（`account.Paused`），不在 Provider 绑定项上造第二套启停开关；允许同一账户被多个 Provider 引用。
- **不回退客户端密钥**：ChatGPT OAuth Provider 始终只使用绑定账户的 OAuth 凭据，不回退客户端请求头中的 API Key。
- **提交前才可切换**：一旦向客户端写出响应头或首个内容事件（流式预读提交后），禁止再做 **账户切换**。
- **切换 ≠ 故障转移**：候选内切换账户不改变目标 Provider 与模型，不增加 `x-ai-gateway-attempts`，不新增暴露内部 `accountId` 或邮箱的对外响应头。
- **不引入 Provider 级自定义冷却配置**：不给 OAuth Provider 新增类似 `keyCooldown` 的配置块；**账户冷却** 统一由 `internal/chatgptauth` 管理并跨 Provider 共享。
- **既有兼容**：历史 `config.yaml` 中的单值 `accountId` 与 `chatgptAccountLimits.sharedCooldown` 继续合法解析不报错。

## 3. 配置模型与校验（`internal/config`）

### 3.1 `Provider` 结构与辅助方法

在 `internal/config/config.go` 的 `Provider` 上新增：

```go
AccountID  string   `yaml:"accountId,omitempty" json:"accountId,omitempty"`
AccountIDs []string `yaml:"accountIds,omitempty" json:"accountIds,omitempty"`
```

新增常量与只读辅助方法（统一收口全仓库对绑定账户的读取，避免漏判 `accountIds`）：

- `maxProviderAccounts = 100`
- `(p *Provider) UsesAccountList() bool`：`p != nil && len(p.AccountIDs) > 0`
- `(p *Provider) BoundAccountIDs() []string`：
  - 若 `p == nil || p.AuthType != "chatgptOAuth"` 返回 `nil`；
  - 若 `len(p.AccountIDs) > 0` 返回 `p.AccountIDs` 的只读副本或切片视图；
  - 若 `strings.TrimSpace(p.AccountID) != ""` 返回 `[]string{p.AccountID}`；
  - 否则返回 `nil`。
- `(p *Provider) HasBoundAccount(id string) bool`：判断 `id` 是否在 `BoundAccountIDs()` 中。
- `(p *Provider) PrimaryAccountID() string`：返回首个绑定账户 ID（仅作兼容或空检查辅助，新代码优先用 `BoundAccountIDs()`）。

### 3.2 校验规则

1. `authType == ""`（API Key 模式）：`accountId` 与 `accountIds` 均必须为空，否则报错。
2. `authType == "chatgptOAuth"`：
   - `accountId` 与 `accountIds` 互斥，同时非空时报错：`providers.<name> 不能同时配置 accountId 与 accountIds`。
   - `len(accountIds) > 100` 时报错。
   - 遍历 `accountIds`：每项 `TrimSpace` 后不能为空；不得含前后空白或非法字符（复用账户 ID 合法性规则）；单 Provider 内重复 ID 直接报错并指明下标。
   - 若 `p.IsEnabled()` 且 `len(p.BoundAccountIDs()) == 0`，报错：`providers.<name> 使用 ChatGPT OAuth 时须配置 accountId 或 accountIds，除非 Provider 已禁用`。
   - 若 `!p.IsEnabled()`，允许未绑定任何账户；但只要配置了非空 `accountId` 或 `accountIds`，保存时仍须校验每个账户 ID 在账户管理器中存在。
3. 手工 YAML 写单元素 `accountIds: ["acc_1"]` 合法放行；Web 前端保存时若只绑 1 个账户写 `accountId`，2 个及以上写 `accountIds`。
4. `ChatGPTAccountLimits.SharedCooldown`：保留结构体字段及 YAML/JSON tag 用于兼容旧配置解析，不再作为运行时关闭冷却的开关（见 ADR 0004）；`config.example.yaml` 移除该项说明或标注已常开，并补充 `accountIds` 示例。

### 3.3 配置迁移（`internal/config/transfer.go`）

- `TransferProviderEntry` 增加 `SourceAccountIDs []string`（导出单个账户时与 `SourceAccountID` 同步填充，或多账户时填充全部有序 ID，前端与规划逻辑统一读 `SourceAccountIDs`，保留 `SourceAccountID` 兼容单账户消费者）。
- `BuildTransferPlan` 收集源包内所有 OAuth Provider 的 `BoundAccountIDs()` 到 `plan.Catalog.SourceAccountIDs`（去重排序）。
- 应用映射时：
  - 单账户 Provider（`AccountID != ""`）：沿用现有单值映射逻辑。
  - 多账户 Provider（`len(AccountIDs) > 0`）：逐项用 `options.AccountMappings[srcID]`（未显式指定且目标存在同 ID 时回落自身）解析为目标账户 ID；
    - 任一项缺失映射或目标账户不存在 → 记录 `unresolved_account_mapping` blocker（`Field: "accountIds"`）；
    - 若同一 Provider 内多个源账户被映射到**同一个目标账户 ID** → 记录 `duplicate_account_mapping` blocker（拦截导入，绝不静默去重）。
  - 停用且未绑定任何账户的 OAuth Provider 允许通过迁移。

## 4. 全局常开账户冷却与选择模型（`internal/chatgptauth`）

### 4.1 冷却分类与时长

在 `internal/chatgptauth/cooldown.go` 扩展现有仅面向 `usage_limit_reached` 的冷却模型为**分类冷却**：

| 失败类别（`CooldownClass`） | 常量值 | 触发条件 | 默认时长 | 是否遵守上游时间 | 写入异常事件 | 触发恢复事件 |
|---|---|---|---|---|---|---|
| 额度耗尽 | `CooldownUsageLimit` (`"usage_limit"`) | HTTP 429（或流式预读等效 429）且 body 为 `usage_limit_reached` | 60s（上限 30 天） | 是：`resets_at` / `resets_in_seconds` / `Retry-After` 取最晚 | 是（`account_cooldown`） | 是（`account_recovered`） |
| 付费/配额拒绝 | `CooldownQuota` (`"quota"`) | HTTP 402（含预读等效） | 60s（上限 30 天） | 是：`Retry-After` | 是（`account_cooldown`） | 是（`account_recovered`） |
| 鉴权/权限拒绝 | `CooldownAuth` (`"auth"`) | HTTP 401 / 403（含预读等效） | 300s | 否（忽略 `Retry-After`） | 是（`account_cooldown`） | 是（`account_recovered`） |
| 普通限流 | `CooldownRateLimit` (`"rate_limit"`) | 非 `usage_limit_reached` 的 HTTP 429（含预读等效） | 30s（上限 30 天） | 是：`Retry-After` | **否** | **否** |
| 临时刷新失败 | `CooldownRefresh` (`"refresh"`) | `AccessToken` 刷新遭遇网络/5xx 等临时失败（非 `invalid_grant`、非客户端取消） | 30s | 否 | 已有 `account_refresh_failed`（不重复写 `account_cooldown`） | 已有 `account_refresh_recovered` / 真实调用 `account_recovered` |

关键不变式：

1. **常开语义**：移除 `m.sharedCooldown` 门控对冷却读写的影响。`SetSharedCooldown` 保留为空操作或仅兼容旧测试签名前移除无用门控，`SharedCooldownEnabled()` 恒返回 `true`（对外 `admission.sharedCooldown` 恒为 `true`，确保旧前端也能正确展示冷却状态）。
2. **单调不缩短**：同一账户已有未到期冷却时，新的冷却若 `until` 不晚于当前 `cooldownUntil`，不缩短已有冷却；仅当 `until` 更晚，或未冷却→进入冷却时更新 `cooldownUntil`、`cooldownReason`、`cooldownStatus`。
3. **请求序号防迟到与恢复证据**：
   - 沿用 `item.cooldownFloor`：手动解除冷却（`ClearCooldown`）或外部凭据替换（`resetInvocationsLocked`）时将 `cooldownFloor = m.invocationSeq.Load()`，序号 `<= cooldownFloor` 的在途请求迟到失败不再写入冷却。
   - 在 `account` 上新增 `cooldownAbnormalSeq uint64`（与 `awaitingRecovery` 配合，由 `invocationMu` 或 `mu` 按现有锁序 `mu → invocationMu` 保护）：当发生**非普通限流**冷却（`usage_limit` / `quota` / `auth`）时，记录 `cooldownAbnormalSeq = max(cooldownAbnormalSeq, ticket.seq)` 并唤醒等待者；仅当之后新发起的真实尝试（`ticket.seq > cooldownAbnormalSeq` 且 `ticket.seq > invocationFloor`）**成功**时，清除 `cooldownAbnormalSeq` 并触发一次 `EventRecovered`（`account_recovered`）。
   - **成功不清除未到期冷却**；**冷却到期本身不产生恢复事件**；**普通 `rate_limit` 不更新 `cooldownAbnormalSeq`、不写事件**。
4. **锁序不变**：严格维持 `m.mu` → `m.invocationMu` → `m.statsMu` / `item.watchers.mu`，绝不反向嵌套，也不与 `server.cfgMu` 嵌套。

### 4.2 账户选择与状态摘要（`SelectAccount` / `InspectAccounts`）

在 `internal/chatgptauth` 新增无副作用、单锁快照式选择接口，避免调用方在循环里多次加锁出现竞态：

```go
type AccountSelection struct {
    AccountID       string
    HasMore         bool      // 排除本次选中账户与 excluded 后，是否还有其他可选择账户
    SoonestCooldown time.Time // 所有被跳过的冷却账户中最早恢复时间
    PausedCount     int
    CooldownCount   int
    ReauthCount     int
    MissingCount    int
}
```

`Manager.SelectAccount(accountIDs []string, excluded map[string]struct{}) AccountSelection`：

1. 先调用一次 `m.syncShared()` 同步跨实例暂停与凭据状态。
2. 持 `m.mu.RLock()` 按 `accountIDs` **严格顺序**扫描：
   - 跳过已在 `excluded` 中的 ID；
   - 账户不存在 → `MissingCount++`；
   - `item.Paused` → `PausedCount++`；
   - `item.NeedsReauth || (item.RefreshToken == "" && !item.ExpiresAt.After(now))` → `ReauthCount++`；
   - `!m.cooldownUntilLocked(item).IsZero()` → `CooldownCount++` 并更新最小 `SoonestCooldown`；
   - 其余即 **可选择账户**：首次命中写入 `AccountID`，再次命中置 `HasMore = true` 后即可提前退出（但若要用于前置全不可选汇总，未命中任何可选账户时会完整扫完并给出精确统计）。
3. 另提供 `Manager.InspectAccounts(accountIDs []string)`（只读统计，不排 `excluded`，用于健康检测、`quotaAware` 和 `untilDisconnect` 恢复时间计算）。
4. 另提供 `Manager.ReportAccountCooldown(ticket *InvocationTicket, class CooldownClass, status int, until time.Time)`（以及无 ticket 的刷新失败冷却入口 `ReportRefreshCooldown(id, provider string)`），统一替代原单一 `ReportUsageLimit`（保留 `ReportUsageLimit` 作为 `CooldownUsageLimit` 薄包装，平滑兼容现有测试）。

### 4.3 `AccountView` 冷却字段扩展

在 `AccountView` 新增可选字段（仅冷却未到期时下发，无敏感信息）：

- `CooldownUntil string`（已有，RFC3339）
- `CooldownReason string`（新增，枚举：`usage_limit` / `quota` / `auth` / `rate_limit` / `refresh`）
- `CooldownStatus int`（新增，触发冷却的 HTTP 状态码，如 `429` / `401` / `402` / `403`，刷新失败为 0 省略）

同时 `chatGPTAdmissionView` 同步透出 `CooldownReason` 与 `CooldownStatus`，`SharedCooldown` 恒为 `true`。

## 5. 主转发链路与候选内账户切换（`cmd/gateway`）

### 5.1 候选前置准入过滤（`runInference`）

遍历候选 `candidate` 时，对 `authType == "chatgptOAuth"` 统一用 `accountIDs := candidate.Provider.BoundAccountIDs()`：

1. **未绑定任何账户**：仅当 Provider 停用时配置合法，已被最前面的禁用过滤跳过；若异常出现空列表，按 `build_error` 跳过。
2. **一次性快照预检**（替代原 `candidateAccountPaused` + `candidateAccountCooldown` 两次独立检查）：调用 `s.chatgptAuth.SelectAccount(accountIDs, nil)`：
   - 若 `sel.AccountID != ""`：存在至少 1 个 **可选择账户**，进入后续协议兼容、熔断、上下文窗口检查与内层循环。
   - 若 `sel.AccountID == ""`（该 Provider 下全部绑定账户均不可选，不进入熔断 `Allow`、不消耗 `maxAttempts`）：
     - 若为 `untilDisconnect` 模式：
       - 若 `!sel.SoonestCooldown.IsZero()`（至少 1 个账户在冷却中）：等待至 `sel.SoonestCooldown`（响应客户端断开）后重检当前候选；
       - 若无任何冷却账户（全部暂停 / 需重授权 / 缺失，无自动恢复时间）：不无限空等，直接按下方终态中止，结束持续重试。
     - 否则记录跳过统计、日志明细与 `trail`：
       - **存在冷却账户（`sel.CooldownCount > 0`）**：计入 `cooldownSkips++`，更新全局 `soonestCooldown`，记 `AttemptDetail{Kind: "account_cooldown", Reason: "account_cooldown", RetryAfterMs: ...}`；对每个冷却账户调用 `RecordAdmissionSkip(id, SkipCooldown)`（仅当单账户或按跳过归属记账——见第 5.6 节口径）。
       - **无冷却但存在需重授权或缺失（`sel.ReauthCount > 0 || sel.MissingCount > 0`）**：计入 `accountAuthSkips++`（新增计数器），记 `AttemptDetail{Kind: "account_auth_skip", Reason: "account_reauth_required"}`。
       - **全部为人工暂停（`sel.PausedCount > 0`）**：沿用现有 `pausedSkips++`，记 `AttemptDetail{Kind: "account_paused", Reason: "account_paused"}`。

### 5.2 候选内账户切换循环

结构与 `apiKeys` 内层循环同构，两者互斥（配置校验已禁止 OAuth 与 `apiKeys` 共存）：

```
外层：localRetry 循环（有限次 / untilDisconnect）
  └─ 内层：账户切换循环（共享一次 chainRemaining 预算）
       1. sel := s.chatgptAuth.SelectAccount(accountIDs, excludedAccounts)
       2. 若 sel.AccountID == ""：
            - 若 candidateActualAttempts == 0：本轮在进入后变为无可选账户，按原因归还 breaker 探针并退出本候选
            - 若 candidateActualAttempts > 0：本候选账户耗尽；若 untilDisconnect 且有冷却恢复时间则转外层等待，否则退出内层
       3. allowAccountSwitch := sel.HasMore（且非 client 超时模式时 chainRemaining >= 1s）
       4. 调用 forwardAttempt(..., oauthAccountID: sel.AccountID, allowAccountSwitch: allowAccountSwitch, chainBudgetMs: ...)
       5. 处理结果：
            - 准入前竞态被暂停/进入冷却（outcome.accountPaused / outcome.accountCooldown，未发请求）：
              将 sel.AccountID 加入 excludedAccounts；若仍有可选账户立即 continue 切下一账户，不再把整个候选误判为暂停！
            - 本地取/刷新 OAuth 令牌失败（outcome.oauthErr != nil，未发请求）：
              若非客户端取消且非 ErrReauthorizationRequired（临时失败），记 30s refresh 冷却；
              若存在下一个可选账户且剩余预算充足（或未耗尽预算），将 detail.Outcome 置为 "account_switched"，加入 excludedAccounts，立即 continue 切下一账户！
            - 上游返回账户相关失败并被 ShouldRetry 判定切换（outcome.accountSwitch == true）：
              写入账户冷却（usage_limit / quota / auth / rate_limit），将 sel.AccountID 加入 excludedAccounts，
              记录 trail（如 provider#acc_1:429/usage_limit），若剩余预算 > 0（或 disableGenerationTimeout）则 continue 切下一账户。
            - 最后一个可选账户短暂 429（非 usage_limit_reached、非 freeAttempt、且有本地重试额度）：
              暂缓冷却，交外层按 localRetryIntervalMs 重试同一账户；重试耗尽或仍失败时写入冷却。
            - 其他失败（5xx / 网络传输错误 / 普通 400 / queue_timeout）：
              不切账户，退出内层，按既有 localRetry 或路由 failover 逻辑处理。
```

### 5.3 `forwardAttempt` 中的精确改动

1. `forwardAttemptInput` 新增：
   - `oauthAccountID string`：本次尝试锁定的具体账户 ID（空时回落 `candidate.Provider.AccountID`，保证诊断和旧测试无缝兼容）。
   - `allowAccountSwitch bool`：当前候选是否还有下一个可选择账户。
2. `forwardAttempt` 内所有对 `p.AccountID` 的读取（`in.detail.AccountID`、`WatchAdmission`、`BeginInvocationWith`、`AccessToken`、`IsPaused`、`CooldownUntil`、`AcquireGroup*`、`InvocationCurrent`、`recordChatGPTAdmissionSkip`）统一改为使用解析后的 `accountID`。
3. `forwardAttemptOutcome` 新增 `accountSwitch bool` 与 `cooldownClass chatgptauth.CooldownClass`（供外层统一区分切换原因和 trail 格式）。
4. `ShouldRetry` 回调增加账户切换优先分支（位于 `keyTicket` 分支同级）：
   - 当 `p.AuthType == "chatgptOAuth" && in.allowAccountSwitch && isAccountRelatedFailure(upstreamCode)`（`401 / 402 / 403 / 429`，含流式预读等效状态码）：
     - 检查 `in.disableGenerationTimeout || remaining >= time.Second`；
     - 满足时：`abandonAccountSwitch = true`，`abandonBreaker = breaker.OutcomeIgnored`，`abandonReason = accountFailureReason(upstreamCode, errorBody)`，`abandonFree = isAccountSwitchFreeAttempt(...)`，返回 `true`。
   - **关键细节**：`OnErrorBody` 与 `ShouldRetry` 的调用顺序！核对 `internal/proxy/proxy.go` 确认非 2xx HTTP 响应在调用 `ShouldRetry` 前是否已回调 `OnErrorBody`；若是流式预读失败（`UpstreamStreamError`），`err` 携带 `Raw` JSON 字节，解析 `usage_limit_reached` 时同时兼容 `errorBody` 和 `streamErr.Raw`，确保流式预读触发的 `usage_limit_reached` 也能精准提取 `resets_at` / `resets_in_seconds`！
5. **非切换情况下的最后账户冷却**：
   - 当已是最后一个可选择账户（`allowAccountSwitch == false`）且进入终态透传或跨候选转移时，仍须对 `429 usage_limit_reached`、`401/402/403` 及非暂缓的普通 `429` 写入账户冷却，使后续请求立刻跳过该账户。
   - 若上游响应为 `401 / 402 / 403` 且启用了 `localRetry`，与 `apiKeys` 一致禁止在同一个已认证/付费失败的账户上原地 `localRetry`（`localOK = false`）。
   - 若本次真实尝试成功，且是 `invocation` 记录到的成功：调用 `FinishInvocation` 时若该账户此前因非限流冷却过且 `ticket.seq > cooldownAbnormalSeq`，触发 `account_recovered` 事件。

### 5.4 无真实请求时的终态优先级

保持现有优先级并精确落实 Q12：

1. `all_candidates_disabled` / `all_candidates_paused`（503，无 `retry-after`）：全部候选因 Provider 停用或账户人工暂停跳过，且**没有任何冷却跳过或授权阻断跳过**。
   - 注意 Q12 混合场景：若一个多账户 Provider 内部混合「A 暂停 + B 冷却」，该 Provider 归入 `cooldownSkips`（而非 `pausedSkips`）；若路由中候选 1 为停用 Provider、候选 2 为冷却中的 OAuth Provider，仍遵守既有的「若存在非停用跳过按整体优先级判断」规则——需要确认与现有 `main.go:1627` 的 `case attempts == 0 && (disabledSkips > 0 || pausedSkips > 0)` 交互！
   - 具体规则（兼顾现有单候选测试与 Q12）：
     - 单个多账户 Provider 无可选账户时：有冷却 → 只增 `cooldownSkips`；无冷却有需重授权/缺失 → 只增 `accountAuthSkips`；全暂停 → 只增 `pausedSkips`。
     - 路由级无任何真实尝试时：
       - 若存在 `cooldownSkips > 0 || cooldownTriggered` 且没有未跳过的其他可用候选：**仅当全部候选都停用/暂停**时才返回 `all_candidates_disabled` / `all_candidates_paused`；只要存在因为冷却不可用的候选（而其余仅是停用/暂停），返回 **429 `account_usage_limited`** + 最早 `retry-after`（若与既有单候选测试完全一致：现有单候选全停用/全暂停时 `cooldownSkips == 0`，不受影响）。
       - 若 `cooldownSkips == 0` 且存在 `accountAuthSkips > 0`：返回 **503 `account_reauth_required`**（无 `retry-after`），提示「全部候选上游绑定的 ChatGPT OAuth 账户需要重新授权或不可用」。
       - 其余沿用原有顺序：`keySkips`（503 `no_selectable_provider_key`）→ `breakerSkips`（503 `breaker_open`）→ `freeSkips`（429 `all_candidates_rate_limited`）→ `contextSkips`（413）→ `buildErr`（400）。
   - 实现前在 `cmd/gateway/chatgpt_pause_test.go` 与 `chatgpt_admission_test.go` 逐条对照回归，确保既有「候选 1 暂停 + 候选 2 冷却」用例行为完全清晰一致（如有旧测试断言「暂停优先于冷却」，会在实现时核对并同步明确）。

### 5.5 调度联动（`untilDisconnect` / `quotaAware` / 会话粘性）

1. **`untilDisconnect`**：
   - 候选前置全不可选：有冷却恢复时间则 `waitUntilContext(r.Context(), sel.SoonestCooldown)` 后重检；全暂停/全需重授权则直接退出候选，不死等。
   - 候选内层账户耗尽：若所有绑定账户都已在本轮尝试/排除完，查询 `InspectAccounts` 的最早冷却时间（以及最后一次返回的 `retryAfter` / `cooldownUntil`）；有恢复时间则 `waitRetryUntil` 后清空 `excludedAccounts` 继续下一轮，无恢复时间则退出。
   - 热重载刷新：`persistentCandidateEntered` 每轮外层重试刷新 `currentProviderSnapshot(name)`，实时感知 `accountIds` 增删与启停。
2. **`quotaAware`**：
   - `applyQuotaOrder` 对每个 OAuth 候选调用 `s.chatgptAuth.BestQuotaTier(p.BoundAccountIDs())`：
     - 仅在**可选择账户**中取最小值（`QuotaNormal(0) < QuotaLow(1) < QuotaExhausted(2)`）；
     - 若没有任何可选择账户，返回 `QuotaExhausted(2)`。
3. **会话粘性**：
   - `candidateKey(c)` 对 OAuth 候选改为：`c.Provider.Name + "/" + c.TargetModel + "@" + strings.Join(c.Provider.BoundAccountIDs(), ",")`。
   - 调整账户列表或顺序自动失效旧粘性；正常运行时候选内部切换账户不改变候选粘性键。
4. **`hasCompatibleNext` 判定**：
   - `candidateAccountBlocked(p)` 改为：`s.chatgptAuth.SelectAccount(p.BoundAccountIDs(), nil).AccountID == ""`。只要 Provider 还有至少 1 个可选择账户，就不算被阻断。

### 5.6 账户统计与事件（`internal/chatgptauth/accountstats.go`、`cmd/gateway/main.go`）

- 账户级跳过计数：
  - 单账户 Provider 前置跳过时记录该账户的跳过原因（与现有一致）；
  - 多账户 Provider 前置全部不可选时，按每个绑定账户自身的阻断原因分别记 1 次跳过（暂停记 `SkipAccountPaused`，冷却记 `SkipCooldown`，需重授权记 `SkipAuthorization`），保证每个账户的统计面板准确反映被跳过次数。
- `chatGPTBindingChanges(oldCfg, newCfg)`：
  - 比较同一个 Provider 变更前后的绑定账户集合（`BoundAccountIDs()`）：
    - 单→单改绑保持原事件文案；
    - 多账户新增、移除或重排按集合差生成精准的 `account_binding_changed` 事件（新增账户列表、移除账户列表、或仅顺序调整），`AccountIDs` 覆盖所有受影响账户 ID。

## 6. 附属出网与管理路径适配

| 路径 | 文件 | 多账户改造要点 |
|---|---|---|
| **模型目录查询** (`GET /api/providers/models`) | `cmd/gateway/provider_queries.go` | 连接指纹改用 `BoundAccountIDs()`；按配置顺序遍历所有可选择账户（跳过暂停、冷却、需重授权）；遇 `401/402/403/429` 或本地令牌获取失败切下一账户，**不写入账户冷却**，共享 10s `providerCatalogBudget`；缓存按成功命中的具体账户 `CatalogIdentity` 校验；全部失败返回最后错误或 503 无可选账户。 |
| **Provider 健康检测** (`/health`, `POST /api/providers/health`) | `cmd/gateway/main.go` (`chatGPTProviderStatus`) | 遍历 `BoundAccountIDs()` 分类统计：可选账户（及其经该 Provider 的最近调用 `ProviderInvocation`）、冷却账户、暂停账户、需重授权/缺失账户。仍有可选账户时按可选账户聚合（有 `success` → `ok`；无 `success` 但有 `unknown` → `unverified`；仅刷新警告 → `warn`；全部可选账户最近调用都失败 → `error`/`warn`），并在 `Message` 中附带 `X/Y 个账户可选`（多账户时展示，单账户保持简洁兼容）。无可选账户时：有冷却 → `warn`（提示全部冷却中及最早恢复）；有需重授权/缺失 → `error`；全暂停或未绑定 → `unchecked`。 |
| **调试控制台** (`POST /api/debug/run`) | `cmd/gateway/debug_console.go` | `route` / `target` 模式复用 `runInference` 自动获得完整多账户切换与冷却；`provider` 隔离模式对齐 `apiKeys` 调试循环：用 `SelectAccount` 按序尝试可选择账户，遇账户相关失败在共享预算内切下一账户（`diagnostic: true`，**不更新冷却与熔断**），每步写入 `AttemptDetail.AccountID` 与 `account_switched` 轨迹。 |
| **账户侧诊断** (`POST /api/chatgpt/accounts/{id}/diagnose`) | `cmd/gateway/chatgpt_diagnose.go` | 鉴权校验从 `provider.AccountID != id` 放宽为 `!provider.HasBoundAccount(id)`；发起推理诊断时通过 `forwardAttemptInput.oauthAccountID = id` 且 `allowAccountSwitch = false` **严格锁定这 1 个账户**，绝不切到同 Provider 的其他账户。 |
| **账户绑定 / 解绑 / 删除** | `cmd/gateway/main.go` | `chatGPTAccountReferences(cfg)` 扫描所有 `BoundAccountIDs()`，删除账户前拒绝任何被引用账户（409）。<br>`DELETE /api/chatgpt/accounts/{id}/bindings/{provider}`：若为 `accountId` 匹配则清空并禁用；若为 `accountIds` 命中则移除该项——剩余 ≥ 2 项保留 `accountIds` 且保持启用，剩余 1 项归一化回单值 `accountId` 且保持启用，剩余 0 项清空并自动禁用。<br>`PUT /api/chatgpt/accounts/{id}/bindings/{provider}`：若目标 Provider 已含该 `id` 幂等返回 200；若目标当前是未绑定或单账户模式（`accountId`）保持原「绑定/换绑」语义（可选 `?mode=append` 支持从单账户升级追加）；若目标当前是多账户模式（`len(accountIds) >= 2`）默认**追加到列表末尾**（检查上限 100），若原禁用则自动启用。 |

## 7. 前端管理与观测界面（`cmd/gateway/web/src/`）

1. **配置归一化与序列化**（`00-state`、`02-config-normalize`、`07-nav-payload`、`10-preview-yaml`）：
   - Provider 对象同时兼容 `accountId` 与 `accountIds`，表单统一维护 `providerForm.accountIds`（字符串数组）。
   - 保存与 YAML 预览时：`accountIds.length === 1` 写 `accountId`，`accountIds.length >= 2` 写 `accountIds`（均不写另一字段）；空列表在停用态合法。
   - `chatgptAccountLimits` 移除 `sharedCooldown` 表单控件与新下发（兼容读取旧数据不报错），说明文案更新为「所有 ChatGPT OAuth 账户默认启用跨 Provider 共享冷却」。
2. **Provider 编辑抽屉 & Provider 列表**（`11-providers.js.part`、`14-chatgpt-manage.js.part`、`index.template.html`）：
   - 选择 `authType = chatgptOAuth` 时，展示「绑定账户（按顺序优先使用）」有序列表：
     - 每行显示序号（#1, #2...）、邮箱/ID、套餐、状态徽章（暂停 / 冷却倒计时与原因 / 需重授权 / 新鲜主窗口剩余百分比），以及上移、下移、移除按钮；
     - 底部保留带搜索过滤的账户选择器，点击添加账户到列表末尾（已在列表中的账户禁用/标灰「已添加」，上限 100）。
   - Provider 表格单元格展示摘要：单账户维持原邮箱显示；多账户显示「首账户邮箱 等 N 个账户」及可选/冷却计数徽章。
   - `providerChatGPTAccountPaused(provider)` 改为仅当全部绑定账户均暂停时才标「已暂停」，部分暂停显示提示。
3. **账户管理页绑定与冷却展示**（`11-providers.js.part`、`14-chatgpt-manage.js.part`、`15-chatgpt-observe.js.part`、`index.template.html`）：
   - `chatGPTAccountSavedProviders` 与诊断下拉列表按 `provider.accountIds` / `provider.accountId` 共同判断。
   - 账户页「绑定 Provider」弹窗：列出未包含当前账户的所有 OAuth Provider；选中多账户 Provider 时文案明确提示「将追加到列表末尾」，选中单账户 Provider 保持「更换绑定」（或允许选择操作）提示。
   - 账户冷却徽章与准入详情同时展示冷却原因（额度耗尽 / 限流 / 鉴权拒绝 / 付费拒绝 / 刷新失败）与截止时间，始终显示「解除冷却」按钮（不再判断 `admission.sharedCooldown` 为 false 隐藏）。
4. **请求日志与运行异常观测**（`09-format-metrics.js.part`、`index.template.html`）：
   - 请求日志尝试明细行新增展示 `detail.accountId`（优先映射为已知账户邮箱 + ID 提示）。
   - `attemptOutcomeLabel` 新增 `account_switched` → `账户切换`；`attemptDetailExplanation` 补充 `429/usage_limit`、`429/account_rate_limit`、`401/account_auth`、`403/account_auth`、`402/account_quota`、`account_refresh_failed`、`account_reauth_required` 中文说明。
5. **配置迁移页**（`13-config-transfer.js.part`、`index.template.html`）：
   - 导出列表与导入预览展示多账户数量与全部 `sourceAccountIds`；映射冲突（`duplicate_account_mapping`）在预览阻断项清晰标出。
6. **前端产物构建与校验**：
   - 修改完 `cmd/gateway/web/src/` 后必须运行 `go run ./cmd/webbuild` 重建 `cmd/gateway/web/index.html`（如有新增 Tailwind 类名同时运行 `make web-css`），并用 `webbuild -check` 与 `TestRepoArtifactMatchesSources` 验收。

## 8. 并行实现波次规划（面向子代理并行）

为避免多个子代理修改同一文件导致冲突，按清晰的文件所有权划分为 4 个波次：

- **Wave 1（底层基础，2 个子代理并行，文件完全无交集）**：
  - **T1（配置与迁移）**：`internal/config/config.go`、`internal/config/transfer.go`、`config.example.yaml` 及对应 `internal/config/*_test.go`。
  - **T2（OAuth 账户管理器冷却与选择）**：`internal/chatgptauth/cooldown.go`、`internal/chatgptauth/manager.go`、`internal/chatgptauth/state.go`、`internal/chatgptauth/admission.go`、`internal/chatgptauth/quota.go`、`internal/chatgptauth/events.go` 及对应 `internal/chatgptauth/*_test.go`。
- **Wave 2（网关主链路与附属后端，Wave 1 完成后由 2–3 个子代理按文件分工并行）**：
  - **T3（主转发候选循环、准入、调度与绑定管理 API）**：`cmd/gateway/main.go`、`cmd/gateway/chatgpt_admission.go`、`internal/proxy/proxy.go`（核对流式预读 `Raw` 透传）及主链路测试 `cmd/gateway/chatgpt_multi_account_test.go`、更新既有 `chatgpt_admission_test.go` / `chatgpt_pause_test.go`。
  - **T4（附属路径：模型目录、调试控制台、账户诊断）**：`cmd/gateway/provider_queries.go`、`cmd/gateway/debug_console.go`、`cmd/gateway/chatgpt_diagnose.go` 及各自 `*_test.go`。
- **Wave 3（Web 前端与产物，Wave 2 完成后或与 T4 并行，由 1–2 个子代理完成）**：
  - **T5（Web 表单、配置归一化、迁移、日志观测、冷却展示与模板重构 + `webbuild`）**：`cmd/gateway/web/src/**`、`cmd/gateway/web/index.html`（及按需 `vendor/tailwind.css`）。
- **Wave 4（总集成测试、文档同步与浏览器验证）**：
  - **T6**：本机 Go 全量 `go test ./...`、`go vet ./...`、`go test -race ./...`、`webbuild -check`、`CGO_ENABLED=0 go build`、Chrome CDP 前端脚本验证、更新 `CLAUDE.md` 关键机制摘要。

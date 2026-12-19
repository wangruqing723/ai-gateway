> 实现方：Claude（文档模式）

# ChatGPT OAuth Provider 多账户绑定与候选内账户切换任务清单

> 设计文档：[DESIGN.md](./DESIGN.md)｜接口契约：[API_SPEC.md](./API_SPEC.md)｜领域术语：[CONTEXT.md](../../CONTEXT.md)｜架构决策：[ADR 0004](../adr/0004-chatgpt-multi-account-shared-cooldown.md)

## Wave 1：底层配置与账户冷却核心（T1 与 T2 文件完全独立，可并行）

[x] T1：扩展配置模型、校验、模板与迁移映射支持 `accountIds` | P0 | 1h | 无
- 改动文件：`internal/config/config.go`、`internal/config/transfer.go`、`config.example.yaml`、`internal/config/*_test.go`
- 验收要点：
  - `Provider` 新增 `AccountIDs []string` 及 `UsesAccountList()` / `BoundAccountIDs()` / `HasBoundAccount()` / `PrimaryAccountID()`；
  - 严格校验 `accountId` 与 `accountIds` 互斥、上限 100、非空无空白、单 Provider 去重、非 OAuth 禁用、启用态至少绑定 1 个；
  - `chatgptAccountLimits.sharedCooldown` 保持兼容解析；更新 `config.example.yaml`；
  - `transfer.go` 支持 `sourceAccountIds` 收集、逐项映射及 `duplicate_account_mapping` 拦截，补齐单测。

[x] T2：重构 `internal/chatgptauth` 为常开分类共享冷却与有序账户选择 | P0 | 1.5h | 无
- 改动文件：`internal/chatgptauth/cooldown.go`、`internal/chatgptauth/manager.go`、`internal/chatgptauth/state.go`、`internal/chatgptauth/admission.go`、`internal/chatgptauth/quota.go`、`internal/chatgptauth/events.go`、`internal/chatgptauth/*_test.go`
- 验收要点：
  - 账户冷却改为全账户常开，支持 `usage_limit` / `quota` / `auth` / `rate_limit` / `refresh` 五类冷却原因与状态码，单调不缩短、遵守 `cooldownFloor`；
  - 普通 `rate_limit` 不发异常事件且不记恢复基线；非普通限流冷却发 `account_cooldown` 并在后续新请求（`seq > abnormalSeq`）成功后发 `account_recovered`；
  - 新增 `SelectAccount(accountIDs, excluded)`、`InspectAccounts(accountIDs)`、`BestQuotaTier(accountIDs)`、`ReportAccountCooldown`、`ReportRefreshCooldown`；
  - `AccountView` 透出 `cooldownReason` / `cooldownStatus`，保持锁序 `mu → invocationMu → statsMu/watchers.mu`，补齐并发与 race 单测。

## Wave 2：主转发链路与附属后端接口（依赖 T1、T2；T3 与 T4 可并行）

[x] T3：实现候选内多账户切换、调度联动、终态优先级与绑定管理 API | P0 | 2.5h | T1, T2
- 改动文件：`cmd/gateway/main.go`、`cmd/gateway/chatgpt_admission.go`、`internal/proxy/proxy.go`（核对流式预读 `Raw` 透传）、`cmd/gateway/*_test.go`
- 验收要点：
  - `forwardAttemptInput` 支持显式 `oauthAccountID` 与 `allowAccountSwitch`，内层按序切换账户（额度耗尽、普通 429、401/402/403、本地令牌刷新失败、准入前竞态暂停/冷却），共享一次超时预算、不消耗 `maxAttempts`/`localRetry`、熔断记 `OutcomeIgnored`、每次重新申请队列槽；
  - 最后 1 个可选账户的短暂普通 429 先走本地重试再冷却；401 直接冷却切换不强制刷新；`queue_timeout` 与 5xx/传输错误/普通 400 不切账户；流式预读等效 429（含 `usage_limit_reached` `Raw`）正确触发切换与冷却；
  - 联动 `untilDisconnect`（仅等冷却恢复，全暂停/全重授权中止）、`quotaAware`（`BestQuotaTier`）、会话粘性（含序账户列表）；
  - 落地 Q12 混合不可选终态优先级（含 `account_reauth_required` 503）与 `AttemptDetail`（`accountId` / `account_switched` / `AttemptTrail`）；
  - 适配绑定/解绑（多账户移除保留剩余启用、移除最后一个才禁用；多账户绑定默认追加）、删除引用校验、`chatGPTAccountReferences`、`chatGPTBindingChanges`、`chatGPTProviderStatus`、及 `validateChatGPTAccountReference`；
  - 补齐覆盖全部场景的单元/集成测试并更新受常开冷却影响的既有测试。

[x] T4：适配模型目录查询、调试控制台与账户侧诊断 | P1 | 1.5h | T1, T2
- 改动文件：`cmd/gateway/provider_queries.go`、`cmd/gateway/debug_console.go`、`cmd/gateway/chatgpt_diagnose.go` 及各自 `*_test.go`
- 验收要点：
  - `writeChatGPTProviderModels` 支持按序尝试多个可选账户（共享 10s、不写冷却）并更新连接指纹；
  - `debug_console.go` 的 `provider` 模式支持多账户顺序切换验证且不改冷却与熔断，逐条记录 `AttemptDetail.AccountID` 与 `account_switched`；
  - `chatgpt_diagnose.go` 允许选用包含该账户的任意多账户 Provider，并严格锁定单账户不切换；
  - 补齐三条路径的多账户单测。

## Wave 3：Web 管理界面与前端产物（依赖 T1–T4 契约稳定；可由独立前端子代理完成）

[x] T5：适配 Web 界面多账户编辑、冷却展示、迁移映射、日志明细并重建前端产物 | P1 | 2h | T1, T2, T3, T4
- 改动文件：`cmd/gateway/web/src/index.template.html`、`cmd/gateway/web/src/app/00-state.js.part`、`02-config-normalize.js.part`、`07-nav-payload.js.part`、`09-format-metrics.js.part`、`10-preview-yaml.js.part`、`11-providers.js.part`、`13-config-transfer.js.part`、`14-chatgpt-manage.js.part`、`15-chatgpt-observe.js.part`、`cmd/gateway/web/index.html`（及按需 `cmd/gateway/web/vendor/tailwind.css`）
- 验收要点：
  - Provider 抽屉支持有序多账户列表（搜索添加、上移/下移、移除、展示套餐/暂停/冷却/重授权/新鲜用量），单账户落盘 `accountId`、多账户落盘 `accountIds`，YAML 预览与配置归一化同步；
  - 设置页移除 `sharedCooldown` 开关并更新说明；账户页展示冷却原因与截止时间，始终提供手动解除冷却；账户绑定弹窗对多账户 Provider 提示追加末尾；
  - 请求日志尝试明细展示 `accountId`（映射邮箱）与 `account_switched` 中文解释；配置迁移页展示多账户列表并提示重复映射阻断；
  - 运行 `go run ./cmd/webbuild`（必要时 `make web-css`）重建产物并确保 `webbuild -check` 通过。

## Wave 4：全量验收与文档同步（依赖 T3、T4、T5）

[x] T6：本机全量测试、竞态检测、构建验收、浏览器回归与文档更新 | P0 | 1h | T3, T4, T5
- 验收命令与清单：
  - 本机 Go 直接运行 `go test ./...`、`go test -race ./...`、`go vet ./...`、`go run ./cmd/webbuild -check`、`CGO_ENABLED=0 go build -o /tmp/ai-gateway ./cmd/gateway` 全通过；
  - 用系统 Chrome / CDP 或 `scripts/verify-chatgpt-*.cjs` 核对前端关键交互（多账户添加调序、冷却原因与解除、日志明细、无脚本报错）；
  - 更新 `CLAUDE.md` 中 ChatGPT OAuth 多账户与常开冷却的关键机制摘要；
  - 向用户汇报实跑结果并按「提交确认」规则等待确认。

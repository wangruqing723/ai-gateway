---
status: accepted
date: 2026-12-19
---

# ChatGPT OAuth 多账户复用共享账户冷却并常开

单个 ChatGPT OAuth **Provider** 现支持绑定有序多账户列表（`accountIds`），但额度、限流、暂停与令牌生命周期天然属于全局独立的 **ChatGPT OAuth 账户** 实体，而非私有归属于某个 **Provider**。因此候选内 **账户切换** 直接读取并写回 `internal/chatgptauth` 的全局共享账户状态与冷却，不复用 `internal/keypool` 按 Provider 复制私有冷却池，也不新增按 Provider 自定义冷却毫秒数的配置项。同时，**账户冷却** 改为对所有 ChatGPT OAuth 账户常开生效，不再受 `chatgptAccountLimits.sharedCooldown` 开关控制；旧配置中的该字段继续兼容解析以免升级报错，网页端移除该开关，保留逐账户手动解除冷却。

## Considered Options

- **复用 `keypool` 维护 Provider 私有冷却池**：与 `apiKeys` 结构最接近，但同一账户绑定在多个 Provider 上时会各自撞墙一次，冷却状态割裂，且与账户管理页的全局暂停、凭据世代和手工解除冷却难以对齐。
- **保留 `sharedCooldown` 默认关闭，仅对多账户强制开启**：会导致同一账户在单账户 Provider 与多账户 Provider 之间出现不一致的准入和冷却语义，增加排查心智负担。
- **为 OAuth Provider 开放类似 `keyCooldown` 的可配置时长**：额度耗尽优先遵循上游返回的精确重置时间，其余鉴权、付费、限流与临时刷新失败采用与多密钥一致的内置默认时长已覆盖绝大多数场景，避免配置膨胀。

## Consequences

- `chatgptAccountLimits.sharedCooldown` 保留 YAML 兼容解析但不再关闭账户冷却，后续维护者不得把「忽略 `sharedCooldown: false`」误判为漏接缺陷。
- `internal/chatgptauth` 的共享冷却状态从单一额度耗尽扩展为按失败类别（额度耗尽、限流、鉴权、付费、临时刷新失败）记录原因与截止时间，并在所有引用该账户的 Provider 之间共享。
- 任一账户凭据替换、重新授权或手动解除冷却都会通过请求序号下限立即对所有绑定它的 Provider 生效；普通限流冷却不产生运行异常事件，非限流冷却在之后新发起的真实调用成功后产生恢复事件。

领域术语见 [CONTEXT.md](../../CONTEXT.md)。

> 实现方：Antigravity（文档模式，支持派发原生子代理按 Wave 并行实现）

# 上游请求敏感信息智能脱敏任务清单

> 设计文档：[DESIGN.md](./DESIGN.md)｜接口契约：[API_SPEC.md](./API_SPEC.md)｜领域术语：[GLOSSARY.md](../../GLOSSARY.md)｜架构决策：[ADR 0005](../adr/0005-request-redaction-reversibility-and-tool-guard.md)

## Wave 1：底层配置模型与纯 Go 脱敏核心包（T1、T2、T3 文件完全独立，可 3 路并行）

[x] T1：扩展配置模型、严格校验、默认值、示例模板与配置迁移引用检查 | P0 | 1.5h | 无
- 改动文件：`internal/config/config.go`、`internal/config/redaction.go`（新建）、`internal/config/redaction_test.go`（新建）、`internal/config/transfer.go`、`internal/config/transfer_test.go`、`config.example.yaml`
- 验收要点：
  - 新增 `RedactionConfig`、`RedactionPolicy`、`RedactionCustomWord`、`RedactionCustomRule`、`RedactionNeverMask`、`RedactionSemanticConfig`、`RedactionRerouteConfig`、`RedactionBinding`；
  - `Provider` / `Route` / `Target` 新增 `Redaction *RedactionBinding` 及 `ResolveRedactionPolicy` 覆盖解析函数（`target > route > provider > defaultPolicy`）；
  - 严格校验：策略名引用存在性、动作枚举合法性、RE2 正则可编译且不匹配空串、语义/分流公网地址护栏（默认仅允许回环/私有内网，公网须显式授权）；
  - `transfer.go` 导出/导入保留 `Redaction` 绑定并在导入预览提示缺失策略告警；同步更新 `config.example.yaml` 并补齐单测。

[x] T2：实现 `internal/redaction` 核心检测引擎、确定性占位符、内存还原表与代码安全豁免 | P0 | 2.5h | 无
- 改动文件：`internal/redaction/types.go`、`internal/redaction/vault.go`、`internal/redaction/detector_secrets.go`、`internal/redaction/detector_pii.go`、`internal/redaction/detector_custom.go`、`internal/redaction/engine.go`、`internal/redaction/engine_test.go`（均新建）
- 验收要点：
  - 实现 `FallbackVault`（进程随机密钥 HMAC-SHA256 确定性 8 位短哈希、请求级 `RequestRestoreTable` + 并发安全 TTL/LRU 兜底表、零明文落盘、`Clear()`）；
  - 实现 Layer 1 高置信度检测器：私钥块、主流 API Key 前缀、JWT、凭据连接串、上下文键名口令（含代码变量语法豁免 `$VAR`/`${...}`/`%s`/`{{...}}`）、IPv4（排除回环/广播/版本号）、邮箱（排除示例域）、手机号（排除 ID/路径/金额上下文）、身份证/银行卡（含校验位），以及默认关闭的易误伤类别；
  - 支持自定义词表（`ignoreCase`/`wholeWord`）、前缀/RE2 规则、`neverMask` 白名单、区间合并去重与零命中零拷贝；
  - 补齐覆盖误报、漏报、并发与 `-race` 的表驱动单测与基准测试（验证 100KB 文本延迟在毫秒级）。

[x] T3：实现协议感知 JSON 结构化遍历器与可选 Layer 2 语义模型适配器 | P0 | 2h | 无
- 改动文件：`internal/redaction/json_walk.go`、`internal/redaction/json_walk_test.go`、`internal/redaction/semantic.go`、`internal/redaction/semantic_test.go`、`internal/redaction/hint.go`（均新建）
- 验收要点：
  - 按 `anthropic`、`openai-chat`、`openai-responses`、`gemini` 四种上游格式精准遍历白名单文本叶子（含 `tool_use.input`/`function_call.arguments` 的 JSON 字符串叶子），**硬跳过** `thinking`/`redacted_thinking`/`signature`/`thoughtSignature`/`encrypted_content`、`tools` 定义与协议 ID；
  - 实现 `skipSystem` 与触发替换时的非前缀位置简短保留指令注入（`injectPreserveHint`）；
  - 实现 Layer 2 语义检测双适配器（`ner_http` 与复用本地 Provider 的 `provider` 模式）、块级 SHA-256 偏移缓存、超时控制与 `fallbackToRules` 降级逻辑，补齐单测。

## Wave 2：流式/非流式响应还原器与工具参数缓冲拦截（依赖 T2；T4 与 T5 文件独立，可并行）

[x] T4：实现非流式与流式响应还原器（前缀滑动窗口 + 宽容还原 + 工具参数逐调用完整缓冲拦截） | P0 | 2.5h | T2
- 改动文件：`internal/redaction/restore.go`、`internal/redaction/stream_restore.go`、`internal/redaction/restore_test.go`、`internal/redaction/stream_restore_test.go`（均新建）
- 验收要点：
  - 实现精确 + 宽容还原（大小写/多余空格仅在哈希精确命中表项时还原）与 JSON 字符串安全转义（处理 `"`、`\`、`\n` 等）；
  - 实现普通文本 SSE 前缀滑动窗口（无 `__AIGW_` 前缀零缓冲直吐，跨 chunk 切碎占位符无缝还原）；
  - 实现 Anthropic / OpenAI Chat / OpenAI Responses 三种客户端格式的 `tool_use` / `tool_calls` / `function_call` 参数逐调用完整缓冲校验：校验通过一次性写出，检测到孤儿占位符或不可逆掩码时按策略阻断（丢弃污染调用并通知外层发协议合规 SSE error）或告警放行；
  - 补齐跨 chunk 切分、含转义字符原值、孤儿占位符拦截、超大参数边界等单测。

[x] T5：扩展 `internal/metrics` 记录脱敏摘要与聚合指标 | P1 | 1h | T1
- 改动文件：`internal/metrics/metrics.go`、`internal/metrics/metrics_test.go`
- 验收要点：
  - `RequestLog` 新增 `Redaction *RedactionSummary`（零明文）；
  - `Collector` 新增脱敏聚合计数（`requestsApplied`、`totalHits`、`totalRestored`、`orphanBlocked`、`orphanWarned`、`requestsBlocked`、`requestsRerouted`、`failClosedErrors`、`byKind`），并输出到 `/api/metrics` 快照；
  - 补齐并发与指标聚合单测。

## Wave 3：代理转发、主链路编排、管理 API 与调试控制台接入（依赖 T1–T5）

[x] T6：在 `internal/proxy` 接入响应还原与流式工具参数残余拦截 | P0 | 2h | T4
- 改动文件：`internal/proxy/proxy.go`、`internal/proxy/redaction_test.go`（新建）
- 验收要点：
  - `proxy.Options` 支持可选 `ResponseRestorer`；
  - 同时覆盖非流式响应、同格式流式透传与跨格式流式转换三条出口；
  - 流式工具参数命中孤儿阻断时，丢弃污染事件并通过 `writeStreamFailure` 写出协议合规 SSE `error` 事件终止流；非流式命中阻断返回 502 `redaction_orphan_placeholder`；
  - 补齐三种客户端格式（Anthropic / OpenAI Chat / OpenAI Responses）的流式与非流式端到端代理单测。

[x] T7：在 `cmd/gateway` 串联候选脱敏、敏感请求本地分流、热重载、试跑 API 与调试控制台 | P0 | 2.5h | T1, T2, T3, T5, T6
- 改动文件：`cmd/gateway/main.go`、`cmd/gateway/redaction.go`（新建）、`cmd/gateway/redaction_test.go`（新建）、`cmd/gateway/debug_console.go`
- 验收要点：
  - `server` 持有 `redaction.Manager`，在 `applyRuntimeConfig` 中 `Reconcile` 热重载；
  - 候选循环内解析生效策略，支持同候选内多密钥/多账户切换与本地重试复用已脱敏请求体；
  - 实现敏感请求本地分流（命中敏感信息转向受信任本地目标，失败严格 Fail-Closed 返回 503 `redaction_reroute_failed`、绝不回退公网）；
  - 落地错误终态（`400 redaction_blocked`、`503 redaction_failed`、`503 redaction_reroute_failed`）与响应头 `x-ai-gateway-redaction*`，脱敏摘要写入 `RequestLog` 与 `metrics`；
  - 实现 `POST /api/redaction/test`（无状态试跑，零落盘）与 `POST /api/redaction/vault/clear`；
  - 调试控制台（`debug_console.go`）按已保存配置执行脱敏并回显脱敏摘要；补齐完整集成测试。

## Wave 4：Web 管理界面与前端产物（依赖 T7 契约稳定；可由独立前端子代理完成）

[x] T8：新增前端脱敏策略管理、试跑沙箱、三层绑定、日志与监控展示并重建产物 | P1 | 2.5h | T7
- 改动文件：`cmd/gateway/web/src/index.template.html`、`cmd/gateway/web/src/app/00-state.js.part`、`02-config-normalize.js.part`、`07-nav-payload.js.part`、`09-format-metrics.js.part`、`10-preview-yaml.js.part`、`11-providers.js.part`、`12-routes.js.part`、`13-config-transfer.js.part`、`21-redaction.js.part`（新建）、`cmd/gateway/web/index.html`（及按需 `cmd/gateway/web/vendor/tailwind.css`）
- 验收要点：
  - 新增「隐私脱敏」配置区：全局紧急总开关、命名策略列表增删改、内置类别动作选择器、自定义词表/规则与白名单编辑器、可选 Layer 2 语义模型与本地分流配置、以及实时「试跑（Try it）」沙箱与「清空还原缓存」按钮；
  - Provider 抽屉与 Route/Target 编辑器新增简洁的脱敏策略绑定下拉（继承 / 关闭 / 指定策略）；
  - 监控页展示脱敏聚合卡片，请求日志列表与详情展示脱敏徽标与摘要（零明文），迁移预览提示策略引用缺失告警；
  - 运行 `make web-css`（如有新 Tailwind class）与 `go run ./cmd/webbuild`，确保 `go run ./cmd/webbuild -check` exit=0。

## Wave 5：全量验收与文档同步（依赖 T6、T7、T8）

[x] T9：本机全量测试、竞态检测、构建验收、浏览器回归与文档更新 | P0 | 1h | T6, T7, T8
- 验收清单：
  - 本机实跑 `go test ./...`、`go test -race ./...`、`go vet ./...`、`go run ./cmd/webbuild -check`、`CGO_ENABLED=0 go build -o /tmp/ai-gateway ./cmd/gateway` 全部通过；
  - 用无头浏览器核对前端「隐私脱敏」页、试跑沙箱、Provider/Route 绑定与日志徽标无脚本报错；
  - 将 [ADR 0005](../adr/0005-request-redaction-reversibility-and-tool-guard.md) 状态更新为 `accepted`，并在 `AGENTS.md` 的 Key Mechanisms 补充请求脱敏摘要；
  - 向用户汇报实跑输出并按「提交确认」规则等待确认。

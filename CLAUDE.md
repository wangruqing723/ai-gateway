# CLAUDE.md（项目级 · 仅作用于当前目录树）

This file provides guidance to AI coding assistants (Claude Code, Codex, and others) when working with code in this repository.

> 注：`AGENTS.md` 指向本文件，所有指南以 CLAUDE.md 为唯一信息源。更新指南请只编辑本文件。

---
## 工作模式

**默认**：直接模式——Claude 直接处理任务，不落地文档；任务命中下方触发条件时，先三选一询问处理模式。Codex 不适用该工作模式，直接处理即可。

### 三种处理模式

| 模式 | 落地文档（`docs/<日期>-<slug>/`） | 实现方 |
|------|------|------|
| 1. 文档模式 | ✅ | Claude |
| 2. 协作模式 | ✅ | Codex |
| 3. 直接模式 | ❌ | Claude |

没有「协作但不落地文档」：`TASKS.md` 是委托 Codex 的任务依据，协作模式必须落地文档。

### 模式切换口令

以下口令在当前会话内有效，优先级高于触发条件判断(Claude 可以根据用户的自然表达判断模式，无需记忆口令：)：

| 口令（用户说） | 行为 |
|------|------|
| `!docs` / "落地文档" / "先出文档" | 强制文档模式：先落地文档，确认后 Claude 实现 |
| `!collab` / "协作模式" / "交给 Codex"  | 强制协作模式：Claude 规划 → Codex 实现 |
| `!solo` / "你来实现" / "直接写" / "不用Codex"| 强制直接模式：Claude 直接实现，不落地文档、不委托 Codex |
| `!plan` / "只给我方案" / "不写代码" / "先规划"| 纯规划模式：只落地文档（建需求目录 + 出文档），不写任何代码 |
| `!quick` / "快速给我" / "简单说"  | 快速模式：跳过分析直接给出答案或代码 |

---

### 模式询问触发条件

当任务满足以下**任意一条**时，Claude 必须先询问用户选择处理模式，再开始任何实质性工作：

- 需要新建 3 个以上文件
- 涉及多个模块、目录或架构分层的改动（如跨多个相对独立的代码单元）
- 预计实现步骤超过 5 步
- 需要设计新的接口或数据结构
- 涉及重构现有架构

**询问格式**（固定使用以下格式，不要自由发挥）：

> 这个任务比较复杂（[一句话说明原因]）。请选择处理方式：
> - **1. 文档模式**：先在 `docs/<日期>-<slug>/` 落地 TASKS.md（按需 DESIGN.md），确认后我来实现
> - **2. 协作模式**：落地文档后委托 Codex 实现（Claude 规划 → Codex 实现）
> - **3. 直接模式**：不落地文档，我直接实现

**用户回复处理规则**：
- 回复"1"或"文档" → 进入文档模式
- 回复"2"或"协作" → 进入协作模式
- 回复"3"或"直接" → 直接模式：Claude 直接实现，不落地文档
- 其他回复（含旧习惯的"是 / 否"，三选一下有歧义）→ 再问一次，不要自行假设

---

### 不触发询问的例外（强制 · 优先于触发条件）

下列情况一律**禁止反问「选择处理模式」**（被委托方再问即自指递归，且委托任务必然命中触发条件）：

- **被委托方 → 直接实现**：输入来自其他 agent 的委托（`codex-rescue` 子代理、任何 Agent/Task 子代理、Codex CLI 侧），或 prompt 含 `[DELEGATED]`。有设计疑问就先做能做的、疑问记 `KNOWN_ISSUES.md`，不改架构。
- **主会话续做已有需求**（用户让按已有 `docs/<日期>-<slug>/` 继续实现）→ 按 `TASKS.md` 头部记录的实现方继续，规则见 skill。
- **本会话已用口令选定模式**：说过 `!solo` / `!docs` / `!quick` / `!plan`。

---

### 文档模式 / 协作模式 / `!plan` 执行细节 → 见 skill

进入文档模式、协作模式、`!plan`，或续做已有需求时，**调用 skill `delegating-to-codex`**（位于 `~/.claude/skills/`；目录名沿用旧称，现覆盖所有落地文档的流程）。
该 skill 涵盖：需求目录与文档规范、`TASKS.md` 头部实现方、各模式流程与续做规则、
委托前置检查、委托前确认、`/codex:rescue` 委托内容要求、`KNOWN_ISSUES.md` 格式、归档。

常驻关键约束（摘要，细节以 skill 为准）：

**共同（文档模式 / 协作模式 / `!plan`）**
- 一需求一目录 `docs/<日期>-<slug>/`，不往旧文档里堆新需求。
- `TASKS.md` **必出**，头部记录实现方；`DESIGN.md` / `API_SPEC.md` 按任务复杂度按需产出。
- 归档由 Claude 提议、等用户确认后执行。

**文档模式（Claude 实现）**
- 落地后展示 `TASKS.md` 摘要，**等用户明确确认**才开始实现。
- 实现中逐条勾选 `TASKS.md`；设计要调整就直接改 `DESIGN.md` 并在 `TASKS.md` 注明，不写 `KNOWN_ISSUES.md`（那是给 Codex 用的）。
- 代码变更完成后走全局「提交确认」规则，由用户拍板 `git commit`。

**协作模式（Codex 实现）**
- Claude 只做规划与评审，**不写业务实现代码**；由 Codex 落地为可运行代码。
- 委托前必须先用 `/codex:setup` 检查 Codex 可用性；缺失/未认证则**停下询问用户**，不擅自实现、不重试。
- 首次委托前展示 `TASKS.md` 摘要并**等用户明确确认**，才用 `/codex:rescue` 委托；续做时用户说「继续」即视为确认（仍须先 `/codex:setup`）。
- 委托 prompt 开头必须写：`[DELEGATED] 你是被委托的实现方，规划已完成，直接按 TASKS.md 实现，勿反问协作模式、勿重新规划`。漏写会被反问卡住。
- 验收通过的条目由 Claude 在 `TASKS.md` 勾选（续做时据此判断剩余条目）。
- **验收不信自述，只信实跑输出**：Codex 自报「测试全绿」不作为验收依据，Claude 必须自己在本机直接用 Go 工具链实跑一遍并贴出完整输出。改了 `cmd/gateway/web/src/` 的任务，还要单独确认 `webbuild -check` exit=0 —— 已连续两轮出现「改了前端源码、忘了重建 `index.html` 产物」却自报全绿的情况，`TestRepoArtifactMatchesSources` 会失败但不会被自述暴露。
- 默认**不自动提交**；Codex 产出后走全局「提交确认」规则，由用户拍板 `git commit`。
- 未用 worktree 时提交即止，不 cherry-pick / merge / push（详见全局「开发与提交规范」）。

---

## 项目概述

`ai-gateway` 是轻量本地 API 网关，统一接入 Claude Code、Claude Desktop、Codex CLI，并在 Anthropic、OpenAI Chat、OpenAI Responses 三种客户端格式和不同上游 provider 之间路由、转换与转发。

仓库当前以 Go 实现为主：

- **Go 版（当前主版本）**：根目录是 Go module，工具链与 CI 用 Go 1.27，`go.mod` 的 `go 1.23` 是语言版本下限（不是工具链选择器，故不随镜像升级上抬）。所有新功能与修复优先在这里完成。
- **Node.js 版（历史参考）**：最后版本已固化为 Git tag `v1.0.0-node`。修改 converter、router、proxy、vision、cache 时可用该 tag 核对兼容语义；Go 版的严格配置校验、动态 FIFO、三协议转换和运行时 hardening 属于有意演进，不要求逐函数照搬历史实现。

Go 源码注释、日志、README 主要使用中文；新增说明请保持这一约定。

## Project Structure & Module Organization

- `cmd/gateway/`：主入口、HTTP 服务、健康检查、配置 API、启动辅助逻辑。
- `internal/config/`：YAML 配置加载、默认值与校验。
- `internal/router/`：模型路由匹配与 API Key 解析。
- `internal/queue/`：per-provider 并发控制、限速和排队等待。
- `internal/proxy/`：流式/非流式转发与超时控制。
- `internal/converter/`：Anthropic、OpenAI Chat、OpenAI Responses 与内部格式互转。
- `internal/vision/`：图片检测、视觉模型翻译、SQLite 缓存和 singleflight 去重。
- `internal/cache/`：基于 `modernc.org/sqlite` 的纯 Go 图片缓存。
- `internal/metrics/`：内存环形请求日志与运行指标聚合，支持 P95、成功率、Provider 排行。
- `internal/providerhealth/`：上游 Provider 健康检测，探测 `/v1/models` 端点。
- `internal/keypool/`：Provider 多密钥的顺序选择、冷却状态与 ticket 管理；由 `applyRuntimeConfig` 调用 `Reconcile` 同步运行时状态。
- `internal/breaker/`：per-provider 熔断器，自维护连续失败计数与 closed/open/half_open 状态机，供候选循环做准入过滤。
- `internal/balancer/`：候选尝试顺序（`failover` / `round-robin` / `least-queue`）与 prompt cache 会话粘性。只认下标和身份字符串，不依赖 `router`、`config`，避免成环。
- `cmd/gateway/web/`：嵌入式前端资源与固定版本 vendor 脚本，路径需匹配 `//go:embed web/index.html web/vendor/*`。
- 前端开发热加载：本地 compose 挂载 `./cmd/gateway/web:/app/web:ro` 并设置 `AI_GATEWAY_WEB_DIR=/app/web`；该变量存在时服务从磁盘读取 `index.html` 并通过 SSE 自动刷新浏览器，生产环境不设置时使用 `go:embed`。
- `TODO-review.md`：Go 版问题修复跟踪。
- `config.example.yaml`：配置模板；本地复制为 `config.yaml`。

## Build, Test, and Development Commands

本项目日常 Go 编译、格式化、测试、竞态检测与 `webbuild` 校验直接使用本机 Go 工具链（Go 1.27，本机已配置 `GOPROXY=https://goproxy.cn,direct` 且自带 C 编译器可运行 `-race`），无需再通过 Docker 容器执行：

```bash
go test ./...
go test -race ./...
go vet ./...
gofmt -w ./cmd ./internal
go run ./cmd/webbuild -check
go run ./cmd/gateway
CGO_ENABLED=0 go build -o ai-gateway ./cmd/gateway
```

仅在未安装本机 Go 的环境中才回退到 Docker 临时容器（容器名固定 `ai-gateway-dev-verify`，`golang:1.27-alpine` 用于常规检查，`golang:1.27` 用于 `-race`；`golang:1.27-alpine` 无 gcc，切勿在容器内临时安装 `gcc`/`musl-dev`）。

Go 静态构建必须设置 `CGO_ENABLED=0`，以保持 distroless 镜像和纯 Go SQLite 驱动兼容。如需容器运行或打包：

```bash
docker build -t ai-gateway:go .
docker compose up -d
```

## Coding Style & Naming Conventions

Go 代码使用 `gofmt` 默认格式和 idiomatic Go 命名。包名保持短小，导出标识符只在跨包需要时使用，错误信息要带足上下文。共享逻辑放在 `internal/*` 对应包内，`cmd/gateway` 只放启动、路由入口和服务组装逻辑。

配置字段使用 lower camelCase，并同步更新 `config.example.yaml`、`internal/config.applyDefaults` 与 `validate`。涉及格式转换时应保留已记录的客户端兼容语义；安全边界、错误终态和新增协议能力以当前 Go 测试与文档为准。

## Testing Guidelines

仓库已有覆盖 converter、queue、proxy、vision、config、metrics、Provider 健康检测和 `cmd/gateway` HTTP 边界的 `*_test.go` 套件。新增测试放在被测包旁边，优先使用 table-driven tests，并为并发改动运行 race detector。

运行全部测试：

```bash
go test ./...
```

运行单个测试：

```bash
go test ./internal/<pkg>/ -run TestName -v
```

流式或真实 provider 行为变更应补充明确记录命令的本地 smoke test，并在 PR 中说明所需假配置或本地配置；仓库当前没有固定的 `test-stream.sh`。

## Request Flow & Runtime Conventions

`cmd/gateway/main.go` 的 `server.handle()` 按顺序处理：

1. 特殊路由：`HEAD`、`GET /`、`/api/config*`、`GET /health`、`GET /v1/models`。
- 观测 API：`GET /api/metrics`（聚合指标）、`GET /api/logs`（请求日志，支持筛选）、`POST /api/debug/run`（按已保存配置运行一次调试请求并以 SSE 返回过程）、`POST /api/providers/health`（触发 Provider 健康检测）、`POST /api/providers/breaker/reset`（手动闭合熔断器，可带 `?provider=`）、`GET /api/providers/models?provider=`（按已落盘配置中的单值 `apiKey` 或列表模式下的可选择密钥，查询该 provider 上游的真实 `/v1/models` 模型列表，供前端选择目标模型）。`/api/logs` 的 `debug=only` / `debug=exclude` 可筛选调试记录。
2. HTTP 边界校验 method、Origin、`Content-Type` 和请求体大小；无 Origin 的本机 CLI 请求保持兼容。
3. `converter.DetectClientFormat(urlPath)` 按路径识别客户端格式。
4. `FromAnthropic`、`FromOpenAIChat`、`FromOpenAIResponses` 规范化为 `*converter.Internal`，转换错误必须在路由前返回。
5. `router.MatchRoute(model, cfg)` 按 `routes` 顺序匹配，支持 `*`/`?` 且大小写不敏感；模型名尾部的 `[1M]` 本地标记在这里先剥离，路由匹配和无显式 target model 时的上游转发都使用剥离后的名字。返回 `Match.Candidates`（至少 1 个，按配置顺序）与 `Match.Strategy`，每个候选是 (Provider 值拷贝, TargetModel) 对。router 保持无状态，不做重排。
6. `balancer.StickyKey(internal.System, internal.Messages)` 取粘性键——必须在 vision 翻译之前取，翻译会把图片块换成随缓存命中情况变化的文字描述，掺进哈希会让同一会话算出两个键。随后 `server.candidateOrder` 调 `balancer.Selector.Select` 得到尝试顺序下标序列，长度恒等于候选数、不丢候选。
7. 若配置 `vision` 且消息含图片，`vision.Translator.Translate` 先调用视觉模型替换图片块为文本描述。视觉翻译在候选循环外，产出的是文字描述，与目标无关。
8. 视觉翻译完成后，若任一候选配置了 `contextWindow`，调用 `tokenest.Estimate` 对已翻译的内部请求估算一次输入 token，所有候选共享该值；未配置时不估算。随后按第 6 步的顺序遍历候选，真实尝试次数受 `failover.AttemptLimit()` 约束，每个候选在 `forwardAttempt` 之前完成窗口裁决：
   1. 列表模式先检查是否有可选择密钥；没有则记 `key_skip` 并跳过，不消耗 `maxAttempts`、不排队、不调用 `breaker.Report`，同时汇总最早冷却恢复时间。
   2. 熔断准入 `breaker.Allow(name)`，被跳过的候选不消耗尝试额度。
   3. `contextWindow` 裁决紧跟其后：`budget = contextWindow - estimatedInput - contextSafetyMargin`；低于 1024 的候选记 `context_skip` 并跳过，不消耗 `maxAttempts`，也不调用 `breaker.Report`（尚未进入 `forwardAttempt`、没有借出探针额度）。
   4. 列表模式由 `keypool` 按配置顺序选择密钥；单值模式使用 `router.ResolveAPIKey`，优先读取 provider 配置，其次读取 `x-api-key` 或 `Authorization: Bearer`。列表模式不回退客户端密钥。
   5. 按 provider `format` 通过 checked API 转为 Anthropic 或 OpenAI Chat 上游请求；该候选构建失败则跳过，全部失败才返回错误。
   6. 非直通模式通过 `queue.Manager.Acquire` 获取执行槽，`release()` 必须 `defer` 在单次尝试函数内，否则循环里累积不释放。
   7. `proxy.Forward` 转发请求，并把响应转换回客户端格式；列表模式遇到 401/402/403/429（含流式预读阶段的等效状态码），若还有可选择密钥且切换链剩余预算至少 1 秒，就立即改用下一把密钥。切换不占 `maxAttempts` 或本地重试次数；每把密钥都重新 `Acquire` 队列槽，切换链共用一次超时预算。响应已提交给客户端后不再切换。其余情况沿用 `ShouldRetry` 的 failover/localRetry 判定并返回 `ErrAttemptAbandoned`，不写客户端。唯一例外是只剩一个可选择密钥时的短暂 429：未达到 `maxRetryAfterMs` 的 freeAttempt 条件且仍有本地重试额度时，可按本地重试间隔重试同一密钥，重试耗尽后再冷却。流式响应在写出 200 头之前先进入预读阶段（`internal/proxy/preread.go`）：上游 200 之后、第一个内容事件之前出现的失败事件（`rate_limit_error`、`overloaded_error`、`response.failed` 等）按错误类型换算成等效状态码（限流→429、过载→529/5xx），读到第一个内容事件、等满 3 秒或上游结束时才向客户端提交 200 头并原样补写暂存的开场字节。
   8. 同一候选的本地重试之间释放队列 slot；该候选内层循环结束后，`breaker.Report` 用最终结果上报一次。判据取 `OnUpstreamStatus` 回调拿到的真实上游状态码，并且**在任何状态码下都要看 `forwardErr`**——2xx 响应头之后才失败（流中途断开、活跃超时、响应转换失败）同样计入熔断。
9. 成功或额度耗尽后写响应头 `x-ai-gateway-provider` / `x-ai-gateway-attempts`，并记一条请求日志（`Attempts`、`AttemptTrail`）。若一个真实请求都未发出，终态优先级为：全部 Provider 停用 `all_candidates_disabled`（503）→ 无可选择密钥 `no_selectable_provider_key`（503，存在冷却项时按最早恢复时间附 `retry-after`）→ 熔断 `breaker_open`（503）→ 长时间限流 `all_candidates_rate_limited`（429）→ 上下文窗口不够 `context_window_exceeded`（413）→ 协议转换失败 `conversion_error`（400）。

## Key Mechanisms

- **上游请求敏感信息智能脱敏**：顶层 `redaction` 定义全局紧急总开关、内存兜底还原表参数与命名**脱敏策略**（`redaction.policies`），Provider / Route / Target 按 `target > route > provider > defaultPolicy` 绑定生效策略。采用「Layer 1 纯 Go 确定性+启发式引擎（必选，内置私钥/API Key/JWT/连接串/上下文口令+代码变量豁免/PII/自定义词与 RE2 规则/白名单）+ Layer 2 本地/内网语义模型或 NER HTTP（可选，含块级 SHA-256 偏移缓存与内网地址护栏）」两层检测。以确定性短哈希**可逆占位符**（`__AIGW_<KIND>_<HASH8>__`）为主，双层内存**请求还原表**（请求级 + 进程内 TTL/LRU 兜底表，零明文落盘）支持多轮一致、跨轮兜底与大小写/空格宽容还原；协议感知 JSON 遍历器在同格式透传路径原地替换白名单文本叶子，硬跳过签名推理块、`tools` 定义与协议 ID。流式响应普通文本走前缀滑动窗口近零缓冲透传，工具调用参数（`tool_use` / `tool_calls` / `function_call`）逐调用完整缓冲还原并校验，检测到**孤儿占位符**或**不可逆掩码**默认丢弃污染调用并发出协议合规 SSE `error` 中止流（非流式返回 502 `redaction_orphan_placeholder`）。支持可选**敏感请求本地分流**（命中敏感信息转交本地受信任目标明文处理，失败严格 Fail-Closed 返回 503 `redaction_reroute_failed`、绝不回退公网）。管理面提供 `POST /api/redaction/test` 无状态试跑沙箱与 `POST /api/redaction/vault/clear`，日志与指标零明文记录脱敏摘要。详细设计见 `docs/2026-12-25-request-sensitive-redaction/DESIGN.md` 与 `docs/adr/0005-request-redaction-reversibility-and-tool-guard.md`。

- **Gemini 上游协议**：`format: gemini` 接入 Gemini Developer API，不新增客户端入口、不支持 Vertex AI。保留 baseUrl 末尾 `/v1`、`/v1beta`、`/v1alpha`，未指定时补 `/v1beta`；模型放入 generateContent / streamGenerateContent URL，认证仅用 `x-goog-api-key` 并脱敏。三个现有客户端格式均支持流式与非流式转换。工具思维签名使用进程内有界 TTL/LRU 缓存，缺失时使用官方迁移哨兵；Prompt 策略拒绝通过类型化错误识别，不计熔断。`generationConfig` 按子键合并，`maxOutputTokens` 受网关预算保护。模型列表最多翻页 5 次并过滤 generateContent；健康探测使用 models?pageSize=1；Gemini vision 只接受 base64 图片，URL 图片走既有软降级。详细设计见 `docs/2026-12-02-gemini-protocol/DESIGN.md`。

- **直通模式**：`config.DirectMode=true` 时跳过队列，限流交给上游 429 透传，仅保留 `directTimeout*` 三档超时。
- **队列模式**：默认模式，使用 per-provider 动态 FIFO admission、滑动窗口限速和覆盖完整等待阶段的 `maxQueueWait`。
- **负载均衡**：路由级 `strategy` 字段，与 `failover.enabled` 正交——策略决定「先试谁」，failover 决定「失败了还能试谁」，`round-robin` + failover 关闭是合法组合（纯分流、不转移）。`round-robin` 按 per-route 计数器轮转起点；`least-queue` 按 `queue.StatusOf` 的 `running+queued` 升序，相同负载按轮转顺序打散。directMode 无队列，负载恒为 0，`least-queue` 因此自然退化成 `round-robin`，而不是静默退回配置顺序。单候选路由写非 `failover` 策略在启动校验时直接报错，不静默忽略。
- **会话粘性**：`round-robin` / `least-queue` 下对可缓存前缀（system + 首条 user 消息文本）做 SHA-256 当近似会话身份，命中则把该目标提到队首，保住上游侧 prompt cache 前缀。TTL 5 分钟、LRU 上限 1000 条、前缀短于 256 字符不参与。只在候选**成功后**才 `Remember`，绝不在选中时绑定——绑定失败过的目标会把整条会话钉在坏上游上。映射值存 `provider/model` 而不是下标，热重载改 `targets` 顺序后下标会指向另一个上游。
- **故障转移额度**：`maxAttempts` 只约束「真实尝试」。两类放弃不消耗额度：熔断跳过，以及 429 且 `Retry-After` 超过 `failover.maxRetryAfterMs`（上游自报这段时间不可用，与熔断跳过同等待遇）。否则一个自曝限流的上游会挤掉本来还能试的健康候选。`maxRetryAfterMs` 显式写 0 表示不设上限。最后一个候选 `allowFailoverTransfer=false`，它的 429 会原样透传给客户端，比网关合成终态更准确。
- **本地重试**：`localRetry.maxRetries` 是同一候选的额外转发次数，次数不设上限且须为非负整数，间隔由 `intervalMs` 固定指定（默认 1000ms）；两字段在 provider / route / target 之间按字段级 target > route > provider 覆盖，显式 0 关闭本层。它复用 failover 的失败分类，但独立于 `failover.enabled`；本地子尝试不额外增加 `maxAttempts`，同一候选最终只计一次，且长 `Retry-After` 的 freeAttempt 不做本地重试。响应开始前的可转移失败才会重试；队列 slot 在两次请求间释放，客户端断开可中止等待，每候选最终结果只向 breaker 上报一次。每条请求日志的尝试明细与轨迹在追加时折叠，只保留头 20 + 尾 20；明细记录会标出省略条数，轨迹中插入省略段标记。
- **路由生成超时与持续重试**：Route / Target 可配置 `timeoutMode`（省略继承，target > route > global；最终默认 `global`），Provider 不配置超时模式。`client` 关闭非流式整体、流式响应头等待和流式活跃生成超时；队列等待、底层建连/TLS 与独立 vision 超时保留。客户端断开会终止请求，连接持续沉默但未报错时网关不会主动重连。Route / Target 的 `localRetry.mode` 为 inherit、`limited` 或 `untilDisconnect`，最终默认 `limited`；Provider 不配置 mode，但仍提供 `maxRetries` / `intervalMs`。持续模式隐藏次数控件但保存原 `maxRetries`，要求逐字段覆盖（target > route > provider）后的有效间隔大于 0，范围上限仍为 60000ms；校验使用每个候选的最终覆盖值，允许候选正间隔覆盖路由 0。它只对响应提交前可恢复的失败持续重试当前候选，遵守冷却与固定间隔，不自动轮到后续候选；输出后不自动重放。超时模式与重试模式正交。调试 route / target 跟随最近加载的已保存配置，Provider 隔离单发保持不变。
- **ChatGPT OAuth Provider 多账户与常开冷却**：`authType: chatgptOAuth` 的 Provider 支持通过有序列表 `accountIds`（与单值 `accountId` 互斥，上限 100、禁止重复）绑定多个全局 **ChatGPT OAuth 账户**；启停统一走账户全局暂停，允许同一账户被多个 Provider 引用。转发时按配置顺序选用首个可选择账户（未暂停、未冷却、非需重授权），响应提交前遇 `429 usage_limit_reached`、普通 `429`、`401/402/403`、本地 OAuth 令牌刷新失败或准入前竞态暂停/冷却，在当前路由候选内立即切换到下一个账户（共享一次超时预算、剩不足 1s 停止切换、不占 `maxAttempts` / `localRetry`、熔断记 `OutcomeIgnored`、每次重排队列槽）；上游 `5xx`、传输错误、普通 `400`、`queue_timeout` 不切账户。**账户冷却** 对所有 ChatGPT OAuth 账户常开且跨 Provider 共享（`chatgptAccountLimits.sharedCooldown` 仅兼容解析不再关闭冷却）：额度耗尽按上游重置时间（缺省 60s、上限 30 天）、`402` 60s（遵守 `Retry-After`）、`401/403` 300s（忽略 `Retry-After`）、普通 `429` 30s（遵守 `Retry-After`，最后 1 个可选账户短暂 `429` 先本地重试再冷却，不写异常事件）、临时刷新失败 30s；非普通限流冷却写入 `account_cooldown` 事件并在之后新发起的真实调用成功后触发 `account_recovered`。模型目录查询按序切换且不写冷却（共享 10s），调试控制台 `provider` 模式按序切换且不改冷却/熔断，账户诊断严格锁定单账户不切换，配置迁移对多账户逐项映射并拦截 `duplicate_account_mapping`。详细设计见 `docs/2026-12-19-chatgpt-provider-multi-account/DESIGN.md` 与 `docs/adr/0004-chatgpt-multi-account-shared-cooldown.md`。

- **Provider 多密钥与 Key 切换**：`apiKeys` 与 `apiKey` 互斥，列表最多 100 项；按配置顺序选用已启用且未冷却的密钥。列表模式下 401/403 属 `auth`（默认冷却 300000ms）、402 属 `quota`（60000ms）、429 属 `rateLimit`（30000ms）；`keyCooldown` 各项可设 0–86400000ms。`quota` / `rateLimit` 有效 `Retry-After` 直接决定冷却时长，不受 `maxRetryAfterMs` 限制；`auth` 忽略它。某类冷却值为 0 时关闭该类默认冷却，但仍遵守有效 `Retry-After`。切换仅在仍有下一个可选密钥且切换链剩余至少 1 秒时立即发生，不占候选额度或本地重试；其他错误按既有规则处理。只剩一个可选密钥时，短暂 429 若不是 `freeAttempt` 且仍有本地重试额度，可先在同一密钥上本地重试；重试耗尽后才冷却。熔断仍按每候选最终结果上报一次，密钥相关 4xx 的熔断结论为 `OutcomeIgnored`。

  冷却仅在到期、手动解除、凭据替换、连接设置变化、密钥删除或进程重启时结束；成功不会清除冷却。冷却持续时间配置变化不重算已有 `until`。`auth` / `quota` 失败后的 `key_recovered` 只由之后新选择的 ticket（序号大于最近一次异常序号）成功触发；失败前已发出的请求后来成功、冷却到期本身都不算恢复。`rateLimit` 冷却不记 `key_cooldown`，也不触发 `key_recovered`。`applyRuntimeConfig` 调用 `keypool.Reconcile`；凭据变化清该密钥状态，连接指纹变化清该 Provider 全部密钥状态，配置移除则删除状态。

  其他出网路径沿用以下口径：

  | 路径 | 切换密钥 | 遵守已有冷却 | 更新冷却 | 预算 |
  |---|---|---|---|---|
  | 图片识别 | 是 | 是 | 是 | 共享 120s，换密钥不重置；每次重新排队 |
  | 健康检测 | 是 | 是 | 否 | 单次 5s，换密钥不重置 |
  | 已保存配置的模型查询 | 是 | 是 | 否 | 10s |
  | 未保存表单的连接测试 | 是 | 否 | 否 | 5s |
  | 单密钥测试 | 否 | 否 | 否 | 5s；停用密钥也可测 |

- **上下文窗口与动态输出预算**：`Provider.ContextWindow`、`Route.ContextWindow`、`Target.ContextWindow` 按 **target > route > provider** 覆盖，三层都为 nil 时完全不启用。启用后在 vision 翻译之后估算输入 token，图片块按每张固定 1500 token 计值（不按 base64 长度，避免把图片文本严重高估；固定值也避免朝不安全方向低估），预算为 `contextWindow - estimatedInput - contextSafetyMargin`。预算低于 1024 的候选在 `forwardAttempt` 前跳过，不发网络请求、不调用 `breaker.Report`、不消耗 `maxAttempts`；全部候选装不下返回 413 `context_window_exceeded`。预算只对既有 maxTokens 优先级链做 `min` 向下压制，不向上抬；`[1M]` 标记会剥离并把窗口覆盖为 1000000，但不改变 maxTokens。
- **可配置的转移边界**：非流式整体超时用独立的 `onRequestTimeout`（默认 **false**），不并入 `onTransportError`——后者覆盖的连接失败几乎不耗时、是 failover 最该管的场景，而整体超时每个候选都要等满一整个 `timeout` 预算，转移会让总耗时接近翻倍。流式活跃超时不可配置转移：那时字节已写给客户端。流式响应另有一个**提交前窗口**：上游 200 之后、第一个内容事件之前，网关还在预读开场事件，此时客户端一个字节都没收到，流内失败事件按等效状态码参与正常的 failover / 本地重试 / 熔断判定；预读最长等待 3 秒（读到内容事件即提交），只有「开场后一直无内容」的请求才会多等这一小段。
- **配置零值语义**：`Failover` / `Breaker` 的数值项一律用 `*int`，`applyDefaults` 只在 `nil` 时填默认值。值类型分不清「写了 0」和「没写」：`maxRetryAfterMs: 0` 是合法的「不设上限」会被改掉，而 `maxAttempts` / `breaker` 三项写 0 本该报错，却会被静默改成默认值、让 `validate` 的下界检查变成死代码。读取统一走 accessor（`AttemptLimit()` / `RetryAfterCapMs()` / `FailureThreshold()` / `CooldownMs()` / `ProbeLimit()`），默认值只留一处来源。
- **流式转发**：同格式直接透传；跨格式使用 `converter.NewStreamTransformer` 逐行转换，避免 `bufio.Scanner` 的大行限制。工具参数被截断（不合法 JSON 前缀，典型成因是上游撞 `max_tokens` 砍在参数中间）不再作废整条响应：OpenAI 系客户端原样透传半截 `arguments`（字符串字段，截断值协议合法）并标 `incomplete` / `finish_reason=length`；Anthropic 系客户端因 `tool_use.input` 必须是对象无法表达截断值，改报 `stop_reason: max_tokens`。判别用 `json.Valid`——`[]`、`"s"` 这类**完整但非对象**的值是上游协议违规，仍硬失败，不标 incomplete。四条跨格式路径（anthropic→responses/chat、openai→anthropic、responses→chat/anthropic）语义一致。
- **maxTokens 配置**：`Provider.MaxTokens` / `Route.MaxTokens` / `Target.MaxTokens` 三层，完整优先级 **target > route > provider > 客户端传入值 > 全局默认 `converter.DefaultMaxTokens`（32768）**。三层任一命中就硬覆盖客户端值（不取 min）；三层都为 nil 时客户端传了什么用什么，客户端也没传才落到默认值。落地分两个函数：`OverrideMaxTokens`（配置命中，无条件改写）与 `EnsureMaxTokens`（配置为 nil，仅在字段完全缺失时补默认值）。后者只对透传路径有实际作用——跨格式的 `ToXxxBody` 无条件写入 `in.MaxTokens`（已含 `getIntDefault` 默认值），字段必然存在；而透传是客户端原始 body 浅拷贝，客户端没传就真没有该字段，Anthropic 的 `max_tokens` 必填，缺了上游直接 400。`*int` 与其他零值语义字段同理：nil = 未配置，0 由 validate 报错。透传路径（anthropic→anthropic 等同格式）同样改写，否则 Claude Code / Codex 直连同格式上游时完全不受约束、与跨格式请求行为分裂。字段名按 provider 格式区分：anthropic/openai-chat 用 `max_tokens`（openai-chat 若客户端带了 `max_completion_tokens` 则只改它，不两个都塞——部分上游判两者互斥），openai-responses 用 `max_output_tokens`。旧的硬编默认 `4096` 是把 Codex 推进死循环的元凶：思考型模型烧光 4096 预算就被截断，工具调用参数被砍断后客户端丢弃整条响应重投，表现为「同一条命令反复执行」。
- **Provider User-Agent**：转发路径按固定优先级取值：`provider.userAgent` 非空时使用它；否则原样转发客户端请求的 `User-Agent`；客户端也未携带时完全不设该头，交给 Go 填默认值 `Go-http-client/1.1`。第三档必须不设头，不能 `Set("User-Agent", "")`：设空字符串会让该头彻底消失。此外 `fetchUpstreamModels`（模型列表查询）与 `providerhealth.checkOne`（健康检测）也要带上配置的 UA——它们探测 `/v1/models`，同样受上游 UA 准入影响（实测 agentrouter.org 在 Go 默认 UA 下返回 401、换成配置值返回完整列表）；不带的话模型列表查不了、健康检测把该 provider 永久误判成不健康。这两条是网关自己发起的请求，没有客户端 UA 可转发，故只有「配了就用」一档。新增走上游的请求构建路径时，都要考虑是否需要带 UA。
- **超时控制**：`internal/proxy` 统一用 `context` 收口；流式超时后会补发合规 SSE 收尾事件。
- **配置热重载**：`/api/config` 使用严格 YAML 解码、结构化脱敏、revision/ETag 与串行事务；`host`、`port` 只报告 `restartRequired`，其他运行时组件统一动态传播。`applyRuntimeConfig` 内 `queue`、`httpclient.Pool`、`breaker`、`selector` 都要 `Reconcile`：Pool 按仍被 Provider 引用的非空代理释放旧 Transport 的空闲连接；selector 按 `route.match` 归属，删掉或改名的路由要连带丢掉轮转计数器与粘性映射（`rr` 既无 TTL 也无 LRU 兜底，不清理就随历史 match 单调增长）；`match` 未变时必须保留状态，否则每次保存配置都会冲掉全部会话粘性、让上游侧 prompt cache 作废。
- **请求观测**：最近 1000 条请求日志使用环形缓冲；累计与最近一分钟指标使用独立有界秒桶和固定延迟直方图，不受日志容量限制。图片识别失败作为独立软降级指标进入 `/api/metrics`，熔断与 Provider 健康边界变化进入内存运行事件流。
- **调试控制台**：页面只从最近加载的已保存配置快照选择 Provider、路由和候选，未保存的新对象不能发起调试。`POST /api/debug/run` 接收 `provider` / `route` / `target` 模式和 Anthropic、OpenAI Chat、OpenAI Responses 客户端格式；原始 JSON 作为请求 body 原样发送。Provider 模式隔离单发，不上报熔断、不更新密钥冷却，也不应用路由持续重试；`route` / `target` 按已保存配置中的超时与重试模式走真实链路，会影响熔断与密钥冷却并消耗上游额度。调试请求写入带 `debug` 与 `debugMode` 的请求日志，但不进入 `/api/metrics` 聚合；前端用 `debug=only` / `debug=exclude` 筛选，响应以 SSE 分片读取并始终作为纯文本展示。
- **Provider 健康检测**：`internal/providerhealth` 通过探测 `/v1/models` 判断上游是否可用；手动触发 `POST /api/providers/health` 后结果缓存在内存中，`/health` 响应携带缓存状态，也可用 `providerHealth.checkIntervalSeconds` 开启周期探测。
- **出网代理**：`internal/httpclient.Pool` 是所有出网路径（转发、vision 翻译、健康检测、模型查询）按 Provider 代理配置解析 client 的唯一入口，并按规范化代理 URL 复用连接池。`provider.proxy` 非空时使用该代理；空值时 Pool 的默认 client 显式设置 `Proxy: http.ProxyFromEnvironment`，由全局 `HTTPS_PROXY` / `HTTP_PROXY` 决定代理或直连。自建 `Transport` 的零值 `Proxy` 语义是「完全不走代理」，只有 `http.DefaultTransport` 才默认带上；漏掉这行会让 `HTTPS_PROXY` 被静默忽略。代理由环境变量注入（compose 用 `AI_GATEWAY_HTTPS_PROXY` 等映射，默认空 = 不走代理），宿主机代理在容器内要写 `host.docker.internal`；不能为单个 Provider 强制关闭全局代理，`NO_PROXY` 是按 host 的逃生口。注意 `ProxyFromEnvironment` 内部对环境变量做了 `sync.Once` 缓存，进程启动后改 env 不生效，也因此无法用单测稳定覆盖——改动此处须做端到端验证。

## Commit & Pull Request Guidelines

提交信息遵循 Conventional Commit 风格，例如 `feat: ...`、`fix(docker): ...`、`fix(ci): ...`。PR 应包含行为摘要、测试结果、配置或迁移说明，以及关联 issue。涉及 Docker、运行时行为或前端界面时，附必要日志或截图。

## Security & Configuration Tips

不要提交真实 API Key、token 或本地 `config.yaml`。`config.Load` 查找顺序是当前工作目录 `config.yaml`，然后 `~/.config/ai-gateway/config.yaml`。Docker 环境需保持容器内 `host: "0.0.0.0"`、`port: 7789` 与默认 Compose target 一致，并确保 `config.yaml`、`data/` 对 Compose 配置的运行 UID/GID 可写。

`/api/config` 的 `PUT` 与 `reload` 可改写磁盘配置并热重载，当前无强制 gateway token；默认 Compose 仅发布到 `127.0.0.1`。浏览器管理接口只允许 `localhost`/loopback Origin，不支持远程域名反向代理后直接操作；跨机器管理应使用 SSH 本地端口转发。无 Origin 的 API 客户端仍需由前置代理提供认证、TLS 和访问控制，应用内 method/Origin/media-type/body-limit 防护不等价于公网鉴权。

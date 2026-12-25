# 上游请求敏感信息智能脱敏设计文档

> 关联文档：[API_SPEC.md](./API_SPEC.md)｜[TASKS.md](./TASKS.md)｜领域术语：[GLOSSARY.md](../../GLOSSARY.md)｜架构决策：[ADR 0005](../adr/0005-request-redaction-reversibility-and-tool-guard.md)

## 1. 背景与目标

`ai-gateway` 在本地统一代理 Coding Agent（Claude Code、Codex、OpenCode 等）发往公网、第三方中转与内网自建模型提供商的请求。请求中经常携带 `.env` 凭据、私钥、数据库连接串、内网 IP/域名、员工邮箱/手机号与内部业务代号。

本设计的目标是在**不破坏 Coding Agent 工具调用与代码编辑可用性**、**不破坏上游 Prompt Cache**、**保持 `CGO_ENABLED=0` 纯 Go 单二进制部署**的前提下，提供一套可按上游信任边界精细控制的智能脱敏体系：

1. **防泄露**：高置信度识别结构化凭据与 PII，支持自定义词表/规则与可选本地语义模型增强；异常时默认 Fail-Closed。
2. **防污染落盘**：以确定性短哈希**可逆占位符**为核心，支持多轮一致与响应自动还原；流式响应中对 `tool_use` / `function_call` 参数逐调用完整缓冲校验，检测到**孤儿占位符**或**不可逆掩码**默认中止流，杜绝占位符写进项目代码。
3. **防误伤与协议保真**：默认保守开启高置信度规则 + 内置代码排除表 + 代码变量语法豁免；同格式透传路径原地结构化替换白名单文本叶子，硬跳过签名推理块与协议 ID。
4. **按信任边界与本地分流**：通过命名**脱敏策略**按 `target > route > provider` 绑定，内网可信上游免脱敏，并支持将命中敏感信息的请求直接分流至本地受信任目标。

---

## 2. 总体架构与请求流水线位置

新增独立包 `internal/redaction/`，不依赖 `cmd/gateway` 与 `internal/router`，仅被 `cmd/gateway`、`internal/proxy`、`internal/config`、`internal/metrics` 引用，避免包成环。

### 2.1 在 `server.handle()` 中的接入点

```
客户端请求
  ├─ 1. HTTP 边界校验 + DetectClientFormat + FromXxx -> Internal
  ├─ 2. router.MatchRoute -> Candidates + Strategy
  ├─ 3. balancer.StickyKey（按原始明文计算，保持会话粘性不受各候选策略差异影响）
  ├─ 4. vision.Translator.Translate（视觉翻译在候选循环外；产出文本随后参与脱敏扫描）
  ├─ 5. contextWindow 输入估算（如有配置）
  └─ 6. 候选循环（每个候选独立按生效策略执行）
        ├─ 6.1 解析该候选生效的脱敏策略（target > route > provider > defaultPolicy）
        │      若全局 redaction.enabled == false 或生效策略为 off -> 跳过脱敏，明文转发
        ├─ 6.2 若策略配置了 rerouteTarget（敏感请求本地分流）：
        │      先做干跑/检测；若命中敏感信息 -> 切换至 rerouteTarget 明文转发（失败严格 Fail-Closed，不回退）
        ├─ 6.3 构造待发往上游的请求 JSON（同格式透传为浅拷贝 JSON，跨格式为 ToXxxBody 产物）
        ├─ 6.4 redaction.Engine.MaskRequest(ctx, upstreamFormat, bodyBytes, policy, sessionVault)
        │      ├─ 仅扫描协议白名单文本叶子（硬跳过 thinking/signature/tool schema/ID）
        │      ├─ Layer 1 纯 Go 确定性+启发式检测（+ 自定义词表/规则 + 白名单过滤）
        │      ├─ Layer 2（可选）本地/内网 LLM 或 NER HTTP 增强
        │      ├─ 命中 block 类别 -> 立即返回 400 redaction_blocked（不发上游、不计熔断、不占 maxAttempts）
        │      ├─ 引擎/模型异常 -> 按 Fail-Closed 返回 503 redaction_failed（或显式 fallbackToRules）
        │      └─ 生成本次请求的 RequestRestoreTable + 更新进程内短期 LRU 兜底表；
        │         如有替换且开启保留指令 -> 在非固定前缀区注入简短保留指令
        ├─ 6.5 队列 Acquire + proxy.Forward（携带 ResponseRestorer）
        │      ├─ 非流式响应：对客户端格式 JSON 文本与工具参数执行安全还原与残余检测
        │      └─ 流式响应：普通文本走前缀滑动窗口还原；tool_use/function_call 参数逐调用完整缓冲校验
        └─ 6.6 记录脱敏摘要到 RequestLog / Metrics（零明文），附带响应头标记
```

> **为什么脱敏落在候选循环内、上游请求 JSON 构造之后？**
> 1. 不同候选可能属于不同信任域（例如候选 1 是内网可信模型免脱敏，候选 2 是公网中转需严格脱敏），候选循环内执行才能互不污染。
> 2. 同格式透传路径直接对最终 JSON 的白名单文本节点原地替换，不破坏 `cache_control`、Anthropic beta 扩展字段与签名块；跨格式路径也复用同一套协议感知遍历器。
> 3. 同一次候选内的本地重试（`localRetry`）或同 Provider 多密钥/多账户切换，直接复用已脱敏的请求体与 `RequestRestoreTable`，避免重复扫描。

---

## 3. 核心机制设计

### 3.1 占位符规范与多轮一致性

- **格式**：`__AIGW_<KIND>_<HASH8>__`
  - `<KIND>` 为大写字母与下划线（如 `API_KEY`、`PRIVATE_KEY`、`PASSWORD`、`CONN_STR`、`IP`、`EMAIL`、`PHONE`、`ID_CARD`、`BANK_CARD`、`TERM`、`ENTITY` 或用户自定义规则名）。
  - `<HASH8>` 为 8 位小写十六进制/base32 编码：`HMAC-SHA256(processSecret, kind + "\x00" + canonicalValue)` 的前 40 bit 编码。
  - 全部字符均在 `[A-Za-z0-9_]` 内，在 Go/JS/Python/Shell/SQL/JSON/YAML/Markdown 中均不破坏词法边界。
- **不可逆掩码格式**：`__AIGW_REDACTED_<KIND>__`（无哈希后缀，绝不进入还原表）。
- **进程密钥（`processSecret`）**：进程启动时由 `crypto/rand` 生成 32 字节随机密钥，仅驻留内存。同一运行周期内同一敏感值永远映射到同一占位符（保住上游 Prompt Cache）；进程重启后旧哈希自然失效，不留下跨重启静态指纹。
- **双层内存还原表**：
  1. **请求级 `RequestRestoreTable`**：本次请求扫描替换时实时构建 `hashKey -> rawValue`，随请求结束释放。
  2. **进程内短期 LRU 兜底表（`FallbackVault`）**：默认上限 10,000 条、TTL 30 分钟、带 `sync.RWMutex` 与后台惰性淘汰；用于应对客户端做上下文压缩后上游仍引用上一轮占位符的场景。纯内存驻留，绝不落盘、绝不通过任何 API 导出明文。

### 3.2 保留指令注入（防模型改写占位符）

- **触发条件**：仅当本次请求**实际发生了至少 1 处可逆替换**且策略开启 `injectPreserveHint`（默认 `true`）时注入；未命中任何敏感信息的请求**零改动**。
- **注入位置**：为保护上游对固定 `system` prompt 的 Prompt Cache，默认采用「非前缀位置注入」——将简短提示附加在**最后一条含占位符的 user 消息尾部**（或追加独立的 system 尾部 block，可配置），不改动 `system` 头部与早期历史消息。
- **提示内容（紧凑低 token，约 55 tokens）**：明确告知模型 `__AIGW_*__` 是本地代理生成的可逆占位符，在代码、命令和工具参数中必须逐字原样保留，不得改写、截断、改变大小写或当作待查找的引用变量；如需读取其真实内容（如解码/比较），应直接提示用户解除脱敏。

### 3.3 协议感知白名单扫描（硬跳过安全禁区）

遍历器严格按 4 种上游格式（`anthropic`、`openai-chat`、`openai-responses`、`gemini`）定位可扫描文本叶子：

| 格式 | 允许扫描的字段 | 硬跳过（绝不触碰） |
|---|---|---|
| **Anthropic Messages** | `system`（字符串或 `text` 块，可配跳过）、`messages[].content` 中的 `text` 块、`tool_use.input` 的字符串叶子值、`tool_result.content` 的文本块 | `thinking`、`redacted_thinking`、`signature`、`tools` 定义（名称/schema 结构）、`tool_use.id`、`tool_use_id`、`model`、`cache_control`、图片 `base64` |
| **OpenAI Chat** | `messages[].content`（字符串或 `text` 块；`role=system` 可配跳过）、`tool_calls[].function.arguments`（解析 JSON 字符串后仅脱敏字符串叶子并重序列化）、`role=tool` 的 `content` | `tools` 定义、`tool_call_id`、`id`、`model`、`reasoning_content`（签名/推理块按策略默认不碰）、图片 `image_url` |
| **OpenAI Responses** | `instructions`（可配跳过）、`input` 中的 `message` 文本块、`function_call.arguments` 的 JSON 字符串叶子、`function_call_output.output` | `reasoning` / `encrypted_content`、`tools` 定义、`call_id`、`item.id`、`model` |
| **Gemini Developer API** | `systemInstruction.parts[].text`（可配跳过）、`contents[].parts[].text`、`functionCall.args` 的字符串叶子、`functionResponse.response` 的字符串叶子 | 带 `thought: true` / `thoughtSignature` 的 part、`tools` 定义、`inlineData` |

> **关键细节**：`tool_use.input` / `function_call.arguments` 只脱敏**字符串叶子值**，不碰对象键名、数字、布尔值，保证 JSON Schema 合法性。已存在且与当前占位符完全一致的文本不重复替换、不重复计数。

### 3.4 两层识别引擎

#### Layer 1：纯 Go 确定性 + 启发式引擎（必选，默认开启）

借鉴 `gitleaks`、`cc-switch (packyme/privacy-filter)` 与 `magpie` 的多阶段管线，所有正则在配置热重载时预编译（使用 Go 标准 `regexp`，天然 RE2 线性时间保证，杜绝 ReDoS），并用 **Aho-Corasick / 关键词预筛**跳过无关文本，做到 O(n) 扫描：

1. **内置高置信度规则（默认开启）**：
   - **私钥块**：`-----BEGIN ... PRIVATE KEY-----` 完整块（默认动作可设为 `redact` 不可逆掩码或 `block`）。
   - **明确前缀 API 密钥**：OpenAI/Anthropic `sk-` / `sk-ant-` / `sk-proj-`、GitHub `ghp_`/`github_pat_`、GitLab `glpat-`、AWS `AKIA`/`ASIA`、Google `AIza`、Slack `xox[baprs]-`、Stripe `sk_live_`/`rk_live_`、HuggingFace `hf_`、npm/PyPI/Cloudflare 等主流云与平台令牌。
   - **JWT 令牌**：三段式 Base64URL 且头部解码含 `"alg"`。
   - **含凭据的连接串**：`postgres://user:pass@host`、`mysql://`、`redis://`、`mongodb://`、`amqp://`、`https://user:pass@host`（仅替换凭据段或整段，保留协议与结构语义）。
   - **上下文键名敏感值**：`password` / `passwd` / `secret` / `api_key` / `access_token` / `client_secret` / `private_key` 等键后的赋值（支持 `=`、`:`、YAML、JSON、Markdown 加粗/反引号格式），**配合代码变量语法豁免**。
   - **高置信度 PII**：内网/公网 IPv4（内置排除 `127.0.0.0/8`、`0.0.0.0`、`255.255.255.255`、版本号上下文如 `v1.2.3.4`）、邮箱（排除 `noreply@`、`example.com`/`example.org`、`localhost`）、中国大陆手机号（排除订单号/trace_id/路径段/金额/字节数上下文）、带校验位验证的身份证号与 Luhn 校验银行卡号。
2. **易误伤类别（默认关闭，按需开启）**：
   - 通用高熵字符串（香农熵阈值 + 排除 Git SHA-1/SHA-256、UUID、Base64 图片/哈希前缀）；
   - 本地绝对路径用户名（如 `/Users/<name>/`、`C:\Users\<name>\`）；
   - MAC 地址、内网域名后缀。
3. **用户自定义规则与白名单**：
   - `customWords`：字面敏感词表（支持 `ignoreCase`、`wholeWord`）；
   - `customRules`：用户自定义前缀规则或 RE2 正则规则（保存配置时强校验：可编译、不匹配空串、规则名合法且不冲突）；
   - `neverMask`：白名单（字面量或正则），命中后直接豁免，优先级高于一切检测规则。
4. **代码变量语法豁免（内置）**：
   - 针对上下文键名规则，自动跳过 `$VAR`、`${DB_PASS}`、`%s`/`%v`、`{{ var }}`、`<your_key>`、`process.env.XXX`、`os.Getenv(...)`、`YOUR_API_KEY`、`changeme`、`placeholder` 等常见模板/示例代码值。
5. **区间合并**：各检测器统一产出 `(start, end, kind, action, priority)`，按起点升序、长度降序去重叠合并后单遍重建字符串（零命中时零拷贝直接返回原切片）。

#### Layer 2：本地/内网语义模型增强（可选，默认关闭）

用于识别纯规则难以覆盖的自然语言实体（人名、客户公司名、内部项目代号、非标准地址等）：

- **适配器 A（LLM 识别模式）**：复用 `config.Providers` 中已配置的本地/内网 Provider + Model，通过独立短超时（默认 4s）请求结构化 JSON 实体列表；
- **适配器 B（专用 NER HTTP 模式）**：对接本地/内网轻量 NER 服务（兼容 Presidio `/analyze` 或简洁标准 JSON `{"texts":[...]} -> {"entities":[[{start,end,label,score}]]}`），支持置信度阈值 `minScore`（如 `0.75`）；
- **防二次泄露护栏**：配置校验强制解析目标 URL Host，默认只允许回环（`localhost`/`127.0.0.1`/`::1`）或私有内网（RFC1918 / Docker `host.docker.internal` / 无点号内网服务名）；指向公网域名或公网 IP 时校验报错，除非用户显式勾选 `allowRemoteEndpoint: true`。
- **增量缓存优化**：按文本块 SHA-256 在进程内短时缓存 Layer 2 识别结果（TTL 10 分钟、LRU 2000 项，仅缓存 `(start, end, kind)` 偏移而不存明文），使多轮对话中的历史消息只需识别**最新追加的那 1–2 条消息**，大幅降低重复推理延迟。

### 3.5 响应还原与流式工具参数完整缓冲拦截

响应还原器 `ResponseRestorer` 挂载在 `internal/proxy` 输出回客户端的最终出口（同时覆盖非流式、同格式流式透传、跨格式流式转换三种路径）：

1. **普通文本流式还原（前缀滑动窗口）**：
   - 仅当扫描到 `__AIGW_`（含宽容模式下的大小写变体 `__aigw_`）潜在前缀时，暂存尾部最多 64 字节等待闭合 `__`；
   - 正常文本（99.9% 的字节）**零缓冲直吐**，不增加首字延迟（TTFT）；
   - 还原时对原值执行 JSON 字符串安全转义（处理 `"`、`\`、`\n`、`\r`、`\t`、控制字符），保证 SSE JSON 事件结构绝不被原值里的引号或换行符破坏。
2. **宽容还原**：
   - 除精确匹配 `__AIGW_<KIND>_<HASH8>__` 外，允许大小写走样与边界多余空格（如 `__aigw_ip_a3f9c1__`、`__AIGW_IP_ a3f9c1 __`），提取 `<HASH8>` 后在 `RequestRestoreTable` 与 `FallbackVault` 中精确查找；**只有哈希精确命中才还原**，绝不做模糊猜测。
3. **工具调用参数逐调用完整缓冲校验（核心防污染防线）**：
   - 在流式响应中解析出 `tool_use`（Anthropic `content_block_start/delta/stop`）、`tool_calls`（OpenAI Chat delta）或 `function_call`（OpenAI Responses `response.function_call_arguments.delta/done`）的参数流；
   - 在单个工具调用闭合前，将其增量事件缓存在网关内存（设单调用缓冲上限如 4 MiB，超限按策略处理）；
   - 闭合时拼出完整参数字符串，先执行完整安全还原（含跨 chunk 拼接后的占位符），再做**残余扫描**：
     - 检查是否仍存在任何孤儿占位符（形如 `__AIGW_<KIND>_<ID>__` 但无法还原）或不可逆掩码（`__AIGW_REDACTED_<KIND>__`）；
     - **校验通过**：将还原后的完整工具参数按原客户端协议事件一次性写出并 Flush；
     - **命中残余且策略为 `block`（默认）**：丢弃该污染工具调用事件（绝不写给客户端），立即调用现有 `writeStreamFailure` 发出协议合规的 SSE `error` 事件（错误码 `redaction_orphan_placeholder`）并中止流；
     - **命中残余且策略为 `warn`**：放行输出，但在请求日志与响应头标记 `orphanDetected: true`。
   - 非流式响应同样对最终 JSON 的全部 `tool_use`/`tool_calls`/`function_call` 参数执行还原与残余扫描，命中阻断时直接返回 HTTP `502` + `redaction_orphan_placeholder` JSON 错误。

### 3.6 与多候选 Failover、敏感请求本地分流及现有机制的协同

- **与 Failover 协同**：每个候选按自身生效策略独立脱敏与还原。因 `block` 动作拦截（400）或 `redaction_failed`（503）终止的请求，视为安全边界拦截，**不触发转移到下一个候选**（避免策略被下游宽松候选绕过）、不计入熔断。
- **敏感请求本地分流（`rerouteTarget`）**：
  - 策略可绑定 `reroute: { provider, model }`（同样受「默认内网/回环或显式受信任」护栏约束）；
  - 当该候选开启本地分流且检测到任意敏感信息时，绕过原定公网候选，直接将**原始明文请求**转发至 `reroute` 目标；
  - 若 `reroute` 目标不可用、熔断或转发失败，**严格 Fail-Closed 返回 503 `redaction_reroute_failed`**，绝不回退到公网候选，也不降级为脱敏后发公网。
- **与 `StickyKey` / `vision` / `contextWindow` 协同**：
  - `StickyKey` 在脱敏前计算，保证多轮会话粘性稳定；
  - `vision` 翻译完成后产出的文本描述会随消息一起进入脱敏扫描；
  - `contextWindow` 估算在候选循环外按已翻译文本执行一次即可（占位符通常比原私钥/凭据更短，不会导致低估风险）。
- **与配置迁移（`internal/config/transfer.go`）协同**：
  - `Provider.Redaction`、`Route.Redaction`、`Target.Redaction` 随提供商/路由配置一并导出；
  - 导入预览阶段校验引用的命名策略在目标实例是否存在，不存在时给出明确告警（提示导入前创建策略或调整绑定），不静默失效。

---

## 4. 性能开销评估与优化设计

这是用户重点关注的问题——按两种运行模式拆分量化评估：

| 环节 | 仅 Layer 1（纯 Go 引擎，默认推荐） | 开启 Layer 2（本地小模型 / NER） |
|---|---|---|
| **无敏感词 / 跳过脱敏的请求** | `enabled=false` 或可信 Provider：**0 ms**；开启但未命中：约 **0.2–2 ms**（100 KB 文本） | 同左（若启用 Layer 2 需扫描新消息文本） |
| **入站扫描与替换（100 KB–500 KB Coding Agent 上下文）** | 关键词预筛 + 单遍 RE2：**1–8 ms**（多轮历史文本可按内容哈希缓存 Layer 1 命中区间，二次请求降至 **< 1 ms**） | 首次扫描新消息：**30–150 ms**（轻量本地 NER / Presidio）或 **300–1500 ms**（本地小 LLM）；历史消息命中块级缓存后 **0 ms** |
| **流式普通文本 TTFT（首字延迟）** | **~0 ms**（无 `__AIGW_` 前缀时直接零缓冲透传，命中前缀仅缓冲 ≤64 字节） | 同左（Layer 2 只在入站跑，不影响出站流式速度） |
| **流式工具调用参数缓冲** | **几乎 0 体感延迟**：客户端本来必须等 `tool_use` 参数 JSON 完整闭合才能执行工具，网关在闭合瞬间放行仅增加 **< 0.5 ms** 的内存校验开销（仅 UI 上看不到工具参数逐字滚动，改为工具调用就绪时整体出现） | 同左 |
| **内存开销** | 单请求零命中时不复制字符串；进程内 `FallbackVault`（1 万条上限）约占 **2–5 MB** | 额外块级偏移缓存约占 **2–4 MB** |

**结论**：在默认的 **Layer 1 纯 Go 引擎**下，单次请求总延迟增量在 **1–10 毫秒级**，相比上游 LLM 动辄 500ms–3000ms 的首字延迟与数十秒的生成耗时**几乎无感（< 1%）**。只有在开启 Layer 2 语义模型时才会有几十到几百毫秒的入站延迟，且通过「历史消息块级 SHA-256 偏移缓存」可确保多轮长对话只扫描最新 1 条消息，不会随上下文变长线性恶化。

---

## 5. 可观测性、安全边界与热重载

1. **零明文原则**：
   - `RequestLog` 仅记录 `RedactionSummary`（`applied`, `policy`, `hitCount`, `kindCounts`, `restoredCount`, `orphanCount`, `blocked`, `rerouted`, `layer2Used`, `durationMs`），**绝不记录任何敏感原值**；
   - `FallbackVault` 仅驻留内存，配置热重载不清空（除非用户手动点「清空还原缓存」或进程重启），保证正在进行的多轮对话不断链；
   - `/api/redaction/test`（「试跑」沙箱）完全无状态，输入文本不落盘、不写入请求日志或事件流。
2. **热重载**：
   - `applyRuntimeConfig` 调用 `redaction.Manager.Reconcile(cfg.Redaction)`，原子替换编译好的策略集与正则/关键词自动机，下一条请求即生效；
   - 规则编译失败、正则匹配空串、策略名引用不存在或公网语义后端未显式授权时，`PUT /api/config` 直接拒绝保存，不影响运行中的旧配置。
3. **安全错误码**：
   - `400 redaction_blocked`：命中配置为 `block` 的高危类别，未发往上游（错误信息仅给类别与脱敏提示，绝不回显原值）；
   - `503 redaction_failed`：脱敏引擎/语义模型异常且未开启降级，Fail-Closed 阻断；
   - `503 redaction_reroute_failed`：敏感请求本地分流目标失败，Fail-Closed 阻断；
   - `502 redaction_orphan_placeholder`（非流式）或 SSE `error` 事件（流式）：工具调用参数检测到孤儿占位符或不可逆掩码，已拦截防止落盘。

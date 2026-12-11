# Go 版审查与修复记录

## 待办：四协议互转 P2 远期演进项（2026/12/11 登记）

> 来源：2026-12-11 四协议（Chat / Responses / Anthropic / Gemini）互转兼容性调研（参考 `wei-shaw/sub2api`、`farion1231/cc-switch`、`yetone/magpie`）。P0/P1 修复见 `docs/2026-12-11-protocol-compat-hardening/`，以下 P2 项按需排期：

- [ ] **跨协议无损保留 Reasoning / Signature 状态**（参考 Magpie `#1445` / `#6540`）：引入带认证网关信封，在客户端支持的载体（Responses `reasoning.encrypted_content`、Anthropic `redacted_thinking.data`、Gemini 标准 Base64 `thoughtSignature`、Chat `reasoning_details`）中往返透传原生思考状态，并保证出站 Gemini `thoughtSignature` 恒为合法标准 Base64。
- [ ] **无状态上游模拟 `previous_response_id` 会话回放**（参考 Sub2API `#9278`）：按 `response.id` 缓存历史 `input + output`，使带 `previous_response_id` / `store: true` 的 Responses 请求可在 Anthropic / Gemini / Chat 上游上续聊。
- [ ] **服务端内置工具与搜索引用映射**：映射 Anthropic `web_search` ↔ Responses `web_search`，以及将 Gemini `groundingMetadata` 映射为 Anthropic `server_tool_use`/`citations` 与 Responses `annotations`。
- [ ] **Gemini 客户端入口支持**：新增 `/v1beta/models/{model}:generateContent` / `:streamGenerateContent` 客户端协议入口（`FromGemini` 及反向响应/流式转换），支持 Gemini CLI 直连网关。

---

> 来源：`/code-review` 对 `poc/go-rewrite` 分支（相对 `dev`）全部提交的多角度审查。
> 10 个角度发现约 50 个候选，逐个验证 + 补充扫描后，保留以下 16 个非 REFUTED 结论。
> 下方行号是 2026/06/24 审查时的历史快照，根目录迁移和后续 hardening 后不再作为当前位置索引。对当时 PoC 而言无致命崩溃 bug，主要是并发竞争、与 Node 的边界行为偏差、超时语义差异。

## 2026/08/29 openai-responses 上游协议与尝试链观测（v1.4.0）

本轮 `/code-review` 针对「尝试链观测 + Responses 上游协议」的未提交改动，15 项发现全部修复（拆成 12 个任务落地）。设计取舍见 `docs/2026-08-29-attempt-observability-review-fixes/DESIGN.md`，任务拆解见同目录 `TASKS.md`，未验证边界见同目录 `KNOWN_ISSUES.md`。

- [x] 发现 1–3 字段策略：`exists && value != nil` 谓词分不清「显式写默认值」与「字段缺失」，把 `store:false`、`n:1`、`parallel_tool_calls:true`、`stream_options:{include_usage:true}` 误判为不兼容而硬拒三条客户端→上游路径。改为 `isMeaningfulExtra` 三分法（必须拒 / 必须映射 / 可静默丢），并补 `tool_choice` 跨协议归一化为 `{"type":"function","name":x}`
- [x] 发现 4：`tool_choice` 从 `copyResponsesCompatibleExtras` 移除，否则原始结构会覆盖上一条的映射结果
- [x] 发现 5：`reasoning` 事件补进 Responses 响应转换分支；删除死代码 `ConvertOpenAIResponsesResponse`
- [x] 发现 6 / 9 / 13：流式文本块改 `textOrder` 保序（原靠 map 迭代，顺序随机，须 `-count=20` 才复现）；`ensureTool` / `ensureResponseTool` 去重
- [x] 发现 7 / 8 / 14 / 15：错误正文读取分路径限量——放弃路径按 `maxObservedErrorBodyBytes = 8 KiB` 截断、保留路径用完整上限；`truncateUTF8` 改 `strings.ToValidUTF8` 兜住半个 UTF-8 序列；删除死代码 `handleStreamError` / `handleError`
- [x] 发现 10 / 11 / 12：放弃原因细分 `queue_timeout` / `client_disconnected` / `queue_error` 三支；移除 `reqLog.Format` 冗余赋值；前端补「已开始响应，未转移」标记
- [x] `providers.*.format` 新增合法值 `openai-responses`，校验报中文错误，旧值语义与默认分支不变

验证（2026/08/29–08/30）：`gofmt` / `go build` / `go vet` / `go test ./...` 14 包全绿，新增 23 个测试函数；`go test -race ./...` 14 包全绿；`webbuild -check` 判定前端产物与源码一致。镜像 `v1.4.0`（digest `5d91439f39fe`，`revision=5cf098e`）重建容器后启动无报错，真实流量实测 failover 转移链 `linxi-free:502/server → sota3:200`。

边界结论（截至 2026/08/29）：`openai-responses` 只验证到「配置能加载、格式被校验接受」，**从未对真实 Responses 上游发过请求**；跨协议流式转换、「已开始响应未转移」标记渲染、`isMeaningfulExtra` 清单对真实 Codex 字段集的完备性均只有单元测试保证。详见 `KNOWN_ISSUES.md` KI-1…KI-5。其中前两项已在 2026/08/30 取得端到端实证，见下一节。

## 2026/08/30 跨厂商思考块、代理与流式 usage（未发版）

起因：Claude Code 在真实会话里请求 openai chat / responses 格式上游全部失败，日志显示 21 次候选构建失败（`unsupported openai chat target content block "thinking"` ×17、`unsupported openai responses message role "system"` ×4），全部靠 failover 兜到 anthropic 上游才成功——即**只要多轮对话，非 Anthropic 上游就永远不可用**。

- [x] 跨厂商思考块：Anthropic 多轮历史里的 `thinking` / `redacted_thinking` 块转非 Anthropic 上游时剥离（新增 `isReasoningBlock` / `stripReasoningBlocks`）。`signature` 是 Anthropic 对思考内容的加密签名、只有它自己能验签，跨厂商传过去纯属噪音。**丢弃不损失本轮推理能力**——上游本轮是否思考由 `reasoning_effort` 决定，与历史思考块无关；承载语义的 `text` / `tool_use` 全部保留。同厂商（Anthropic 上游）仍原样保留思考块与签名。
- [x] 客户端 `system` 角色：Claude Code 直接在 `messages` 数组里放 `role: "system"`（Anthropic 顶层 `system` 走的是 `Internal.System`，不经这里），Responses 协议用 `developer` 表达该语义，新增 `responsesRole` 做映射。这类消息承载真实指令，必须映射而不能丢。
- [x] 三处校验同步放宽：`validate*TargetMessages` 跑在 body 构建**之前**，只在构建期处理不够——不放行则多轮历史永远转不过去。放宽是精准的：仅思考块与 `system` 角色，未知块仍返回 `conversion_error`（已实测）。
- [x] 代理环境变量：`cmd/gateway/main.go` 自建 `http.Transport` 未设 `Proxy`，零值语义是「完全不走代理」，导致 `HTTPS_PROXY` 被静默忽略。该 client 是所有出网路径的唯一出口（转发 / vision / 健康检测 / 模型查询），补 `http.ProxyFromEnvironment`。详见 `KNOWN_ISSUES.md` KI-6。
- [x] Responses 流式 usage：`response.completed` 的 `response.usage` 未传入 `finish`，`message_delta.usage.output_tokens` 恒为 0，使所有经 Responses 上游的流式请求产出 token 统计失真。新增 `responsesEventUsage` / `anthropicStreamUsage`。详见 `KNOWN_ISSUES.md` KI-7。

验证（2026/08/30）：`gofmt` / `go vet` / `go test ./...` 全绿；新增 4 个测试函数（3 个思考块/角色映射 + 1 个 usage 三子测试）。端到端用本地 echo 假上游抓取网关实发 body 实证：思考块与 `signature` 已剥离、`system` → `developer` 已映射、`tool_calls` / `tool_result` 语义完整、流式 7 事件序列合规且 `output_tokens` 正确透传。真实 `ar-gh` 上游返回 401 业务错误（凭据待确认），协议构建本身无误。

残留边界：Chat 上游流式 usage 与 `message_start.input_tokens` 有意不修，理由见 `KNOWN_ISSUES.md` KI-8。

## 2026/07/11 本机使用 hardening

本轮针对当前 Go 主版本重新做了核心链路、配置管理、并发状态和部署边界审查。代码与回归测试范围已完成以下修复：

- [x] proxy 请求/响应体上限、响应头/流活跃超时、客户端断开与协议失败终态
- [x] queue 动态 FIFO、完整 deadline、取消、动态限额、Provider 删除/重加与权威 limits
- [x] Anthropic、OpenAI Chat、OpenAI Responses 三协议 request/response/SSE 与 tools/system 映射
- [x] vision shared recognition waiter 生命周期、最后 waiter 取消、动态 direct mode 与一层图片 gate
- [x] config 严格字段/边界校验、结构化密钥脱敏、原子保存、精确 sentinel 与 Provider 身份保护
- [x] 配置 revision/ETag 并发控制、统一 runtime apply、`restartRequired` 与实际监听地址区分
- [x] metrics 有界分钟桶/直方图、Provider health 指纹/generation/singleflight/cooldown
- [x] 本机 loopback Origin 边界、method/media type/body limit、安全响应头和本地 vendor 资源
- [x] 优雅停机、默认/开发 Compose 分离及 CI test/race/vet/Compose gate
- [x] 最终全量 test/race/vet、两套 Compose、镜像 build、定向 SSE/queue smoke 与真实浏览器验收

最终验证（2026/07/12）：Docker Go 1.23 全量 test/race/vet 通过；高风险 converter/proxy/gateway 与最初 SSE/queue 隔离复现均重复 20 次通过；默认/开发 Compose、vendor SHA/JS、最终镜像构建通过；真实浏览器桌面与 390x844 移动端验收通过。

边界结论：本轮关闭的是个人本机使用场景的已知审查项，不代表适合直接暴露公网，也不声明为通用多租户生产就绪。远程访问仍必须由前置代理提供认证、TLS 和访问控制。

## ✅ 历史 PoC 修复状态：全部完成 (2026/06/24)

所有 16 个问题已修复完成：
- ✅ **第一批（并发，影响最大）**：#1 #2 #3 —— 生产并发下的真实隐患，`go test -race` 可复现。
- ✅ **第二批（超时/流式语义对齐 Node）**：#4 #5 #6 #7 #8 #16。
- ✅ **第三批（迁移等价性，可用真实流量对拍发现）**：#9 #10 #11 #12。
- ✅ **清理（非 bug，可顺手做）**：#13 #14 #15。

---

## 🔴 并发 / 数据竞争

### ✅ 1. 共享 `*config.Provider` 被逐请求修改 [已修复]
- **位置**：`cmd/gateway/main.go:163`（+ `internal/router/router.go:23,28`）
- **问题**：`MatchRoute` 直接从 `cfg.Providers` map 返回共享指针，handler 随后 `p.APIKey = ResolveAPIKey(...)`。同一 provider 的并发请求写同一结构体的 `APIKey`。
- **后果**：数据竞争；当 key 来自客户端请求头时，一个请求可能用了另一个请求的 key 转发。
- **修法**：按请求复制 Provider，或把解析出的 key 单独传给 proxy，不回写共享结构体。

### ✅ 2. `timedOut` 数据竞争 + 定时器竞争 [已修复]
- **位置**：`internal/proxy/proxy.go:136–140`
- **问题**：`timedOut` 为普通 `bool`，超时 goroutine 写、主 goroutine 在 `finishStream` 读，无同步；另读循环 `timer.Reset()` 与 goroutine 消费 `timer.C` 并发，是经典 racy 模式。
- **后果**：数据竞争；可能漏触发或误触发流式活跃超时。
- **修法**：改用 `atomic.Bool`；超时信号改为基于 context（如单独的 timeout context）而非裸 timer + bool。

### ✅ 3. singleflight leader 把自己的 ctx 错误广播给所有等待者 [已修复]
- **位置**：`internal/vision/vision.go:219`
- **问题**：leader 用自己的请求 ctx 调用 `Acquire(ctx,…)` 和 `doRecognize(ctx,…)`，再把结果/错误写进所有等待者共享的 `recognition`。
- **后果**：leader 客户端断开时，其它同图在途请求即便自身 ctx 存活也收到取消错误。相比 Node 是回归。
- **修法**：识别用与单个请求解耦的 context（如 `context.Background()` + 自身超时），或 leader 取消时让等待者重新选举/各自重试。

---

## 🟠 超时 / 流式正确性

### ✅ 4. 流式路径没有整体超时 [已修复]
- **位置**：`internal/proxy/proxy.go:52`
- **问题**：请求 deadline 仅 `if !opts.IsStreaming` 时挂载。流式打到"接受连接却不发字节"的上游时，活跃计时器要等 `Do` 返回响应头才启动，`HTTPClient.Do` 无限阻塞。
- **后果**：流式请求可永久挂起；与 Node 对两条路径都施加 `timeout` 不一致。
- **修法**：给流式加 `http.Transport.ResponseHeaderTimeout`，或对 `Do` 阶段套一个 header 超时 context。

### ✅ 5. `bufio.Scanner` 4MB 单行上限静默截断流 [已修复]
- **位置**：`internal/proxy/proxy.go:171`
- **问题**：单行 SSE >4MB 时 scanner 以 `bufio.ErrTooLong` 停止，`finishStream` 把非 EOF 错误（`timedOut=false`）当客户端断开——不发 `gracefulSSEClose`，流截断、原因误标。
- **后果**：大图片/工具调用 delta 触发时客户端收到截断流且无合规收尾。
- **修法**：区分 `ErrTooLong` 与客户端断开；或改用无单行上限的逐字节/分块读取 + 自定义分行。

### ✅ 6. 非流式超时返回 502/proxy_error，而非 504/timeout_error [已修复]
- **位置**：`internal/proxy/proxy.go:66`
- **问题**：非流式超时时 `Do` 返回 `DeadlineExceeded`，落到通用分支写 502 `proxy_error`。
- **后果**：状态码与错误类型都与 Node（504 `timeout_error`）不一致。
- **修法**：用 `errors.Is(err, context.DeadlineExceeded)` 单独分支，返回 504 + `timeout_error`。

### ✅ 7. 非超时类 Acquire 失败时不写任何响应 [已修复]
- **位置**：`cmd/gateway/main.go:201`
- **问题**：客户端在队列等待中断开时 `Acquire` 返回 `ctx.Err()`（非 `ErrQueueTimeout`），handler 只记日志就 return，未调 `writeJSONError`，net/http 默认补发空 200。
- **后果**：客户端已断开时影响有限，但控制流缺陷真实存在。
- **修法**：对 `ctx.Err()` 分支显式不写响应（注释说明客户端已断开），或统一兜底响应逻辑。

### ✅ 8. 格式转换流被客户端断开时误报"转发异常" [已修复]
- **位置**：`internal/proxy/proxy.go:208`
- **问题**：非透传流式中客户端断开 → ctx 取消 → `scanner.Err()` 返回 `context.Canceled` → `finishStream` 当转发错误返回 → `main.go` 打假的"转发结束（异常）"日志。
- **后果**：每次客户端断开都被误记为异常；Node 把断开当正常结束。
- **修法**：在 `finishStream` 里识别 `context.Canceled`/客户端断开，按正常结束处理。

### ✅ 16. 非流式路径客户端断开和超时未区分处理 [已修复]
- **位置**：`cmd/gateway/main.go:244-246`
- **问题**：`proxy.Forward` 返回错误时一律记录为"转发结束（异常）"，未区分 `context.Canceled`（客户端主动断开）、`context.DeadlineExceeded`（真实超时）和其他转发错误。
- **后果**：客户端主动停止请求（如 Claude Code 点击停止按钮）被误报为转发异常；真实的超时错误也没有单独标注超时时长。
- **修法**：在 main handler 返回前用 `errors.Is` 区分三种情况：`context.Canceled` → "客户端断开连接"；`context.DeadlineExceeded` → "转发超时（X秒）"；其他 → "转发结束（异常）"。

---

## 🟠 行为偏离 Node 原版

### ✅ 9. 缺 `media_type` 时图片哈希与 Node 不一致 [已修复]
- **位置**：`internal/cache/cache.go:76`
- **问题**：base64 块缺 `media_type` 时 Go 哈希 `"_<data>"`，Node 因模板插值 `undefined` 得 `"undefined_<data>"`。
- **后果**：Node/Go 混合或迁移部署时同图缓存互相命中不了，重复识别。
- **修法**：缺失时显式拼 `"undefined"` 以对齐，或（更优）双方统一改为只用 data 哈希并接受不向后兼容。

### ✅ 10. `blocksHaveImage` 递归深度与 Node 不一致 [已修复]
- **位置**：`internal/vision/vision.go:84`
- **问题**：Go 递归进入嵌套 `tool_result` 任意深度，Node 的 `hasImages` 只查一层。
- **后果**：图片嵌套两层时 Go 触发视觉翻译、Node 跳过 → 同输入产生不同上游请求体。
- **修法**：对齐 Node 只查一层（注意 Node 的 `processBlocks` 实际会递归，gate 与处理深度不一致是 Node 自身特性，需决定以哪边为准）。

### ✅ 11. content 块 `text` 为 JSON 数字时类型断言隐患 [已修复]
- **位置**：`internal/converter/converter.go:203`
- **问题**：客户端发 `content:[{type:"text", text:123}]`（数字解析为 float64），归一化时 `block["text"]` 透传，下游 `getString` 取不到字符串。
- **后果**：文本丢失/为空。
- **修法**：归一化时对 `text` 做数字→字符串兼容（如 `fmt.Sprint`）。

### ✅ 12. `nextReqID` 读改写竞争产生重复请求 ID [已修复]
- **位置**：`cmd/gateway/main.go:254`
- **问题**：`atomic.AddUint64` 后跟非原子的 `if n>99999 { StoreUint64(1) }`，两步不构成整体原子。
- **后果**：计数接近 99999 时并发可让两个请求拿到同一 `r00001`，破坏日志关联。
- **修法**：改用 CAS 循环，或直接 `n % 100000` 取模生成 ID。

---

## 🟡 清理 / 一致性（非 bug）

### ✅ 13. passthrough 判定逻辑三处重复且已分歧 [已修复]
- **位置**：`internal/proxy/proxy.go:147` vs `internal/converter/stream.go:17`
- **问题**：proxy 用 2 分句窄规则，transformer 用含 `providerFormat == clientFormat` 的宽规则。`openai-responses`→`openai-responses` 等相同格式对，proxy 走逐行 scanner、transformer 认为 passthrough，两模块对帧处理分歧。
- **修法**：抽出单一 `isPassthrough(provider, client)` 函数，两处共用。

### ✅ 14. `writeJSONError` 等多处重复定义 [已修复]
- **位置**：`cmd/gateway/helpers.go:39` 与 `internal/proxy/proxy.go`（逐字节相同）；另 `buildVisionURL`/`buildUpstreamURL`、vision 与 upstream 的 header 设置（vision 已漂移，缺 `accept` 头）。
- **问题**：重复实现，改一处易漏另一处。
- **修法**：提取到共享内部包（如 `internal/httputil`）。

### ✅ 15. 每条日志都重新加载时区 [已修复]
- **位置**：`cmd/gateway/helpers.go:17`
- **问题**：`beijingTime()` 被每次 `logf` 调用，每次都 `time.LoadLocation("Asia/Shanghai")`。
- **后果**：热路径上重复解析，浪费。
- **修法**：包级 `var beijingLoc = ...` 缓存一次。

---

## 已 REFUTED（不修，仅备查）

- `internal/queue/queue.go:135` 切片 `[:0]` 复用"无界增长"——候选自相矛盾，锁内安全。
- `internal/converter/response.go:45` 空 `stop_reason` 处理——Go 已正确兜底为 `"stop"`。
- 若干 vision waiter `fromCache=false` 候选——定位错行或属故意行为。

# ai-gateway

轻量本地 API Gateway，统一接入 Claude Code、Claude Desktop 和 Codex CLI，并在 Anthropic、OpenAI Chat、OpenAI Responses 三种客户端格式和不同上游 provider 之间路由、转换与转发。

**当前主版本**：Go 1.27（工具链镜像与 CI 均为 1.27；`go.mod` 语言下限保持 1.23）。Node.js 最后版本已固化为 Git tag `v1.0.0-node`。

## 特性

- **多格式输入**：同时支持 Anthropic、OpenAI Chat、OpenAI Responses 三种格式
- **模型名映射**：将客户端发来的模型名映射到实际 provider 模型
- **多 Provider 路由**：不同模型走不同 provider，支持 Anthropic / OpenAI 兼容格式
- **ChatGPT OAuth 账户**：通过 Codex OAuth 添加 ChatGPT 账户，安全保存并刷新令牌，可绑定到 Responses Provider
- **故障转移**：一条路由可配多个候选 (provider, model)，前一个失败自动换下一个；只在尚未向客户端写出字节时转移
- **熔断保护**：连续失败的 provider 暂时摘掉，后续请求直接跳过它，冷却结束后用真实请求做半开探测
- **负载均衡**：多候选路由可选 `round-robin` 轮转或 `least-queue` 按在途量分流，并按可缓存前缀做会话粘性，避免上游侧 prompt cache 反复失效
- **视觉无缝衔接**：为纯文本模型配置视觉伴侣模型后，网关自动检测图片并先调用视觉模型生成描述
- **格式自动转换**：请求/响应在不同格式之间自动转换，流式响应完整支持
- **监控仪表盘**：实时请求速率、成功率、P95 延迟、Provider 队列状态、最近错误和系统资源
- **请求日志**：记录每次代理转发的完整链路（状态码、耗时、Provider、模型、错误），支持按状态/Provider/模型/流式/调试/关键词筛选
- **调试控制台**：按已保存的 Provider、路由或指定候选发送三种客户端协议请求，流式查看响应和脱敏上游请求
- **Provider 健康检测**：手动触发对每个上游 Provider 的 `/v1/models` 探测，展示健康/异常/未检测状态
- **Web 配置管理**：内置深色管理页面，可查看、编辑、保存 Provider、路由、全局超时、缓存和直通模式配置
- **配置热重载**：管理页面保存配置后服务会热重载；开发模式下前端资源支持热加载
- **配置迁移**：提供商／路由可全部或选择导出为含凭据 YAML；支持合并、逐项覆盖及整体替换，预览确认后一次性保存
- **本地安全边界**：默认只发布到 `127.0.0.1`，并限制 method、Origin、Content-Type 与请求体大小
- **轻量部署**：静态 Go 二进制 + distroless 镜像，镜像和内存占用显著低于历史 Node 版

## 架构

```text
Claude Code / Desktop  ->  /v1/messages           (Anthropic)       ┐
OpenAI Chat 工具        ->  /v1/chat/completions   (OpenAI Chat)     ├-> 路由 -> Provider
Codex CLI              ->  /v1/responses          (OpenAI Responses) ┘
```

## 目录结构

```text
.
├── cmd/gateway/        # 主入口：HTTP 服务、请求处理、健康检查、配置 API
├── internal/config/    # YAML 配置加载、默认值与校验
├── internal/router/    # 模型路由匹配与 API Key 解析
├── internal/queue/     # per-provider 并发控制、限速和排队等待
├── internal/proxy/     # 流式/非流式转发与超时控制
├── internal/converter/ # Anthropic / OpenAI Chat / OpenAI Responses 互转
├── internal/vision/    # 图片检测、视觉模型翻译、SQLite 缓存和 singleflight 去重
├── internal/cache/     # 基于 modernc.org/sqlite 的纯 Go 图片缓存
├── internal/breaker/   # per-provider 熔断状态机
├── internal/balancer/  # 候选选择策略与 prompt cache 会话粘性
├── internal/metrics/   # 内存环形请求日志与运行指标聚合
├── internal/httpclient/ # 按 Provider 代理配置复用 HTTP 连接池
├── internal/providerhealth/ # 上游 Provider 健康探测
├── cmd/gateway/web/    # 嵌入式管理页面资源
├── Dockerfile          # Go 主版本镜像构建入口
├── docker-compose.yml  # Go 主版本部署入口
├── go.mod
└── config.example.yaml
```

## 安装与配置

```bash
git clone <repo>
cd ai-gateway
cp config.example.yaml config.yaml
```

编辑 `config.yaml`：

```yaml
port: 7789
host: "127.0.0.1"

providers:
  mimo:
    baseUrl: "https://your-provider.com"
    apiKey: "sk-xxx"
    format: anthropic
    # userAgent: "claude-cli/2.1.161 (external, cli)" # 可选：显式覆盖上游 User-Agent

  mimo_vision:
    baseUrl: "https://your-vision-provider.com/v1"
    apiKey: "sk-xxx"
    format: openai

routes:
  - match: "claude-3-5-sonnet*"
    provider: mimo
    model: "your-main-model"
    vision:
      provider: mimo_vision
      model: "your-vision-model"

  - match: "*"
    provider: mimo
    model: "your-main-model"
```

### Responses 历史推理密文兼容

在提供商「高级设置」或候选调优、快捷编辑中选择「历史推理密文（Responses）」。配置字段为 `encryptedContentPolicy`，只在最终上游协议是 `openai-responses` 时生效。候选（`routes[].targets[]`）省略时继承提供商，显式设置时覆盖提供商。

- `preserve`（始终保留，默认）：透传全部历史推理密文。
- `smart`（智能移除）：逐条核对历史密文，只保留本网关观察到由当前提供商返回的密文。其他提供商、未知或有多个来源的密文均移除。
- `strip`（始终移除）：不向上游发送任何历史推理密文。

智能模式按提供商名称、上游地址和认证类型区分来源，不依赖客户端提供的 ID 或上一轮路由。仅从成功完成的 Responses 响应（含 SSE）记录来源，索引只在本进程内保存摘要，不保存密文原文。每个响应最多记录 256 项，索引最多 16,384 项，有效期 24 小时。重启、过期、淘汰或跨实例未命中时视为未知。同一提供商内切换密钥、账户或实际后端不会重新区分来源；这类线路若仍报密文不兼容，可选 `strip`。

兼容旧字段 `stripEncryptedContent`：`true` 等同 `strip`，`false` 等同 `preserve`（候选显式 `false` 仍覆盖提供商）。同一层同时配置时新策略优先。管理页保存时使用新字段，提供商默认值可省略。

仅移除发往该 Responses 候选的 `input` 中 `type: reasoning` 项的 `encrypted_content`，保留推理项、摘要、工具历史、`include` 和本轮推理设置。不会修改返回给客户端的响应或后续候选的原始输入。需要完整透传历史密文的线路请选择 `preserve`。

### 上下文窗口与输入计数

`contextWindow`（输入与输出合计）和 `tokenEstimator`（输入估算方式）分别按候选 > 路由 > 提供商继承。没有生效窗口时不分词。省略计数方式时默认 `heuristic`（字符估算）；需要按 GPT 的 `o200k_base` 词表估算时，可在对应候选的「输入 token 计数方式」中选择离线分词，不必改变同一提供商的其他模型。例如只在现有 `targets` 中的一个候选上添加：

```yaml
- provider: ar
  model: gpt-6.3-astra
  enabled: false  # 示例保持停用，设置预算不会启用候选
  contextWindow: 256000
  tokenEstimator: o200k_base
```

离线分词使用编译进网关的词表，不调用外部计数服务。按候选转换协议、合并扩展、移除不兼容字段和历史密文后，在请求脱敏前计入正文、工具定义、调用参数和工具返回值。图片仍按每张 1500 token 估算；消息封装、分块边界、脱敏替换和上游隐藏提示可能造成偏差，这不是计费用量。`[1M]` 标记在字符模式下仍按百万窗口处理；离线分词模式若配置了更小的窗口则遵守该上限。

可用输出预算 = 窗口 − 估算输入 − `contextSafetyMargin`（默认 4096）。不足 1024 时跳过该候选，不占实际尝试次数；否则只下调超出预算的输出上限，不裁剪历史。仅因窗口不足而没有可用候选时返回 413。Provider 隔离调试不读取路由和候选覆盖。

### Provider 多密钥与 Key 切换

需要为同一个上游配置多把密钥时，用 `apiKeys` 列表替代 `apiKey`；两种写法不能同时配置。单值 `apiKey` 继续使用原行为，列表模式则按配置顺序选择已启用且未冷却的密钥：上游返回 401、402、403 或 429，且仍有下一把可选密钥时，网关会在当前 Provider 内立即切换。Key 切换不占候选 `maxAttempts` 或本地重试次数，每次请求会重新排队，并与同一切换链共用超时预算；列表模式不会回退到客户端请求头中的密钥。若只剩一把可选密钥，短暂 429 可先按本地重试规则重试。

路由和候选可用 `timeoutMode` 选择 `global` 或 `client`，省略时继承上级，最终默认 `global`；候选优先于路由。Provider 不设置超时模式。`client` 关闭非流式整体超时、流式响应头等待超时和活跃生成超时，排队等待、底层建连/TLS 与独立 vision 超时仍保留。客户端断开会终止请求；若连接持续沉默但没有报错，网关不会主动重连。

`localRetry.mode` 只允许配置在路由或候选，选项为继承、`limited`（默认）和 `untilDisconnect`；候选可用 `timeoutMode: global` 恢复全局超时，也可用 `localRetry.mode: limited` 恢复有限重试。`timeoutMode` 与重试模式相互独立。重试次数和间隔逐字段按候选 > 路由 > Provider 覆盖；默认不做额外本地重试，`maxRetries` 可设任意非负整数，有限模式下 0 关闭本地重试，`intervalMs` 范围为 0–60000，省略时默认 1000。

`untilDisconnect` 忽略但保留原 `maxRetries`，最终有效 `intervalMs` 必须大于 0。它只会在响应提交前遇到可恢复失败时重试当前候选，等待遵守密钥/账户冷却和固定间隔，不会自动轮到后续候选；不可恢复失败结束。响应开始输出后不会自动重放。客户端模式下，若单次连接一直沉默且未报错，持续重试也不会主动触发重连。调试 route/target 按已保存配置执行这些模式；Provider 隔离单发不应用路由持续重试。

为限制单条请求日志的体积，尝试明细与轨迹会在追加时折叠，只保留头 20 条（段）和尾 20 条；明细会记录省略条数，轨迹会插入省略段标记。

```yaml
providers:
  tabi:
    baseUrl: "https://tabitoken.com"
    format: anthropic
    apiKeys:
      - id: primary
        name: 主密钥
        value: "sk-xxx"
      - id: backup
        name: 备用密钥
        value: "sk-yyy"
    # keyCooldown:
    #   authMs: 300000     # 401/403，默认 5 分钟
    #   quotaMs: 60000     # 402，默认 1 分钟
    #   rateLimitMs: 30000 # 429，默认 30 秒
```

密钥冷却时长可按类别配置，范围为 0–86400000 毫秒。402 和 429 响应带有效 `Retry-After` 时按该时长冷却；401 和 403 不读取该响应头。冷却到期前，管理页会显示密钥状态、失败原因和剩余时间；成功请求不会提前解除冷却。到期、在网页上手动「解除冷却」、替换密钥、修改连接设置、删除密钥或重启网关会结束对应冷却。提供商编辑页可新增、替换、停用、排序和删除密钥，也可逐把测试；密钥值不在列表中展示，只显示指纹。

#### 手工合并重复 Provider

如果 `TaBi1`、`TaBi2`、`TaBi3` 连接的是同一上游且只有密钥不同，可手工合并：

1. 保留 `TaBi1` 的 Provider 设置，删除其单值 `apiKey`，把三把密钥分别放入 `apiKeys`，并为每项设置不同的 `id` 和可选 `name`。
2. 删除 `providers` 下的 `TaBi2`、`TaBi3` 配置块。
3. 检查 `routes` 中的 `targets`：删除指向 `TaBi2`、`TaBi3` 的目标，或把它们改为指向 `TaBi1`；旧式单 Provider 路由若引用它们，也改为 `TaBi1`。

网关不会自动扫描、合并重复 Provider，也不会替您改写 `config.yaml`；合并时需手工调整 Provider 配置和路由引用。

### 提供商与路由配置迁移

在管理页的「提供商」或「路由」页点击「导入 / 导出」，两处打开同一弹窗。操作针对当前已保存且已加载配置；存在未保存的可视配置、YAML 或编辑表单时，先保存或取消，不会自动处理草稿。

**导出**默认全部配置，也可勾选单个／多个提供商或路由。选中路由会自动包含全部候选和该路由视觉提供商；只选提供商不反向携带路由。文件是带 `kind` 和 `version` 的 YAML，保留候选、密钥及路由顺序和启停配置。

> **文件包含真实凭据。** 单值 API Key、全部列表密钥（包括停用／冷却项）、代理密码及私有头／请求体均包含在未加密下载文件中。请按凭据文件保管，勿提交到仓库或分享给不可信对象。冷却等运行状态不导出，空单值密钥不会从客户端或环境补抓。

**导入**支持上传或粘贴 YAML，也可从原生 `config.yaml` 只提取提供商和路由；全局设置始终保留，并在预览中列出被忽略字段。

- 默认合并，允许选择条目；同名提供商精确比较，路由 `match` 忽略大小写比较。冲突默认保留目标，可逐项整体覆盖，不拼接密钥列表或自动改名。
- 覆盖路由保留原位置；新增路由按文件顺序整批后插，也可选前插。前置启用 `*` 可能遮挡新增规则，预览会提示，不自动重排。
- 整体替换必须有非空提供商和路由集合，不能局部勾选；未包含的目标项会被删除，应用前独立确认，建议先手动导出备份。
- 预览只展示身份、依赖、顺序、动作、变化字段名和密钥数量，不显示配置原值；确认后一次性保存并热重载，不自动连接上游测试凭据。
- 源文件及最终完整配置均不超过 1 MiB；未知字段、凭据保留占位符、多个 YAML 文档、ZIP 和重复 `match` 拒绝。遗留重复路由须先整理；导出选中重复模式也会阻止下载。
- 预览有效期 10 分钟。修改内容／选择／冲突／账户映射／位置、配置版本变化或进程重启后须重新预览，不能跳过预览直接应用。

**OAuth 迁移**：文件只带 Provider 的账户引用，不带 OAuth 令牌。先用既有账户导入导出功能迁移账户，再把源引用映射到目标已有账户；相同本地 ID 可匹配，其余手动选择，不按邮箱猜测。未绑定的源 OAuth Provider 应先绑定后再导出，或在合并时排除；实际导入绑定未解决时不能应用。提供商／路由包也不包含网关全局配置、日志、缓存、用量或熔断状态，不是整个实例备份。

新增 `/api/config/export`、`/api/config/import/preview`、`/api/config/import/apply` 均仅接受显式 POST 和非空 loopback 同源 Origin，配套精确 `If-Match`；不提供无 Origin 的脚本入口。该限制不是身份认证，只在可信本机或 SSH 本地转发下使用，不能将管理面直接暴露到公网。关闭弹窗释放当次原文／凭证，不保存导入历史或额外自动备份。

可复跑的验证命令（只使用隔离假配置，不操作正式配置）：

```bash
node scripts/verify-provider-route-transfer.cjs
go test ./cmd/gateway -run TestConfigTransferSmokeLocalHTTP -count=1 -v
```

### 全局默认请求扩展与 User-Agent

全局设置可选配置 `globalUpstreamExtras`，按实际发往上游的协议格式分别追加默认请求头和请求体：`anthropic`、`openai`、`openai-responses`。例如 Claude 客户端被转成 OpenAI Chat 后，使用 `openai` 项，而不是 `anthropic` 项。

```yaml
globalUserAgent:
  anthropic: "gateway-anthropic/1.0"
  openai: "gateway-openai/1.0"
  openai-responses: "gateway-responses/1.0"
globalUserAgentEnabled:
  openai: false # 仅禁用 openai 格式的全局 User-Agent
globalUpstreamExtras:
  openai:
    headers:
      X-Gateway-Default: "shared"
      X-Optional: "retained while disabled"
    disabledHeaders:
      - X-Optional
    body:
      enable_thinking: true
      optional_field: "retained while disabled"
    disabledBody:
      - optional_field
```

这些项都是可选的最低优先级兜底。请求体的同名键按“全局 → Provider → 路由 → 候选”浅合并，后者覆盖前者；请求头按“全局 → Provider `extraHeaders`”写入。因此原有的 Provider／路由／候选顺序和覆盖语义不变。鉴权、内容类型、模型、消息、流式、输出上限等网关维护字段仍不能通过全局项覆盖。

全局 User-Agent 可以通过 `globalUserAgentEnabled.<format>: false` 单独关闭；请求头和请求体字段分别列入对应格式的 `disabledHeaders`、`disabledBody`。禁用会保留配置值且不发送该项，未配置开关的旧配置默认启用。

专用 `globalUserAgent` 也按实际上游格式分别配置。每种模型请求的 UA 优先级固定为：`provider.userAgent` → 对应格式的 `globalUserAgent` → 客户端 `User-Agent` → Go 默认值 `Go-http-client/1.1`。路由和候选没有独立 User-Agent 字段；当 Provider 未配置 `userAgent` 时，只使用当前目标格式的全局值，其他格式的值不会串用。设置页中的“全局上游默认项”区域默认折叠。

Provider 的 `userAgent` 仍同时作用于模型列表查询（`GET /api/providers/models`）和 Provider 健康检测——它们探测上游 `/v1/models`，同样受 UA 准入影响。`globalUpstreamExtras` 的格式化 body 只用于模型推理请求（含视觉识别），不会伪造到这些无请求体的管理请求中。

未配置 Provider 或全局 UA 时，普通转发会继续原样转发客户端 UA；客户端也未携带时不显式设置该头，由 Go 自动填入 `Go-http-client/1.1`。这样可兼容按客户端类型准入的上游，但会向上游泄露客户端身份和版本；需要固定值时请配置全局或 Provider 的专用字段。

## 本地开发

开发、编译、测试与竞态检测直接使用本机 Go 工具链（Go 1.27）。如访问官方模块代理超时，可先执行一次 `go env -w GOPROXY=https://goproxy.cn,direct`：

```bash
go run ./cmd/gateway
CGO_ENABLED=0 go build -o ai-gateway ./cmd/gateway
go vet ./...
gofmt -w ./cmd ./internal
go test ./...
go test -race ./...
go run ./cmd/webbuild -check
```

仓库测试覆盖 converter、queue、proxy、vision、config、metrics、Provider 健康检测和 `cmd/gateway` HTTP 边界。新增行为仍应优先补 table-driven 回归测试。

### 无本机 Go 环境时的 Docker 验证（备选）

如果开发机未安装 Go，可使用 `golang:1.27-alpine` 临时容器执行常规检查（容器名固定为 `ai-gateway-dev-verify`；运行镜像为 distroless，不含 Go 工具链）：

```bash
docker run --pull never --rm --name ai-gateway-dev-verify \
  -e GOPROXY=https://goproxy.cn,direct \
  -e GOMODCACHE=/gomodcache \
  -v "$PWD":/work \
  -v /tmp/ai-gateway-gomodcache:/gomodcache \
  -w /work \
  golang:1.27-alpine go test ./...

docker run --pull never --rm --name ai-gateway-dev-verify \
  -v "$PWD":/work \
  -w /work \
  golang:1.27-alpine gofmt -w ./cmd ./internal
```

## 管理页面

启动后访问：

```text
http://127.0.0.1:7789/
```

当前管理页面左侧菜单顺序为：监控仪表盘、提供商、路由、调试、请求日志、全局设置。默认首页为监控仪表盘。监控仪表盘展示服务状态、Provider 队列、系统资源、请求速率、成功率、P95 延迟、Provider 延迟排行、最近错误和 Provider 健康状态；请求日志展示最近代理转发请求，并支持按状态、Provider、模型、流式类型、调试记录和关键词筛选。配置编辑能力拆分到提供商、路由、全局设置三个菜单中。

配置菜单支持：

- 查看 Provider、路由数量、运行模式和超时概览
- 在“提供商”中可视化编辑 Provider、上游地址、协议格式、并发、限速、队列等待、User-Agent 和独立代理；弹窗可用当前未保存的表单值检测上游
- 在“提供商”中连接、查看和删除 ChatGPT OAuth 账户，并将账户绑定到 Responses Provider；点击“连接账户”后可选择在当前浏览器窗口的新标签页打开授权页面，或一键复制授权链接。生成链接后，如果服务未自动接收授权回调，可粘贴 ChatGPT 返回的完整回调链接提交
- 在“路由”中可视化编辑路由规则、目标模型、视觉伴随模型、路由/候选超时模式和有限/持续本地重试
- 在“全局设置”中可视化编辑监听、超时、缓存、直通模式、全局 User-Agent 及按上游格式的默认请求头／请求体
- 在“全局设置”中使用 YAML 原文编辑完整配置
- 右侧配置预览与复制；提供商、路由菜单展示对应片段，全局设置展示完整配置
- 保存配置并触发服务热重载

页面采用固定视口布局：左侧菜单保持视口高度，配置内容和预览区域在各自面板内滚动，避免配置项过多时拉长整个页面。

### 调试控制台

调试页从最近加载的已保存配置中选择 Provider、路由或指定候选。简易表单支持 system、单条用户消息、流式开关、Max tokens、Temperature 和 Top P。也可以直接编辑原始 JSON。客户端格式可选 Anthropic、OpenAI Chat 和 OpenAI Responses。请求与响应只保留在当前页面内存。

两种编辑视图都支持以下临时选项。它们作为 `POST /api/debug/run` 的顶层字段发送，留空时省略，不改写客户端 `body` 或已保存配置。切换调试对象后选项重置。

- **上游请求协议** `upstreamFormat` 可选 `anthropic`、`openai`（Chat）、`openai-responses` 或 `gemini`。路由模式下应用到全部候选，指定候选模式只作用于所选目标。ChatGPT OAuth 仅允许 `openai-responses`。Provider 模式的模型目录也会按所选协议查询。
- **上游思考强度** `reasoningEffort` 可选 `none`、`minimal`、`low`、`medium`、`high` 或 `xhigh`。网关在合并请求体扩展后按上游协议写入，再应用候选或 Provider 的 `maxReasoningEffort` 上限。可在「上游请求」中查看每次实际发送的协议和请求体。

Provider 模式隔离单发，不上报熔断、不更新密钥冷却，也不应用路由的持续重试；路由和指定候选模式按已保存配置执行，包括其超时与重试模式，会影响熔断与密钥冷却，并消耗真实上游额度。所有调试请求会出现在请求日志中并带「调试」标记，但不会计入网关监控聚合。调试接口为 `POST /api/debug/run`，以 SSE 发送执行过程；日志筛选支持全部、仅调试和排除调试记录。

### ChatGPT 账户预检与批量预检

在“提供商”的 ChatGPT OAuth 账户列表打开“账户诊断”，默认执行独立账户预检，不需要绑定 Provider。仅勾选本地检查时不会出网；刷新链路、用量查询、实际模型调用都需显式选择。切换到“Provider 链路诊断”可继续验证已保存绑定的代理、地址和队列设置。

实际调用可从账户远端目录选择模型或手动填写。测试内容是选填项，未填写或仅有空白时使用 `Reply with OK.`；非空内容保留原始换行和首尾空白，最多 4096 UTF-8 字节。调用输出预算为 256 token，界面仅展示诊断结论，不展示模型回复，也不持久化测试内容。改变模型、内容或检测范围后须重新确认消耗额度。

勾选账户后使用“批量预检”，每批最多 50 个账户，并发 3；每账户开始执行后最多 45 秒，整批最多 15 分钟。整批使用统一模型和测试内容，目录来自明确选定的一个账户，不代表其他账户拥有相同权限。暂停账户只执行本地检查，其他出网步骤跳过；不自动更换模型或重试调用。

批量结果逐账户显示。取消会停止后续任务和在途等待，保留已收到结果；已发送调用可能消耗额度，已完成令牌轮换不会回滚。断线或关闭页面不会自动续跑或重试，未收到的结果标为未知。独立账户调用记录与 Provider 链路调用来源分开展示，均不进入普通请求日志或 Provider 熔断统计。

账户独立预检和账户模型目录沿用 OAuth 管理代理；Provider 链路诊断仍使用所选 Provider 的代理。所有测试均应由用户主动启动，导入账户或打开弹窗不会自动发起实际模型调用。

### 前端热加载

默认镜像构建使用 `go:embed` 嵌入 `cmd/gateway/web/index.html`。本地开发时可通过环境变量启用磁盘读取与 SSE 自动刷新：

```bash
AI_GATEWAY_WEB_DIR=cmd/gateway/web go run ./cmd/gateway
```

开发 Compose 可独立启动：

```bash
docker compose -f docker-compose.dev.yml up -d
```

该配置使用本地源码构建 `ai-gateway:dev`，开发镜像使用内置 `scratch` 运行层，避免构建时访问 GCR；管理页监听 `127.0.0.1:7790`，并与默认远端 Compose 共用 `config.yaml` 和 `data/`。修改 `cmd/gateway/web` 中的页面文件后，浏览器会通过 SSE 自动刷新；若热加载代码是新加的，旧页面需要先手动刷新一次以建立 `/__dev/reload` SSE 连接。

## Docker 部署

镜像通过 GitHub Actions 自动构建并发布到 GHCR，支持 `linux/amd64` 和 `linux/arm64`。

进入容器部署前，请先把 `config.yaml` 保持为 `host: "0.0.0.0"`、`port: 7789`。这只是容器内监听地址；下面的端口映射仍只发布到宿主机 `127.0.0.1`。

### Docker Compose

跨平台（macOS / Linux·WSL）推荐用启动脚本，它会以「当前宿主用户」的 UID/GID 运行容器，保证管理页面能写回 `config.yaml`：

```bash
./scripts/up.sh        # 或 make up
```

脚本做三件事：把本机 `id -u`/`id -g` 写入 `.env`（compose 自动读取）；首次运行从模板生成 `config.yaml`；在 Linux 上把 `config.yaml`、`data` 属主对齐到当前用户（首次可能需要 sudo）。

也可以直接用 compose：

```bash
docker compose up -d
```

当前 compose 默认本地构建 `ai-gateway:local`，并挂载：

- `./config.yaml:/app/config.yaml`
- `./data:/app/data`

`config.yaml` 需要可写权限，因为管理页面保存配置时会写回该文件并触发热重载。compose 默认用 macOS 用户的 UID/GID 运行容器：

```yaml
user: "${AI_GATEWAY_UID:-501}:${AI_GATEWAY_GID:-20}"
```

> **为什么 macOS 直接跑没问题、WSL/原生 Linux 会报 `permission denied`**：macOS Docker Desktop 的文件共享层会自动映射 bind mount 属主，任意容器 UID 都能写；原生 Linux/WSL 的 bind mount 严格穿透宿主属主，容器 UID（默认 501）与文件属主（常为 `root` 或你的用户）不一致时，只落到 others 只读权限，保存即失败。用 `./scripts/up.sh` 让容器 UID 与文件属主对齐即可解决。

若不用脚本、手动在其它机器运行，需自行对齐两侧：

```bash
export AI_GATEWAY_UID=$(id -u)
export AI_GATEWAY_GID=$(id -g)
sudo chown -R "$AI_GATEWAY_UID:$AI_GATEWAY_GID" config.yaml data   # 仅 Linux 需要
docker compose up -d --build --force-recreate
```

### Docker 命令

```bash
docker build -t ai-gateway:go .
mkdir -p data
docker run -d \
  --name ai-gateway \
  --user "$(id -u):$(id -g)" \
  -p 127.0.0.1:7789:7789 \
  -v "$(pwd)/config.yaml:/app/config.yaml" \
  -v "$(pwd)/data:/app/data" \
  -e TZ=Asia/Shanghai \
  --memory=128m \
  ai-gateway:go
```

验证：

```bash
curl http://localhost:7789/health
docker logs -f ai-gateway
```

### 出网代理

默认不走代理。只在「上游需要代理才能访问」时才配，例如公司网络限制出网，或上游域名被 DNS 污染——后者在容器内的典型表现是 `dial tcp <错误IP>:443: connect: connection refused`，而宿主机上同一域名却能正常访问。

每个 Provider 也可在 `config.yaml` 配置自己的 `proxy`。连接池按代理地址复用，转发、上游模型列表、Provider 健康检测与 vision 翻译都会使用该 Provider 的解析结果：

| `provider.proxy` | 全局 `HTTPS_PROXY` / `HTTP_PROXY` | 实际行为 |
| --- | --- | --- |
| 非空 | 任意 | 使用 Provider 独立代理 |
| 空 | 已设置 | 使用全局环境代理 |
| 空 | 未设置 | 直连 |

```yaml
providers:
  corp-upstream:
    baseUrl: "https://api.example.com"
    format: openai
    proxy: "http://proxy.corp.example:7890"
  authenticated-proxy:
    baseUrl: "https://api.example.com"
    format: openai
    proxy: "http://alice:password@proxy.corp.example:7890"
```

仅支持 `http`、`https`、`socks5`、`socks5h` 代理 URL（`socks5h` 在 Go 的 `http.Transport` 里与 `socks5` 行为一致）。空值的语义是继承全局代理，不能表达「仅这个 Provider 强制直连」；需要排除某个目标时请用 `NO_PROXY`（或 Compose 的 `AI_GATEWAY_NO_PROXY`）按 host 排除。

ChatGPT OAuth 可单独配置 `AI_GATEWAY_OAUTH_PROXY`。非空时，它用于 OAuth 授权码交换、账户用量查询、独立账户预检和账户级模型目录查询，并优先于全局代理；用量查询若需先刷新令牌，也走该代理。网关转发 Provider 请求时若需刷新令牌，则使用该 Provider 的代理客户端。未设置专用代理时，OAuth 管理请求使用全局 `HTTP_PROXY` / `HTTPS_PROXY` 与 `NO_PROXY`。专用 OAuth 代理不改变 Provider 请求的代理选择，也不需要把各 Provider 加进 `NO_PROXY`。

在 `.env` 里设置（模板见 `.env.example`），然后重建容器：

```bash
AI_GATEWAY_HTTPS_PROXY=http://host.docker.internal:7897
AI_GATEWAY_HTTP_PROXY=http://host.docker.internal:7897
```

如果只有 ChatGPT OAuth 需要代理，让全局代理留空，只设置专用变量：

```bash
AI_GATEWAY_OAUTH_PROXY=http://host.docker.internal:7897
```

`AI_GATEWAY_OAUTH_PROXY` 是显式代理设置，不读取 `NO_PROXY`；它影响授权码交换和账户额度查询。额度查询需要刷新令牌时也会使用该代理。Provider 请求及请求期间触发的令牌刷新仍使用自己的 `provider.proxy`，或按全局代理配置运行。

```bash
docker compose up -d --force-recreate   # 单独 restart 不会更新环境变量
```

要点：

- **宿主机代理必须写 `host.docker.internal`，不能写 `127.0.0.1`** —— 后者在容器里指容器自己。macOS/Windows 的 Docker Desktop 与 colima 都自带该域名。**原生 Linux 默认没有**，需要在 `docker-compose.yml` 里自行加 `extra_hosts`（文件内有注释掉的现成写法）。
- **不要把 `host.docker.internal` 强制映射成 `host-gateway`**：在 colima 上它会解析成 compose 网络在虚拟机内的网桥网关（如 `172.23.0.1`），那个地址上没有东西监听，代理请求全部 `proxyconnect ... connection refused`，而且会覆盖掉本来正确的内置映射。`docker run --add-host` 与 compose 的 `extra_hosts` 对 `host-gateway` 的解析结果不同，用前者验证过不代表后者可用。
- **填之前先自测地址真的通**（把 7897 换成你的端口，返回 200 才算通）：

  ```bash
  docker run --rm --network ai-gateway_default curlimages/curl:latest \
    -s -m 6 -o /dev/null -w '%{http_code}\n' \
    -x http://host.docker.internal:7897 https://api.github.com
  ```
- 全局环境代理作用于未配置 `provider.proxy` 的 Provider（上游转发、vision 图片翻译、健康检测和模型列表查询）；未设置 `AI_GATEWAY_OAUTH_PROXY` 时，OAuth 也沿用全局代理。
- 不想让某些目标走代理就用 `AI_GATEWAY_NO_PROXY`（逗号分隔）。**本机回环自动排除，但容器网络里的服务名不会** —— 若某个 provider 的 `baseUrl` 指向同一 docker 网络内的另一个容器（如 `http://my-llm:8000`），开代理后该请求会被送去代理并失败，必须把服务名写进 `NO_PROXY`。指向局域网 IP 的 provider 同理。
- 变量留空等于不设置，与不走代理完全一致，不会因为「配了个空值」而出错。

独立 `docker run` 加代理时，同样要带上 `--add-host`：

```bash
docker run -d \
  --name ai-gateway \
  --user "$(id -u):$(id -g)" \
  -p 127.0.0.1:7789:7789 \
  -v "$(pwd)/config.yaml:/app/config.yaml" \
  -v "$(pwd)/data:/app/data" \
  -e TZ=Asia/Shanghai \
  --add-host=host.docker.internal:host-gateway \
  -e HTTPS_PROXY=http://host.docker.internal:7897 \
  -e NO_PROXY=localhost,127.0.0.1,::1 \
  --memory=128m \
  ai-gateway:go
```

### 本地安全边界

本项目按个人本机使用设计，不新增强制 gateway token。默认 `docker-compose.yml` 把网关端口发布到 `127.0.0.1:7789`，并把 OAuth 回调端口 `1455`/`1457` 发布到宿主机 loopback；应用同时校验推理和配置接口的 HTTP method、浏览器 Origin、`Content-Type` 与请求体大小。

不要直接把网关端口暴露到公网或不可信局域网。浏览器管理接口只接受 `localhost` 或 loopback IP 的同源请求，不支持通过远程域名反向代理后直接保存配置；跨机器使用时应通过 SSH 本地端口转发后仍以 `127.0.0.1` 访问。所有非静态请求还会校验 `Host`：只放行 loopback、配置中的 `host`；配置为 `0.0.0.0` 或 `::` 时放行 IP 字面量，以阻断 DNS rebinding。通过反向代理访问时请保留本机 Host，或把代理使用的域名写入 `host`。无 `Origin` 的非浏览器 API 客户端即使置于反向代理后，也仍需由代理提供认证、TLS、来源限制和访问日志；应用内这些本地防护不等价于公网鉴权。

配置保存带不透明 revision/ETag 冲突检测，已配置 API Key 只通过专用 sentinel 往返，不会作为展示文本写回文件。除 `host`、`port` 外，队列、direct mode、缓存策略和 Provider 健康状态会动态更新；`host` 或 `port` 变化会返回 `restartRequired`。

裸进程可在修改 `host`/`port` 后重启进程生效。Compose 部署必须保持容器内监听为 `0.0.0.0:7789`，因为默认端口映射固定为 `127.0.0.1:7789:7789`；若确需修改端口，要同步修改 Compose 的 container target，并执行 `docker compose up -d --force-recreate`，单独 `docker compose restart` 不会更新端口映射。

改动端口映射后建议自查一次实际绑定，确认没有意外暴露到所有网卡：

```bash
docker port ai-gateway 7789      # 期望只有 127.0.0.1:7789，不应出现 0.0.0.0 或 [::]
```

注意请求日志里的 `clientIp` **无法用来判断是否有局域网访问**：Docker 的 NAT 会把所有经端口映射进来的连接都改写成容器网络的网桥地址（如 `172.23.0.1`），本机来源与局域网来源在日志里完全一样。要确认暴露面只能看实际绑定，不能看日志。

### SQLite 数据卷注意事项

Go 版用真正的 SQLite（`modernc.org/sqlite`），会用文件锁保证并发安全。只要 `data` 目录所在文件系统支持正常文件锁语义，bind mount 与 named volume 都可用。

要点：

- Docker 环境下 `host` 必须设为 `"0.0.0.0"`，否则端口映射不会生效。
- `data` 目录要放在容器运行时（Colima / Docker Desktop）共享给虚拟机的路径下，通常是用户家目录范围内。
- `config.yaml` 和 `data` 目录要对容器配置的 `AI_GATEWAY_UID`/`AI_GATEWAY_GID` 可写；独立 `docker run` 示例使用当前宿主 UID/GID，避免放宽为全员可写。
- 使用 Docker named volume 时仍需先用辅助容器把目录 ownership 初始化为实际运行 UID/GID；named volume 不会自动解决 nonroot 写权限。

## 功能实现状态

| 能力 | 状态 | 说明 |
|---|---|---|
| 配置加载/校验 | 已实现 | 严格字段检查、完整边界校验和安全默认值；部分规则有意严于历史 Node 版 |
| 路由匹配 | 已实现 | `*`/`?` 通配，大小写不敏感 |
| 并发/限速队列 | 已实现 | 动态 FIFO admission + 滑动窗口 + 完整等待超时 |
| 流式转发 + 活跃超时 | 已实现 | context 统一收口，超时补发合规 SSE 收尾 |
| 非流式转发 | 已实现 | 三格式互转后回写 |
| 格式互转 converter | 已实现 | 三格式请求/响应/流式 SSE 双向转换 |
| vision 图片识别 | 已实现 | 调用视觉模型 + SQLite 缓存复用 + 同图并发去重 |
| SQLite 图片缓存 | 已实现 | 纯 Go SQLite，`CGO_ENABLED=0` 可编译 |
| 健康检查 `/health` | 已实现 | 实际监听地址 + 队列状态 + Provider 状态 + 熔断状态 + 粘性映射数 + 缓存与内存 |
| Provider 多密钥 | 已实现 | 顺序切换、冷却、网页管理与逐密钥测试 |

实测收益：镜像约 20MB 级别，启动后内存约个位数 MB；历史 Node 版镜像约 150MB 级别。

## 接入客户端

### Claude Code

`~/.claude/settings.json`：

```json
{
  "env": {
    "ANTHROPIC_BASE_URL": "http://127.0.0.1:7789",
    "ANTHROPIC_API_KEY": "any"
  },
  "model": "claude-3-5-sonnet-20241022"
}
```

### Claude Desktop

**Mac**：`~/Library/Application Support/Claude/claude_desktop_config.json`

```json
{
  "apiBaseUrl": "http://127.0.0.1:7789"
}
```

**Windows**：`%APPDATA%\Claude\claude_desktop_config.json`（同上）

### Codex CLI

```bash
export OPENAI_BASE_URL="http://127.0.0.1:7789"
export OPENAI_API_KEY="any"
codex
```

## Node.js 历史版本

Node.js 最后版本保留在 Git tag `v1.0.0-node`，镜像地址为 `ghcr.io/wangruqing723/ai-gateway:1.0.0-node`。主分支只维护 Go 版本。

## 常用操作

| 操作 | 命令 |
|---|---|
| 启动（推荐，跨平台对齐属主） | `./scripts/up.sh` 或 `make up` |
| 启动（原生 compose） | `docker compose up -d` |
| 停止 | `docker compose down` 或 `make down` |
| 重启 | `docker compose restart` |
| 重建本地镜像 | `docker compose up -d --build --force-recreate` |
| 查看日志 | `docker compose logs -f` 或 `make logs` |

开机自启动推荐使用 Docker Compose 的 `restart: unless-stopped`。

## 许可

MIT

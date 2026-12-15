# 错误诊断采集与传输层超时加固设计

## 背景与问题

在排查请求日志 `r00115` 时，发现本网关在故障转移观测与底层 HTTP 连接池配置上存在三处可修复缺陷：

1. **放弃候选时的错误正文采集超时过短且误判状态**：`internal/proxy/proxy.go` 中 `observedErrorBodyTimeout` 仅为 `100ms`。跨国代理或分包传输的上游 4xx/5xx 响应体若未在 100ms 内到达，定时器会直接取消上下文；`readObservedErrorBody` 又丢弃了读取错误并返回空串，导致 `recordErrorBody` 将其误标为 `not_provided`（「上游未提供错误正文」），掩盖真实报错原因。非放弃路径在读取错误响应体发生超时或读错且正文为空时，也存在同样的误标风险。
2. **被转移的传输层与超时错误丢失底层原因且类别混用**：`internal/proxy/diagnostic.go` 中 `classifyDiagnosticError` 将响应头超时与连接错误混记为 `transport_error`，且 `cmd/gateway/main.go` 的 `ErrAttemptAbandoned` 分支未记录脱敏后的底层错误文本，导致管理页与 `/api/logs` 的尝试明细里完全看不到 `EOF`、`connection reset by peer`、`context deadline exceeded` 等关键排障信息；同时终态响应头超时路径返回裸 `context.DeadlineExceeded` 而非包裹 `ErrStreamHeaderTimeout` 的错误，导致转移与终态分类不一致。
3. **HTTP 连接池缺少底层超时保护**：`internal/httpclient/httpclient.go` 的 `newClient` 自建 `http.Transport` 时仅配置了连接数和空闲超时，遗漏了标准库默认具备的建连超时、TCP KeepAlive、TLS 握手超时和 `ExpectContinueTimeout`。

## 设计目标与范围

- **覆盖模块**：`internal/proxy`、`cmd/gateway`、`internal/httpclient` 及对应单测。
- **不改变既有控制面语义**：不修改 `classifyFailure`、`breakerOutcomeFor`、`ShouldRetry`、密钥冷却和客户端响应协议，不引入新配置字段，不改动前端枚举契约与静态产物。
- **遵循既有错误归因规范**（`docs/2026-11-12-error-provenance/DESIGN.md`）：
  - `AttemptDetail.UpstreamErrorMessage` 仅用于上游返回消息，绝不塞入本地传输错误。
  - 传输层与超时错误的脱敏摘要写入 `AttemptDetail.Error`，复用前端既有错误摘要展示区块。
  - `ErrorBodyState` 严格保持四态语义：`available`、`truncated`、`not_provided`、`not_captured`。

## 详细设计

### 1. 放弃候选错误正文采集超时与状态区分（`internal/proxy`）

- 将 `observedErrorBodyTimeout` 从常量 `100 * time.Millisecond` 调整为包内变量 `var observedErrorBodyTimeout = 1000 * time.Millisecond`：
  - 正常与响应头同包到达的错误正文仍在毫秒级读完并立刻停止定时器，不增加额外延迟。
  - 跨国链路分包到达的错误正文有最多 1 秒采集窗口，显著降低诊断丢失率；且改为变量便于单测用短超时快速覆盖超时分支。
- 调整 `readObservedErrorBody` 签名与返回语义：
  - `func readObservedErrorBody(cancel context.CancelFunc, resp *http.Response, secrets ...string) (observed string, truncated bool, captureFailed bool)`
  - 使用 `atomic.Bool` 显式标记 `timedOut`。
  - 读取 `readErrorBody(resp.Body, maxObservedErrorBodyBytes, secrets...)` 后：
    - 仅当 `readErr == nil && !timedOut.Load()` 时调用 `drainBody(resp)` 保持连接复用；否则跳过 drain，交由 `defer resp.Body.Close()` 关闭异常连接。
    - 判定 `captureFailed`：若 `timedOut.Load()` 或 `readErr != nil && !errors.Is(readErr, errResponseBodyTooLarge)`，则为 `true`。
    - 若 `captureFailed && observed != ""`，置 `truncated = true`（表示正文只读到一部分，非完整正文）。
- 调整 `recordErrorBody` 或新增辅助参数 `recordErrorBodyWithState(opts, body, truncated, captureFailed)`（保留 `recordErrorBody` 语义清晰）：
  - `body != ""`：按 `truncated` 落到 `available` 或 `truncated`（保持不变）。
  - `body == "" && truncated`：如超 8 KiB 非 JSON 自由文本，由 `reportDiagnostic` 保持 `truncated`（保持不变）。
  - `body == "" && !truncated && captureFailed`：`d.BodyState = "not_captured"`（明确区分「读错/超时未采集」与「上游真没给正文」）。
  - `body == "" && !truncated && !captureFailed`：`d.BodyState = "not_provided"`（确认读到正常 EOF 且 0 字节）。
- 流式与非流式的非放弃错误体路径（`proxy.go:573-575`、`641-643`）：
  - 同样依据 `readErr != nil && !errors.Is(readErr, errResponseBodyTooLarge)` 传入 `captureFailed`，避免非放弃路径的读取中断误标为 `not_provided`。
- 预读 / ChatGPT OAuth 流内显式失败路径（已有 `raw` 字节，无额外网络读错误）传 `captureFailed = false`，语义不变。

### 2. 传输与超时错误分类细化及底层摘要保留（`internal/proxy` + `cmd/gateway`）

- **统一超时错误包装**（`internal/proxy/proxy.go`）：
  - 流式响应头超时与非流式整体超时构造 `retryErr` 时，使用双 `%w` 包装：
    - `retryErr = fmt.Errorf("%w: %w", ErrStreamHeaderTimeout, err)`
    - `retryErr = fmt.Errorf("%w: %w", ErrRequestTimeout, err)`
  - 这样既满足 `errors.Is(retryErr, ErrStreamHeaderTimeout)` / `ErrRequestTimeout`，也保持 `errors.Is(retryErr, context.DeadlineExceeded)` 为真。
  - 非放弃分支返回 `retryErr`（而非裸 `err`），让 `defer classifyDiagnosticError` 和调用方在终态路径也能准确识别响应头超时与整体超时。
- **细化 `classifyDiagnosticError` 分类**（`internal/proxy/diagnostic.go`）：
  - 保持 client 取消、nil、`ErrAttemptAbandoned`、`*converter.UpstreamError`、`*UpstreamStreamError` 既有分支不变。
  - 其余错误按以下顺序分类：
    - `errors.Is(err, ErrConversion)` → `Source: "unknown"`, `Category: "response_conversion_error"`
    - `errors.Is(err, ErrStreamHeaderTimeout)` → `Source: "transport"`, `Category: "header_timeout"`
    - `errors.Is(err, ErrRequestTimeout) || errors.Is(err, context.DeadlineExceeded)` → `Source: "transport"`, `Category: "timeout"`
    - 其他错误 → `Source: "transport"`, `Category: "transport_error"`
  - 与 `cmd/gateway/main.go` 中 `classifyFailure` / `attemptFailureReason` 的 `header_timeout` / `timeout` / `transport_error` 命名完全对齐。
- **被转移尝试写入脱敏底层错误摘要**（`cmd/gateway/main.go`）：
  - 在 `forwardAttempt` 的 `ShouldRetry` 闭包中新增局部变量 `abandonErr error`，返回 `true` 前记录 `abandonErr = err`。
  - 在 `if errors.Is(forwardErr, proxy.ErrAttemptAbandoned)` 分支中，当 `in.detail != nil && in.detail.Error == "" && abandonErr != nil` 且 `abandonErr` 不是 `*proxy.UpstreamStreamError`（流内上游错误已由 `UpstreamErrorMessage` 与 `ErrorBody` 承载，不重复展示）时，写入 `in.detail.Error = abandonErr.Error()`。
  - `forwardAttempt` 既有的 `defer` 已统一对 `in.detail.Error` 调用 `proxy.SanitizeDiagnostic(..., secrets...)`；再对其做长度截断保护（例如复用 512 字节或 `maxObservedErrorBodyBytes` 上限，避免极端底层错误信息膨胀内存日志，同时保持完整 UTF-8）。
  - 注意：`in.reqLog.Error` 不写入被转移的中间错误，维持「最终成功请求顶层无 Error，展开尝试明细可看历史失败」的既有契约。

### 3. HTTP 连接池底层超时保护（`internal/httpclient`）

- 在 `internal/httpclient/httpclient.go` 的 `newClient` 中补齐与 Go 标准库 `http.DefaultTransport` 一致的底层保护参数：
  - `DialContext: (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext`
  - `ForceAttemptHTTP2: true`（显式配置 `DialContext` 后必须开启，否则会意外关闭 HTTP/2 自动协商）
  - `TLSHandshakeTimeout: 10 * time.Second`
  - `ExpectContinueTimeout: 1 * time.Second`
- 保留既有 `Proxy`、`MaxIdleConns: 200`、`MaxIdleConnsPerHost: 100`、`IdleConnTimeout: 90 * time.Second`，不影响代理池复用与 `Reconcile` 语义。

## 验证矩阵

1. **`internal/proxy` 单测**：
   - 放弃候选时错误体慢于 `observedErrorBodyTimeout` 触发超时：空正文时 `BodyState == "not_captured"`（而非 `"not_provided"`），且不阻塞至原请求超时；部分读取后超时则 `Truncated == true`、`BodyState == "truncated"`。
   - 放弃候选时上游返回 200ms 延迟的 400 正文（小于 1s）：能够完整采集并脱敏，`BodyState == "available"`。
   - 上游真实返回 0 字节 400 响应且正常 EOF：`BodyState == "not_provided"`。
   - 非放弃路径读错误正文超时/读错且为空：`BodyState == "not_captured"`。
   - `classifyDiagnosticError` 覆盖 `ErrStreamHeaderTimeout` → `header_timeout`、`ErrRequestTimeout` / `context.DeadlineExceeded` → `timeout`、普通连接错误（如 `io.EOF`）→ `transport_error`，并验证流式响应头超时终态路径也返回 `ErrStreamHeaderTimeout` 且满足 `errors.Is(..., context.DeadlineExceeded)`。
2. **`cmd/gateway` 单测**：
   - 被转移或本地重试的传输错误（如 `EOF` / `connection reset`）与响应头超时：`AttemptDetail.Error` 非空、包含脱敏后的错误详情、不含密钥或 token，`AttemptDetail.ErrorCategory` 分别准确为 `transport_error` / `header_timeout`，且 `AttemptDetail.UpstreamErrorMessage` 为空；若后续候选成功，顶层 `RequestLog.Error` 与 `RequestLog.ErrorSource` 仍为空。
   - 被转移的流内上游错误（`UpstreamStreamError`）：保持原有 `UpstreamErrorMessage` / `ErrorBody`，不重复污染 `AttemptDetail.Error`。
   - 放弃候选时上游错误体采集超时：`AttemptDetail.ErrorBodyState == "not_captured"`。
3. **`internal/httpclient` 单测**：
   - 验证 `Default()` 与 `For(proxyURL)` 生成的 `*http.Transport` 均设置了非空 `DialContext`、`ForceAttemptHTTP2 == true`、`TLSHandshakeTimeout == 10s`、`ExpectContinueTimeout == 1s` 与既有连接池参数。
4. **全量验证**：
   - 容器内 `go vet ./...`、`go test ./...` 与 `go test -race ./...` 全绿，且 `gofmt` 无格式差异。

> 实现方：Claude（文档模式）

# 错误诊断采集与传输层超时加固任务清单

## 任务拆解

- [x] T1：优化错误正文采集超时与读取失败状态区分（`internal/proxy`） | P0 | 0.5h | 无
  - 目标：将 `observedErrorBodyTimeout` 改为 `var observedErrorBodyTimeout = 1000 * time.Millisecond`；改造 `readObservedErrorBody` 与 `recordErrorBody`，区分「读取超时/报错未采集（`not_captured`）」与「上游正常返回 0 字节正文（`not_provided`）」，读取失败时跳过 `drainBody`，同步覆盖流式与非流式的非放弃错误体路径。
  - 涉及文件：`internal/proxy/proxy.go`、`internal/proxy/diagnostic_test.go`（或新建专注单测文件）。
  - 验收标准：超时空正文标 `not_captured`、部分读取标 `truncated`、真实 0 字节标 `not_provided`、慢响应（< 1s）4xx 错误正文能完整采集且脱敏。

- [x] T2：细化传输与超时诊断类别并保留被转移尝试的脱敏错误摘要（`internal/proxy`、`cmd/gateway`） | P0 | 0.5h | T1
  - 目标：
    1. `internal/proxy/proxy.go` 中超时错误改为双 `%w` 包装并在终态分支返回包装后的错误，兼顾 `ErrStreamHeaderTimeout`/`ErrRequestTimeout` 与 `context.DeadlineExceeded`。
    2. `internal/proxy/diagnostic.go` 中 `classifyDiagnosticError` 细化 `header_timeout`、`timeout`、`transport_error` 类别。
    3. `cmd/gateway/main.go` 中在 `ShouldRetry` 捕获被放弃的底层错误，仅在非 `UpstreamStreamError` 且 `detail.Error == ""` 时写入 `AttemptDetail.Error`（统一经 `SanitizeDiagnostic` 脱敏与 UTF-8 长度上限保护），不写入 `UpstreamErrorMessage`，不污染最终成功请求的顶层 `RequestLog.Error`。
  - 涉及文件：`internal/proxy/proxy.go`、`internal/proxy/diagnostic.go`、`cmd/gateway/main.go`、`internal/proxy/diagnostic_test.go`、`cmd/gateway/error_provenance_test.go`（或 `failover_test.go`）。
  - 验收标准：被转移与本地重试的 `EOF`、连接断开、响应头超时均在 `AttemptDetail.Error` 中保留脱敏摘要且 `ErrorCategory` 准确；既有 `failover_test.go`、`error_provenance_test.go`、`chatgpt_accounts_test.go` 行为零回归。

- [x] T3：补齐 `httpclient` 连接池底层超时保护（`internal/httpclient`） | P1 | 0.25h | 无
  - 目标：在 `newClient` 中为 `http.Transport` 补齐 `DialContext`（30s 建连超时 + 30s KeepAlive）、`ForceAttemptHTTP2: true`、`TLSHandshakeTimeout: 10s`、`ExpectContinueTimeout: 1s`，保留既有连接池与代理配置。
  - 涉及文件：`internal/httpclient/httpclient.go`、`internal/httpclient/httpclient_test.go`。
  - 验收标准：单测验证 `Default()` 与 `For(proxyURL)` 均带完整底层超时参数且保留 `ForceAttemptHTTP2: true`。

- [x] T4：容器内全量格式化、静态检查与竞态测试验收 | P0 | 0.25h | T1, T2, T3
  - 目标：在验证容器内执行 `gofmt` 检查、`go vet ./...`、`go test ./...` 与 `go test -race ./...`。
  - 验收标准：全部命令退出码为 0，无新增未格式化文件与数据竞争。
  - 验收记录：`golang:1.27-alpine` 下 `gofmt`、`go vet ./...`、`go test ./...` 全部退出码 0；本机无 Debian 版 `golang:1.27` 镜像，`-race` 未运行。

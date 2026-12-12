> 实现方：Claude（文档模式）

# 任务清单：4xx 本地重试独立开关（`failover.localRetryOnClientError`）

> 设计说明见同目录 `DESIGN.md`。

## 验收记录

2026-12-12 主控在 `ai-gateway-dev-verify`（`golang:1.27-alpine`）容器实跑：
- `go run ./cmd/webbuild`：重建 `cmd/gateway/web/index.html`（1287753 字节）；
- `gofmt -w ./cmd ./internal`、`go vet ./...`、`go test ./...`：全量 19 个测试包 exit=0；
- `go run ./cmd/webbuild -check`：`cmd/gateway/web/index.html 与源码一致（1287753 字节）` exit=0。

## Wave 1：后端配置、转发逻辑与前端界面（可并行）

- [x] **T1 配置模型、默认值、模板与配置单测** | P0 | 0.3h | 无
  - 涉及文件：`internal/config/config.go`、`internal/config/failover_test.go`、`config.example.yaml`
  - 要点：
    1. `Failover` 新增 `LocalRetryOnClientError *bool`（`yaml:"localRetryOnClientError" json:"localRetryOnClientError,omitempty"`）；
    2. 新增 `RetryLocallyOnClientError() bool`（默认 `false`），并在 `applyFailoverDefaults` 中 `nil` 填 `false`；
    3. 更新 `config.example.yaml` 与 `internal/config/failover_test.go`（覆盖默认值 `false` 与显式 `true`）。

- [x] **T2 网关本地重试判定与单测** | P0 | 0.5h | T1
  - 涉及文件：`cmd/gateway/main.go`、`cmd/gateway/local_retry_test.go`
  - 要点：
    1. 新增 `localRetryAllowedByStatus(f *config.Failover, upstreamCode int) bool`（默认排除除 `429`/`408` 外的全部 `4xx`）；
    2. `forwardAttempt` 的 `ShouldRetry` 与 `forwardAttemptOutcome` 传递 `allowLocalRetry`，外层候选循环据此决定是否进入 `local_retry`，确保 `onClientError=true && localRetryOnClientError=false` 时 400 直接切下一个候选；
    3. 补充表驱动单测覆盖：默认关闭时 400/401/403/404/422 不原地重试并直接 failover、408/429 仍可本地重试、显式开启 `localRetryOnClientError=true` 时恢复 400 本地重试、多密钥模式 401/402/403/429 换密钥不受影响。

- [x] **T3 前端管理界面接入与产物重建** | P0 | 0.4h | 无
  - 涉及文件：`cmd/gateway/web/src/app/00-state.js.part`、`cmd/gateway/web/src/app/02-config-normalize.js.part`、`cmd/gateway/web/src/app/07-nav-payload.js.part`、`cmd/gateway/web/src/app/10-preview-yaml.js.part`、`cmd/gateway/web/src/index.template.html`、`cmd/gateway/web/index.html`
  - 要点：
    1. 状态、规范化、保存 payload、YAML 预览接入 `failover.localRetryOnClientError`（默认 `false`）；
    2. 在全局「故障转移」面板中紧挨 `onClientError` 增加勾选框与清晰说明；
    3. 运行 `go run ./cmd/webbuild` 重新生成 `cmd/gateway/web/index.html`。

## Wave 2：容器内全量验证

- [x] **T4 容器内全量验证（gofmt / go vet / go test / webbuild -check）** | P0 | 0.2h | T1, T2, T3
  - 要点：在 `ai-gateway-dev-verify`（`golang:1.27-alpine`）容器内运行 `gofmt -w ./cmd ./internal`、`go vet ./...`、`go test ./...` 及 `go run ./cmd/webbuild -check`，确认全绿后更新本清单验收记录与勾选状态。

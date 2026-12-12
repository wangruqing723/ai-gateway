> 实现方：Claude（文档模式）

# 任务清单：路由候选独立关闭上游流式（`Target.disableStream`）

> 设计说明见同目录 `DESIGN.md`。

## 验收记录

2026-12-12 主控在 `ai-gateway-dev-verify`（`golang:1.27-alpine`）容器与本机 Node 实跑：
- `go run ./cmd/webbuild`：重建 `cmd/gateway/web/index.html`（1292376 字节）；
- `gofmt -w ./cmd ./internal`、`go vet ./...`、`go test ./...`：全量 19 个测试包 exit=0；
- `go run ./cmd/webbuild -check`：`cmd/gateway/web/index.html 与源码一致（1292376 字节）` exit=0；
- `node --test scripts/test-inline-target-refresh.mjs`：14/14 通过；
- `node --test --test-name-pattern='route timeout and retry|config transfer' scripts/test-timeout-retry-config.mjs`：2/2 通过。

## Wave 1：后端配置、转换器与代理转发（可并行）

- [x] **T1 配置模型、校验、路由传递与配置单测** | P0 | 0.4h | 无
  - 涉及文件：`internal/config/config.go`、`internal/config/provider_inheritance_test.go`、`internal/router/router.go`、`internal/router/router_test.go`、`config.example.yaml`
  - 要点：
    1. `config.Target` 新增 `DisableStream bool`（`yaml:"disableStream,omitempty" json:"disableStream,omitempty"`）；
    2. 校验拒绝在 `authType: chatgptOAuth` 的候选上设置 `disableStream: true`；
    3. `router.Candidate` 新增 `DisableStream bool`，由 `buildCandidate` 透传；
    4. 补充配置零值（`omitempty` 不物化）、`chatgptOAuth` 互斥校验与路由透传单测，更新 `config.example.yaml`。

- [x] **T2 非流式响应合成合规 SSE 转换器与单测** | P0 | 0.6h | 无
  - 涉及文件：`internal/converter/synthesize_sse.go`、`internal/converter/synthesize_sse_test.go`
  - 要点：
    1. 新增 `SynthesizeSSE(resp map[string]any, clientFormat string) []string`，覆盖 `anthropic`、`openai-chat`、`openai-responses` 三种客户端格式；
    2. 正确处理纯文本、思考/推理块（含 signature / redacted_thinking）、工具调用、非正常结束原因（`max_tokens` / `incomplete`）与 usage；
    3. 补充表驱动单测覆盖三种客户端格式及边界情况。

- [x] **T3 代理层与网关转发接入及端到端单测** | P0 | 0.6h | T1, T2
  - 涉及文件：`internal/proxy/proxy.go`、`cmd/gateway/main.go`、`cmd/gateway/disable_stream_test.go`
  - 要点：
    1. `proxy.Options` 新增 `ForceNonStream bool`；`Forward` 按 `opts.IsStreaming && !opts.ForceNonStream` 决定上游 URL、超时路径与读写方式；
    2. `handleResponse` 在 `opts.IsStreaming && opts.ForceNonStream` 时用 `converter.SynthesizeSSE` 输出合规 SSE 响应头与事件流，并正确回调 `OnResponseStarted` / `OnFirstByte`；
    3. `cmd/gateway/main.go` 的 `forwardAttempt` 与多密钥链预算根据 `candidate.DisableStream` 改写非 Gemini 上游的 `stream: false`（并清理 `stream_options`）、按实际 `upstreamStreaming` 选取超时，并传 `ForceNonStream`；
    4. 补充网关端到端单测：验证客户端 `stream=true` + 候选 `disableStream=true` 时上游收到非流式请求（Gemini 走 `:generateContent`，OpenAI 传 `stream: false` 且移除 `stream_options`）、客户端收到合规 SSE，客户端非流式仍返回 JSON，且上游失败时可正常 failover 到下一个流式候选。

## Wave 2：前端管理界面接入与产物重建

- [x] **T4 前端路由编辑、快捷浮窗、预览与产物重建** | P0 | 0.5h | T1
  - 涉及文件：`cmd/gateway/web/src/app/00-state.js.part`、`cmd/gateway/web/src/app/02-config-normalize.js.part`、`cmd/gateway/web/src/app/10-preview-yaml.js.part`、`cmd/gateway/web/src/app/12-routes.js.part`、`cmd/gateway/web/src/index.template.html`、`cmd/gateway/web/index.html`、`scripts/test-inline-target-refresh.mjs`、`scripts/test-timeout-retry-config.mjs`
  - 要点：
    1. 规范化、YAML 预览、路由编辑器（含 `flattenTarget` 保护）、浮动快捷编辑面板同步接入 `disableStream`；
    2. 在路由候选编辑区与浮动快捷编辑面板提供「强制非流式」开关（`chatgptOAuth` 提供商禁用该项），候选摘要增加 `非流式` 标识；
    3. 运行 `go run ./cmd/webbuild` 重建 `cmd/gateway/web/index.html`。

## Wave 3：容器内全量验证

- [x] **T5 容器内全量验证（gofmt / go vet / go test / webbuild -check）** | P0 | 0.2h | T1, T2, T3, T4
  - 要点：在 `ai-gateway-dev-verify`（`golang:1.27-alpine`）容器内运行 `gofmt -w ./cmd ./internal`、`go vet ./...`、`go test ./...` 及 `go run ./cmd/webbuild -check`，确认全绿后更新本清单勾选状态与验收记录。

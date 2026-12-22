# 设计说明：路由候选合并 Anthropic `tool_addition`（`Target.mergeToolAdditions`）

## 1. 背景与目标

Claude Code 在启用 MCP 工具延迟加载（ToolSearch）后，会向 `/v1/messages` 发送包含 `type: "tool_addition"` 的消息内容块（典型结构为 `role: "system"` 消息内包含说明 `text` 块与若干 `{"type": "tool_addition", "tool": {"type": "tool_reference", "name": "..."}}` 块），同时在顶层 `tools` 数组中为对应工具附带 `"defer_loading": true`。

网关在 `anthropic → openai / openai-responses / gemini` 跨格式转换时已自动消化 `tool_addition`，但在 `anthropic → anthropic` 同格式透传时默认原样保留（官方 Anthropic 需要该结构）。部分第三方 Anthropic 兼容上游（如阿里云百炼 / new-api 转发通道）无法识别 `tool_addition` 块，直接返回 `HTTP 400`（`Input tag 'tool_addition' found using 'type' does not match any of the expected tags`）。

目标：在路由候选（`Target`）上新增两态配置 `mergeToolAdditions`（默认 `false`，省略即保持现有透传行为）。当候选有效上游协议为 `anthropic` 且启用 `mergeToolAdditions: true` 时：
- 将消息中的 `tool_addition` 合并激活到顶层 `tools`（清除被引用工具的 `defer_loading` 字段；若遇内联完整定义且顶层尚无同名项则去重追加）；
- 仅移除消息内容中的 `tool_addition` 块，保留同一消息内的其余内容块（如 MCP 使用说明 `text` 块）；仅当移除后消息 `content` 为空时才丢弃该条空消息；
- 顶层 `tools` 中未被 `tool_addition` 引用的其余延迟工具保持原样；
- 严格采用写时拷贝（copy-on-write），绝不修改共享的 `in.rawBody`，确保同一请求 failover 到后续候选（如官方 Anthropic）时不受污染。

## 2. 配置模型与校验

### 2.1 字段定义（`internal/config/config.go`）

- `Target` 新增：
  ```go
  // MergeToolAdditions 为 true 时，在 Anthropic 同格式透传前把消息中的 tool_addition 块
  // 合并激活到顶层 tools（清除被引用工具的 defer_loading，若为内联定义则去重追加）并移除对应块；
  // 仅允许有效上游协议为 anthropic 的候选启用。
  MergeToolAdditions bool `yaml:"mergeToolAdditions,omitempty" json:"mergeToolAdditions,omitempty"`
  ```
- 零值语义：`false` 与省略等价，`yaml:"mergeToolAdditions,omitempty"` 确保未配置时不污染既有配置文件与导出 YAML。
- 严格校验规则（`validateRouteTargets` 遍历 `route.Targets` 处）：
  - 计算候选的有效上游协议：`effectiveFormat := t.Format`，为空且 `provider != nil` 时取 `provider.Format`；
  - 若 `t.MergeToolAdditions == true` 且 `effectiveFormat != "anthropic"`，直接返回错误拦截（提示该字段仅支持有效上游协议为 `anthropic` 的候选，并标明当前有效协议）。
- `config.example.yaml`：在多候选 `targets` 示例中补充 `mergeToolAdditions` 说明注释。

### 2.2 路由候选传递（`internal/router/router.go`）

- `router.Candidate` 新增 `MergeToolAdditions bool`。
- `buildCandidate` 将 `target.MergeToolAdditions` 透传到 `Candidate.MergeToolAdditions`。
- `CandidateForProvider`（Provider 隔离调试）使用空 `config.Target{}`，默认 `false`。

## 3. 请求体合并转换逻辑

### 3.1 纯函数实现（`internal/converter/tool_addition.go`）

新增 `MergeAnthropicToolAdditions(body map[string]any)`：

1. **快速路径（零分配）**：
   - 检查 `body["messages"]` 是否为 `[]any` 且包含任意 `type == "tool_addition"` 的块；
   - 若不包含，直接返回，不触碰 `body["messages"]` 和 `body["tools"]`。
2. **消息清理与引用收集（写时拷贝）**：
   - 维护 `activatedNames := map[string]struct{}{}` 与 `inlineTools := []map[string]any{}`；
   - 遍历 `messages`：
     - 若某条消息的 `content` 不是 `[]any` 或不含 `tool_addition`，原样保留该消息引用；
     - 若包含 `tool_addition`，构建新的 `filtered` 块切片：
       - 对每个 `type == "tool_addition"` 块，检查 `block["tool"]`（`map[string]any`）：
         - 若 `tool["type"] == "tool_reference"` 且 `name != ""`：记入 `activatedNames[name]`；
         - 否则若 `tool` 含非空 `name`（防御性兼容内联完整工具定义）：记入 `activatedNames[name]`，并浅拷贝该 `tool`（删除 `defer_loading`）追加到 `inlineTools`；
       - 非 `tool_addition` 块按原顺序保留（如同一 `role: "system"` 消息里的 `text` 说明块）；
     - 若 `len(filtered) == 0`，丢弃该空消息；否则浅拷贝消息 map、写入 `"content": filtered` 后加入 `newMessages`。
   - 将 `body["messages"] = newMessages`。
3. **顶层 `tools` 合并激活（写时拷贝）**：
   - 读取现有 `tools, _ := body["tools"].([]any)`，若 `len(activatedNames) == 0 && len(inlineTools) == 0` 则无需改动 `body["tools"]`；
   - 遍历现有 `tools`，记录 `existingNames`：
     - 若某工具的 `name` 命中 `activatedNames` 且含有 `defer_loading` 键：浅拷贝该工具 map、`delete(cloned, "defer_loading")`，写入 `newTools`；
     - 其余工具（包括未被 `tool_addition` 引用的其他 `defer_loading: true` 工具）原样保留。
   - 遍历 `inlineTools`：若 `name` 不在 `existingNames` 中，追加到 `newTools` 并登记到 `existingNames`（去重）。
   - 若原 `body["tools"]` 存在或 `len(newTools) > 0`，写回 `body["tools"] = newTools`。

### 3.2 网关转发接入（`cmd/gateway/main.go`）

- 在 `forwardAttempt` 构建完成 `upstreamMap`（且位于 `isPassthrough` 的 `needVision` 合并之后、序列化之前）：
  ```go
  if isPassthrough && p.Format == "anthropic" && in.candidate.MergeToolAdditions {
      converter.MergeAnthropicToolAdditions(upstreamMap)
  }
  ```
- 仅作用于 `anthropic → anthropic` 同格式透传路径：
  - 跨格式转换路径（`openai` / `openai-responses` → `anthropic`）本来不会产生 `tool_addition`；
  - `MergeAnthropicToolAdditions` 不会修改 `in.rawBody` 内的嵌套切片/map，确保多候选 failover（如先试 `mergeToolAdditions: true` 候选、失败后试 `mergeToolAdditions: false` 候选）完全隔离。

## 4. 前端管理界面（`cmd/gateway/web/src/`）

参照 `Target.disableStream` 的完整接入路径，确保状态、规范化、编辑表单、快捷浮窗、YAML 预览、单目标扁平化保护与导入导出全部一致：

1. `00-state.js.part`：`candidatePopover` 与 `routeForm.targets[0]` 新增 `mergeToolAdditions: false`。
2. `02-config-normalize.js.part`：规范化 `target.mergeToolAdditions`（仅 `=== true` 时保留，兼容 `MergeToolAdditions`）。
3. `10-preview-yaml.js.part`：仅 `t.mergeToolAdditions === true` 时输出 `mergeToolAdditions: true`。
4. `12-routes.js.part`：
   - `editRoute` / `duplicateRoute` / `newRouteTarget`、`targetOptionCount`、`candidatePopoverOptionCount` / `candidatePopoverOptionSummary`、`candidatePopover`（打开/脏检查/重置/提交）全部接入 `mergeToolAdditions`；
   - `onRouteTargetProviderChange` / `onRouteTargetFormatChange` 与 `onCandidatePopoverProviderChange` / `onCandidatePopoverFormatChange`：当候选有效协议（`targetFormatInfo(...).effective`）不为 `anthropic` 时自动置 `false`；
   - `saveRoute` 与 `commitCandidatePopover`：仅有效协议为 `anthropic` 且勾选时落盘 `mergeToolAdditions: true`；
   - `flattenTarget` 判定增加 `&& !targets[0].mergeToolAdditions`（单目标启用此项时保留 `targets` 形态，不折回单目标写法）。
5. `src/index.template.html`：
   - 路由编辑表单候选区与浮动快捷编辑面板中新增「合并工具增量（移除 `tool_addition`）」勾选框与提示说明；非 `anthropic` 有效协议时禁用并说明原因；
   - 路由卡片候选列表摘要处当 `target.mergeToolAdditions === true` 时展示轻量徽章 `合并工具`；路由编辑抽屉候选摘要同步展示对应说明行。
6. 运行 `go run ./cmd/webbuild` 重建 `cmd/gateway/web/index.html`，并确保 `go run ./cmd/webbuild -check` 通过。

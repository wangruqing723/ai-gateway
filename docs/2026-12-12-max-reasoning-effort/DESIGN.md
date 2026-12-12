# 思考强度上限裁剪（`maxReasoningEffort`）设计文档

## 1. 背景与目标

部分上游中转或模型对思考强度档位的支持范围较窄（例如某 OpenAI Responses 中转仅接受 `minimal` / `low` / `medium` / `high`，收到 `reasoning.effort: "xhigh"` 时直接返回 HTTP 400）。

本需求引入可选配置字段 `maxReasoningEffort`，支持在 **Provider** 和 **Target** 两层声明允许发往上游的最高思考强度，按 `target > provider` 生效，在请求发出前对思考强度字段做**只降不升**的统一裁剪，同时覆盖跨格式转换与同格式透传路径。

## 2. 配置模型与校验

### 2.1 字段定义

在 `internal/config/config.go` 中新增：

- `Provider.MaxReasoningEffort string`（`yaml:"maxReasoningEffort,omitempty" json:"maxReasoningEffort,omitempty"`）
- `Target.MaxReasoningEffort string`（`yaml:"maxReasoningEffort,omitempty" json:"maxReasoningEffort,omitempty"`）

允许取值（大小写敏感，均为小写）：
- `""`（空字符串 / 省略）：Provider 层表示不限制；Target 层表示继承 Provider。
- `"minimal"` / `"low"` / `"medium"` / `"high"` / `"xhigh"`。

不新增 `Route` 级字段，不提供子层显式放开为「不限制」的特殊值。

### 2.2 校验与持久化

- `validate` 校验 `Provider.MaxReasoningEffort` 与 `Target.MaxReasoningEffort`：非空时必须为 `minimal` / `low` / `medium` / `high` / `xhigh` 之一，否则报错。
- `applyDefaults` 不物化空值，零值保持 `omitempty`，避免污染存量 YAML。
- 导出/导入迁移（`internal/config/transfer.go`）直接序列化 `Provider` / `Target`，自然保留并校验该字段。
- 同步更新 `config.example.yaml` 注释说明。

## 3. 路由合成

在 `internal/router/router.go` 中：

- `Candidate` 新增字段 `MaxReasoningEffort string`。
- `buildCandidate` 按 `target > provider` 解析：
  ```go
  func resolveMaxReasoningEffort(target config.Target, provider *config.Provider) string {
      if target.MaxReasoningEffort != "" {
          return target.MaxReasoningEffort
      }
      if provider != nil {
          return provider.MaxReasoningEffort
      }
      return ""
  }
  ```
- `CandidateForProvider` 复用 `buildCandidate`，因此调试控制台的 `provider` 隔离单发模式也会自动继承 Provider 的 `maxReasoningEffort`。

## 4. 请求体裁剪逻辑

在 `internal/converter/` 新增统一裁剪入口：

```go
func ClampReasoningEffort(body map[string]any, providerFormat, maxEffort string)
```

### 4.1 档位排序

```text
none (0) < minimal (1) < low (2) < medium (3) < high (4) < xhigh (5) < max (6)
```

- 仅当 `maxEffort` 为有效上限且请求中已有可识别的思考强度、并且当前档位 **严格高于** `maxEffort` 时，才向下改写。
- 请求未携带思考强度、当前档位低于或等于 `maxEffort`、或当前值为无法识别的自定义字符串时，保持原样不动。
- 比较时忽略大小写（例如 Gemini 透传或自定义体中的 `"HIGH"` / `"XHIGH"` 也能识别），写回时按各协议规范输出小写。

### 4.2 各上游协议落点

| 上游协议 (`providerFormat`) | 裁剪字段路径 | 特殊说明 |
|---|---|---|
| `openai` | `body["reasoning_effort"]` | 字符串字段，超限时覆写为 `maxEffort` |
| `openai-responses` | `body["reasoning"]["effort"]` | 不原地修改共享嵌套 map，先浅拷贝 `reasoning` 再覆写 `effort`（避免透传路径污染 `in.rawBody` 影响后续候选） |
| `gemini` | `body["generationConfig"]["thinkingConfig"]["thinkingLevel"]` | 同上先浅拷贝 `generationConfig` 与 `thinkingConfig`；Gemini REST 无 `minimal` 档位，若 `maxEffort == "minimal"` 则裁剪写为 `"low"` |
| `anthropic` | `body["output_config"]["effort"]` | 同上先浅拷贝 `output_config`；Anthropic 无 `minimal` 档位，若 `maxEffort == "minimal"` 则裁剪写为 `"low"` |

### 4.3 转发链路调用时机

在 `cmd/gateway/main.go` 的 `forwardAttempt` 中，放在 `ApplyExtraBody`（含全局与候选 `extraBody`）**之后**、`StripUnsupportedCodexResponsesFields` / `json.Marshal` **之前**调用：

```go
if in.candidate.MaxReasoningEffort != "" {
    converter.ClampReasoningEffort(upstreamMap, p.Format, in.candidate.MaxReasoningEffort)
}
```

理由：
1. 放在跨格式转换与同格式透传汇合点之后，两条路径共用同一份逻辑，不遗漏透传场景。
2. 放在 `ApplyExtraBody` 之后，确保上限作为最终安全阀生效。
3. 放在 `StripUnsupportedCodexResponsesFields` 之前，保留 `reasoning.effort` 被 Codex 白名单放行后的合法裁剪值。

## 5. 前端配置界面

源码位于 `cmd/gateway/web/src/`，修改后通过 `webbuild` 同步至 `cmd/gateway/web/index.html`：

1. **Provider 表单**：新增「思考强度上限」下拉框（选项：不限制 / `minimal` / `low` / `medium` / `high` / `xhigh`），带简短说明「仅向下裁剪，留空不限制」。
2. **Route 候选编辑（完整编辑表单 + 浮动快捷编辑面板）**：新增「思考强度上限」下拉框（选项：继承提供商 / `minimal` / `low` / `medium` / `high` / `xhigh`）。
3. **单候选扁平化保护**：`flattenTarget` 检查 `!targets[0].maxReasoningEffort`，防止设置了候选级上限的单候选路由被扁平化为 `provider + model` 导致字段丢失。
4. **配置规范化 / YAML 预览 / 迁移**：在 `02-config-normalize.js.part`、`10-preview-yaml.js.part`、`11-providers.js.part`、`12-routes.js.part` 中保留与序列化 `maxReasoningEffort`（空值省略）。
5. **候选摘要胶囊**：若候选显式设置了 `maxReasoningEffort`，可在胶囊内以紧凑标签展示（如 `≤high`），与「非流式」徽章视觉风格一致。

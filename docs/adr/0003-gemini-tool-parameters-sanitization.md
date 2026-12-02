---
status: accepted
date: 2026-12-02
---

# Gemini 工具声明使用清洗降级后的 parameters 字段

Claude Code 与 Codex 发出的工具定义包含大量标准 JSON Schema 特性（如 `$schema`、`$defs`/`$ref`、`additionalProperties`、`const`、可空类型数组 `["string","null"]` 等）。虽然 Gemini 官方近期新增了支持标准 JSON Schema 的 `parametersJsonSchema` 字段，但第三方中转（one-api / new-api 系）与旧版接口对该字段支持并不统一。因此网关在将工具转换为 Gemini `FunctionDeclaration` 时，统一执行递归 Schema 清洗降级（展开内部 `$ref`、规范化可空类型数组、移除不支持的关键字）后写入通用的 `parameters` 字段，而非直传 `parametersJsonSchema`。

## Considered Options

- **直传 `parametersJsonSchema`**：零清洗、语义保真最高，但会在尚未适配该字段的第三方 Gemini 中转上导致工具参数丢失或 400 报错。
- **按配置开关切换字段**：增加用户理解与排障负担，不符合网关开箱兼容官方与中转的定位。

## Consequences

- `internal/converter` 需要维护一套确定性的 Schema 清洗逻辑，并同时复用于结构化输出的 `generationConfig.responseSchema`。
- 极少数依赖复杂 JSON Schema 关键字（如 `patternProperties`、`dependentRequired`）的约束会被安全移除，保留核心 `type` / `properties` / `required` / `items` / `enum` 结构供模型正确调用工具。

领域术语见 [CONTEXT.md](../../CONTEXT.md)，详细设计见 [Gemini 上游协议设计](../2026-12-02-gemini-protocol/DESIGN.md)。

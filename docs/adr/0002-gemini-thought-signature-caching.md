---
status: accepted
date: 2026-12-02
---

# Gemini 多轮工具调用采用短期缓存与官方哨兵值回填思维签名

Gemini 2.5 / 3 思考模型返回 `functionCall` 时会附带不透明的 `thoughtSignature`，且 Gemini 3 在多轮工具调用中要求下一轮回传该 `functionCall` 时原样带回签名，否则返回 400。网关对外仅提供 Anthropic、OpenAI Chat、OpenAI Responses 三种客户端协议，它们均无对应字段承载该签名。因此网关在进程内维护有界 LRU/TTL 缓存，按工具调用 ID 记录 Gemini 返回的 `thoughtSignature` 并在后续轮次原样回填；当缓存未命中（网关重启、故障转移或前几轮由其他模型生成）时，统一回填 Google 官方文档规定的跳过校验哨兵值 `context_engineering_is_the_way_to_go`。

## Considered Options

- **纯无状态省略或始终填哨兵值**：实现最简单，但正常多轮工具调用会损失 Gemini 3 的推理链连贯性，且直接省略会导致 Gemini 3 稳定报 400。
- **将签名编码进 `tool_call_id`**：签名可达数 KB，超出 OpenAI/Anthropic 工具调用 ID 长度与字符集限制，会破坏客户端兼容。
- **持久化签名到 SQLite**：增加每次流式/非流式工具调用的磁盘写放大与清理复杂度，而对话重启恢复时官方哨兵值已足以保证不中断。

## Consequences

- 正常未重启的单实例会话可保持完整的 Gemini 原生思维签名链；跨上游切换或网关重启后自动降级为哨兵值，不阻断会话。
- 缓存必须设置容量上限与过期时间，避免长时间运行造成内存泄漏；签名本身仅作内存关联，不写入日志或配置。

领域术语见 [CONTEXT.md](../../CONTEXT.md)，详细设计见 [Gemini 上游协议设计](../2026-12-02-gemini-protocol/DESIGN.md)。

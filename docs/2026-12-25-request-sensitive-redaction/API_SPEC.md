# 上游请求敏感信息智能脱敏接口与配置契约

> 设计文档：[DESIGN.md](./DESIGN.md)｜任务清单：[TASKS.md](./TASKS.md)｜领域术语：[GLOSSARY.md](../../GLOSSARY.md)

## 1. YAML 配置契约（`config.yaml` / `/api/config`）

### 1.1 顶层 `redaction` 配置

```yaml
redaction:
  enabled: false                  # 全局紧急总开关；false 时保留所有策略与绑定但不执行脱敏
  defaultPolicy: ""               # 可选：未显式绑定时的默认策略名；空字符串表示默认不脱敏
  vaultMaxEntries: 10000          # 可选：进程内兜底还原表 LRU 上限（默认 10000，范围 100-100000）
  vaultTTLSeconds: 1800           # 可选：兜底还原表 TTL 秒数（默认 1800，范围 60-86400）
  policies:
    standard:
      description: "公网中转标准脱敏"
      skipSystem: false           # 可选：跳过 system/instructions 以保护固定前缀缓存
      injectPreserveHint: true    # 触发可逆替换时是否注入简短保留指令（默认 true）
      orphanToolAction: "block"   # 工具参数出现孤儿占位符/不可逆掩码时动作：block（默认）| warn
      failMode: "closed"          # 脱敏异常时：closed（默认）| open（仅允许显式配置）
      categories:
        private_key: "redact"     # mask（可逆）| redact（不可逆）| warn | block | off
        api_key: "mask"
        jwt: "mask"
        conn_str: "mask"
        secret_kv: "mask"
        ip: "mask"
        email: "mask"
        phone: "mask"
        id_card: "mask"
        bank_card: "mask"
        high_entropy: "off"       # 易误伤类别默认 off
        home_path: "off"
        mac: "off"
      customWords:
        - value: "Nightjar"
          ignoreCase: true
          wholeWord: false
          action: "mask"          # mask | redact | warn | block
      customRules:
        - name: "INTERNAL_TOKEN"  # 仅允许 [A-Z0-9_]，长度 2-32
          prefix: "corp_tk_"      # prefix 与 pattern 二选一
          pattern: ""             # RE2 正则，校验禁止匹配空串
          action: "mask"
      neverMask:
        - value: "127.0.0.1"
          isRegex: false
      semantic:                   # 可选 Layer 2 语义模型增强
        enabled: false
        mode: "ner_http"          # ner_http | provider
        endpoint: "http://127.0.0.1:5001/analyze"  # mode=ner_http 时必填
        provider: ""              # mode=provider 时必填（引用已配置 Provider）
        model: ""                 # mode=provider 时必填
        timeoutMs: 4000           # 默认 4000，范围 500-30000
        minScore: 0.75            # 置信度阈值，默认 0.75，范围 0.1-1.0
        allowRemoteEndpoint: false # 默认 false；指向公网地址时必须显式置 true
        fallbackToRules: false    # 语义层超时/失败时是否降级仅走纯 Go 规则层
      reroute:                    # 可选：敏感请求本地分流
        enabled: false
        provider: "ollama-local"
        model: "qwen2.5-coder:32b"
        allowRemoteProvider: false
```

### 1.2 三层绑定字段（`Provider` / `Route` / `Target`）

覆盖优先级：**`target > route > provider > redaction.defaultPolicy`**。

```go
type RedactionBinding struct {
    Mode   string `yaml:"mode,omitempty" json:"mode,omitempty"`     // "" (inherit) | "off" | "policy"
    Policy string `yaml:"policy,omitempty" json:"policy,omitempty"` // mode=="policy" 时必填
}
```

校验规则：
- `mode` 仅允许 `""`（继承上层）、`"off"`（显式关闭）、`"policy"`（绑定命名策略）；
- `mode == "policy"` 时 `policy` 必须在 `redaction.policies` 中存在；
- `mode != "policy"` 时 `policy` 必须为空；
- `customRules` 每条规则必须二选一填写 `prefix` 或 `pattern`，正则必须可编译且 `re.MatchString("") == false`；
- `semantic.enabled == true` 且目标地址非回环/私有内网时，若 `allowRemoteEndpoint != true` 校验拒绝；
- `reroute.enabled == true` 时目标 Provider 必须存在且已启用，非内网地址须 `allowRemoteProvider == true`。

---

## 2. 管理 API 契约

所有新增管理端点遵循现有本机同源（loopback Origin）与 `Content-Type: application/json` 校验规则。

### 2.1 规则试跑沙箱：`POST /api/redaction/test`

无状态测试接口：输入任意文本和策略（可传已保存策略名，或直接传前端未保存的临时策略草稿），返回脱敏结果、命中明细与模拟还原验证结果；**不落盘、不写入请求日志**。

**请求体**：
```json
{
  "policy": "standard",
  "inlinePolicy": null,
  "text": "OPENAI_API_KEY=sk-proj-xxxx1234, host=10.0.1.24, pass=${DB_PASS}",
  "runSemantic": false
}
```

**响应体（200 OK）**：
```json
{
  "redactedText": "OPENAI_API_KEY=__AIGW_API_KEY_a3f9c1e2__, host=__AIGW_IP_7b2e04f1__, pass=${DB_PASS}",
  "restoredText": "OPENAI_API_KEY=sk-proj-xxxx1234, host=10.0.1.24, pass=${DB_PASS}",
  "restoreExactMatch": true,
  "blocked": false,
  "blockedReason": "",
  "durationMs": 1.2,
  "matches": [
    {
      "kind": "API_KEY",
      "action": "mask",
      "placeholder": "__AIGW_API_KEY_a3f9c1e2__",
      "start": 15,
      "end": 31,
      "length": 16,
      "preview": "sk-p…1234",
      "source": "rule:openai_key"
    }
  ]
}
```

### 2.2 清空内存还原兜底表：`POST /api/redaction/vault/clear`

手动立即清空进程内 `FallbackVault` 内存映射，返回清空前的条目数：
```json
{ "cleared": 42 }
```

### 2.3 运行状态查询（并入 `GET /health` 与 `GET /api/metrics`）

`GET /api/metrics` 新增 `redaction` 聚合块：
```json
{
  "redaction": {
    "enabled": true,
    "vaultEntries": 128,
    "requestsApplied": 340,
    "totalHits": 1520,
    "totalRestored": 1490,
    "orphanBlocked": 2,
    "orphanWarned": 1,
    "requestsBlocked": 3,
    "requestsRerouted": 15,
    "failClosedErrors": 0,
    "byKind": {
      "API_KEY": 420,
      "IP": 810,
      "EMAIL": 290
    }
  }
}
```

### 2.4 请求日志扩展（`GET /api/logs`）

`RequestLog` 新增可选字段 `redaction`（仅在参与脱敏或分流时填充，**零明文**）：
```json
{
  "redaction": {
    "policy": "standard",
    "applied": true,
    "hitCount": 3,
    "kindCounts": { "API_KEY": 1, "IP": 2 },
    "restoredCount": 3,
    "orphanCount": 0,
    "orphanAction": "",
    "orphanBlocked": false,
    "blocked": false,
    "reroutedTo": "",
    "layer2Used": false,
    "durationMs": 2
  }
}
```

日志列表和 `/api/metrics` 的最近错误只返回摘要，不携带 `hitDetails`。展开一条有命中的日志时，调用 `GET /api/logs/redaction-details?id=<id>&startedAt=<startedAt>`，两个参数均取自列表。请求 ID 会循环，必须同时匹配原始 `startedAt`；参数无效返回 `400`，记录已淘汰或不匹配返回 `404`。接口沿用网关 Host 和跨站校验，返回 `Cache-Control: no-store`。

```json
{
  "hitDetails": [
    { "kind": "API_KEY", "action": "mask", "preview": "sk••••", "placeholder": "（网关生成的可逆占位符）" }
  ],
  "hitDetailsOmitted": 0
}
```

明细按命中顺序记录类别、动作、安全预览和替换占位符，每条请求最多保留 50 条；超出部分计入 `hitDetailsOmitted`。详情不保存原始敏感值。私钥、API Key、JWT、连接串、密码、高熵密钥及自定义类别仅预览前两个字符，后续统一显示为 `••••`；长度不超过两个字符时显示 `****`。已知的普通 PII 类别沿用通用预览；缺少专用预览时完全遮蔽。没有可逆占位符时，`placeholder` 省略。

`orphanBlocked` 记录实际触发的孤儿阻断：普通回复文本发现孤儿占位符会替换为“[无法还原的脱敏内容]”并放行；工具参数仍按工具策略处理；请求或上游最终请求体显式指定 JSON/Schema 时，结构化正文中的孤儿占位符与不可逆掩码始终阻断，与工具策略无关。只在脱敏启用且该候选参与脱敏时执行，不根据提示词或响应外观猜测结构化模式。流式结构化正文按选项或内容块缓冲，校验后才发送该段，故首段正文可能要等到该段结束。未闭合的结构化正文累计最多 4 MiB、256 个选项／内容块；超限或不能安全校验时阻断，不计作发现孤儿。

孤儿阻断错误不回显占位符；工具参数错误可包含安全的工具上下文，结构化错误仅描述原因和数量。后续请求进入脱敏流程时，会在白名单文本节点中清理无法从当前 RequestTable/Vault 还原的完整占位符和不可逆掩码；仍能查到映射的可逆占位符保持原样。工具定义、协议 ID 等非白名单字段不参与清理。

---

## 3. 响应头与错误终态契约

### 3.1 网关响应头（仅脱敏生效时附加）
- `x-ai-gateway-redaction`: `applied` | `rerouted` | `warn` | `blocked`
- `x-ai-gateway-redaction-hits`: 命中脱敏总数（整数字符串）
- `x-ai-gateway-redaction-orphan`: 若存在孤儿占位符告警（`warn` 放行场景），输出孤儿数量

### 3.2 新增错误终态
| HTTP 状态码 | 错误类型 `type` | 触发场景 | 是否消耗 `maxAttempts` / 计入熔断 |
|---|---|---|---|
| `400` | `redaction_blocked` | 命中配置为 `block` 的高危类别 | 否 / 否 |
| `503` | `redaction_failed` | 脱敏引擎或 Layer 2 模型异常且 Fail-Closed | 否 / 否 |
| `503` | `redaction_reroute_failed` | 敏感请求本地分流目标失败（绝不回退公网） | 否 / 否 |
| `502` / SSE `error` | `redaction_orphan_placeholder` | 工具参数存在孤儿占位符或不可逆掩码且工具策略为 `block`，或显式结构化正文存在不可还原占位符/掩码 | 不重试 / 否 |
| `502` / SSE 失败事件 | `redaction_failed` | 显式结构化正文超出脱敏校验上限或无法安全校验 | 不重试 / 否 |

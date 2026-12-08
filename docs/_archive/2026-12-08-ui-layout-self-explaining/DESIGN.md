# 全站布局自解释与信息降噪优化设计（DESIGN）

## 1. 背景与目标

当前管理界面模板 [`cmd/gateway/web/src/index.template.html`](../../cmd/gateway/web/src/index.template.html)（5,249 行）存在大量平铺的次级标签、区块副标题以及挂在每个字段下方的多行规则说明（81 处静态 `<p>` 描述块、168 处静态 `text-muted` 说明）。同时，Provider 编辑/新增/克隆抽屉中的多密钥列表将每条密钥的全部表单字段、指纹、冷却配置与扩展区块默认展开，在多密钥场景（例如 5~10 把密钥对应不同模型）下垂直高度暴涨，干扰主操作路径。

本次重构遵循核心原则：

> **Avoid unnecessary secondary labels and descriptions. Let the layout do the explaining.**

具体目标：
1. **以布局与控件状态传达语义**：通过分组高亮、分段控件、输入单位后缀、实时计数和渐进披露替代平铺解释文字。
2. **统一轻量 Tips 气泡**：把“无法靠图标或布局直接表达、但专业配置偶需查阅”的规则说明收进鼠标悬停/聚焦/点击可见的气泡，保留完整技术语义，不污染主视野。
3. **重构 Provider 抽屉密钥列表与扩展区**：启用密钥极简一行展示、禁用密钥独立折叠、冷却与其余扩展区块默认折叠，解决编辑/新增/克隆时密钥信息过载问题。
4. **零行为回归**：所有表单字段绑定、校验、热重载、拖拽排序、安全警告与 Go 侧前端护栏测试全部保持通过。

---

## 2. 公共基础组件设计

### 2.1 轻量 Tips 气泡（`.gw-tip`）

- **触发图标**：使用纯 CSS 圆形 `i` 徽章（`.gw-tip-icon`），完全不依赖本地 Material Symbols 字体子集（已确认 `material-symbols-outlined.woff2` 未收录 `info` 字形，直接使用会退化成 `INFO` 字母）。
- **交互行为**：
  - 鼠标悬停（`:hover`）与键盘聚焦（`:focus-within`）即可弹出；同时支持点击切换（移动端/触控屏友好），按 `Esc` 或失焦收起。
  - 纯 CSS + 少量语义类实现于 [`cmd/gateway/web/src/tailwind.css`](../../cmd/gateway/web/src/tailwind.css)，不引入外部依赖。
- **定位变体**：
  - `.gw-tip`（默认向上弹出、左/居中对齐）
  - `.gw-tip-right`（靠左元素向右展开，防止被侧边栏或抽屉左缘裁切）
  - `.gw-tip-left`（靠右元素向左展开，防止右侧溢出）
  - `.gw-tip-down`（靠近视口/滚动区顶部时向下展开，防止被顶部栏遮挡）
- **视觉规格**：深色毛玻璃浮层（`bg-panel3 border-line shadow-glow`）、最大宽度 `18rem`（`288px`）、`text-xs leading-relaxed text-text`、`z-50`、`pointer-events-none`（hover 态不遮挡下方控件，避免闪屏）。

### 2.2 输入框内嵌单位与实时计数器

- **单位后缀（`.field-unit`）**：把 `ms`、`秒`、`tokens`、`分钟` 从 `<label>` 标题后缀或下方说明文字中抽出，作为输入容器右侧静态 muted 文本（`pointer-events-none`），配合 `.field` 右内边距对齐。
- **实时字数 / 标签计数**：将“最多 N 个字符 / 最多 20 个标签”这类静态说明改为输入右上角或右下角紧凑计数器（如 `12/64`、`3/20`），超限自动切换为 `text-danger`。

### 2.3 必须保留的安全 / 风险红线

以下信息绝不隐藏进 hover 气泡，只做文案精炼与结构紧凑化（警示条 / 警示芯片）：
- 调试控制台：路由/候选模式会消耗真实上游额度并影响熔断器/密钥冷却；通配符路由必须填具体模型名。
- Provider 抽屉：所有密钥均停用警告；保存后切换为 `apiKeys` 列表模式提示；余额查询修改站点/名称需重填独立令牌。
- ChatGPT 弹窗：导出明文 OAuth 凭据警告；加密备份密码遗忘不可恢复警告；批量诊断额度消耗与非回滚声明；配置迁移非原子操作提示。

---

## 3. Provider 抽屉密钥列表与扩展信息重构

针对「一个提供商配置多个密钥对应不同可用模型，导致编辑/新增/克隆时显示过多信息」的痛点，重构 [`index.template.html:3146-3515`](../../cmd/gateway/web/src/index.template.html:3146) 与 [`11-providers.js.part`](../../cmd/gateway/web/src/app/11-providers.js.part) / [`00-state.js.part`](../../cmd/gateway/web/src/app/00-state.js.part)：

### 3.1 密钥行双态展示（启用密钥极简摘要 + 按需展开编辑）

在前端纯界面状态中新增 `expandedProviderKeyIds`（`Set` 或对象 map，不进入配置 payload、不触发脏检查）：

- **默认收起态（单行紧凑卡片，高度 ~42px）**：
  - 左侧：拖拽把手（`drag_indicator`） + 显示名（`key.name || key.id`，单行截断）
  - 中部：状态圆点/短标签（仅在异常/冷却/未配置值时突出显示，正常启用状态用极简绿点不占字宽） + 紧凑指纹（如 `sk-…abcd`，仅已配置时显示）
  - 右侧：快捷操作组——`解除冷却`（仅冷却中显示）、`测试`（图标按钮 `health_and_safety`）、`展开/收起编辑`（`keyboard_arrow_down` / `keyboard_arrow_up`）、`删除`（`delete`）
- **展开编辑态（点击密钥行或编辑图标展开）**：
  - 展示完整编辑区：`名称`、`密钥值`（password 输入框 + 已配置占位符）、`启用` 复选框、`ID` 只读标识与完整 `测试此密钥` 按钮。
- **自动展开规则**：
  - 点击「添加密钥」新增的行，以及新增/克隆 Provider 时的初始空密钥行，**自动加入 `expandedProviderKeyIds`**，方便用户立即输入。
  - 编辑已有 Provider 时，已保存密钥**默认全部收起**，10 把密钥也只占约半屏高度。

### 3.2 禁用密钥独立折叠区

- 新增界面状态 `providerDisabledKeysOpen`（默认 `false`，打开抽屉时重置为 `false`）。
- 底层仍保持单一数组 `providerForm.apiKeys`，不拆数组，避免影响配置落盘顺序、ID 去重和 `providerKeysPayload`。
- 渲染分两段（均保留各自在 `providerForm.apiKeys` 中的真实 `index`）：
  1. **已启用密钥列表**：展示所有 `key.enabled !== false` 的密钥行；保持原有拖拽排序（`startRowDrag('provider-key', index, $event)`）。
  2. **已停用密钥折叠条**（仅当存在禁用密钥时渲染）：
     - 标题条：`已停用密钥 (N)` + 展开/收起箭头，点击切换 `providerDisabledKeysOpen`。
     - 展开后按同样的紧凑单行展示已停用密钥（样式弱化 `opacity-75`），支持快捷重新启用、展开编辑、测试或删除。
- 若启用密钥为 0 但存在已停用密钥，保留现有的红色风险提示条（`所有密钥都已停用`），并在提示条旁提供一键展开停用列表的入口。

### 3.3 其他扩展信息默认折叠

1. **密钥冷却配置（`keyCooldown`）**：
   - 仅在 `providerForm.keyListMode` 下显示。
   - 收进独立的折叠条 `密钥冷却设置`（新状态 `providerKeyCooldownOpen`，默认 `false`），右侧胶囊摘要展示当前配置态（如 `默认` 或 `已自定义 2 项`），展开后显示 `鉴权失败` / `配额失败` / `限流` 三个带 `ms` 后缀的输入框，并将冷却语义（401/403、402、429 与 Retry-After）收进标题旁 `.gw-tip`。
2. **余额查询（`providerBalanceOpen`）**：
   - 打开抽屉时保持**默认折叠**，标题栏只保留简短状态标签（`已配置` / `未配置`），展开后把 4 段长说明精简为字段 placeholder + `.gw-tip` 气泡。
3. **高级设置（`providerAdvancedOpen`）**：
   - 包含 `模型上限`、`本地重试`、`[1m]`、`网络`（UA/代理/自定义头/请求体）。
   - 打开编辑/克隆抽屉时改为**默认折叠**（避免编辑/克隆时一屏堆满低频字段），在折叠按钮右侧以彩色计数徽章明确提示已配置项数（如 `已配置 3 项`），用户按需一键展开。
   - 内部将 100+ 字的本地重试说明、优先级链、代理规则、extraHeaders/extraBody JSON 解析说明全部收纳到各小节标题旁 `.gw-tip`。

---

## 4. 全站 7 大模块优化清单

### 模块 A：全局壳层与侧边栏（L23–145）
- 删除侧边栏 Logo 下方副标题 `本地统一 API 网关`（L30）。
- 侧边栏底部状态区收紧：去掉 `配置文件` 二级小标题，改为 `description` 图标 + 单行/折行路径；保持 `health?.listenAddress` 表达式不变（Go 测试护栏要求）。

### 模块 B：路由规则页（L205–650）
- 移除 L213 顶部副标题 `按列表顺序匹配，仅首条启用且匹配的规则生效；拖动左侧把手调整顺序`（必要时在标题旁放轻量 `.gw-tip`）。
- 清理列表内部重复提示文本，保持“把手 + 序号 + Pattern + 策略 + 候选胶囊流”高信噪比视觉流。

### 模块 C：全局设置页（L655–1035）
- **全局设置（L776）**：删 L780 副标题；将「队列模式超时」与「直通模式超时」改为双列分态展示——按 `config.directMode` 开关高亮生效组、弱化未生效组并标以 `当前生效` 芯片，彻底删除重复的 `直通模式不读这个值` 与 `流已开始后，中途无数据即断`；`上下文安全余量`、`周期健康检测` 改用单位后缀 + `.gw-tip`。
- **全局上游默认项（L655–775）**：合并 L662/663/682/700 四段分散说明为一个标题旁 `.gw-tip`；注意保留 Go 护栏断言字符串：`global-upstream-extras`、`全局 User-Agent`、`启用请求头`、`启用请求体字段`（见 `cmd/gateway/global_upstream_extras_test.go:440`）。
- **故障转移与熔断（L864–963）**：删 L868、L959；将 L901–929 的 8 个失败类型开关重构为紧凑 **2 列开关网格**，只保留短名称 + 行尾 `.gw-tip`（`非流式整体超时` 旁加 `warning` 图标标示耗时风险）；L932 流式活跃超时边界与 L953 熔断规则收进分区头 `.gw-tip`；当故障转移开关关闭时折叠/淡化下级参数。
- **ChatGPT 账户共享约束 & 后台刷新（L964–1035）**：删 L968/L998 副标题与 L988/L1031 长说明块，收进标题 `.gw-tip`；开关项采用左名称/右开关 + 同行周期参数排布。

### 模块 D：Providers 列表页与 ChatGPT OAuth 账户页（L1038–1825）
- 删 L1049（Providers 副标题）与 L1328（ChatGPT OAuth 副标题）。
- OAuth 账户展开面板（L1599–1820）：精简 L1645/L1652/L1741/L1787 冗长段落到对应小节 `.gw-tip`；标签（L1668）与备注（L1672）改用实时计数（`已填/20`、`字数/2000`）。

### 模块 E：Route 配置抽屉（L3520–4010）
- 策略选择器（L3584）：改为精简一句话短摘要 + `.gw-tip` 查看完整语义（会话粘性 / 负载均衡 / 额度降权）。
- 删除 L3835 重复提示与 L3848 视觉模型长说明（改由标题 `.gw-tip` 承载）。
- 路由级高级默认值（L3906–4010）：L3947（超时模式说明）与 L3978（持续重试说明）收进各自小节标题 `.gw-tip`，靠分段控件与“持续模式隐藏次数框 + 显示直至断开徽章”的布局联动完成自解释。

### 模块 F：调试控制台、监控、日志与 YAML（L1831–3120）
- **YAML 编辑器**：删 L1832 副标题。
- **调试控制台**：删 L1853/L1973/L2003/L2034 四处重复说明（必要边界放入 `.gw-tip`）；L1867 风险提示精简为紧贴模式选择器的紧凑警示条；保留 L1964 通配符必填提示。
- **监控页**：L2173（分位数近似）、L2556（样本不足排序）收进卡片标题旁 `.gw-tip`。
- **请求日志**：L2726 筛选提示改为搜索框/筛选栏旁的 `.gw-tip` 或 placeholder。

### 模块 G：6 个低频业务弹窗（L4015–5225）
- 诊断（L4016）、批量操作（L4228）、ChatGPT 导入导出与加密备份（L4314）、账户绑定（L4645）、OAuth 授权（L4683）、配置导入导出（L4794）：
  - 清理重复的头部副标题与冗长步骤解说，改用紧凑编号步骤 / 结构化预检表 / `.gw-tip`。
  - **严格保留**所有安全边界、明文凭据风险、密码不可找回、消费额度、非原子操作类警告，文案压短至一行可读。

---

## 5. 约束与验收标准

1. **图标子集安全**：新增/替换的 `material-symbols-outlined` 名称必须全部出自现有已打包的 37 个图标集合（`info`、`warning`、`keyboard_arrow_down`、`keyboard_arrow_up`、`health_and_safety` 等）。
2. **护栏测试不可破**：
   - `cmd/gateway/global_upstream_extras_test.go`（断言 `global-upstream-extras`、`全局 User-Agent`、`启用请求头`、`启用请求体字段`）
   - `cmd/gateway/main_test.go`（`TestEmbeddedAdminPageUsesLocalAssetsAndSafeConfigState`、`TestBuiltStylesheetKeepsLocalFontsAndComponentLayers`、`TestEmbeddedAdminPageUsesActualListenerAndKeepsRestartWarnings`）
   - `internal/webbuild/webbuild_test.go`（`TestRepoArtifactMatchesSources`）
3. **产物同步**：每次修改 `cmd/gateway/web/src/` 后，在宿主机/容器执行 `make web-css`（如改动了 CSS 或引入新 Tailwind 类）和 `go run ./cmd/webbuild`（容器 `golang:1.27-alpine`），并用 `go test ./...` 与 `go run ./cmd/webbuild -check` 全绿验证。

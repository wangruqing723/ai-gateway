> 实现方：Claude（文档模式）

# 全站布局自解释与信息降噪优化任务清单（TASKS）

参考设计文档：[`DESIGN.md`](./DESIGN.md)

## 任务拆解

- [x] T1. 建立统一轻量 Tips 气泡与输入单位后缀样式基础 | P0 | 30m | 无
  - 在 `cmd/gateway/web/src/tailwind.css` 新增 `.gw-tip`（含 `right`/`left`/`down` 方向变体，支持 hover + focus-within + 点击切换）与 `.field-unit` 单位后缀样式。
  - 仅复用本地子集已有图标（如 `info`、`warning`），不引入未子集化的图标名。
  - 验证：`make web-css` 生成产物无警告，不破坏 `@layer` 层叠顺序。

- [x] T2. 重构 Provider 抽屉：密钥列表紧凑化、禁用密钥折叠与扩展区默认折叠 | P0 | 1.5h | T1
  - 在 `cmd/gateway/web/src/app/00-state.js.part` 与 `11-providers.js.part` 新增纯界面折叠状态：`expandedProviderKeyIds`、`providerDisabledKeysOpen`、`providerKeyCooldownOpen`，并在打开新增/编辑/克隆抽屉时正确初始化（新增空行自动展开；编辑已有 Provider 时密钥、禁用组、冷却设置、余额查询、高级设置均默认折叠）。
  - 在 `cmd/gateway/web/src/index.template.html` 重构 Provider 抽屉密钥区：启用密钥默认单行极简展示（拖拽把手、名称/ID、状态点/标签、指纹、快捷测试/展开/删除），点击展开完整编辑字段；禁用密钥收进独立折叠条「已停用密钥 (N)」且保留底层 `apiKeys` 真实下标与顺序。
  - 将 `keyCooldown` 收进「密钥冷却设置」折叠条（附配置摘要）；清理 Provider 抽屉内并发、余额查询、高级设置（模型上限/本地重试/[1m]/网络）的大段平铺说明，按需收进 `.gw-tip`。
  - 验收：多密钥（含启用+禁用）的编辑、新增、克隆、拖拽排序、单密钥测试、解除冷却、保存提交逻辑完全正常，不误触脏状态。

- [x] T3. 优化全局壳层、路由规则页与 Route 配置抽屉 | P0 | 1h | T1
  - 侧边栏删品牌副标题，收紧底部运行状态与配置路径展示（保留 `health?.listenAddress` 契约）。
  - 路由规则页去掉顶部冗余说明行，保留核心操作流。
  - Route 抽屉精简策略选择说明、视觉伴随模型说明、路由超时模式与持续重试长说明，改用分段状态联动 + `.gw-tip`。

- [x] T4. 优化全局设置页（含全局上游默认项、故障转移与熔断、ChatGPT 约束与后台刷新） | P0 | 1.5h | T1
  - 全局设置卡片：去掉副标题；队列超时 vs 直通超时改为按 `directMode` 分态高亮布局，删重复说明；安全余量与周期检测改用单位后缀 + `.gw-tip`。
  - 全局上游默认项：合并 4 段重复说明至 `.gw-tip`（保留 `global-upstream-extras`、`全局 User-Agent`、`启用请求头`、`启用请求体字段` 护栏文案）。
  - 故障转移与熔断：8 个失败类型开关改为紧凑 2 列网格 + `.gw-tip`；长段熔断/流式边界规则收进标题 `.gw-tip`；关闭时弱化/折叠从属参数。
  - ChatGPT 共享约束与后台刷新：去副标题与大段术语块，参数紧凑对齐，退避/活跃定义收进 `.gw-tip`。

- [x] T5. 优化 Providers 列表页、ChatGPT OAuth 账户页、YAML / 调试 / 监控 / 日志页 | P1 | 1h | T1
  - 去掉 Providers 页、ChatGPT OAuth 页、YAML 编辑器冗余副标题。
  - OAuth 账户展开面板：冗长口径说明收进小节 `.gw-tip`；标签与备注字数上限改为实时计数显示。
  - 调试控制台：去 4 处冗余说明，保留并精简额度/熔断风险提示与通配符必填提示。
  - 监控页与日志页：分位数、样本排序与尝试筛选口径收进卡片/筛选区 `.gw-tip`。

- [x] T6. 精简 6 个低频业务弹窗（诊断、批量、导入导出/备份、绑定、OAuth、配置迁移） | P1 | 1h | T1
  - 去除重复头部副标题与冗长步骤描述，用结构化分区和 `.gw-tip` 呈现细则。
  - 完整保留并压缩所有安全、明文凭据、密码不可恢复、额度消耗与非原子操作警示。

- [x] T7. 重建前端产物、全量回归测试与浏览器实测验收 | P0 | 45m | T2, T3, T4, T5, T6
  - 重建 `cmd/gateway/web/vendor/tailwind.css`（`make web-css`）与 `cmd/gateway/web/index.html`（容器内 `go run ./cmd/webbuild`）。
  - 容器内运行 `go run ./cmd/webbuild -check`、`go vet ./...`、`go test ./...` 并贴出完整实跑输出。
  - 验证无未子集化图标文字退化、无气泡溢出遮挡，所有页面与 Provider 多密钥抽屉交互正常。

- [x] T8. 增量调整：修复 `info` 图标字体子集缺失并将 Provider / Route 编辑弹窗升级为居中双栏标签页 | P0 | 45m | T7
  - 将全站 `.gw-tip` 触发图标改为纯 CSS 圆形 `i` 徽章（`.gw-tip-icon`），清除全部未子集化的 `info` 图标引用。
  - 将 Provider 编辑/新增弹窗升级为居中宽弹窗（`max-w-4xl`）+ 左侧 5 个功能标签页（基本信息 / API 密钥 / 并发与限流 / 余额查询 / 高级设置）+ 右侧内容区。
  - 将 Route 编辑/新增弹窗升级为同款居中宽弹窗 + 左侧 4 个功能标签页（目标候选 / 视觉伴随 / 超时与重试 / 上限与请求体）+ 右侧内容区。
  - 重新构建 CSS 与 HTML 产物并通过全量验证。

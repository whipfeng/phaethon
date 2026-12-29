# 订阅发布控制台重构：独立页面 + 详情/预览 + 编辑体验统一

| | |
|---|---|
| 版本 | v0.1 |
| 状态 | 已实现 |
| 日期 | 2026-12-29 |
| 范围 | `admin/templates/publish.html`（新）、`admin/templates/mappings.html`、`admin/publish.go`、`admin/admin.go`、`admin/templates/layout.html`、`admin/static/app.js`、`admin/static/i18n.js`、`admin/static/style.css`、`config/publish_render.go` |

## 1. 问题

- 订阅发布卡片藏在 Mappings 页面底部，导航无入口；与映射功能混杂。
- 列表风格不统一：动态行缺 `data-label`（移动端错位）；启用开关与状态徽标位置不一致；地址列截断且无说明；holder/created 未展示；无只读详情入口。
- 编辑弹窗：控件风格不统一；条目表 9 列拥挤、裸 checkbox；来源下拉塞入全部订阅节点（VM 上 100+ 项）无过滤；`skip-cert-verify` 有数据模型但 UI 缺失；过期时间编辑按“当前时间+7/30 天”重算会改掉原到期日。
- 无发布详情/预览：只能进编辑态查看条目，无法核对实际渲染出的 Clash 订阅。

## 2. 方案

### 2.1 独立页面与导航
- 新增页面 `/publish`（`publish.html`），导航“配置”组加入「📤 订阅发布」，底部抽屉与底部导航自定义项同步加入。
- 从 `mappings.html` 移除发布卡片、弹窗与 JS，Mappings 页面只保留映射功能。

### 2.2 列表（SSR + htmx 局部刷新，与 subscriptions 页一致）
- 卡片头：标题 + 数量 + `+ 添加发布`；说明使用 `.card-help`。
- 列：名称 | 状态（启用/禁用/已过期 + 到期时间）| 启用（switch）| 节点数 | Token 前缀（等宽 + 复制）| 持有节点 | 最近访问 | 操作（详情/编辑/轮换/删除）。
- 每格带 `data-label` 支持移动端；行禁用时 `row-disabled`。
- 局部刷新：`GET /partials/publish-section` 返回 `publish-section-response`（含 OOB 计数）；增删改/轮换后刷新。
- 发布 token 变更时 `db.BumpRuntimeVersion("publish-tokens")`，SSE 驱动页面自动刷新。

### 2.3 详情（只读弹窗 + 订阅预览）
- 行操作「详情」打开只读弹窗：
  - 基本信息：名称、状态、持有节点、创建/到期/最近访问、Token 前缀（说明完整 token 仅创建/轮换显示一次）。
  - 发布节点只读表：节点名 | 来源（mapping/订阅/节点）| P2P | P2P UDP | V2 | UDP | 跳过证书校验 | Server | Port。
  - 订阅预览：调用 `GET /api/publish-tokens/{name}/preview`，后端用现有 `RenderPublishYAML` 渲染实时来源，返回 `yaml`、`rendered/total` 与 `skipped`（来源缺失/禁用的条目），支持复制 YAML。
- 新增 `GET /api/publish-tokens/{name}` 返回单条详情（含 entries）。

### 2.4 编辑弹窗
- 统一使用现有表单/switch 风格，`modal-xl`；`<form onsubmit>` 支持回车保存。
- 条目表 10 列：节点名 | 来源 | P2P | P2P UDP | V2 | UDP | 跳过证书校验 | Server | Port | 删除；布尔项统一 switch。
- 来源选择改为**可搜索多选**：筛选输入框 + `<select multiple>`（按 Mappings / 各订阅 optgroup 分组），一次可添加多个节点；映射来源自动勾选 `skip-cert-verify`（trojan 自签场景），订阅节点默认继承其 `skip-cert-verify`（`/api/publish-sources` 新增字段）。
- 过期时间：新建支持 Never/7 天/30 天/自定义；编辑已有到期时间时固定按**绝对时间**编辑，不再重算相对天数；自定义未填日期会提示。
- 名称/节点等校验失败给出 toast。

## 3. 测试

- `admin/list_templates_test.go`：发布区块模板保留详情/编辑/开关/复制前缀与 OOB 计数。
- `admin/publish_test.go`：详情接口返回完整记录；预览接口正确渲染并报告跳过条目与 `skip-cert-verify`。
- JS 语法检查（publish.html 内联脚本、i18n.js、app.js）；`go test ./admin/` 全绿。

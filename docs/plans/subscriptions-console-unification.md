# 订阅控制台统一：订阅源 + 订阅发布同页、行内展开详情、协议字段统一

| | |
|---|---|
| 版本 | v0.1 |
| 状态 | 已实现 |
| 日期 | 2026-12-29 |
| 范围 | `admin/templates/subscriptions.html`、`admin/templates/proxies.html`、`admin/templates/layout.html`、`admin/admin.go`、`admin/publish.go`、`admin/proxy_fields.go`、`config/publish_render.go`、`admin/static/app.js`、`admin/static/i18n.js`、`admin/static/style.css` |

## 1. 信息架构（A 方案）

- 顶层「📡 订阅」页（`/subscriptions`）统一承载：
  - 订阅源：拉取上游订阅、生成节点池
  - 订阅发布：对外发布 Clash 订阅 token（消费映射与订阅节点）
- 「代理」页只保留代理节点与代理组；「映射」页只保留映射。
- 旧 `/publish` 路由重定向到 `/subscriptions`；原独立 publish 模板删除。
- 导航/底部抽屉/底部导航自定义项：`./publish` 替换为 `./subscriptions`。

## 2. 详情统一行内展开

- **订阅源行**「详情」：在行下插入展开面板，展示订阅元信息（URL、User-Agent、interval、启用、节点数、DNS/DoH 配置摘要）与节点列表；节点表包含名称/类型/服务器/端口/**协议参数**/健康/延迟/测试按钮；保留「节点面板」入口打开 NodeViewer（完整健康测试与链路覆盖编辑）。
- **订阅发布行**「详情」：行下展开面板，展示发布元信息、解析后的发布节点表与订阅预览（YAML）；仅编辑仍使用弹窗。
- SSE/htmx 局部刷新后恢复展开状态：`expandedSubs` / `expandedPublish` 在 `#sub-section` / `#publish-section` swap 后重新插入并加载面板（`window.restoreExpandedSubs` / `window.restoreExpandedPublish`）。

## 3. 协议字段统一

- 新增 `admin/proxy_fields.go`：`proxyProtocolFields(*config.Proxy) []proxyField`，统一提取非敏感协议字段（h_tunnel `url`、vless `flow/network/ws-path/ws-host/fingerprint/reality/alpn`、`sni/servername/cipher/username/skip-cert-verify/pin-sha256/health-check-url/reverse-address/path-mtu/tfo/private-key=set` 等），不输出密码/UUID/私钥明文。
- 同一份字段用于：
  - 代理列表新增「协议参数」列（模板函数 `proxyFields`）；
  - `GET /api/subscriptions/{name}/nodes` 每个节点返回 `fields`，订阅展开节点表渲染同一组 chips；
  - `GET /api/publish-tokens/{name}/preview` 返回 `nodes`（通过 `config.ResolvePublishEntry` 解析来源），发布展开节点表按同样字段展示（来源为映射的显示映射解析后的类型/服务器/端口/SNI 等字段，来源为订阅节点的显示节点协议字段）。
- 新增 `GET /api/subscriptions/{name}` 返回订阅详情（含 DNS/DoH 配置摘要）。

## 4. 订阅发布编辑弹窗重做

- 来源选择从原生多选下拉改为**可搜索的分组复选列表**（Mappings / 各订阅分组，支持筛选、批量勾选后「添加所选」）。
- 条目表精简为 6 列：节点名 | 来源 | 链路选项（P2P / P2P UDP / V2 / UDP / 跳过证书校验，统一 switch 样式） | Server | Port | 删除。
- 已有到期时间按绝对时间编辑；统一表单布局/按钮/switch 风格。

## 5. 代理组展开状态保留

- `window.restoreExpandedGroups` 在 `#groups-section` 局部刷新后按 `expandedGroups` 重建已展开面板并重新加载成员；
- `app.js` 统一在 `htmx:afterSwap` 中按目标 id 调用 `restoreExpandedGroups` / `restoreExpandedSubs` / `restoreExpandedPublish`。

## 6. 测试

- `admin/proxy_fields_test.go`：h_tunnel URL/通用字段与 VLESS 协议字段、无密码泄漏。
- `admin/publish_test.go`：订阅详情/节点 fields、发布预览 nodes、统一订阅页渲染与 `/publish` 重定向。
- `admin/list_templates_test.go`：代理行协议字段列、发布区块行内展开按钮。

## 7. 交互统一：整行选中展开 + 代理组行式布局（2026-12-29 追加）

- 订阅源行、订阅发布行去掉单独的「详情」按钮：整行可点击（`expandable-row`），点击选中高亮并在本行下方展开详情，再点收起；启用开关、操作按钮、复制前缀按钮阻止冒泡，不误触发展开。
- 代理组由网格卡片改为**一行一个组**（`.groups-list` / `.group-row`）：
  - 行头包含展开箭头、组名/类型、成员统计、成员预览标签与操作按钮；
  - 成员详情固定展开在**该组自己那一行内**（`.group-row-detail`），不再动态插入跨列面板；
  - `expandedGroups` 在 htmx/SSE 局部刷新后由 `restoreExpandedGroups` 恢复展开与成员加载。
- 订阅源/发布展开状态同样在刷新后恢复（`restoreExpandedSubs` / `restoreExpandedPublish`），三者统一在 `htmx:afterSwap` 中处理。

## 8. 协议字段去重与映射/订阅延伸（2026-12-29 追加）

- 代理列表：移除与协议参数重复的独立 `Password`、`SNI` 列；敏感值（password/uuid/private-key/key-passphrase）进入协议参数并带「小眼睛」显示/隐藏（`toggleProtoSecret`），非敏感值直接展示。
- 映射列表：同样新增「协议参数」列（`mappingProtocolFields`：sni/username/password/listen-addr/dst/reverse-address/reverse-proxy/reverse-max-connections/reverse-retry-interval/p2p-identity-optional），移除重复的 Password/SNI/Reverse Addr/Dst Host 列。
- 订阅展开节点表、发布详情节点表统一用同一 `protoFieldChips` 渲染协议参数与敏感眼睛：
  - 订阅节点使用 `proxyProtocolFields`；
  - 发布详情中映射来源节点使用 `mappingProtocolFields`（并叠加 entry 的 skip-cert-verify），订阅来源节点使用 `proxyProtocolFields`。
- 模板与 JS 共用同一字段结构与 `.proto-field` 样式；新增 `mappingProtocolFields` 单测与敏感字段/眼睛模板断言。

## 9. 选中样式统一与代理组表格化（2026-12-29 追加）

- 选中/展开样式统一：订阅源、订阅发布、代理组共用同一套 `tr.selected` 规则——低透明度底色 + accent 边框包围（首末单元格补左右边框），展开详情行同样带 accent 左右/底边框，不再使用刺眼高亮背景。
- 代理组改为标准列表表格（`#group-table`，与代理/映射/订阅表格一致）：列 = 组名（带展开箭头）| 类型 | 成员统计/预览标签 | 订阅 | 启用开关 | 操作（Test/Edit/Copy/Delete）；每行后跟隐藏的 `tr.group-detail-row`，点击组行只在自身下方展开成员详情，收起/刷新恢复逻辑同前。

## 10. 选中样式修正与发布编辑列表打磨（2026-12-29 追加）

- 修复旧 `.data-table tr.selected` 的高亮 accent 背景/白字规则与统一选中样式叠加导致的刺眼问题：选中态改为透明底 + `td` 低透明度底色与 accent 边框包围。
- 发布编辑弹窗条目表：补边框容器/表头底色/单元格分隔线，去掉表格行 hover 高亮与手型光标；输入框统一为表单控件样式（边框、圆角、内边距、focus accent）；来源复选列表与迷你 switch 对齐/间距修正。

# Mesh 静态路由控制台：方向分区 + 禁用 + 多选出口

| | |
|---|---|
| 版本 | v0.1 |
| 状态 | 已实现 |
| 日期 | 2026-12-29 |
| 范围 | `config/config.go`、`mesh/mesh.go`、`admin/admin.go`、`admin/templates/mesh.html`、`admin/templates/rules.html`、`admin/static/i18n.js`、`admin/static/style.css` |

## 1. 背景

mesh 路由有三类概念，之前页面都用“路由”表述，容易混淆：

| 概念 | 方向 | 是否 gossip | 语义 |
|---|---|---|---|
| 本节点通告（DomainSuffixes / Advertise） | 别人 → 我 | 是 | 本节点声明拥有某域名后缀/前缀，其他节点把匹配流量送过来 |
| 静态路由（StaticRoutes / StaticDomainSuffixes） | 我 → 别人 | 否（本地策略） | 命中后主动把流量交给指定出口节点；static 独占，优先于通告 |
| 全网路由视图（两棵树） | 只读汇总 | — | 展示所有节点生效的路由及 owner |

静态路由数据面接线早已存在：`recomputeRoutes()` 把静态前缀/域名后缀按
`RouteSourceStatic` 合并进统一路由表/域名 trie；但页面没有配置入口（只剩
modal 和 JS），且 `SetStaticRoutes` 未触发即时重算。

## 2. 命名与分区

- 只读树标题：`前缀路由（全网生效）` / `域名路由（全网生效）`
- 合并现有通告区块为 **「本节点通告（别人 → 我）」**：
  - 原“路由总开关”改名「本节点通告总开关」，说明仅影响本节点通告、不影响静态路由
  - 子表：「本节点域名通告」「本节点前缀通告」（保留状态列与单条禁用）
- 新增 **「静态路由（我 → 别人）」**：
  - 说明：仅本机生效、不对外通告；静态优先于通告路由
  - 子表：「静态前缀路由」「静态域名路由」，列：目标 | 出口节点 | 状态 | 操作
- 规则页一键按钮：`→ 本节点域名通告` / `→ 本节点前缀通告`（tooltip 同步）
- 命名约定：通告 = 别人来找我；静态路由 = 我去找别人；全网路由 = 只读汇总

## 3. 静态路由禁用

- `MeshStaticRoute` / `MeshStaticDomainSuffix` 新增 `Disabled bool`（默认 false=启用）
- `recomputeRoutes()` 跳过 `Disabled` 的静态条目；禁用后回落到 dynamic 选择（若存在通告）
- API：
  - GET 列表每项返回 `enabled`
  - `PUT /api/mesh/static-routes/:id`、`PUT /api/mesh/static-domain-suffixes/:id`
    支持 `{"enabled": bool}` 单独切换，也支持原有 `prefix/suffix + node-ids` 编辑
  - POST 接受可选 `enabled`（缺省 true）
- UI：状态徽标 + 启用/禁用按钮，禁用行降透明度，与通告条目一致

## 4. 出口节点多选

- 静态前缀/域名弹窗的出口节点由逗号文本输入改为 `<select multiple>`
- 选项来源：`/api/mesh` 的 `bestPaths[].target` + `peers[].nodeId` + `topology.peers[].nodeId`，
  排除本节点；已保存但暂时离线的 nodeID 仍保留在选项里并预选，避免编辑时被静默丢弃
- 保存/编辑提交选中值数组；至少选择一个节点

## 5. 即时生效

`MeshManager.SetStaticRoutes` 更新字段后向 `criticalCh` 投递 `recomputeRoute`
（非阻塞，满时告警），无需等下一次拓扑/gossip 事件或重启即可让静态路由变更生效。

## 6. 测试

- `mesh/static_routes_test.go`：静态前缀/域名路由优先于 dynamic；`Disabled` 后回落到 dynamic
- `admin/mesh_route_toggle_test.go`：静态前缀/域名 `enabled` 切换、条目保留、完整编辑
- `admin/rules_rows_template_test.go`：按钮文案更新
- JS 语法检查（mesh/rules 内联脚本、i18n.js）

## 7. 不做

- 不把静态路由纳入 gossip
- 不改变 static 独占语义
- 不在树节点上区分 static/dynamic 徽标（留待后续需要时再加）

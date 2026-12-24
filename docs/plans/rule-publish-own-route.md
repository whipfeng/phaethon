# 规则配置：一键加入本节点域名/前缀路由

| | |
|---|---|
| 版本 | v0.1 |
| 状态 | 已实现（前端） |
| 日期 | 2026-12-24 |
| 范围 | `admin/templates/rules.html`、`admin/static/i18n.js` |

## 1. 需求

在规则配置页，对能提取域名/前缀的规则提供一键操作：

- `DOMAIN-SUFFIX,example.com,...` → 加入**本节点**域名路由（mesh `DomainSuffixes`）
- `IP-CIDR,10.0.0.0/8,...` → 加入**本节点**前缀路由（mesh `Advertise`）

owner 固定为本节点，不涉及静态路由、不需要选择 node-ids。

## 2. 交互

- 规则列表每行按类型显示按钮：
  - DOMAIN-SUFFIX → `→ 域名路由`
  - IP-CIDR → `→ 前缀路由`
  - MATCH 及其他类型不显示
- 点击直接写入，不弹 owner 选择框
- 成功后 toast 提示；失败显示服务端错误
- 已存在同值 → toast `本节点路由已存在`，不重复添加

## 3. 归一化与校验

- 域名后缀：去首尾空格、去 `*.` 前缀、去首尾点、转小写；拒绝空白/斜杠
- IPv4 CIDR：前端按 `net.ParseCIDR` 语义归一化为网络地址（如 `10.1.2.3/8` → `10.0.0.0/8`）后再比较/提交
- 服务端 `POST /api/mesh/domain-suffixes` / `/api/mesh/advertise` 继续做最终校验和规范化

## 4. 复用接口

- `GET/POST /api/mesh/domain-suffixes` → `{"suffix": "..."}`
- `GET/POST /api/mesh/advertise` → `{"cidr": "..."}`

写入后现有 handler 会 `db.PutMeshConfig` + `GlobalMeshManager.UpdateConfig`，无需重启。

## 5. 客户端重渲染

规则保存后 SSE/轮询会走 `admin/static/app.js:updateRules()` 重建表格。该渲染路径必须与服务器模板一致地输出 `→ 域名路由` / `→ 前缀路由` 按钮，否则保存后按钮会消失（2026-12-24 实测问题）。

## 5. 不做

- 不写静态域名/前缀路由（`/api/mesh/static-*`）
- 不选择 owner 节点
- 不改规则本身
- 不改 gossip / mesh 协议

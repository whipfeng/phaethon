# Mesh 前缀路由 / 域名路由：禁用而非删除

| | |
|---|---|
| 版本 | v0.1 |
| 状态 | 已实现 |
| 日期 | 2026-12-24 |
| 范围 | `config/config.go`、`admin/admin.go`、`main.go`、`admin/templates/mesh.html`、`admin/templates/rules.html`、`admin/static/i18n.js`、`admin/static/style.css` |

## 1. 需求

控制台里本节点的**前缀路由**（mesh `Advertise`，IP-CIDR）和**域名路由**（mesh `DomainSuffixes`）只能删除。
删除会丢配置和稳定 ID，临时下线一条路由后想恢复只能重新录入。

目标：提供**禁用 / 启用**开关。禁用 = 保留配置（可再启用、可编辑、可删除），但：

- 不再通过 gossip 通告给其他节点（LSA 里不出现）；
- 本机不再用于出向选路（`RouteSelector` 命不中）与域名匹配（DNS / 域名路由）；
- 控制台「前缀路由 / 域名路由」两棵树里不再出现该条（树来自运行时路由表，天然过滤）。

## 2. 存储

`config.MeshConfig` 增加两个本地字段（不参与 gossip，老配置缺省即全部启用）：

```go
DisabledAdvertiseIDs    []uint64 `yaml:"disabled-advertise-ids,omitempty"    json:"disabled-advertise-ids,omitempty"`
DisabledDomainSuffixIDs []uint64 `yaml:"disabled-domain-suffix-ids,omitempty" json:"disabled-domain-suffix-ids,omitempty"`
```

用已有的稳定 ID（`AdvertiseIDs` / `DomainSuffixIDs`）标记，值列表本身不动，
因此禁用/启用不会改变行顺序、不会重新分配 ID。

配套方法：

| 方法 | 作用 |
|------|------|
| `AdvertiseEntryEnabled(id)` / `DomainSuffixEntryEnabled(id)` | 查询单条状态 |
| `SetAdvertiseEntryEnabled(id, bool)` / `SetDomainSuffixEntryEnabled(id, bool)` | 置/清禁用标记，幂等 |
| `ActiveAdvertise()` / `ActiveDomainSuffixes()` | 过滤后的生效列表（数据面唯一入口） |
| `PruneDisabledEntryIDs()` | 删除或整表替换后清理悬空标记 |

兼容：ID 列表为空（老配置未回填）时按“全部启用”处理，不做任何过滤。

## 3. 数据面

`MeshManager.UpdateConfig(domainSuffixes, advertise)` 的调用方一律传 `Active*`：

- `main.go` 启动构造 `NewMeshManager` 与配置热更新回调；
- `admin/admin.go` 所有增删改、启用/禁用、整表 PATCH。

`MeshManager` 内部无需感知禁用概念——禁用标记在进入 manager 前就被过滤掉，
gossip LSA、`RouteSelector`、域名匹配自然都不再看到该条。

## 4. API

`GET /api/mesh/advertise`、`GET /api/mesh/domain-suffixes` 每项新增 `enabled` 布尔值。

`PUT /api/mesh/advertise/:id`、`PUT /api/mesh/domain-suffixes/:id`：

- `{"cidr": "..."}` / `{"suffix": "..."}`：原编辑语义不变；
- `{"enabled": false|true}`：仅切换启用状态；
- 两者可同时给，先改值再改状态。

`DELETE` 语义不变，删除时同步清掉该 ID 的禁用标记。

## 5. 控制台

mesh 页两张编辑表新增「状态」列：`已启用` / `已禁用` 徽标，禁用行整行降透明度；
操作列新增 `禁用` / `启用` 切换按钮，`编辑`、`删除` 保留。

规则页的一键「→ 域名路由 / → 前缀路由」：若同值条目已存在但处于禁用状态，
点击会把它**重新启用**（toast 提示“已存在，已重新启用”），避免出现“点了没反应”。

## 6. 总开关（批量）

逐条禁用之外提供本节点级总开关 `routes-disabled`（`MeshConfig.RoutesDisabled`），免除一条条点：

- 打开（`true`）：`ActiveAdvertise()` 与 `ActiveDomainSuffixes()` 直接返回空，
  本节点所有前缀路由 / 域名路由停止通告，控制台两棵树清空；
- 关闭（`false`）：按各条自己的启用状态恢复，**逐条禁用标记原样保留**；
- 条目配置、稳定 ID、单条状态都不受影响，开关本身可反复横跳。

接口：`GET /api/mesh/route-switch` → `{"disabled": bool}`；
`PUT /api/mesh/route-switch` body `{"disabled": true|false}`（保存后热更新 `UpdateConfig`）。

控制台：mesh 页拓扑与「前缀路由」之间新增「路由总开关」区块，
显示「路由通告中 / 路由已停止通告」徽标 + 「全部禁用 / 全部启用」按钮。
总开关关闭时，两张编辑表内会插入一行提示条（“本表所有条目当前都不会被通告”），
避免把单条「已启用」误读成“当前在通告”。

规则页的一键加路由：保存成功后若总开关处于关闭状态，toast 明确提示
“已保存，但路由总开关处于禁用状态（暂不通告）”，避免误以为已生效。

## 7. 不做

- 不改 gossip 协议与 LSA 结构；
- 不改静态路由（`/api/mesh/static-*`，本地策略、不经 gossip）；
- 不引入按节点的路由屏蔽（本功能只管理本节点自己的通告）。

# Gossip 链路状态化后的控制台拓扑页适配设计

> 版本: 0.1.0
> 日期: 2026-11-30
> 状态: DRAFT（仅调研与方案，未改任何代码，待评审/授权）
> 负责人: Phaethon Dev

## 变更记录

| 版本 | 日期 | 变更内容 | 作者 |
|------|------|----------|------|
| 0.1.0 | 2026-11-30 | 初始版本：梳理拓扑页现状、链路状态化后的展示缺口与补全方案 | Phaethon Dev |

---

## 1. 背景与目标

### 1.1 背景

- 主仓 `12fead9` 已把 gossip 从距离矢量改为**链路状态**：每个节点只发布自己的 LSA
  （`Origin + Version + Neighbors + Routes + Domains`），LSA 逐跳原样泛洪，
  `LSATTL = 45s` 未刷新即老化删除（`mesh/topology.go:177-180`，设计见
  `docs/plans/mesh-link-state-convergence.md`）。
- 控制台拓扑页（`admin/templates/mesh.html` + `admin/static/app.js`）的渲染逻辑
  仍沿用链路状态化之前的假设：只区分“直连/中继”，不展示 LSA 版本与老化，
  也没有“正在收敛/即将过期”的状态表达。
- 链路指标在 gossip 中已包含 `jitter / dropRate / sojournMs / retransRate`
  （`mesh/topology.go:113-125`，`mesh/mesh.go:2758-2775`），但控制台只消费了
  其中一部分。

### 1.2 目标

1. 用代码事实说清拓扑页当前展示什么、数据来自哪里、每 45s 老化后会发生什么。
2. 列出链路状态化之后“应有的视图”与现状的差距（按影响排序）。
3. 给出分档补全方案（最小字段补全 / LSA 面板 / 收敛视图），标明各自改动面。
4. 明确**控制台适配不涉及 gossip 协议与数据面**，只动 admin 读接口与前端展示。

### 1.3 非目标

- 不改变 gossip/LSA 协议与泛洪行为。
- 不改变选路、路由表、数据面行为。
- 本文不实施代码，只产出设计与决策依据。

---

## 2. 现状（代码实测）

### 2.1 数据链路

```
mesh.Topology (LSA 表 + peers)
   ├─ GetTopology()      → /api/mesh            → data.topology.peers
   ├─ GetFullTopology()  → /api/mesh/topology   → {nodes[], edges[]}
   └─ GetRouteTree()     → /api/mesh            → data.routes
```

- `GetFullTopology`（`mesh/mesh.go:1565-1774`）合并两类边：
  1. **本机直连边**：来自 `topology.GetAllPeers()` 中有活跃 Sender 的 peer；
  2. **学习到的边**：遍历 `topology.GetLSAs()`，把每个 origin 的
     `Neighbors[].Links` 转成边。
- 每条边的 link 结构 `FullTopologyLink`（`mesh/mesh.go:1554-1563`）字段为
  `localSeq / remoteSeq / friendlyName / srtt / lossRate / retransRate / cost`。

### 2.2 页面结构（`admin/templates/mesh.html:91-116`）

- 画布 `#mesh-topology-canvas` + hover tooltip `#mesh-topo-tooltip`。
- 工具栏：缩放/适应/定位本机/重置布局/“指标”开关/节点定位下拉。
- 表格 `#mesh-topology`，列为
  `Node / Subnet / Neighbors / Status / Last Seen / Admin`。

### 2.3 三个渲染位置的字段覆盖

| 位置 | 代码 | 实际展示 |
|---|---|---|
| 表格 Neighbors 列 | `app.js:1609-1645` | `#localSeq#remoteSeq, srtt, loss, retx, cost, (friendlyName)`，多链路逐行 |
| 画布边标签 | `app.js:2459-2466` | 仅 `#localSeq srtt loss`（受“指标”开关控制） |
| hover tooltip | `app.js:2208-2225` | `from → to, #localSeq, srtt, loss, retx(>0 才显示), cost, friendlyName` |
| 状态列 | `app.js:1671-1672` | `本地 / 直连 / 中继` 三态，由 `directPeers` 决定 |

### 2.4 刷新模型

- `fetchMeshStatus()`（`app.js:1556`）在 `DOMContentLoaded` 触发一次
  （`mesh.html:334-338`），**没有定时刷新**，也没有手动刷新按钮。
- 结论：页面打开后拓扑与指标静止；LSA 45s 老化、节点消失/新增都不会反映，
  必须刷新浏览器才能看到。

### 2.5 成本计算的两套公式

| 边类型 | 代码 | 公式 |
|---|---|---|
| 本机直连边 | `mesh/mesh.go:1643-1649` | `srtt/(1-loss)`；全丢 10000；无 RTT 1000 |
| gossip 学习边 | `mesh/mesh.go:1696` | `linkCost(srtt, loss, retx, drop, sojourn, 1.0) = (srtt+sojourn)/denom/confidence` |

同一对节点，因测量端不同，`cost` 可能用不同公式得出；页面把两者当同一种数字展示。

---

## 3. 缺口清单（链路状态化后）

按影响排序。P0 = 影响对收敛状态的判断；P1 = 指标完整性与一致性；P2 = 可用性/可读性。

| ID | 级别 | 缺口 | 证据 |
|---|---|---|---|
| G1 | P0 | 无 LSA 视图：看不到 origin / version / age / via / 邻居数 / 路由数 / 域名数 | `/api/mesh/topology` 节点仅 `nodeId/vip/subnet`；`GetLSAs()` 未暴露 |
| G2 | P0 | 无老化/收敛状态：不显示 LSA age、无“即将过期(<LSATTL)”、无周期性刷新 | `app.js:1556` 单次加载；`LSATTL=45s` 未体现在 UI |
| G3 | P1 | gossip 已有的 `jitter / dropRate / sojournMs` 在 API 和 UI 全部丢失 | `GossipLink` 有，`FullTopologyLink` 无 |
| G4 | P1 | `cost` 双公式，展示未标注来源 | §2.5 |
| G5 | P1 | 无路径/选路视图：不显示 Dijkstra `bestPaths`、下一跳、末端的所选 owner | `mesh.go:461` 有 `bestPaths`，未暴露 |
| G6 | P2 | 边来源未标注（直连 vs 学习），同对节点多链路仅按 seq 配对去重，方向缺失时不提示 | `app.js:2371-2400` |
| G7 | P2 | 画布标签信息量低（无 retx/cost），tooltip 在触屏不可用；无图例、边颜色单一 | `app.js:2459-2466`、`2208-2235` |
| G8 | P2 | `loss=0` 与“无采样”无法区分（`omitempty` 把 0 省略，前端默认 `0`） | `topology.go:118`、`app.js:1617` |

---

## 4. 方案选项

### 4.1 方案 A：最小字段补全（只补 P1 指标）

- 在 `FullTopologyLink` 增加 `jitter / dropRate / sojournMs`，由
  `GetFullTopology` 从 `qualityTracker` 和 `GossipLink` 填充；
- tooltip/表格补上这三个字段；
- 统一 `cost` 公式（直连边也走 `linkCost`），或在展示层标注来源。

- 改动面：`mesh/mesh.go` 只读导出 + `app.js` 展示；不碰协议/数据面。
- 收益：G3、G4。不改页面结构，风险最低。

### 4.2 方案 B：新增 LSA 面板（P0 核心）

- 新增只读接口 `GET /api/mesh/lsa`（或在 `/api/mesh/topology` 里附加 `lsa` 段），
  返回每条 LSA：`origin / version / ageMs / via / neighborCount / routeCount /
  domainCount / isSelf`；
- `/api/mesh/topology` 的每个 node 增补 `lsaVersion / lsaAgeMs / lsaState`；
- 页面新增一个可折叠 “Link-State” 表（Origin / Version / Age / Via / Neighbors /
  Routes / Domains），并按 age 上色：
  - `age < 0.7*LSATTL` 正常；
  - `0.7*LSATTL ≤ age < LSATTL` 即将过期（黄）；
  - 超过 `LSATTL` 本就已删除，不会出现。
- 节点状态由三态扩展为 `本地 / 直连 / 学习(正常) / 即将过期`。

- 改动面：`admin/admin.go`（路由 + 只读 handler）、`mesh/mesh.go`（只读导出
  age/via）、`mesh/topology.go`（如需暴露 `via`，加只读访问器）、`app.js`、
  `mesh.html`、`i18n.js`。
- 收益：G1、G2（数据侧）；协议零改动。

### 4.3 方案 C：收敛视图 + 有界自动刷新

- 在方案 A+B 基础上：
  - 页面可见时每 5s 拉一次 `/api/mesh/topology`（`document.hidden` 时暂停），
    让老化/新增可见；提供“暂停自动刷新”开关；
  - 展示 `bestPaths`（目的 owner / 下一跳 / 路径 cost），把“链路 cost”与
    “端到端路径 cost”分开；
  - 画布边按状态着色（直连/学习/即将过期），并加图例。

- 改动面：在 A/B 之上增加窄范围定时器与只读路径导出。
- 风险：轮询增加 admin 负载（15 节点、66 边量级很小，可接受，但需默认低频）。

### 4.4 对比

| 维度 | A 指标补全 | B LSA 面板 | C 收敛视图 |
|---|---|---|---|
| 解决缺口 | G3/G4 | G1/G2 | G1/G2/G5/G7 |
| 后端改动 | 只读导出 | 新只读接口 | 新只读接口 + 路径导出 |
| 前端改动 | 局部 | 新表 + 状态色 | 新表 + 定时器 + 图例 |
| 协议/数据面 | 无 | 无 | 无 |
| 风险 | 低 | 低 | 低-中（轮询） |
| 建议 | 先做 | 必做 | 视需要 |

---

## 5. 推荐路线

**阶段 0（本文）**：只出方案，等评审。

**阶段 1（低风险，先落地）**：方案 A + 方案 B 的数据与表格部分
（补齐 jitter/dropRate/sojourn、统一 cost、新增 LSA 表与 age 状态色）。
不改协议、不动数据面、不加轮询。

**阶段 2（按需）**：方案 C 的可见性轮询 + `bestPaths` 路径视图 + 图例/边状态色。
轮询默认 5s、页面隐藏即停、提供开关。

**明确不做**：任何会改变 gossip 字段语义、LSA 版本推进、选路结果的改动。

---

## 6. 关键设计细节

### 6.1 只读导出（不改变现有结构语义）

- `Topology` 增加只读方法（返回拷贝，避免暴露内部指针）：
  - `GetLSASnapshot() []LSASnapshot{Origin, Version, Age(time.Duration), Via,
    NeighborCount, RouteCount, DomainCount}`。
- `FullTopologyLink` 增补字段（均为只读展示，`omitempty` 视需要）：
  `Jitter, DropRate, SojournMs`。
- `FullTopologyNode` 增补：`lsaVersion, lsaAgeMs, lsaState`。

### 6.2 年龄与状态判定

- age 用服务端 `time.Since(LastSeen)` 计算并下发毫秒值，避免前端时钟漂移。
- `lsaState` 由服务端给出枚举（`self/direct/learned/expiring`），前端只负责配色，
  避免前后端对 `LSATTL` 阈值理解不一致。

### 6.3 指标“未知”的表达

- 不建议靠 `omitempty` 推断。可对 `srtt` 用 `-1`（或显式 `hasSample` 布尔）表示
  “无采样”，前端显示 `—` 而非 `0.0ms / 0%`（对应 G8）。

### 6.4 刷新策略

- 只在拓扑页处于前台且网络空闲时轮询；`document.visibilityState === 'hidden'`
  时停表，重新可见时立即拉一次。

---

## 7. 验证方法与所需证据

1. **数据一致性**：同一时刻 `/api/mesh/lsa` 的 version/age 与后端日志中的 LSA
   版本推进、`pruneStaleLSAs` 老化记录一致。
2. **老化可视**：停掉一个节点，页面应在 ≤`LSATTL`+轮询周期内把该节点标黄→移除。
3. **指标完整**：对比 `GossipLink` 原始 JSON 与页面展示，确认
   jitter/dropRate/sojourn 不丢失。
4. **cost 一致**：同一链路在“直连边”和“学习边”两条路径上 cost 公式一致（或
   展示层明确标注来源）。
5. **回归**：拓扑页首屏耗时、轮询期间 admin CPU/内存无明显上升；移动端仅靠表格
   也能看到全部指标（不依赖 hover）。

---

## 8. 风险与回退

| 风险 | 影响 | 缓解 |
|---|---|---|
| 暴露 `via` 被视为泄漏内部拓扑细节 | 低 | 仅登录后的 admin 可见；`via` 只显示直连来源节点 ID |
| 轮询增加 admin 负载 | 低 | 默认 5s、页面隐藏即停、可关闭 |
| 前端/后端对“过期”阈值不一致 | 中 | `lsaState` 由服务端判定，前端只渲染 |
| 统一 cost 公式改变现有展示数值 | 低 | 只影响展示，不参与选路；变更记录注明 |

回退：阶段 1 可仅隐藏新表/新字段；阶段 2 关闭轮询定时器即回到单次加载。

---

## 9. 验收标准

- [ ] 评审确认是否接受新增只读接口 `/api/mesh/lsa`（或并入 topology）。
- [ ] 评审确认 `jitter/dropRate/sojournMs` 是否需要在页面展示（还是仅 tooltip）。
- [ ] 评审确认阶段 2 的轮询频率与默认开关。
- [ ] 实施后：老化/收敛在页面可见，指标无丢失，拓扑页无性能回归。

---

## 10. 待决问题（需用户授权）

1. LSA 面板是独立接口还是并入 `/api/mesh/topology`？
2. `cost` 统一为哪一种公式（`linkCost` 全量口径 vs 保留双口径并标注）？
3. 是否接受拓扑页默认开启 5s 可见性轮询？

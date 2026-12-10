# Mesh 层 per-link leg 预算与路径 MTU 自适应设计（一次性根治）

> 版本: 0.6.3
> 日期: 2026-12-01
> 状态: 主方向已实机验证通过（mb 办公线路 1280 钳制生效）；§4.11 无向链路预算
> 修正已实现并通过单测（含被动 leg 声明值继承）；发起端 TCP MSS 消费链已
> 代码核对 + 单测锁定（双向 1189/1149），见 §4.11.5
> 负责人: Phaethon Dev
> 依据: `docs/plans/mtu_fragmentation_decisions.md` §8（commit `8ae3d9b`），
> 主仓 HEAD `c367cec`（包含预期基线 `12fead9` 及其后 4 个提交），
> gvisor-fork HEAD `0a391cf`
> 注: 文件名沿用初稿（`mesh-pmtu-mtu1300-design.md`），"1300" 仅为历史命名，
> 结论见 §2.4——该链路 1300 并不安全。

## 变更记录

| 版本 | 日期 | 变更内容 | 作者 |
|------|------|----------|------|
| 0.1.0 | 2026-11-30 | 初始版本：尺寸预算、PMTU 黑洞触发条件、全局降级与 gossip 影响评估 | Phaethon Dev |
| 0.2.0 | 2026-11-30 | 按 §8 实测重写，提出 A′ 静态声明 → B 演进两步走 | Phaethon Dev |
| 0.3.0 | 2026-11-30 | 按用户“一步到位、不做过渡”决策重写：取消 A′/B 两阶段，直接落地 gossip 传播 + 路径 min 的单阶段根治方案；原 A′ 的配置字段与观测指标并入 | Phaethon Dev |
| 0.4.0 | 2026-11-30 | 补全两层分片架构：源端按路径 min 主分片（主）、中转窄口剥壳切内层兜底（辅）；明确快路径尺寸闸门、IPIP 外层永不切分、已有分片先重组（复用 patch #15）、不写第二套分片器；配置字段定名 `path-mtu` | Phaethon Dev |
| 0.4.1 | 2026-11-30 | 落地实现：闸门改用**内层长度**比较（IPIP 外层扣掉外层头，避免误退恰好装得下的外层）；补 `transitIpipReframe` 计数；leg `maxDgram = 声明M-28` 记账。主仓与 fork 代码已改、编译与单测通过 | Phaethon Dev |
| 0.4.2 | 2026-11-30 | 拉取远端最新（主仓 `673807a`，fork `0a391cf`）后复验：主仓 `go build ./...` 通过；`config/mesh/p2p/dialer` 单测全绿（p2p stripe 时序失败为既有 flaky，单跑通过）；补 `TestTransitFastPathMTUGateIPIPReframe` 锁定 IPIP 超预算帧剥壳后注入内层、外层不外发、`bypass/reframe` 计数各 +1 | Phaethon Dev |
| 0.5.0 | 2026-11-30 | 四节点（mb/qg/qgw/vm）实机验证：上行（mb 发出）钳制生效 5.1MB/s；反向（vm→mb，经 qg 被动 leg 入 mb）未钳制、1.7MB/s，实测暴露**方向性缺口**。新增 §4.11：把 leg 预算定义为**物理链路的无向属性**（两端声明取 min，0 视为无约束），被动端继承、并随 gossip 让第三方算对路径 min | Phaethon Dev |
| 0.6.0 | 2026-11-30 | 落地 §4.11：`TopologyGraph.normaliseUndirectedLegMTU()` 在构图后对每对节点做双向 min 合并并回填两侧边；路由/闸门/选路消费的 `PathMTU` 全部来自合并后的图，故被动端与第三方同时修正。新增 `TestNormaliseUndirectedLegMTU`、`TestDijkstraPathMTUInheritsReverseDeclaration`；`mesh/config/p2p` 全绿 | Phaethon Dev |
| 0.6.1 | 2026-11-30 | 被动 leg 诊断值继承：`declaredMTU` 改 `atomic.Uint32`，`handleGossip` 从对端自身 LSA（hop 0）取指向本节点的链路声明并经 `SetDeclaredMTU` 只降不升写入；新增 `TestPeerDeclaredLinkMTU`、`TestUDPLegInheritsDeclaredMTU`、`TestUDPLegDeclaredMTUTakesTighter`。§4.11.5 记录反向吞吐未定论，下一步核对发起端 TCP MSS 而非重复测速 | Phaethon Dev |
| 0.6.2 | 2026-11-30 | 核对 TCP MSS 消费链：主动连接（`connect.go:562`）与被动接受（`accept.go:206/520` 的 `FindRoute`）都经 RouteSelector branch 2/3 取得 `InnerMTU`，双向 MSS=1149；补 `TestRouteSelectorInnerMTUBudget` 锁定 1280→1189、未声明/宽路径→1400、IPIP 分支同值。结论：代码无需调整，反向吞吐不再复测 | Phaethon Dev |
| 0.6.3 | 2026-12-01 | 队列体系研判后落地可观测性缺口：`Peer` 快照新增 `legOversize` 并在 `/api/mesh` 与代理 runtime 输出；同步删除 p2p 侧 `smallCh` 死链、入站预算 64MB→32MB 并与 DNS 计入对齐（详见 `mesh-datapath-perf-design.md` §4） | Phaethon Dev |
| 0.7.0 | 2026-12-10 | 修正 LSA 只洪泛声明值：`GossipLink.LegMTU` 改取 `LinkNIC.LegMTU()`（声明 + DPLPMTUD confirmed）；多跳 ingress 的 `pathMTU` 现在能覆盖远端腿的确认值，避免 confirmed<1400 且未声明时的源端超发。补 `TestBuildOwnLSALegMTUUsesEffective` | Phaethon Dev |

---

## 1. 背景、实测证据与决策

### 1.1 实测证据（DF 探针，mb 办公线路 → 公网）

| 探针 | 结果 | 推导 |
|---|---|---|
| ICMP payload 1260，DF，三次 | 全过 | 路径 MTU ≥ 1260 + 28 = **1288** |
| ICMP payload 1300，DF，三次 | 全挡 | 路径 MTU < 1300 + 28 = **1328** |
| 结论 | — | 办公线路路径 MTU 落在 **1288–1328** |

- 完整记录：`docs/issues/mesh-transfer-throughput-20261109.md`；
  授权与决策更新：`docs/plans/mtu_fragmentation_decisions.md` §8。
- **局限**：目前只实测了办公线路一条窄路径，其余节点公网路径未逐条实测。
  本设计不要求先全网实测——值由各节点按链路声明，缺失即按默认处理。

### 1.2 根因链（mb 经办公线路的 UDP leg）

1. 内层包按 `mesh.InnerMTU = 1400` 生成；
2. 交给 UDP leg 时封装为外层数据报：
   `1400 + 3(frame) + 40(AEAD) + 28(外层 IP/UDP) = 1471`；
   IPIP 分支再加 20B：`1491`；
3. 办公线路真实路径 MTU 仅 1288–1328，1471/1491 必然超限；
4. OS 按路径 MTU 对 UDP 数据报做 IP 分片，中间设备丢弃非首片；
5. 接收端凑不齐分片 → 大上传 / TLS 握手（证书、大段）卡死，小包正常。

> 与 §1 术语对齐：§8 里的“1420 内层包（IPIP 分支 1440）”指 IPIP 封装后的
> 内层包 + 头；真正落到网线上的 UDP leg 数据报还要再加 frame 3B、AEAD 40B、
> 外层 IP/UDP 28B，即 1471/1491。这正是 1288–1328 路径上必然黑洞的原因。

### 1.3 用户决策（2026-11-30）

1. **不做全局降级**：`InnerMTU` 保持 1400，宽路径继续吃满吞吐；
2. **一步到位、根治，不做过渡**：不采用“先本端静态钳制（A′）、再演进 gossip（B）”
   的两步走，直接一次性落地“per-link 预算 + gossip 传播 + 路径取 min”；
3. 只在过窄链路（路径无法承载 1400 内层，即 `M < 1492`）时才钳制/分片；
   宽路径行为不变；
4. `tun.OverlayMTU` 允许改（OS 级红线仅指物理网卡/系统网络配置），但**问题不在
   TUN**，修复落点在 leg 承载层；
5. 设计必须包含“外层报文尺寸/分片”可观测指标，用于后续实锤其他窄路径；
6. **两层分片、全部切内层**：源端按路径 min 钳制内层（主路径），中转节点
   在窄口兜底再切一次（辅助路径）；两层都复用 gvisor fork 现有分片器
   （`handleFragments`），**不手写第二套分片器**；
7. **外层永远原子**：任何情况下都不切 IPIP 外层帧，隧道端点也不重组外层；
8. **保留逐跳选路**：不引入源路由（否决理由见 §4.10.1），中转节点自行选路，
   因此必须自己承担路径变化后的兜底。

### 1.4 非目标与边界

- 不改物理网卡/系统路由/系统 MTU（OS 级红线）。
- 不做应用层大包切片（历史结论否决，见 `mtu_fragmentation_decisions.md` §4）。
- 不在本期引入主动 DF 探测/PMTUD（见 §11 待决第 1 条）。
- 本文不实施代码；产出设计与决策依据，实施需另行授权。

---

## 2. 术语与尺寸预算

### 2.1 术语

| 术语 | 定义 |
|---|---|
| 内层包 | 业务 IP 包（TUN/modeb 进入 mesh、由 RouteSelector 处理的包），预算 `InnerMTU` |
| leg 数据报 | UDP leg 网线上的一个 UDP payload（含 frame 头、可选 AEAD、可选 IPIP 内层） |
| 路径 MTU `M` | 物理/公网 IP 层最大报文（本办公线路实测 1288–1328） |
| 链路预算 | 某条链路上**发送端**声明的 `M`；方向性见 §4.8 |

### 2.2 常量来源（代码实测）

| 项 | 值 | 代码位置 |
|---|---|---|
| 内层预算 | 1400 | `mesh/netstack.go:804` `const InnerMTU = 1400` |
| TUN 适配器 MTU | 1400 | `tun/device.go:26` `OverlayMTU = mesh.InnerMTU` |
| UDP leg 分片阈值 | 1472 | `p2p/udp_leg_transport.go:22` `legFragmentLimit = 1500-20-8` |
| UDP 帧头 | 3B | `frame/frame.go:41` |
| AEAD 开销 | 40B（nonce 24 + tag 16） | `util/htunnel_crypto.go:27-28` |
| IPIP 封装头 | 20B | `mesh/netstack.go:245` `SetIPIPInnerMTU` + fork |
| 外层 IPv4+UDP 头 | 28B | 推导用（20+8） |

> AEAD 仅在链路配置密码时启用；本设计按最坏情况（加密开启）推导。

### 2.3 leg 数据报尺寸公式

设内层包 `I` 字节：

| 分支 | 封装 | 网线数据报 |
|---|---|---|
| 2（mesh 直连，无 IPIP） | `I + 3 + 40 + 28` | `I + 71` |
| 3（IPIP，非 mesh 出口） | `I + 20 + 3 + 40 + 28` | `I + 91` |

当前 `I = 1400`：分支 2 为 **1471**，分支 3 为 **1491**（与 1500 路径仅差 9B 余量）。

### 2.4 预算换算（路径 min `M` → 内层 → MSS → 网线最大值）

统一按 **IPIP 最坏开销 91B** 推导（同一路径可能混跑分支 2/3，取最坏安全）：

```
innerBudget(M) = clamp(M - 91, 576, 1400)
MSS            = innerBudget - 40   （IPv4 20 + TCP 20）
网线最大值      = innerBudget + 91 = M（IPIP） / M-20（非 IPIP）
```

| 路径 M | innerBudget | MSS | 网线最大（IPIP） | 相对 1400 |
|---|---|---|---|---|
| 1500（默认/未声明） | 1400 | 1360 | 1491 | 基线 |
| 1492（PPPoE） | 1400 | 1360 | 1491 | 不变（1B 余量） |
| 1400 | 1309 | 1269 | 1400 | -6.5% |
| 1328（实测上界） | 1237 | 1197 | 1328 | -11.6% |
| 1300 | 1209 | 1169 | 1300 | -13.6%，**对 1288 下界不安全** |
| 1288（实测下界） | 1197 | 1157 | 1288 | -14.5% |
| 1280（建议值） | 1189 | 1149 | 1280 | -15.1%，留 8B 余量 |

**关键结论**：办公线路实测下界是 1288，因此声明 **1300 并不安全**（1300 > 1288，
在最差点仍会分片）。建议该链路声明 **1280**（留 8B 余量）；若要完全贴合实测，
上限只能取 1288。

### 2.5 为什么钳制必须在路由层

- UDP/ICMP 与转发包不受 TCP MSS 约束，只有当 egress route 自带显式 MTU 时，
  fork 才会在写出前把内层包分片（`ipv4.go:628`、IPIP 转发路径 `ipv4.go:1044`）。
- 本机发起与转发两条路径都会使用 `route.MTU()` / `Route.ExplicitMTU()`：
  - 路由创建：fork `stack.go:1915`、`stack.go:2176` 传入 `s.routeMTU(decision)`；
  - 写路径：`ipv4.go:628` 用 `ExplicitMTU` 限制分片；IPIP 在 `ipv4.go:1044` 先切内层。
- 因此“按路径降内层预算”的正确落点是 **RouteDecision 的显式 MTU**，而不是在
  leg 发送时对已封装数据报做二次处理（那会变成应用层分片，已否决）。

---

## 3. 现状与缺口

### 3.1 现状

- 所有 mesh 出向路由统一取全局 `ipipInnerMTU = InnerMTU = 1400`
  （fork `stack.go:685-690` `routeMTU()` 对 `MeshEgress || NeedIPIP` 返回全局值）。
- gossip 为 LSA 逐跳洪泛：每个节点发布自己的 LSA（`Origin+Version+Neighbors+
  Routes+Domains`），接收方按最高版本保存并原样转发（`mesh/topology.go:133-146,
  241-253`）。
- 拓扑图 `TopologyGraph.Edges[from][to]` 携带 `[]*LinkQualityInfo`
  （`mesh/mesh.go:3237-3253`）；Dijkstra 已保存完整 `Path`（`mesh/mesh.go:3407-3413`）。
- 选路入口 `NextHopLink(target)` 只返回 `(nextHop, LinkNIC)`
  （`mesh/mesh.go:875-899`），供 `netstack.go:491/517` 使用。
- UDP leg 用固定常量 `legFragmentLimit = 1472` 做超限计数，不参与钳制。
- **中转快路径完全绕开 netstack**：`tryTransitFastPath`（`mesh/mesh.go:1372-1423`）
  只做 TTL/校验和重算 + 重新入队，不做任何尺寸检查；帧一旦超限，
  直接由外层 UDP 的 IP 分片兜底 → 窄链路上必然黑洞。
- `RouteDecision` 目前**没有** per-decision MTU 字段；fork 的重载能力在
  `Route.ExplicitMTU()`，但值来自全局 `routeMTU()`。

### 3.2 缺口

1. 没有“按链路声明路径预算”的配置入口；
2. 预算没有随 gossip 传播，路由无法知道整条路径的最小承载能力；
3. 没有把预算传递到 RouteDecision / Route 的链路；
4. `legOversize` 以 1472 为界，对“帧 ≤1472 但路径 < 该帧”的黑洞完全盲区；
5. 没有外层数据报实际尺寸/分片的可观测指标（§8 明确要求）；
6. 中转快路径没有尺寸闸门，也没有“超限时退回 netstack 走分片”的通道；
7. 中转节点不感知自己下一跳路径的预算，源端与中转端的拓扑视图不一致时
   没有任何兜底。

---

## 4. 单阶段目标架构

### 4.1 数据流

```
proxy.path-mtu = M（操作员声明，0=未声明）
      │ p2p 建链时写入
      ▼
LinkNIC.LegMTU ──┬──► 本端 LSA 的 GossipLink.LegMTU ──► LSA 洪泛全簇
                 │                                            │
                 └──────────► buildTopologyGraph ◄────────────┘
                                   │ 每条边带 LegMTU
                                   ▼
                        Dijkstra: pathMTU = min(沿途各边)
                                   │（滞回保留旧路径时同样重算）
                                   ▼
              ┌────────────────────┴────────────────────┐
              ▼ 源端（主路径）                          ▼ 中转端（兜底）
   SelectedRoute.LegMTU                       rt.bestPaths[target].PathMTU
   InnerMTU = clamp(pathMTU-91, 576, 1400)    （本节点到自己下一跳的路径预算）
              │                                          │
   RouteDecision.InnerMTU（fork）              快路径尺寸闸门：
              │                                frame > innerBudget ?
   route MTU → MSS / 内层分片                    ├─ 否 → 原样快转（零开销）
   （本机发起与转发均生效）                       └─ 是 → 退回 netstack →
                                                  同一 RouteDecision.InnerMTU →
                                                  fork 内层分片（复用同一分片器）
```

一句话：**每条链路由发送端声明承载能力，全簇经 gossip 获知，源端按到目标的
路径最小预算一次性钳制内层；中转节点在各跳再核对一次自己的下一跳预算，
只有超限才退回 netstack 用同一套内层分片器兜底。未声明/宽路径行为不变。**

### 4.2 预算值来源与信任模型

- **来源**：仍由各节点按链路声明（配置项），因为“真实路径 MTU”没有无侵入的
  自动测量手段；主动探测见 §11。声明值即该链路发送方向的权威值。
- **配置落点**：与 `p2p-udp` 并列的代理级字段
  `path-mtu`（yaml/json 同名，Go 字段 `Proxy.PathMTU *int`，缺省/0=未声明）。
  一条代理对应一条链路，所以“代理级”即“链路级”，不需要新增全局配置。
- **为什么只声明一处而不是只声明 UDP leg**：声明描述的是**这条链路下的
  underlay 路径**能承载多大 IP 报文；UDP leg 只是这条路径上唯一真正落网线的
  载体。一个值同时覆盖 leg 数据报（mesh 帧与 IPIP 外层）和未来的 TCP MSS，
  不存在“UDP 一个值、TCP 另一个值”。
- **权威性**：每个节点只声明**自己出向**链路的预算；LSA 原样洪泛，接收方按
  origin 信任其自报值。不采用对端代报，避免方向混淆。
- **未声明**（0/缺省/旧节点）：视为“无额外钳制”，即 1400 基线行为；不做保守
  猜测，避免旧节点被误降速。
- **门控**：新增能力名 `mtu-budget` 仅用于可观测/未来语义扩展；路由对任意非 0
  声明值直接采信（字段自描述、来源单跳权威）。未宣告能力的节点不发送该值。

### 4.3 协议扩展（后向兼容，不升大版本）

- `GossipLink` 增加可选字段（`mesh/topology.go:112-125`）：
  `LegMTU uint16 \`json:"legMtu,omitempty"\``，0/缺省表示未声明；
- `GossipInfo.Capabilities` 增加常量 `CapabilityMTUBudget = "mtu-budget"`
  （已有 `CapabilityStripe` 先例，`mesh/topology.go:184-199`）；
- 可选字段对旧节点透明（JSON 忽略），洪泛原样转发不会丢失；
- 不需升 `P2PProtocolVersion`（当前 11，`mesh/topology.go:169-175`）。
- 本端 LSA 构造时，从每个直连 `LinkNIC.LegMTU` 填入对应 `GossipLink.LegMTU`。

### 4.4 拓扑图与路径 min

1. `LinkQualityInfo` 增加 `LegMTU uint16`（`mesh/mesh.go:3237-3247`）；
2. `buildTopologyGraph` 填值：
   - 本端直连边：取 `peer.Sender.GetLinkNIC().LegMTU`；
   - 中继边：取 `NodeLSA.Neighbors[].Links[].LegMTU`（`mesh.go:3319-3355`）；
3. Dijkstra（`mesh.go:3417-3507`）在 `nodeInfo`/`dijkstraResult` 增加 `pathMTU`：
   `newPathMTU = min(currentPathMTU, bestLink.LegMTU)`，其中 0 视为无约束；
4. 滞回保留旧路径时（`applyHysteresis`，`mesh.go:3540-3570`），必须按当前图用
   `pathMinMTU(source, graph, oldPath.Path)` 重算，不能沿用旧值（与 `pathCost`
   同样的理由：路径可能在保留期内变窄）；
5. `NextHopLink` 扩展返回 `pathMTU`（或新增 `NextHopLinkBudget`），供选路层使用。

### 4.5 路由决策与 fork

**主仓**

1. `SelectRouteResult` 增加 `LegMTU uint16`（`mesh/route_selector.go:22-31`）；
2. `netstack.go:491/517` 取 `NextHopLink` 的 pathMTU 填入结果；
3. RouteSelector 分支 2/3（`route_selector.go:154-169`）设置
   `decision.InnerMTU = InnerBudgetForPath(r.LegMTU)`，保持 `MeshEgress: true`；
4. V2 直连路由（`netstack.go:291` `CreateV2RouteFunc`）按该代理直连 LinkNIC 的
   `LegMTU` 填 `InnerMTU`（直连无多跳，直接取本链路边值）；
5. 共享换算函数放在 `mesh`（或 `config`）：
   `func InnerBudgetForPath(m uint16) uint32`，0/≥1492 → 1400。
6. `RouteSelector` 在**每个节点**（含中转）都会运行，所以兜底层不需要新代码：
   中转节点从 `NextHopLink(targetNodeID)` 拿到本节点视角的 pathMTU，同样填
   `InnerMTU`，fork 在写出时切内层（§4.10.2）。

**fork（最小改动）**

1. `RouteDecision` 增加 `InnerMTU uint32`（`gvisor-fork/pkg/tcpip/stack/stack.go:73`）；
2. `routeMTU(decision)` 优先返回 `decision.InnerMTU`：

```go
func (s *Stack) routeMTU(decision RouteDecision) uint32 {
    if decision.InnerMTU != 0 && (decision.MeshEgress || decision.NeedIPIP) {
        return decision.InnerMTU
    }
    if decision.MeshEgress || decision.NeedIPIP {
        return s.ipipInnerMTU
    }
    return 0
}
```

3. 路由创建点无需改动：`stack.go:1915/2176` 已传 `routeMTU(decision)`；
   写路径 `ipv4.go:628`、IPIP `ipv4.go:1044` 已消费 `ExplicitMTU/route.MTU()`，
   本机发起与转发均自动生效。

### 4.6 UDP leg 发送路径（记账，不做事后分片）

- 活跃/被动两侧建 leg 时，从各自代理条目取声明值 `M`：
  `newUDPLegTransport(base, active, legSecret, peerIP, declaredM)`
  （`p2p/p2p.go:1834` 被动、`p2p/p2p.go:2258` 主动）；
- per-leg 上限 `maxDgram = M - 28`（无声明时沿用 1472）；
- `writeLeg`（`p2p/udp_leg_transport.go:255-266`）用该 leg 的 `maxDgram` 判定：
  - 超限只计数+日志，**不截断、不改道、不重封装**（维持“失败自然暴露”原则）；
  - 正常应恒为 0：路由层已把内层钳到预算，帧不应超过 `maxDgram`。
- `legFragmentLimit` 保留为默认常量供未声明链路使用。

### 4.7 TUN / OS 边界

- **不改** `tun.OverlayMTU`（保持 1400）：TUN 是入口，netstack 在 egress 路由处
  按路径预算把内层包分片/降 MSS，符合“只在过窄路径钳制/分片”。
  （overlay TUN 属 mesh 自有领地、允许改，但问题不在 TUN，本期不动。）
- **不改**物理网卡/系统 MTU；OS 级红线不动。
- 内层分片发生在 mesh 自有 netstack 内，分片后各片都 ≤ 预算，逐片封装成独立
  leg 数据报；对端在内层重组。这不是外层 IP 分片，不触发中间设备丢非首片。

### 4.8 方向性与多跳

> **2026-11-30 修正**：本节原“按发送方向各声明一次”的表述被实测证伪——被动侧不会
> 自动获得声明。正确模型是“leg 预算是物理链路的无向属性”，详见 **§4.11**。

- **预算粒度**：一条物理链路只应有一个有效预算 `M = min_nonzero(两端声明)`，
  两个方向共用；
- **多跳**：路径 min 覆盖“沿途任一窄链路”，包括不在本端出口的中间窄段；
  这是本方案相对“仅本端静态钳制”的核心收益。
- **对称性**：不假设两条不同物理路径对称；但**同一条 leg 的两个方向对称**，
  由 §4.11 的无向合并保证被动端与第三方都算对。

### 4.9 默认不变式

```
M = pathMTU（0=未声明）
if M == 0 || M >= 1492:  innerBudget = 1400（与今天逐字节一致）
else:                    innerBudget = clamp(M-91, 576, 1400)
```

- 未声明/旧节点/宽路径：1472 阈值、1400 内层、1360 MSS 不变；
- 只有全簇链路都“声明且可算”的路径才降预算，且只降该路径。

### 4.10 两层分片：源端主路径 + 中转兜底

#### 4.10.1 为什么必须有兜底层

- 选路是**逐跳、各节点自行计算**的（否决源路由，理由见 4.10.6）：每个节点用
  自己的拓扑视图跑 Dijkstra，LSA 收敛时序、链路质量变化都会让两端的“路径 min”
  短暂不一致；
- 源端按自己视图钳制后，中转到下一跳的实际路径仍可能更窄（源端看到 A→B→Z
  预算 1500，B 的视图却是 B→C→Z，C 段只有 1288）；
- 旧节点未升级时根本不带 `InnerMTU`；
- 所以“源端一次钳死”不成立，中转必须在自己选定的下一跳上再核对一次。

#### 4.10.2 兜底的触发点

中转快路径 `tryTransitFastPath`（`mesh/mesh.go:1372-1423`）在 TTL/校验和
处理之前加一道**尺寸闸门**：

```go
// bp 来自 rt.bestPaths[target]，与慢路径共用同一份 Dijkstra 结果
innerLen := len(frame)
if frame[9] == 4 {            // IPIP 外层：扣掉外层头，比较的是内层负载
    innerLen -= ihl
}
if bp.PathMTU != 0 && innerLen > int(InnerBudgetForPath(bp.PathMTU)) {
    atomic.AddUint64(&m.transitMTUBypass, 1)
    if frame[9] == 4 {        // 外层永不切分：剥壳后把内层注入 netstack
        atomic.AddUint64(&m.transitIpipReframe, 1)
        linkNIC.InjectInboundOwned(copy(Decapsulate(frame)), func() {})
        return true
    }
    return false // 普通内层：退回 netstack，由 fork 分内层
}
```

- 比较用**内层长度**而非整帧：IPIP 外层天然多 20B，若直接拿整帧比会把
  “恰好装得下”的外层也误退回，平白多一次剥壳重封与可能的 egress 重选；
- 不超限：原样快转，行为与今天逐字节一致，零额外分配；
- 超限：普通内层退回 netstack；IPIP 外层剥壳后注入内层，两条路径最终都交给
  fork 的同一套内层分片逻辑。此时 `RouteSelector` 用**本节点到目标 owner 的
  路径 min** 填 `RouteDecision.InnerMTU`，fork 在写出前按预算切内层
  （`ipv4.go:628` 写路径 / `ipv4.go:1044` IPIP 转发路径）；
- 切出的每个内层分片各自封装成独立 leg 数据报（≤ 预算），对端按内层 ID
  重组。**分片动作全部在 fork 里，mesh 层没有任何切片代码。**

#### 4.10.3 IPIP 外层：永远不切，兜底只能“剥壳”

外层帧是所有设计的禁区：

- 隧道终点是 decap-before-reassembly（`ipip_tunnel.go:36-70` 按外层 dst 匹配
  本地 EIP），外层一旦被 IP 分片，非首片没有内层头，整包直接废掉；
- fork 已明确 `IsMeshOuter` 豁免显式 MTU（`ipv4.go:628`），IPIP 转发/发起路径
  都是**先切内层再封装**（`ipv4.go:1044`、`ipv4.go:1160`）。

因此中转节点遇到超预算的 IPIP 帧（proto=4、outer dst 是别的节点 EIP）时，
唯一合法动作是**剥壳后交给同一套内层封装/分片逻辑**：

1. `mesh.Decapsulate`（`mesh/ipip.go:167`）剥掉外层 20B；
2. 把内层注入 Link NIC（**不是 TUN**，`netstack.go:940-978` 的 SNAT 只匹配
   `InputInterface: "tun"`，所以不会二次 SNAT，内层源 IP 保持客户端 VIP）；
3. netstack 按内层 dst 重新选 egress（branch 3），走 `forwardWithIPIPEncapsulation`，
   由 fork 按本跳预算切内层，每个分片各自加一个新外层（outer dst 仍是 egress EIP）；
4. 每个新外层都是原子报文，尺寸 ≤ 下一跳预算。

这与源端主分片调用的是**同一个 `handleFragments` + `newIPIPOuterPacket`**，
不存在第二套实现。兜底路径的两个可接受代价：

- 内层 TTL 多减 1（中转注入被当作一次转发）；外层 TTL 因重新封装回到 64，
  环路仍由内层 TTL 兜底；
- egress 可能按本节点视角重选（sticky `(src,target)` 会尽量保持稳定）。

#### 4.10.4 内层已经是分片时怎么办

- **正常路径不存在这个场景**：patch #15 在 `HandlePacket` / `handleLocalPacket`
  的路由之前先 `reassembleFragment`（`ipv4.go:1229-1237`、`1300-1308`），
  所以进入任何封装点的都是**完整报文**；
- **兜底路径**：剥壳注入的内层若本身是分片，同样先走 patch #15 重组，
  凑齐完整报文后再按本跳预算切分——复用的还是同一段重组代码；
- **明确不做“对分片再切片”**：IPv4 允许分片的分片，但必须重写
  offset/MF/ID 链；gvisor 的 `handleFragments` 是按整包设计的，硬切会产出
  语义错误的分片链。本设计宁可等重组、或重组超时丢包计数，也不写第二套
  “分片再分片”逻辑；
- 兄弟分片丢失导致长期凑不齐时，按现有重组超时丢弃并计数，即正常 UDP 语义。

#### 4.10.5 两层与 leg 记账的边界

- 两层都只保证“**内层** ≤ 预算”；leg 侧 `legOversize` 保留为不变式告警：
  两层生效后应恒 0，非 0 说明某处漏配或有新 bug，不参与选路、不做截断；
- `legOversize` 的阈值也要从固定 1472 改为“本 leg 声明预算 - 28”
  （未声明时仍 1472），否则窄链路会继续盲区。

#### 4.10.6 为什么不用源路由

把“要走的节点序列”塞进帧、每跳校验并强行走源端路径，看似能一次解决，
但代价是：改转发平面、每跳多一层校验、与多 owner/自愈/滞回全部冲突，
且源端视图一旦过期反而制造环路。逐跳选路 + 中转兜底以极小改动拿到同样效果，
故维持现状选路不变。

### 4.11 方向性缺口与“无向链路预算”修正（2026-11-30 实机验证发现）

#### 4.11.1 实测暴露的问题

按 §4.8“方向性”实现后，只有**声明方自己发出**的方向被钳制。四节点实测：

| 方向 | 走哪条 leg | pathMTU | 50MB 实测 |
|---|---|---|---|
| mb → vm（mb 发出，已声明 QG_P2P=1280） | mb 主动 QG_P2P | 1280 / inner 1189 | **10.2s ≈ 5.1MB/s** |
| vm → mb（经 qg 进 mb，qg 侧为被动 leg） | qg 被动继承 mb 的 QG_P2P 反向 | **0 / inner 1400** | **30.8s ≈ 1.7MB/s** |

qg 的 `/api/p2p` 显示：到 mb 有两条 —— `id=10`（`transport=udp`，`proxyName` 为空，
被动继承）与 `id=11`（`MB_HT`，主动 TCP）。批量数据实测走的是 `id=10` 这条
**被动 UDP leg**：`legOut` 由 1918 涨到 75361（≈73k 帧，对应 50MB）。
`peerSender.GetLegMTU()` 对被动 peer 恒返回 0（`p2p/p2p.go:390`，
“Only the active side owns a proxy config”），因此：

- qg 自己发出的方向按 1400 内层 → 外层 ~1440 > 办公线路 1300 → 依赖 OS 分片，
  吞吐掉到 1.7MB/s；
- qg 在 gossip 里把该边报成 `LegMTU=0`，于是**第三方 vm 的 `vm→mb` 路径 min
  也=0**（`vm` 的 `bestPath→mb` `pathMTU=0`），整条回程链都失去钳制。

这与用户预期“只对 UDP leg 声明一次即可”不符：当前一条声明只覆盖了一个方向。

#### 4.11.2 修正：leg 预算是物理链路的无向属性

一条 underlay 路径的 MTU 是物理属性，天然对称；不应按发送方向各声明一次。
修正模型（替换 §4.8 的“方向性”表述）：

1. **无向合并**：拓扑图里一对节点 `(A,B)` 的链路预算
   `M(A,B) = min_nonzero( A声明的M , B声明的M )`；两端都没声明则 0（无约束）。
   实现上在构图/取边时对 `Edges[A][B]` 与 `Edges[B][A]` 合并，0 不参与 min。
2. **被动端继承**：`LinkNIC` 的发送预算取“无向合并值”，而不是只取本端
   `sender.GetLegMTU()`。这样 qg 向 mb 发送也按 1280/1189 钳制。
3. **gossip 依旧只报自己知道的声明**：不需要新增协议字段。每个 origin 报自己
   端点方向的声明；接收方在构图时对同一对节点做无向合并，第三方（vm）自然算出
   `vm→mb` 的路径 min=1280。语义仍是“origin 是其声明的唯一权威”，只是把“同一
   物理链路的另一端声明”也视为有效证据。
4. **优先级**：本地声明与对端声明冲突时取较小者（保守，宁可分片不漏）。
   仅一端声明时直接采用该值。

#### 4.11.3 改动面（已落地，v0.6.0）

- `mesh/mesh.go`：新增 `TopologyGraph.normaliseUndirectedLegMTU()`，在
  `buildTopologyGraph` 末尾（两侧边写入完成后）对每个无序节点对做一次
  `min_nonzero(Edges[A][B], Edges[B][A])`，并把合并值**回填到两个方向的所有边**。
  `0` 不参与 min；两端都 0 时保持无约束。
- 数据面无需改 `LinkNIC.LegMTU()`：路由、快路径闸门（`bp.PathMTU`）、选路
  （`SelectRouteResult.LegMTU` → fork `RouteDecision.InnerMTU`）都从路由表/拓扑图
  取 `PathMTU`，图合并后自然拿到 1280。`LinkNIC.LegMTU()` 仍返回本端 sender 活值，
  保证“本端改小立即生效”；被动端为 0 时不再靠它兜底，而是靠构图合并。
- gossip 协议不变：各 origin 仍只报自己端点方向的声明；每跳各自构图时合并，
  第三方（vm）用一阶 gossip 即可算出 `vm→mb` 路径 min=1280。
- `p2p/udp_leg_transport.go` + `p2p/p2p.go`：**被动 leg 诊断值继承**。被动 leg
  构造时没有本地代理配置，`declaredMTU=0`；`handleGossip` 从对端自身 LSA
  （`Hop==0`）中指向本节点的邻居边取该链路声明值（多条取最小非零），经
  `SetDeclaredMTU` 原子写入（`declaredMTU` 改为 `atomic.Uint32`，读写跨 gossip/
  写循环两个 goroutine）。这只修正 `legOversize` 的诊断预算（1280→1252），
  不改变路由钳制；gossip 的“origin 唯一权威”不变——被动端不上报继承值，
  只在本地使用。
- 单测：`TestNormaliseUndirectedLegMTU`（一端声明/两端冲突/两端皆无）与
  `TestDijkstraPathMTUInheritsReverseDeclaration`（qg 本端未声明、仅 mb 反向声明时，
  vm 经 qg 到 mb 得到 1280）；`TestPeerDeclaredLinkMTU`（只认 hop 0、只匹配本节点、
  最小非零）、`TestUDPLegInheritsDeclaredMTU`（0→1472、1280→1252、0 不覆盖）。

#### 4.11.4 与 4.8 的关系

§4.8 的“多跳覆盖沿途窄链”“回程由回程方向节点声明覆盖”仍成立；**删除**“按发送
方向各声明一次、天然对齐”的表述——实测证明被动侧不会自动获得声明，必须做无向合并。

#### 4.11.5 复测结论与 MSS 消费链核对（2026-11-30）

- 路径预算：合并后 `/api/mesh` bestPaths 在 mb/qg/qgw/vm 一致显示走向 mb 的路径
  `pathMTU=1280`、`innerBudget=1189`（vm→mb、qg→mb 均由 0 变为 1280）。
- 反向 50MB 复测（vm 工作站内置 SSH → mb，同窗口交替 3 轮）：28.1s / 48.9s / 36.1s，
  与本修正前 30.8s 区间重叠、方差大，不能据此判定钳制是否在源端生效；按用户决策
  不再复测吞吐，改为定向核对 MSS 消费链。
- **MSS 消费链已核对（v0.6.2）**，两个方向都拿到 1189：
  1. 选路：`route_selector.go:158-176` 对任何 LinkNIC 出口都置
     `MeshEgress=true`、`InnerMTU=InnerBudgetForPath(LegMTU)`（1280→1189）；
     branch 2（mesh 前缀）不依赖 `src`，`SelectRoute` 直接取
     `nextHopLinkBudget(target).PathMTU`（无向合并后的图），因此**被动接受端
     算出的预算与发起端一致**。
  2. fork 路由：`stack.go:1924/2185` 把 `s.routeMTU(decision)` 传给 `makeRoute`
     → `Route.mtu`；`MTU()`/`ExplicitMTU()` 返回 1189/非零。
  3. 主动连接：`connect.go:562` 用 `ep.route` 的
     `calculateAdvertisedMSS` → `advertisedMSS(1189, true, 0)` = 1189−20−20 = **1149**。
  4. 被动接受：`accept.go:193-206` 的 `FindRoute(NICID, SYN.dst, SYN.src)` 同样走
     RouteSelector（`remoteAddr`=对端 mesh IP → branch 2），SYN-ACK 的
     `amss`/`MSS` 也是 **1149**；SYN cookie 路径 `accept.go:502-520` 相同。
  5. 写路径：`ipv4.go:628-630` 用同一 `ExplicitMTU()` 收紧分片预算，UDP/ICMP 与
     转发包也在 1189 内切分，IPIP 外层（`IsMeshOuter`）豁免。
  结论：由于 TCP 的发送 MSS 取对端通告值，mb 的 SYN-ACK（1149）约束 vm→mb 上行，
  vm 的 SYN（1149）约束 mb→vm 下行，双向都在办公线路预算内，无需按方向配置第二
  个值。回归单测 `mesh/route_selector_inner_mtu_test.go`
  （`TestRouteSelectorInnerMTUBudget`）锁定 1280→1189 / 未声明与宽路径→1400 /
  IPIP 分支同值；fork 侧 `TestAdvertisedMSS` 锁定 1189→1149、1400→1360。
- 被动 leg `declaredMTU` 继承（§4.11.3）只让 `legOversize` 诊断预算变准；诊断口径
  以 `declaredMTU=1280 / maxDgram=1252` 为准。
- 残留可选项（非阻塞）：若后续仍观察到反向慢速，优先看 `transitMTUBypass/
  transitIpipReframe/legOversize` 计数与 OS 侧 TCP 路径（系统 sshd 经 TUN）的
  DF 分片行为，而不是重复全量测速。

---

## 5. 与初稿 A′ 的关系

- 初稿 A′（本端静态钳制、仅覆盖本端出口）**不再作为独立阶段**；
- 其中仍然有效的部分全部并入本方案：配置字段、`RouteDecision.InnerMTU` 链路、
  UDP leg 记账、可观测指标、验证方法；
- 删除的是“先只做本地、再演进 gossip”的过渡安排，避免二次改协议与双真源。

---

## 6. 可观测性（§8 强制要求）

| 指标 | 含义 | 用途 |
|---|---|---|
| `edgeLegMTU{from,to}` | gossip/拓扑中每条边声明的预算（0=未声明） | 确认全网声明生效 |
| `pathLegMTU{dst}` | 当前选路路径的 min 预算 | 与 route MTU 对账 |
| `legDeclaredMTU` | 该 leg 声明值 | 确认配置生效 |
| `legInnerBudget` | 推导出的内层预算 | 与 route MTU 对账 |
| `legMaxDgram` | 观测到的最大 leg 数据报 | 验证 ≤ 声明 M |
| `legOversize` | 超过 leg `maxDgram` 的帧数 | 根治后应恒 0 |
| `legOverBudget` | 帧 ≤1472 但 > 本 leg `maxDgram` 的数量 | 定位“声明值与实际不符” |
| `legFragHint` | 外层疑似被 IP 分片的迹象（接收侧辅助） | 实锤其他窄路径 |
| `transitMTUBypass` | 快路径因超预算退回 netstack 的帧数 | 兜底层触发频率 |
| `transitIpipReframe` | 中转超预算 IPIP 帧剥壳重封的帧数 | 验证 IPIP 兜底生效 |
| `transitMTUDrop` | 兜底后仍无法处理（如重组超时）而丢弃的帧数 | 异常告警，正常应极低 |

落地状态（2026-12-01）：`legOversize` 已通过 `Peer` 快照暴露在 `/api/mesh` 的
`peers[].legOversize`，代理 runtime（`p2pRuntimeByProxy`）同时输出 `legDrops`/`legOversize`；
其余 `legMaxDgram/legOverBudget/legFragHint` 仍为设计预留，尚未实现计数。

日志（首条 + 每 1000 条）：选路命中窄路径时 info 一次
`[ROUTE] dst=... pathMTU=1280 innerBudget=1189 via=...`；leg 建立时
`[UDP-LEG] peer=mb declaredMTU=1280 maxDgram=1252`。

控制台（可与第二份“链路状态控制台适配”文档合并）：链路表格展示
`声明预算 / 路径 min / 最近最大数据报`。

---

## 7. 验证方法

### 7.1 单测

- `config`：`LegMTU/InnerBudget` 边界（0、575、576、1280、1288、1491、1492、1500、1501）。
- `mesh`：Dijkstra 路径 min（单跳、多跳、含未声明边、0 视为无约束）；滞回重算；
  RouteSelector 分支 2/3 与 V2 的 `InnerMTU`；`tryTransitFastPath` 闸门
  （不超限零开销、超限返回 false 且计数、`PathMTU=0` 不拦）；
  **IPIP 超预算帧剥壳兜底**（`TestTransitFastPathMTUGateIPIPReframe`：外层不外发、
  注入的是内层、`transitMTUBypass/transitIpipReframe` 各 +1、release 恰一次）。
- `p2p`：`writeLeg` 按 per-leg `maxDgram` 计数；默认 1472 不变。
- `mesh`（集装箱成）：超预算 IPIP 帧剥壳后注入的是内层而非外层；内层分片
  注入后由 patch #15 重组；重组超时计数 `transitMTUDrop`。
- fork：`routeMTU` 优先 `decision.InnerMTU`；MSS 由 `ExplicitMTU` 推导
  （锁定 1400→1360、1189→1149）。

### 7.2 尺寸实锤（办公线路）

1. 生效前：抓包确认 UDP leg 出现 IP 分片（1471/1491 > 1288）；
2. 全簇升级 + 声明 `path-mtu: 1280` 后：确认 leg 数据报最大 ≤1280、无 IP 分片、
   `legOversize/legOverBudget = 0`；
3. 三方路径实测：源端 A、窄口中转 B（办公线路）、目标 C，确认
   `transitMTUBypass` 计数增长而 `legOversize` 保持 0；
4. 保留 DF 探针脚本与输出归档。

### 7.3 端到端

- TLS 握手：经该链路访问公网 HTTPS，确认证书/大段握手不再卡死；
- 大上传：与修复前同时段对比吞吐与失败率；
- 大 UDP / ICMP：确认不再黑洞；
- TCP 满段：确认 MSS 实际协商为 `innerBudget-40`。

### 7.4 宽路径回归

- 1500 路径（未声明链路）吞吐与今天逐字节一致；
- 交替 A/B ≥3 次取中位数，按既定 OS/mesh 同表规则报告。

### 7.5 证据归档

抓包、计数器快照、探针输出、吞吐对比表归档到 `docs/issues/` 对应记录。

### 7.6 四节点实测结果（2026-11-30，mb/qg/qgw/vm）

版本：主仓 `673807a` + 本次改动（内部版本 `v0.8.3-147-g673807a-dirty`），
fork `0a391cf`；四节点 pin 均 `succeeded`；mb en0 实测 MTU=1300。

**配置**：mb `QG_P2P` 声明 `path-mtu=1280`；其余三条腿未声明；qg 的 MB_HT
（TCP）恢复 p2p。

**路径预算（`/api/mesh` bestPaths）**：

| 节点 | 代表路径 | pathMTU | innerBudget |
|---|---|---|---|
| mb | mb→qg / mb→* | 1280 | 1189 |
| qg / qgw / vm | →mb（主动方向） | 0 | 1400 |
| vm | vm→mb（经 qg 被动 leg） | 0 | 1400 |

**50MB 传输（vm 工作站内置 SSH 到 mb，同一时段交替）**：

| 方向 | 耗时 | 吞吐 | 结论 |
|---|---|---|---|
| mb → vm（mb 发出，已钳制） | 10.2s | ≈5.1 MB/s | 完整 52428800B，无卡死 |
| vm → mb（经 qg 被动 leg 入 mb，未钳制） | 30.8s | ≈1.7 MB/s | 完整 52428800B，但慢 3× |

qg `id=10` 被动 UDP leg 在测试中 `legOut` 1918→75361、`legIn` 2233→50669，
证实双向批量都走这条办公线路 UDP leg；未钳制方向按 1400 内层发出，被 OS
按 1300 物理路径分片，吞吐下降到约 1/3。**不是黑洞（无丢包失败），但未达到
“窄口钳制”的目标**。→ 触发 §4.11 修正。

**计数器**：mb `transitFastPath` 在该测试中为 0（数据由 mb 发起或终点在 mb，
不经中转快路径）；qgw `transitMTUBypass=1`（中转兜底闸门真实触发过 1 次）。

---

## 8. 推广与回退

**一次性升级，但声明是独立动作**（不是两阶段方案，只是安全的发布顺序）：

1. 合入 fork `RouteDecision.InnerMTU`（独立 commit）+ 主仓 gossip/拓扑/选路/
   快路径闸门/IPIP 剥壳兜底/leg 记账；
2. 全簇升级。此时代码已具备能力，但所有链路 `M=0`，行为与今天完全一致（惰性）；
3. 单测 + vm 基础功能 + 宽路径回归；
4. 仅对 mb 办公线路代理声明 `path-mtu: 1280`，验证 §7.2/7.3；
5. 其他节点按需声明（出现同类卡死或已实测），不提前铺开。

**回退**

- 将声明值改回 0/删除配置即恢复 1400/1472，无需协议变更、无需回滚升级；
- fork 改动在 `InnerMTU==0` 时行为与现状一致，可单独回退。

---

## 9. 风险

| 风险 | 影响 | 缓解 |
|---|---|---|
| 声明值高于真实下界（如 1300 vs 1288） | 仍分片 | 取实测下界再留余量（建议 1280）；文档明确“不得取中值/上界” |
| 声明值过低 | 该路径吞吐下降 | 只影响被声明路径；`legMaxDgram` 观察实际余量 |
| 旧节点不声明 | 该边按无约束处理 | 全簇升级后声明；升级本身惰性无风险 |
| LSA 洪泛延迟/抖动 | 路径预算短暂不一致 | 预算随 LSA 版本收敛；下降立即生效、上升可加滞回 |
| 多 owner/路径切换 | 预算随之变化 | pathMTU 随 Dijkstra 结果重算，与选路同生命周期 |
| fork 改动引入路由回归 | 高 | `InnerMTU==0` 保持旧路径；单测锁 1400/1189 两档；先 vm |
| 中转剥壳重封改变 egress/TTL | 路由抖动、多减 1 TTL | 仅兜底路径触发；sticky 保持 egress 稳定；内层 TTL 仍限环路 |
| 快路径闸门用了与选路不一致的预算 | 该拦未拦 / 误拦 | 闸门与慢路径共用 `rt.bestPaths` 同一份 Dijkstra 结果；单测锁定 |
| 配置误填（<576 或 >1500） | 异常 MSS/无效果 | 启动校验拒绝；边界告警 |

---

## 10. 验收标准

- [ ] 评审通过单阶段方案（配置字段、gossip `LegMTU`、路径 min、fork `InnerMTU`）。
- [ ] 未声明链路的 1400/1472/1360 行为逐字节不变（单测锁定）。
- [ ] 多跳路径 min 生效：中间窄链路能被上游选路感知并钳制（单测 + vm 拓扑）。
- [ ] 办公线路声明 1280 后：抓包无 IP 分片，`legOversize/legOverBudget=0`，
       TLS 握手与大上传不再卡死。
- [ ] 1500 宽路径吞吐无回归（A/B ≥3 中位数）。
- [ ] 中转兜底生效：源端视图宽、中转下一跳窄时，`transitMTUBypass` 增长、
      帧由 fork 切内层、`legOversize` 保持 0；IPIP 场景 `transitIpipReframe` 增长
      且外层从未被分片。
- [ ] 内层分片入口先重组：对分片再切片的代码路径不存在（单测/审查锁定）。
- [ ] §6 指标可在日志/控制台读取，能用于后续窄路径实锤。

---

## 11. 待决问题（需用户确认）

1. **预算值来源**：本期是否只接受“逐链路声明”（推荐，无探针风险、一次到位），
   把“自动 DF 探测”作为后续独立能力？还是要求本期就内置主动探测？
2. 办公线路声明值取 **1280**（建议，8B 余量）还是 **1288**（贴实测下界）？
   （1300 不安全，已排除。）
3. 控制台展示是否与第二份“链路状态控制台适配”文档合并实施？
4. 全簇升级窗口如何安排（一次性全升 vs 分批）？
5. IPIP 中转兜底的**重组等待**是否接受：超预算 IPIP 帧剥壳后，若内层是分片，
   等 patch #15 重组完再重封（推荐，复用现有逻辑，不做“分片再分片”）。
   替代方案是直接丢弃 + 计数（更简单，但拓扑漂移时大包会瞬断）。


---

## 12. DPLPMTUD 自动探测设计（RFC 8899 简化版，本期确认实施）

**状态**：已评审（2026-11-30 操作员拍板：自动探测为本期实施；§11.1 的"后续
独立能力"提前落地；声明机制退役为可选锚点）。
**依赖**：无（独立于 QUIC 演进方向；RFC 8899 本就适用于任意数据报协议，
含我们的 UDP leg）。

### 12.1 目标与语义

UDP leg 的路径 MTU 自动探测，消除对操作员声明的硬依赖：

| 语义 | 规则 |
|---|---|
| 声明值（若配置） | 操作员锚点：**上限**——生效预算 ≤ 声明值，高于声明值的探测跳过 |
| 未声明 | **纯自动探测**为准（初始 1200，IPv6 最小安全值） |
| 生效预算 | min(声明值(若设), 探测确认值) |
| 探测失败 | 不影响数据面（探测帧丢失即失败信号，独立于数据） |

效果：零配置自适应——路径变窄自动缩、变宽自动扩；今早黑洞类问题（路径丢
大包且 ICMP 不回）从机制上免疫。

### 12.2 状态机（每条 UDP leg）

```
confirmed = 1200（初始，IPv6 最小安全值）
probing = idle | probing{candidate, retries, deadline}
搜索策略 = 阶梯上行（1200 → 1400 → 1450 → 1500），超时回退一级并停
确认 = 对端回显探测帧 → confirmed = candidate
失败 = 超时×3 → candidate 作废，停在 confirmed，稍后（60s）以更小尺寸复探
事件 = 路由/接口/链路重建 → confirmed 重置 1200 全量重探
周期 = 600s 全量复探（RFC 8899 建议值）
```

### 12.3 帧格式（frame 包新增）

- `FramePathProbe`：{seq uint32, size uint16, padding[]}——探测帧按候选尺寸
  构造（padding 填充至目标字节数），纯 leg 层信令，不走 TUN 数据路径
- `FramePathProbeAck`：{seq, size}——对端原样回显；收到即确认对端可达该尺寸
- 未知帧类型：旧版本节点丢弃/忽略 → 探测超时 → 停留在基线 ✓ 混跑期安全降级

### 12.4 与预算消费链整合

- LinkNIC 增 `confirmedPMTU` 字段（探测状态机写入）
- 生效预算 = min(声明值(实时配置读取，已部署 v165 ✓), 确认值(探测))
- 探测值作为运行时状态，不写配置/不进 db（声明机制退役后成为唯一来源）
- **适用域**：确认值只描述 UDP 腿的数据报预算，仅当数据实际走 UDP 时生效。
  腿未激活（数据在 TCP 承载上流式分帧）时 `ConfirmedPMTU()` 必须返回 0，不参与
  min 合并。否则一个从未完成探测的腿会把 1200 基线扩散到整张拓扑的 pathMTU，
  让中转快路径对每个满尺寸帧回退 netstack（2026-12-02 edge-c 多跳冻结实锤：
  edge-a 13/13 bestPaths=1200、transitMTUBypass +15440、8 条流全部 rto-recovery）。

### 12.5 混跑期兼容

- 对端未实现 ProbeAck（v165 以下）→ 探测超时 → 该 leg 停留在基线/确认值
  ✓ 安全降级，不影响数据面
- 探测仅在两端均 v166+ 时启用：hello 握手携带能力位（版本 ≥ v166 视为支持）

### 12.6 实施切片

1. 帧类型 FramePathProbe/FramePathProbeAck（frame 包 + 单测）
2. leg 探测状态机（confirmed/probing/回退/事件重探，单测锁定）
3. 生效预算整合（LinkNIC.confirmedPMTU + LegMTU() min 语义）
4. 周期复探与事件重探接线
5. mb↔edge-a 双端实测（探测值 ~1400+ 交叉验证 DF 探测）→ 扩散

### 12.7 验收标准

- [ ] mb↔edge-a：探测确认值 ≥1400（与裸 TCP 2.8MB/s 实测一致）
- [ ] QG 办公腿：探测确认值落在 1288-1327（与今早 DF 探测交叉验证）
- [ ] 确认值生效：legOversize=0、大包无分片、无卡死
- [ ] 声明/未声明两态行为符合 §12.1 语义表
- [ ] 对端不支持 ProbeAck 时安全降级（基线保持，无数据面影响）
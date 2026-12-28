# Mesh 多 owner 选路最终结论（2026-11-25，2026-12-28 修订）

状态：已落地。质量加权 rendezvous（前缀 + 域名同构），并已加入**源 IP 维度**
（2026-11-25 第二轮，修正了第 3 节原先"不做源维度"的结论）。
2026-12-28 修订（见 §2/§3/§7 的「2026-12-28」标注）：key 改为**路由身份**、
增加成本分层与 hysteresis、DNS 缓存按 (src,domain) 隔离、明确否决 5 元组。

本文件用于终止重复讨论。下面每一条都是最终结论；如无新事实，不要重开。

## 1. 适用范围

- 只有**入口**会选 egress nodeid：`tun` 入站和代理 server 入站。
- 转发路径（mesh 中转、forwarder）**不再选 nodeid**，只按已有拓扑/规则走。
- 前缀路由（按目标 IP）与域名路由（按域名）使用**同一套算法**。

## 2. 选路算法

1. **static 独占**：存在可用 static 条目时只用 static，dynamic 不参与。
   注意：当前**节点声明产生的都是 dynamic**；static 是后续单独加控制台页面去
   支持的能力（前缀路由和域名路由都预留），不是现在就有的语义。
   —— 不要再把“节点自己的声明”说成 static。
2. **sticky**：key = `selectionKey{Src, Target}`（结构体，不是字符串拼接）：
   - **2026-12-28 修订**：`Target` 是**路由身份**，不是单 IP / 完整 qname：
     - 前缀路由：命中的规范 CIDR（`route.Prefix.String()`，如 `192.0.2.0/24`）；
     - 域名路由：trie 命中的**后缀**（如 `googlevideo.com`，取自 Lookup 的 matchLen），
       不是完整主机名。
     这样同一客户端访问同一路由项下的多个目标 IP / 多个子域名都落在同一 owner，
     不再被拆到不同 owner；`Src` 仍是**真实客户端源 IP**。
   - 5 元组不采纳（§7）：域名路由在 DNS 阶段选 owner，端口根本不可得；且按连接
     拆分会破坏主备亲和、扩大故障面。
   - **只有 IPIP 分支（非 mesh 网段的外部声明前缀，可能多 owner）才做 owner
     选路**，源维度也只在这里生效。mesh 网段前缀按构造只有一个 owner，直接取
     owner（`SelectMeshOwner`），**不选举、不进 sticky**；其它路由都是固定的，
     不存在“选 nodeid”这一步。`Src` 留空只表示“源未知”（本机自发流量/展示查询），
     不是一种选路策略。
   - 域名侧同构：`Src` 取 DNS 查询的真实源 IP（DNSHijacker 的 `remoteAddr`），
     在域名解析阶段就定下 owner。
   - TCP/UDP 共用一个 key 结构，不做 5 元组、不再按连接拆分。
   - 命中且 owner 仍可用 → 直接复用。
   - 拓扑代次（generation）变化后，不立即重选；仅当该目标**空闲超过 10 分钟**
     （`stickyRebalanceGrace`）才按新拓扑重哈希，避免活跃连接被抖断。
3. **质量加权 rendezvous**：首次选 owner 时
   `score = effCost * ln(u)`，`u = hash(src, target, owner) ∈ (0,1]`，取最大者。
   - **2026-12-28 修订（成本分层 + 容量仅在层内加权）**：
     - 先算各候选 `cost`，只有 `cost ≤ bestCost × 1.25`（`ownerCostTierRatio`）的
       dynamic owner 进入主候选层；层外只作 standby（主候选全不可用时接管）。
       cost（延迟/丢包）是体感主因，容量不能把明显更差的延迟路径"买"回主候选。
     - 层内 `effCost = cost × bestCap / capacity`；容量未知（0）在存在已测候选时
       按 `capacity = bestCap × 0.25`（`ownerUnknownCapacityPrior`）保守计权，
       保留有限探索但不再给满权重。选择概率 ∝ capacity/cost。
     - sticky  hysteresis：已选 owner 只要仍可用且 `cost ≤ bestCost × 1.5`
       （`ownerStickyKeepRatio`）就保留，避免在 1.25 边界处随测量抖动反复切换。
     - 注意：容量仍只做 owner 选择权重，不进入 SPF link cost / Dijkstra。
   - 取 cost 来源：`routeTable.bestPaths[nodeID].Cost`；缺省 `1.0`。
   - owner 集合先按 NodeID 排序，保证与 gossip 到达顺序无关。
   - **定位（2026-11-25 补充）**：同一目标由多个节点同时声明在现实中很少见；
     即使出现，也只是**主备冗余**——正常只有主节点承接，主节点失效后由备节点
     **确定性接管**，不以分担流量为目的。加权退化出的"按成本分摊"只是这种情况下的
     自然结果，不要把它当成多 owner 的主要用途。

## 3. 源 IP 维度（2026-11-25 修正为采纳；2026-12-28 补 DNS 缓存一致性）

- **(src, target) 二元组已采纳**，取代此前"不做源维度"的结论。原因：不给源维度时，
  同一目标下不同客户端/连接会被哈希到同一 owner，无法体现"主备 + 按源分散"的预期；
  且源 IP 在两个入口都是可得的真实值：
  - TUN 入口：`ipv4.forwardUnicastPacket` 的 `srcAddr` 是 **pre-SNAT** 真实客户端。
  - 代理入口：`clientAddr` 参数就是真实客户端。
  - DNS 入口：`serveLoop` 的 `remoteAddr.Addr` 就是查询方真实源 IP。
  - **2026-12-28**：DNS 缓存与挂起/回填路径必须带 src——`DNSCache` 改为按
    `(src, domain)` 隔离（LRU 有界），转发响应按匹配 waiter 的 src 各自回填；
    否则第一个查询者会把整个节点的同域名 owner 钉死，源维度名存实亡。
    共享 src（NAT/共享解析器）的固有限制如实接受，不引入 ECS。
- 统一在 gvisor fork 内实现，不分阶段绕路：
  - `stack.RouteSelector` 签名扩为 `func(src, dst tcpip.Address)`；
    新增 `Stack.FindRouteFrom(src, ...)`，原 `FindRoute` 以零源调用，行为不变。
  - `decisionForSelector` 的按 dst 缓存只对零源调用生效；带源决策不按 dst 缓存
    （转发分支本来就是 `Cacheable=false`）。
  - IPv4 转发路径传入 pre-SNAT 源；TCP connect/reroute 通过 `Endpoint.RouteSrc`
    接收代理拨号写入的真实客户端源。
- 仍**不做 5 元组**：选定 owner 后连接内稳定，端口/协议维度不参与选择。
- 不为 UDP 单独拆流程：UDP 与 TCP 共用同一个 `selectionKey`。

## 4. 兜底链路语义（用户已纠正）

- 数据面**先直接进 mesh**：若 mesh 内有该前缀/域名的路由，在 mesh 内传播直达。
  （此前能访问某目标，很可能就是因为某节点声明了到它的路由。）
- mesh 内没有路由才进入 **forwarder**，此时才匹配规则；规则不命中才 DIRECT。
- mesh 网段是 **100.0.0.0/8**（不是旧文档里的 100.64.0.0/10 之类过时说法）。

## 5. 数据结构与展示

- 多 owner（多节点声明同一前缀 / 同一域名）**全量存储**，不是"只能存一个"。
  - 域名按 `(suffix, owner)` 聚合，保留多节点同域名（`db86800`）。
- 控制台 mesh 页面里叫**"前缀路由"**（原"路由表"，`c2e2068`）。域名侧是独立的一棵树，
  两棵树，不共用一个展示。

## 6. 顺带定论的旧问题

- 反向连接落到 DIRECT：动态 MATCH 规则缺 `Enabled` 已修（`52dfcd9`）。
  排查时若仍看到 DIRECT，先确认规则确实被编译进 forwarder，并确认该目标
  在 mesh 侧是否真的没有路由（先 mesh 后 forwarder 的顺序）。
- 规则页面偶发缩成一列：已修复（提交在 `e7f3b84` 之前那批）。

## 7. 连接级负载均衡 / 5 元组：否决（2026-11-25 追加，2026-12-28 复核确认）

- **2026-12-28 复核**：用户提出选路 key 是否加入端口构成 5 元组。结论仍是**不做**：
  1) 域名路由在 DNS 解析阶段确定 owner，客户端后续连接的源端口此时不存在，5 元组
     在域名侧不可实现；
  2) 前缀路由按 (src, 命中前缀) 已保证同客户端同路由项亲和；加入端口会把同一应用
     的多个连接拆到不同 owner，与"多 owner 是主备冗余"的定位相反，且放大部分 owner
     劣化的影响面（与 §7 原否决理由一致）；
  3) 5 元组 ECMP 是 L4 路由器在无更高层亲和需求时的标准手段，适用于"同质多路径
     负载均衡"，不适用于本系统按路由项主备的语义；
  4) 若未来真出现单目标打满某 owner，仍按原结论用局部手段（static 独占/该目标单独
     分流），不全局改 key 维度。

- 现状是**目标级**分担：每个目标 IP / 域名独立选一个 owner，同一目标的所有连接固定到该 owner。
- 前提修正：多 owner 本质是**主备冗余**（正常只有主节点承接，主节点失效后备节点
  确定性接管），不是负载均衡；同目标多声明很少见，正常状态下实际接近单主。
  因此这里讨论的"分担"只在极少数重叠声明时才可能出现。
- **不做连接级（5 元组）分担**：收益只在单目标热点；代价是把同一应用的多个连接拆到
  不同出口，路径质量差异会让部分连接变慢，且任一 owner 劣化都会命中一部分新连接，故障面变大。
- 真出现单目标打满某 owner 时，用**局部手段**（static 独占 / 对该目标单独分流），
  不要全局改 key 维度。
- 若未来要重开：先拿出“某 owner 被单目标打满”的实测证据，再讨论。

## 8. 关键代码/常量

| 位置 | 说明 |
|---|---|
| `mesh/mesh.go` `selectEgressNodeID` | 前缀选路（static → sticky → 加权），带 src |
| `mesh/mesh.go` `selectEgressNodeIDForDomain` | 域名选路（同构），src = DNS 查询源 |
| `mesh/mesh.go` `selectionKey` / `makeSelectionKey` | sticky key 结构体 `{Src, Target}` |
| `mesh/mesh.go` `pickWeightedOwner` / `unitHash` | 加权 rendezvous，hash(src,target,owner) |
| `mesh/netstack.go` `selectRouteFunc` | 仅 IPIP 分支选 owner 并传 src；mesh 前缀直接取唯一 owner |
| `mesh/mesh.go` `SelectMeshOwner` | mesh 前缀取唯一 owner，不选举、不进 sticky |
| `mesh/netstack.go` `NetDialWithModeB` | 代理拨号写入 `Endpoint.RouteSrc` |
| `mesh/dns.go` `processQuery` | 把 DNS 查询源传给 `ResolveDomainSubnet` |
| fork `stack.FindRouteFrom` / `RouteSelector(src,dst)` | 源感知选路入口 |
| fork `ipv4.forwardUnicastPacket` | 转发传入 pre-SNAT 源 |
| `mesh/sticky_lru.go` `stickyRebalanceGrace` | 10 分钟空闲宽限 |
| `mesh/sticky_lru.go` `stickyLRUMax` | 粘性表容量 |

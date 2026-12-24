# Mesh Gossip Phase 2：建链摘要同步（DBD/LSR 式 bootstrap）

| | |
|---|---|
| 版本 | v0.1（待评审） |
| 状态 | 设计草案，未实施 |
| 日期 | 2026-12-24 |
| 关联 | `docs/plans/mesh-gossip-flooding-v2-design.md`（Phase 1 增量洪泛）；`docs/plans/mesh-link-state-console-adaptation.md` |
| 前置 | Phase 1 已上线：周期 60s 增量洪泛 + Digests + `FrameGossipPull` 已就位 |

## 1. 问题与现状

当前建链（OPEN/bootstrap）路径：

```
p2p.runSession()
  → broadcastGossipToPeer(peer)
    → mesh.BuildGossipInfo()        // 自身 LSA + GetLSAs() 全部 LSA
```

即**每条链路重连都会收到一份全量真实 LSDB**。接收端按 `(type, origin, version)` 去重，所以不会重复计算拓扑，但：

- 同一对节点有多条链路时，每条链路都会各收一份全量；
- 节点数增长时，建链帧大小 O(N)；
- 现有文档把该行为描述为“与 OSPF 一致”，**不准确**：OSPF 邻接建立是 DBD（LSA 头部/摘要）交换 + LSR/LSU 按需拉取，不是直接推全量 LSDB。

Phase 1 已经具备对账能力：每帧携带 `Digests`（版本向量），缺口用 `FrameGossipPull`（LSR）拉取。因此建链全量对支持增量的对端是**冗余的**。

## 2. 决策（ADR）

**对声明了 `gossip-incremental-v1` 的对端，建链 bootstrap 不再发送全量 LSDB，只发送：**

1. 自身 LSA（`ClaimedSubnets` 中仅 own）
2. 完整 `Digests` 版本向量
3. `CertDigests`（证书按需拉取，维持现状）
4. `Rosters`、`Policies`（体量小、信任面，保持全量）
5. Capabilities / MinVersion / Seq / FriendlyName

对端收到后对比 `Digests` 与本端 LSDB：

- 对端缺失或版本更旧的 LSA → 发 `FrameGossipPull` 拉取（LSU 式补齐）
- 本端缺失或版本更旧的 LSA → 本端在对端 bootstrap 的 `Digests` 中同样会发现，双方各自拉取
- 双方并发拉取是允许的；`HandleGossipPull` 幂等

即采用 **OSPF DBD → LSR → LSU** 的同构流程，而不是“建链推全量”。

### 2.1 兼容路径（当前机群已无老端）

当前机群（v155+）全部声明 `gossip-incremental-v1`，因此 Phase 2 实施**直接把该能力作为硬前提**：

- capable 对端 → digest bootstrap（§2）
- 非 capable 对端 → **告警并拒绝该 P2P mesh 会话**（不注册为 mesh peer、不建立/关闭会话）。P2P 会话只承载 gossip/信令/mesh 包，没有拓扑就没有用途；底层代理配置仍可按 v1 普通代理使用，与 P2P 会话无关。
- **这不是兼容，是 fail-fast 护栏**：非 capable 节点不参与 mesh 拓扑；为避免“我能路由到它、它不能路由到我”的半双工拓扑，接收侧也应忽略它的 LSA。若未来真要兼容，只能保留 full fallback，与硬切冲突。

**硬切的边界：只停发全量，不拒收全量。**

- 当前 v155/v153 节点在 `runSession` 里仍会无条件给新链路发 full bootstrap；灰度 canary 必须继续**接收 capable 对端**的 full bootstrap，否则 canary↔现网节点直接断同步。
- **接收侧永久接受 capable 对端的 full**：full bootstrap 是幂等的，接收端按版本去重 + 验签，没有拒绝的必要；保留它可以兼容回滚、旧版本、调试工具和未来实现（Postel 原则：发送保守，接收宽容）。
- 发送侧对 capable 对端从第一阶段就只发 digest bootstrap；对非 capable 对端告警并跳过该链路拓扑同步（不发 full、不发 digest）。

如果为了灰度保守，可以临时保留一个版本的发送侧 full fallback；该 fallback 不是主路径，验证一轮后删除。设计上不再为老端维护长期双路径。

### 2.2 能力检测时机（实现约束）

P2P 没有独立 hello：双方的能力集都在**第一帧 gossip** 里携带。我方 bootstrap 在这之前就发出，因此**发送侧不能依赖对端能力**：

- `MeshManager` 永远发 digest bootstrap（hard cut）
- 对端能力在第一帧 gossip 的 `recordCapabilities` 之后才可知
- `registerPeerWithMesh` 校验 `gossip-incremental-v1`；不满足 → 告警 + 拒绝该 P2P mesh 会话（fail-fast）
- 接收侧始终接受 full（现网 v155/v153 仍会发）

## 3. 时序

```
A（主动）                                              B（被动）
  |-- OPEN: own LSA + Digests + CertDigests + Roster/Policy -->|
  |<-- OPEN: own LSA + Digests + CertDigests + Roster/Policy --|
  |                                                           |
  | 比较 B.Digests vs 本地 LSDB：缺失/更旧 → LSR 列表         |
  |-- FrameGossipPull([{type,origin,version}...]) ----------->|
  |<-- FrameGossip(请求的 LSA，签名完整) ----------------------|
  |                                                           |
  |<-- FrameGossipPull([...]) --------------------------------|
  |-- FrameGossip(请求的 LSA) -------------------------------->|
  |                                                           |
  | 两边 recomputeRoutes；链路进入稳定增量洪泛                |
```

要点：

- OPEN 帧不含全量 LSDB，只有自身 LSA + 摘要；**真实 LSA 内容只按缺口传**。
- 空 LSDB 的节点：对端 `Digests` 里所有版本都是“缺失”，会拉全量——等价于全量同步，但走 LSR 路径，不需要单独的 full 分支。
- LSR 列表需要分页/上限（见 §5），避免节点数大时单帧过大。
- 证书仍走 `CertDigests` + 按需拉取；不因本变更改为全量。
- 现有 `handleDigestSync`（`mesh/mesh.go:3032`）已经实现“本端更新者推送、对端更新者拉取”，并会发 `FrameGossipPull`；Phase 2 的主要改动只是 bootstrap 帧构建分流，不需要新帧。

## 4. 正确性与安全性

- LSA 内容本身带签名（v3/v4），Digests 只是提示；拉取回来的 LSA 仍按现有 `UpdateGossip` 验签、验链、验版本，不能因为摘要来自对端就跳过验证。
- 版本比较仍按 `(type, origin, version)`；旧版本不回退，重复 LSA 幂等。
- Split horizon、自身 LSA 权威性、LSA TTL/prune 逻辑不变。
- 多链路：每条链路的 bootstrap 独立进行；接收端去重。另一条链路已同步不会抑制本链路的摘要交换，但也不会再传全量内容。
- 建链期间旧路由不清空：LSDB 只增/更新，路由在 LSA 到达后重算；不会因为摘要交换出现“先清空再重建”的黑洞窗口。

## 5. 容量与限流

- `Digests` 大小 ≈ LSA 数 × (type+origin+version)，当前 10 节点级别为百字节级；建链帧从 20KB+ 降到 ~1KB 级。
- `FrameGossipPull` 的请求列表设上限（建议 128 条/帧），超出分批；对同一 origin 的重复拉取做 1s 级去重，避免链路抖动引发 LSR 风暴。
- 拉取响应（LSU）按 LSA 逐条发送或小批打包，受现有 P2P 帧大小/队列约束。
- 监控：bootstrap 模式（digest/full）、digests 数量、pull 请求数、pull 命中率、建链到路由收敛耗时、bootstrap 字节数。

## 6. 实施切片

1. **Bootstrap 构建分流**：`broadcastGossipToPeer` 根据对端能力选择：
   - capable → 新 `BuildGossipBootstrap()`（own LSA + Digests + 信任面）
   - 非 capable → 告警并跳过该链路 LSDB 同步（不发 full/digest），拒绝该 P2P mesh 会话（底层代理配置仍可走 v1）；保守灰度可临时沿 `BuildGossipInfo()` 全量，随后删除
   - **接收侧永久接受 full bootstrap**（现网 v155/v153、回滚节点、调试工具都可能发）
2. **摘要对账接线**：确认 `UpdateGossip` 对“仅 own+Digests”的 bootstrap 帧会计算 `want` 并触发 `FrameGossipPull`；补齐缺失/更旧条目。
3. **LSR 分页/去重/限流**：`HandleGossipPull` 与请求侧加 128 条上限、1s 去重、指标。
4. **可观测性**：`[GOSSIP-BOOTSTRAP]` 日志（mode/digests/pulls/bytes/convergence）。
5. **测试**：
   - capable 对端 bootstrap 不含全量 LSA（除 own），含完整 Digests
   - 非 capable 对端：默认告警并拒绝 P2P mesh 会话（底层代理可走 v1）；若保留临时 fallback 则收全量
   - 空 LSDB 节点通过 LSR 拉到全部 LSA
   - 部分缺失/版本更旧/本地更新三种对账
   - 多链路重连：每条链路独立 bootstrap，接收端去重
   - LSR 重复/分页/限流；验签失败不回退
6. **灰度**：先在 mb/vm/qg/qgw 验证建链耗时、收敛、无黑洞；再边缘→核心。
7. **只清理发送侧 full**：
   - 接收侧永久保留 full bootstrap 兼容（幂等、验签、可兼容回滚/旧版本/调试工具）。
   - 发送侧在本次就 hard cut（capable 只发 digest；非 capable 告警并跳过 LSDB 同步）；验证稳定后删除发送侧 full fallback，不需要碰接收侧。

## 7. 明确不做

- 不改 60s 周期洪泛（Phase 1 增量）与 15s 信令帧节奏。
- 不改 per-link 信令（UDP/MESH/LaneAck）语义。
- 不改 LSA 签名、TTL/prune、owner 选择与 SPF cost。
- 不引入新的帧类型（复用 `FrameGossip` / `FrameGossipPull`）。
- 不做 LSA 内容的增量压缩（后续如需，另立设计）。

## 8. 风险

| 风险 | 影响 | 缓解 |
|---|---|---|
| 建链多一个 LSR/LSU 往返 | 路由收敛慢约 1 RTT | 当前 LSDB 小；建链期间旧路由保持，不黑洞 |
| 多节点同时重连触发 LSR 风暴 | 控制面瞬时负载 | 128 条/帧、1s 去重、分页 |
| capability 判断错误/异常节点 | 对端收不到内容 | 默认拒绝建链并告警；保守灰度可临时 full fallback |
| 摘要伪造 | 触发无效拉取 | 拉取响应验签；限流；摘要仅作提示 |
| 与 VM agent 并行开发冲突 | 代码覆盖 | 本设计只新增文档；代码阶段避开 `dialer/vless.go`、`tools/*`，push 前拉取/rebase |

## 9. 结论

- **目标态（Phase 2）**：建链只发自身 LSA + Digests，真实 LSA 按缺口拉取；与 OSPF/IS-IS 的邻接数据库同步方式一致。
- **当前机群**：已无老端，实施时把 `gossip-incremental-v1` 作为硬前提，非 capable 直接告警并拒绝 P2P mesh 会话（底层代理可走 v1），不再维护长期全量 fallback；保守灰度最多临时保留一个版本。
- **收益**：建链控制面流量从 O(N) 降到 O(变化)，多链路重连不再重复推全量；代价是建链多一个 RTT。

# Gossip 洪泛策略 v2 评估与设计（可靠链路版）

状态：评估完成，待拍板实施。前提：控制面 gossip 走可靠 TCP 帧
（frame.FrameGossip，enqueueWrite reliable）；帧结构不推倒，重构**洪泛策略与
字段生命周期**。
关联：`mesh-node-identity-pki-design.md` §7（LSDB/对账）、
`mesh-control-isolation-inflight-cap.md` §3.2（LaneAck）、
`p2p_udp_transport_design.md` §3（UDP 腿信令）。

## 0 结论摘要

GossipInfo 单载体**保留**（含 per-link 信令内嵌——零握手设计是三份设计文档的
一致契约，拆帧风险大于收益），但洪泛策略按标准链路状态协议分层重构：

| 问题 | 现状 | 目标 |
|---|---|---|
| 体量 | 单帧 8-10KB（8 节点 12 链路），质量字段占 4-5KB | 去质量后 ~2KB |
| 流量 | 每 15s 全量 LSDB 重发，O(N²) | 内容变化才发，增量 UPDATE；兜底降频 60s（可配置） |
| 版本 | 每 15s 无条件 bump + bbolt 写 | 内容变化才 bump（内容比较已有 lsaContentEqual） |
| CPU | 每 15s 全表 ECDSA 验签 + x509 解析重复 | (origin,version) 验签结果缓存 |
| 保活 | 混在 gossip 数据帧里 | 交给已有 FrameLinkPing/Pong（独立小帧） |
| TTL | 45s 与 15s 周期耦合 | 与兜底周期解耦：TTL = N×兜底周期 |

## 1 现状盘点（调研实锤）

1. **单帧构成**（broadcastGossip，mesh.go:2996-3058）：own LSA + 全 LSDB
   （split horizon）+ Digests + Rosters + Cert + per-link 信令。8 节点 12 链路
   估算 8-10KB/帧；GossipLink 满配 ~150-170B/链（srtt/loss/jitter/dropRate/
   sojournMs/retransRate/legMtu），**质量占 LSA 体量大头**。
2. **质量字段的真实消费面**：qualityLoop（10s，mesh.go:3160）只进内存
   qualityTracker；本机直连选路（linkCostForPeer）、转发门（下一跳
   LinkNIC.LegMTU）、本机拓扑图全部用 tracker/LinkNIC。**LSA 里的质量数据唯一
   价值 = 让远端节点在拓扑图上看到非直连链路质量**（lsaContentEqual 明确忽略
   质量——它不影响任何路由决策）。
3. **无条件 bump**：每 15s broadcastGossip bump（mesh.go:2994）+ 每建连
   BuildGossipInfo bump，每次同步 bbolt 写（bucket mesh_lsa_version）。
4. **每帧校验开销**：UpdateGossip 写锁内每帧 x509.Parse+Verify+sha256（cert）、
   逐 LSA ECDSA 验签——LSA 未变也每 15s 重复验。
5. **per-link 信令语义**（不可拆）：UDP 腿缺字段=peerCapable=false+withdraw
   （udp_leg.go:202-238）；MESH 腿缺字段=立即 fallback（mesh_leg_fsm.go:134-149）。
   "缺失=撤销"是协商语义本身，与可靠性无关；紧急路径已有 FrameLaneAck/
   FrameLaneGauge。FSM 另有非 gossip 状态源（Tick/ProbeAck 等）。
6. **发送侧已无扁平 Routes/DomainSuffixes**（仅 bootstrap 兼容老接收方保留）。

## 2 标准对照（可靠承载下的链路状态协议）

- **BGP over TCP**（与我们同为可靠承载的最佳对照）：OPEN 一次性协商、UPDATE
  只发增量、KEEPALIVE 19B 小帧保活、Route-Refresh 按需。**从不重发已确认状态**。
- **OSPF**：HELLO 独立小帧（10s）；LSA 只含拓扑；TE 质量 = 独立 Opaque LSA
  （可选、独立洪泛域）；刷新 30min；DBD→LSR→LSU 对账。
- 我们的现状 = **把 OPEN/UPDATE/KEEPALIVE/TE 全塞进一个 8-10KB JSON，每 15s
  全量重发**。可靠链路下这是反模式：可靠传输的意义恰恰是"确认过就不重发"。

## 3 目标架构（帧族分层，复用现有帧）

| 层 | 承载 | 频率/触发 |
|---|---|---|
| OPEN（建链） | bootstrap 帧（现 BuildGossipInfo 路径）：Capabilities/MinVersion/Seq/FriendlyName/**Cert**/**全量 LSDB+Digests**（邻接建立全量同步，与 OSPF 一致） | 每建链一次 |
| UPDATE（增量） | 仅**内容变化的 LSA**（拓扑结构，无质量字段） | 事件驱动（拓扑变化/名单变更） |
| 对账 | Digests + FrameGossipPull（已就位，S5） | 每帧携带摘要兜底 + 缺口按需拉取 |
| 保活 | FrameLinkPing/Pong（已有） | 现有节奏不变 |
| per-link 信令 | gossip 内嵌字段（UDP/Mesh/LaneAck，契约不变） | 随兜底帧 + FSM 状态变化事件触发立即单播 |
| 兜底全量 | 全量 LSDB（无质量） | 60s（可配置），兼做 LSA 刷新 |
| telemetry（质量） | **不洪泛**：远端拓扑图展示改为按需拉取（console 通道）或独立 type=0x03 telemetry LSA（二期可选） | 移出 UPDATE |

## 4 具体改动点

1. **bump 策略**：buildOwnLSA 后用 lsaContentEqual 对比上一版本，内容未变不
   bump、不写 bbolt；Topology 增加 `changedLSAs()` 供 UPDATE 路径取增量。
2. **gossipWorker 重构**：15s tick 拆为三件事——(a) pruneStaleLSAs、
   (b) per-link 信令兜底帧（小：仅 own LSA 框架+信令字段+Digests，不含全表）、
   (c) 全量兜底帧按独立周期（默认 60s，配置项 `gossip-interval`）。
   内容变化的 LSA 立即单播（事件驱动，不等兜底）。
3. **质量出 LSA**：GossipLink 发送侧不再填质量字段（wire 字段保留做接收兼容，
   老节点照收）；lsaContentEqual 不变；远端拓扑图展示降级为"结构可见、质量
   ——"（或二期 telemetry LSA）。
4. **验签/解析缓存**：Topology 增 `sigCache map[lsaKey]error`（同版本同内容
   只验一次）；setPeerCertLocked 的 x509 解析按 certDER sha256 缓存。
5. **Cert/Roster 节流**：Cert 仅 bootstrap + 版本变更帧携带；Roster 变更事件
   立即洪泛 + 兜底帧携带（已有 PublishRoster→TriggerGossip）。
6. **TTL 解耦**：LSATTL 45s → `3× 兜底周期`（默认 180s），按类型配置
   （roster 无 TTL 不变）；防复活 floor 语义不变。
7. **协议版本**：P2PProtocolVersion 11→12，Min 保持 11（混跑）；新语义仅
   新-新之间生效（对端 SupportsCapability 判定）。

## 5 混跑与风险

- **v11 老节点**：仍按 15s 全量发（含质量）——新节点照收（接收兼容不删）；
  老节点拓扑图上远端质量展示在全网升级前不受影响（它们发的质量新节点仍存）。
  新→老方向：老节点收到的 LSA 无质量字段，其拓扑图远端质量显示降级——可接受，
  升级后恢复。
- **TTL 联动是硬约束**：不联动则降频即误杀 LSA；实现上 TTL 取
  `max(45s, 3×interval)`。
- **FSM 风险最低化**：per-link 字段契约一字不动，只调兜底周期——FSM 的
  "缺失=撤销"语义在 60s 间隔下退避窗口需复核（udp_leg 的回流超时 > 60s 才安全），
  必要时兜底帧保活信令部分维持 15s、仅 LSDB 部分降频（帧分离方案备选）。
- **验证口径**：帧字节数观测（每帧长度日志/debug 指标）前后对比。

## 6 实施切片与单测

| 切片 | 内容 | 单测 |
|---|---|---|
| G1 | bump 改内容驱动 + changedLSAs + TTL 解耦（180s）+ 兜底周期配置化 | 内容不变不 bump/不写库；TTL 联动；周期配置 |
| G2 | gossipWorker 拆分：增量 UPDATE 事件驱动 + 信令兜底帧 + 全量兜底帧 | 增量只含变化 LSA；信令帧不含全表；事件立即单播 |
| G3 | 质量出 LSA（发送剔除 + 接收兼容 + 远端展示降级） | 发送 LSA 无质量字段；老格式质量照收 |
| G4 | 验签/证书解析缓存 | 同版本只验一次；缓存命中路径 |
| G5 | Cert/Roster 节流 + 协议版本 12 + 混跑验收（帧字节观测前后对比） | 节流语义；v11 对端兼容矩阵 |

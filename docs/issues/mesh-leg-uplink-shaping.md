# UDP leg → 上行整形器丢包（gg→ylaio）

## 1. 现象

gg 家宽上行约 2.4Mbps，gg→ylaio 大流量（同一 ylaio 拉包通道）稳定复现丢包：

| 状态 | 丢包 | 吞吐 |
|---|---|---|
| 未整形（v96） | 15.1%，伴随一次单向 leg 黑洞回退 | 2.43Mbps |
| 发送量自测整形（v97，9ed01a19） | 8.82% / 5.30% / 10.87%（均值 8.3%） | 2.30–2.41Mbps |

gg 侧 `UdpSndbufErrors=0`、`UdpRcvbufErrors=0`、网卡 TX errors/dropped=0、
`IpOutDiscards` 累计约 20，说明丢包发生在本机之外（上行整形器/路径），
不是 socket 或网卡溢出。反向 ylaio→gg 可达 6.6Mbps，瓶颈只在 gg 上行。

## 2. 为什么 v97 的整形修不掉

v97 的 `legPacer` 用**自己观测到的发送速率 ×1.25** 作为整形速率。
这个信号永远 ≥ 实际瓶颈：发送端只会看到自己发出去的字节，看不到被整形器
丢掉的部分。于是桶永远按“高于瓶颈”的速率补充，突发照样打到整形器队列尾部，
只能把 15% 压到 8%（突发被摊平了一点），不可能压到瓶颈以下。

这也是 `docs/issues/mesh-ssh-stall-under-bulk.md` 里 BBR 负结果的同一类错误：
拿发送侧的估计去整形，环路里没有真实投递量。

## 3. 标准做法：投递速率 + 逐包整形

分层与 Linux TSQ 一致：拥塞控制在上层算出**投递速率**，载波按它把数据包摊开。

1. **投递速率**（`p2p/lane_flow.go`）
   - 对端每 50ms 用 `FrameLaneAck` 回报累计接收字节 `rx`（走 TCP 控制面，不受 UDP 丢包影响）。
   - UDP leg 的数据写绕过 stripe lane 队列（`Send` 直接进 `writeLeg`），所以它
     单独占用保留 lane ID `laneIDUDPLeg = 0xFFFFFFFF`：`udpLegTransport.SetLegMeter`
     在数据报真正写出后计入 `legFlow.tx`、在每个入站 `FrameMeshPacket` 分发前
     计入 `legFlow.rx`，对端把 `legFlow.rx` 放进每条 LaneAck。旧对端不认识该
     ID（`flowByID` 返回 nil）直接忽略。
   - 每 200ms 算一次 `s = Δrx / Δt`，放进 10 个样本的环形窗口（≈2s）。
   - 整形速率取窗口内**最大值** `paceRate`。最大滤波是 BBR `btlBw` 的标准做法：
     按估计值发送时，投递量会重现估计值（不自我衰减）；容量真的下降时，
     旧样本最多 2s 内老化掉。
   - 不直接用 EMARate：噪声会让“按当前速率发送 → 测得略低 → 再降”的棘轮效应发生。

2. **逐包整形**（`p2p/leg_pacer.go` + `p2p/udp_leg_transport.go`）
   - `stripeTransport.updateLanePacers()` 每 200ms 把 `legFlow` 的 `paceRate`
     经 `stripeConfig.onLegPace` 下发给 UDP leg 的 `SetPaceRate`。
   - `writeLeg` 对每个 `FrameMeshPacket` 数据报单独 `take(len(dgram))`，
     所以无论上层 batch 多大，线上都是按 `paceRate` 间隔的单个数据报。
   - 桶深 = 1ms 速率，下限一个满包（1500B），上限 32KB；速率下限 64KB/s、
     上限 256MB/s。
   - 控制帧、探测帧不整形（Ping/Pong 的时序就是 RTT 和链路存活判据）。

3. **只作用于异步载波**
   - TCP 载波由内核 TSQ 整形，叠加应用层整形只会增加延迟
     （`mesh-ssh-stall-under-bulk.md` 的 −28% 结论）。
   - 因此 `SetPaceRate` 只由 UDP leg 实现，TCP lane 不实现、不受影响。

4. **开关**
   - 默认开启（每个异步载波都应整形，与 QUIC 一致）。
   - admin 开关沿用 `SetLanePacingEnabled`；A/B 可用
     `PHAETHON_LEG_PACE_OFF=1` 启动。
   - 没有投递速率样本（对端不支持 LaneAck）时速率为 0，整形自动旁路，
     与旧版本完全兼容。

## 4. 验证

- 单测：`TestLegPacerSpacesDatagrams`（40×1400B 在 300KB/s 下摊到约 182ms）、
  `TestLegPacerDoesNotCapSustainedRate`（按整形速率发送不额外等待）、
  `TestLaneFlowPaceRateWindowedMax`（窗口内保持最大值、老化后下降）、
  `TestStripeLegAckRoutesToLegFlow`（保留 ID 的 ack 只进 legFlow 并驱动
  `onLegPace`，关闭开关后速率归零）、`TestStripeLaneAckCarriesLegRx`
  （每条 LaneAck 都携带 leg 的接收计数）、`TestUDPLegMeterHooks`。
- 灰度：ylaio + gg 升到新版本，同一通道 3 轮 A/B，对比丢包与吞吐；
  无单向黑洞回退（`ForceFallback`）事件。
- 观察 `/api/p2p` 的 leg 计数器：`legOut` 与对端 `legIn` 的差额即路径丢包。

## 5. 整形后遗留：选路振荡的根因与修复（2026-12-14）

### 5.1 现场证据

ylaio→gg 拉一个 9.9MB 文件（约 65s）时，gg 的 `bestPaths→ylaio` 在
`52/NIC12 → 39/NIC5 → 52/NIC12 → 52/NIC6 → 39/NIC5 → 57/NIC12 → 64/NIC4 →
53/NIC5 → 45/NIC12` 之间反复翻盘。空闲时 leg cost≈34，这条 leg 自己承载
大流量时抬到 48–59，而 TCP 邻居一直稳定在≈47。SPF 于是离开这条 leg，
流量转到 TCP，TCP 侧同期出现约 500 次重传（≈7%）——真实丢包被掩盖。

### 5.2 根因

链路 cost 是**载荷相关**的：

- Phase C 把 ping 放进了数据队列，本链路自己的 bulk 直接抬高了 SRTT；
- `linkCost` 又把 egress sojourn（排队时延）加进 cost。

于是「链路上有流量 → cost 升高 → SPF 换路 → 换回来流量又升高 → 再换路」，
构成正反馈。这与仓库既有结论一致：负载/投递类指标不能进入链路 cost
（`docs/issues/edge-b-access-path-and-stall-20261203.md`「拓扑容量/带宽指标」；
同 `mesh-ssh-stall-under-bulk.md` 的 BBR 负结果）。

### 5.3 彻底修复（标准做法：SPF cost 必须与负载无关）

1. **探测回归控制队列**：`sendPing` 改回 `isControl=true`。链路 cost 度量的是
   路径 RTT，不掺入本机数据队列自身的堆积。
2. **RTT 用无排队基线**：`PeerQuality` 按分钟维护 10 个 bucket 的最小 RTT
   （与 `laneFlow` 的 min-RTT 基础时延同款），取 `rttFloor` 作为路由时延。
   瞬时 SRTT / 排队时延 / egress sojourn 一律**只做观测**，不进 cost。
3. **丢包用长窗平滑**：`lossEMA`（10s 采样、α=0.2，≈50s 时间常数）并入
   lossEff，抑制抽样噪声触发换路。
4. 既有 15% 源端死区、confidence 衰减、每跳 5ms 惩罚保持不变；环路自由仍靠
   纯 SPF，不引入路由抖动抑制。

### 5.4 影响面与验证

| 文件 | 改动 |
|------|------|
| `mesh/quality.go` | `rttFloor` 分钟桶、`lossEMA`、`RoutingStats()` |
| `mesh/mesh.go` | `linkCost` 不再收 sojourn；`linkCostForPeer` 用 `RoutingStats()` |
| `p2p/p2p.go` | ping 回归 control 队列 |

回归测试：`mesh/quality_routing_stability_test.go`
（队列突发下 cost 不涨、rttFloor 窗口老化、忽略 egress sojourn、loss 平滑）。
灰度顺序仍为 灰度→验证→可控 8 节点→验证→剩余节点。

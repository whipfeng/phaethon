# 链路容量测量与容量感知 owner 选择

## 背景

从 mb 浏览器访问目标业务页面（`https://<TARGET_HOST>/<APP_ROUTE>`）长期卡顿。
实测（mb 视角）：

| owner | 路径 cost | pathMTU | 公共依赖 chunk（7.34 MiB）耗时 | 吞吐 |
|---|---|---|---|---|
| qg（直连） | — | 1280 | 7.94 s | 925,606 B/s |
| deskw | 96 | 1280 | 47.43 s | 154,859 B/s |
| deskll | 96 | 1280 | — | — |
| deskzq | 95 | 1280 | — | — |

三个 owner 的 SPF cost 几乎相同（95/96），但真实投递吞吐相差约 6 倍。
`pickWeightedOwner` 的加权 rendezvous 只按 cost 分配，近似把每条 HTTP/2
连接等概率分给三个 owner；sticky 又把一条连接钉在慢 owner 上 10 分钟，
表现为"刷新十次，快慢随机"。

根因不是 cost 公式不够准，而是 **cost 里没有容量维度**。但容量不能塞进
`linkCost`：

- 历史事故（`8d8c6644`、`docs/plans/link_quality_v2_congestion_aware.md`
  §2026-12-14）已经实锤 cost 与载荷耦合会导致拓扑振荡——链路跑满 →
  cost 上升 → SPF 绕开 → 流量回落 → cost 下降 → 流量回来。
- OSPF/IS-IS 类 SPF 的标准做法也是 link metric 由管理/拓扑属性决定，
  负载相关量只作为 TE 属性参与路径选择，不进入 SPF 度量本身。

因此本方案把容量定位为 **owner 选择输入**，SPF cost 维持延迟/丢包。

## 1. 容量测量

### 1.1 数据来源

发送侧已有：

- `laneFlow.tx`：本端累计写入载荷字节；
- `laneFlow.txFrames`：本端累计写入帧数（供给侧门槛用）；
- `laneFlow.acked`：对端通过 `FrameLaneAck` 回报的累计已读字节。

在每个 lane tick（50 ms）调用 `stripeTransport.observeLink`，对
primary carrier、全部 stripe lane、UDP leg 的计数器求和后交给
`capacityState.observe`。用累计量差分而不是瞬时速率，天然平滑采样抖动。

### 1.2 窗口与滤波

| 参数 | 值 | 说明 |
|---|---|---|
| bucket | 5 s | 差分窗口 |
| 容量窗口 | 24 buckets（120 s，2026-12-28 由 10 min 缩短） | 取窗口内最近峰值（相邻 bucket 均值平滑，抗 ACK 聚合尖峰） |
| 空闲过期 | 3 min（2026-12-28 新增） | 超过 3 min 无有效样本 → 容量归 0（未知）并随 LSA 撤回 |
| 容量下限 | 8 KB/s | 低于它不算一次"瓶颈采样" |
| 供给侧门槛 | 平均帧长 ≥ 512 B | 只发 ACK 量级帧的方向记为未测量 |
| 应用受限门槛 | 空闲 tick > 10% | 发送端无积压（队列空、credit 开且在途为 0）的区间不采样 |
| 前向丢包窗口 | 12 slots（60 s） | (sent−delivered)/sent |
| 前向丢包最小流量 | 32 KB | 不足则回退 ping 丢包 |

- **容量 = 最近 120 s 窗口内最大投递速率**（BBR `btlBw` 风格；2026-12-28 由
  10 min 缩短，避免历史峰值钉死 10 分钟、链路劣化/空闲后长期不退）。本端 pacing
  和交叉流量只会让某一段采样变低，不会变高，所以 max filter 不会自我衰减。
- **ACK 聚合尖峰抑制（2026-12-28）**：单个 5 s bucket 可能因对端聚合确认（把两个
  区间的数据在一个 bucket 里确认）被抬高接近 2×；取相邻 bucket 速率均值再取最大
  （时间间隔 >10 s 的孤立样本不配对），真实持续峰值不变，单 bucket 尖峰被削弱。
- **空闲过期（2026-12-28）**：`lastSample` 超过 3 min 未更新时 `capacity()` 返回 0
  （未测量）；mesh 质量拉取改为无条件写入（含 0），LSA 随之撤回该边容量。窗口内
  短暂空闲（<3 min）仍保留最后峰值，不会抖掉估计。
- **供给侧门槛**：投递速率只有在发送方向真的承载了数据面大帧时才有意义。
  下载时回程方向只承载内层 TCP ACK（约 60 B/帧），它的"速率"是反向流的回声，
  不是带宽采样；此类方向记 0（未测量），而不是记一个低值。
- **应用受限门槛**（BBR `is_app_limited` 的对应物）：一个 5 s 区间里若超过
  10% 的 50 ms tick 看到"无积压"（primary/lane 队列为空、peer credit 门开着、
  且 `tx == acked`）说明限制来自发送端而不是路径，该区间的投递速率会低估链路，
  不写入容量窗口。`tx > acked`（已写入但未被对端确认的在途字节）必须算积压：
  慢载波的发送缓冲会吸收写入，本地队列随即排空，但管道仍被一个 BDP 的数据填满；
  只看本地队列会把这类真实 bulk 全部误判成应用受限（2026-12-15 实测：
  慢 Wi-Fi 上 1.8 MB/s 的直连传输采样恒为 0）。
  前向丢包 slot 不受此门槛影响（丢包是路径属性，与发送端是否有更多数据无关）。
- **前向丢包 = 最近 60 s 的 `(sent − delivered)/sent`**。稳定在途积压会在
  分子分母同时抵消；积压增长会让比值偏高，即偏向"这条链路更贵"，方向安全。
- 计数器回退（lane 重建 / 新 generation / flow detach）时只重置基线，不产生
  负差分。

### 1.3 方向性

容量是 **方向性** 的：节点只测得到自己出方向。一个节点对在 gossip 里会有
两份值，`normaliseUndirectedCapacity` 合并成 **可信测量中的较小值**
（0 = 未测量，不构成约束）。

合并仍然保留，是因为 target 既可能被下载也可能被上传，而 SPF 只走其中一个
方向；取较小值是对"这对节点能跑多快"的保守估计。它过去的问题不在合并本身，
而在把 ACK 回声当成了可信测量：供给侧门槛把这类方向归为 0 后，数据方向的值
自然生效。

## 2. 前向丢包与 RTT 口径修复

这轮同时修正了三处测量口径（`p2p/p2p.go`、`mesh/quality.go`）：

1. **丢包用前向投递丢包，不用 ping 丢包**。ping loss 衡量的是反方向能不能把
   pong 送回来；把它当成出方向 cost 的丢包项，会让"回程差"伪装成"去程差"。
   `GetLinkQualityStatsByNodeSeq` 在链路有足够流量时用
   `ForwardLossRate()` 覆盖 ping loss，否则回退 ping loss。
2. **RTT floor 折原始样本，不折 EWMA**。`rttFloor` 是"无排队基线"的最小值，
   而 EWMA srtt 已被平滑，把它当最小值会把基线抬高。新增
   `rttSampler.getStatsWithLast` / `GetLinkQualityStatsWithSampleByNodeSeq`
   把最近一次 raw sample 交给 `UpdateACKStatsWithSample`。
3. **RTT 从写完成时刻起算**。`recordPong` 优先用 `onWire[seq]` 的写完成时间，
   入队时间包含本机发送队列等待，那是反压不是路径 RTT。
4. **重连继承样本权重**。`rttSampler.seed` 把继承的权重转成新 generation 的
   `sampleCount`（上限 `linkQualityEvidenceCap`）。否则 floor 对但
   `calculateConfidence` 看到 0 样本，链路在收到前几个 pong 前被放大 100 倍
   cost，一次重连就像一次 10 s 级故障。
5. **dropRate 不再进入 cost**。本机 egress 队列 RED 是"自己忙"，不是路径
   属性；把它算进 cost 会重建 load→cost 反馈。

## 3. LSA 兼容发布（v3 + v4 双签）

`GossipLink` 新增 `capacityBps`（omitempty），但全网是混跑升级，必须让旧节点
继续接受新节点的 LSA：

- `CanonicalTopologyLSAV3`：格式 `lsatop3`，把 `CapacityBps` 投影为 0。
  **升级后的源节点始终签 v3**，旧验签方看到的字节与升级前完全一致。
- `CanonicalTopologyLSAV4`：格式 `lsatop4`，覆盖 `capacityBps`。只有 LSA
  实际携带容量时才额外签 v4。
- `VerifyTopologyLSA`：优先验 v4；只有 v3 且携带 `capacityBps` 的 LSA 直接
  拒绝（否则中转可以给旧签名 LSA 挂一个伪造容量）。
- relay 逐字节保留 `SignedV4/SigV4`；`NodeLSA.V4Verified` 记录该副本的容量
  已被签名覆盖。

不 bump `P2PProtocolVersion`：新字段是向后兼容的 JSON 增量，旧节点忽略
`capacityBps`/`signedV4`/`sigV4`。

## 4. owner 选择

`pickWeightedOwner` 是确定性加权 rendezvous（`max effCost·ln(u)`），2026-12-28
补充成本分层与未知容量先验：

1. **成本分层（先于容量）**：只保留 `cost ≤ bestCost × 1.25` 的 dynamic 候选进入
   主候选层；更差的只作 standby。2× 延迟差不再靠 1/cost 线性权重仍拿 1/3 份额。
2. 层内 `effCost = pathCost · bestCapacity / capacity`，选择概率 ∝ capacity/cost；
   容量只缩放层内权重，不做硬性淘汰（避免测量噪声固化误路由）。
3. **容量未知（0）当前有已测候选时按 `bestCap × 0.25` 保守计权**（有限探索），
   不再给满 1/cost 权重；全部候选都未知时仍退化为 1/cost。
4. sticky hysteresis：已选 owner 在 `cost ≤ bestCost × 1.5` 内保持，减少阈值边界
   抖动。

容量只影响 owner 选择，不写回 `linkCost`、不影响 Dijkstra 的松弛与 tie-break，
因此不存在负载反馈引发拓扑振荡的路径。

## 5. 路径容量

`dijkstra` 在松弛时用 `minCapacity` 累积路径瓶颈容量：
`dijkstraResult.CapacityBps`，`GetBestPaths()` 以 `bandwidthBps` 输出（0 =
路径上没有已测边）。owner 选择直接消费它。

## 6. 非目标 / 已否决

- **不把容量写进 link cost**：见背景，重建 load→cost 反馈。
- **不用容量回写 transport pacing**：测量只读，pacing 继续由既有拥塞控制决定。
- **不持久化容量到 DB**：容量是 120 s 滚动测量 + 3 min 空闲过期（2026-12-28），
  重启后数秒内即可重新测到；持久化一个 24 h TTL 的旧峰值反而会让重启后的节点
  按故障前的条件选路，且与滚动窗口/空闲过期语义矛盾。测量状态属于活链路，
  不属于控制面数据库。
- **不新增专用探测流量**：容量只在真实业务流量上被动测量；无流量时 owner
  按"未知"参与探索，与既有 sticky/质量加权行为一致。

## 7. 验证

- 单测：`p2p/capacity_test.go`（init/窗口最大/120s 窗口淘汰/3min 空闲过期/
  ACK 聚合尖峰平滑/计数器回退/前向丢包钳制/ACK 方向不产生容量采样/应用受限
  区间不采样/10% 空闲 tick 容差/在途字节算积压）、
  `mesh/capacity_routing_test.go`（v3 投影与 v4 覆盖、v4 篡改/剥离拒绝、
  无向合并只取可信测量、Dijkstra 瓶颈、成本分层排除更慢 owner/未知容量限额
  探索/层内比例权重/过期清零）、`mesh/multi_owner_domain_test.go`（按命中
  后缀选主、子域名同 owner）、`mesh/sticky_lru_test.go`（sticky 1.5 迟滞）、
  `p2p/link_quality_test.go`（seed 样本数）。
- `go test ./...` 全绿。
- 现场：`GET /api/mesh` 的 `bandwidthBps` 随流量出现；卡顿 URL 的
  `chunk-vendors.js` 耗时应从 47 s 级降到与 qg 同量级。
- 发布按既有门控：灰度 → 自查 → 可控节点 → 复查 → 剩余节点。

## 附录：2026-12-17 容量进 Dijkstra 的试验（已回退）

曾按“带宽感知选路”把容量写进 Dijkstra 松弛（v151），实测：
- ylaig 的公网 EIP 出向仅约 1Mbps，qgw/vm/qg 经任意下一跳到 ylaig 均 ~100–118KB/s，带宽加权无效；
- `Cost` 语义被改成带宽加权值，破坏 `/api/mesh` 接口语义；
- 与本文 §6“不把容量写进 link cost”的否决理由一致（load→cost 反馈风险）。

已于 `44acbce` 精确回退，维持 §6 结论：容量只用于 owner 选择。

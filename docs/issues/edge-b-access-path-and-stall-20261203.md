# edge-b 访问路径与偶发卡顿排查（2026-12-03）

**创建时间**: 2026-12-03
**状态**: 观测完成，根因待日志实锤
**优先级**: 中

## 问题描述

本机（mb，Mac 198.51.100.88，Wi-Fi en0）浏览器访问 edge-b 控制台
`https://edge-b.phn/console/` 感觉卡顿，偶发数秒停顿。需要确认：
到 edge-b 的选路是否经过窄路 UDP。

## 当前拓扑与选路

采集方式：`GET /api/mesh/topology`、`/api/mesh`、`/api/p2p`（mTLS 客户端证书）。
版本：全网 `v0.8.4-57-g2d443cef`，13 节点 / 56 边。

| 源 | 选中路径 | 各跳属性 | 累计 cost |
|---|---|---|---|
| mb | mb → qgw → edge-b | MB_HT：H_TUNNEL / tcp+stripe×2，srtt 8.5ms，jitter 7.1ms，lossRate 8.9%（n=1064）；edge-b_TJ：TROJAN / tcp，srtt 39.5ms，lossRate 0，retrans≈1e-7 | 60.06 |
| qg | qg →（qgw）→ edge-b | qg↔qgw：UDP（WIN7_VPN），srtt 0.44ms；qgw↔edge-b：tcp，srtt 39.5ms | ≈40–81 |
| vm | vm → edge-b | 直连 tcp，srtt 50ms | 60.2 |

补充：

- mb 有直连 edge-b 的 TCP 腿（`edge-b_TJ`，srtt 90–97ms），因成本高于经 qgw，未被选中。
- mb 的其余直连腿：qg=`mesh`、qgw=`tcp+stripe×2`、edge-a=`tcp`、edge-b=`tcp`。
- mb 的 `bestPaths` 对全部目标均为 `nextHop=qgw`，即本机出网统一经 qgw 汇聚。
- mb 所有 bestPath 的 `pathMTU=0`、`innerBudget=1400`。

**路径更正（按用户现场确认）**：本机 Mac（198.51.100.88）访问 `edge-b.phn` 时，
DNS 由 qg 旁路网关（198.51.100.101 → qg TUN）提供，流量实际走
**Mac → qg 旁路网关 → qg mesh 层 → edge-b 直连 TCP 腿（203.0.113.14:39999）**，
mb 自身 mesh 节点不参与转发，全程无 UDP 腿。上表 mb 行仅反映 mb 节点自身的选路，不是本场景实际路径。

## 窄路 UDP 排查结论

**没有经过窄路 UDP。**

- mb → qgw → edge-b 全程 TCP（qgw 侧 `MB_HT` 为 H_TUNNEL，carrier `tcp+stripe×2`；qgw → edge-b 为 TROJAN `tcp`）。
- edge-b 被观测到的入向腿（mb/qg/qgw/vm/gg）全部为 `tcp`，没有 UDP 腿终结于 edge-b。
- qg → edge-b 路径中唯一一段 UDP 是 qg↔qgw 同域网关跳（srtt 0.44ms），不是窄路。
- 全网唯一显式声明 `legMtu` 的链路是 qg↔jf=1280，不在 edge-b 路径上。
- 因此最近“UDP 腿批量预算回落 16KB”的改动与该路径无关。

## 实测数据（2026-12-03 15:30–15:45）

| 场景 | 结果 |
|---|---|
| mb → edge-b 控制台页（25,420B） | 常规 0.18–0.32s；22 次采样中 2 次正文传输停顿至 5.6–5.7s（TTFB 正常，停顿发生在首字节之后） |
| qg → edge-b 控制台页（对照，有线） | 10 次全部 0.18s，无停顿 |
| mb → qgw 直连 admin（198.51.100.100:39999，不经 mesh） | 12 次 0.07–0.15s，无停顿 |
| mb 本机控制台（127.0.0.1:39999） | 6–40ms（排除页面渲染慢） |
| mb Wi-Fi → qgw ICMP | 50 包 0 丢包，avg 5.1ms，max 19.8ms；Wi-Fi RSSI −18dBm / noise −84 / 2.4GHz ch6 / 144Mbps |

mb `/api/mesh` 关键计数：`tcpStats.retransmits=599`、`segments_sent=65866`、
`timeouts=279`、`sack_recovery=93`；`channelDropStats` 全 0。

## 初步判断（未实锤）

- 停顿特征（TTFB 正常、正文传输卡 5–6s）符合 TCP RTO 逐级退避
  （0.2/0.4/0.8/1.6/3.2s 叠加），指向丢包而非带宽瓶颈。
- 候选丢包点：
  1. mb↔qgw 的 MESH/HT 数据腿（mesh 层 lossRate 8.9%，与 2/22≈9% 的停顿率吻合）；
  2. mb 本地 gVisor TCP（tcpStats 有较多 timeouts/retransmits，需按流区分）。
- 物理链路已排除整体劣化：ICMP 0 丢包；且同 Wi-Fi 下 mb→qgw 直连 admin 稳定，
  说明不是无线链路本身不通。
- 需要 mb / qgw 两端 `[MESH-LEG]`、`[HT]` 日志在停顿时刻的对照才能定论。

## 复现实锤（2026-12-03 16:45–17:15）

同一份包、同一条 qg 出网路径，只换目标节点：

| 场景 | 结果 |
|---|---|
| qg → edge-b 下载 `v0.8.4-57` linux 包（9,467,170B） | **92.5s，102 KB/s** |
| qg → edge-a 下载同一文件（9,467,170B） | **3.54s / 2.68 MB/s**、3.92s / 2.42 MB/s |
| 差值 | **约 23–25 倍** |

**关键对照：绕过 phaethon/mesh，纯 OS SSH（scp 20MB 随机文件）**

| 方向 | 结果 | 折算 |
|---|---|---|
| qg → edge-b 上传（edge-b 入方向） | 13s | **≈ 1.6 MB/s** |
| edge-b → qg 下载（edge-b 出方向） | 196s | **≈ 107 KB/s** |

即 edge-b 主机公网**出方向被硬限在约 1Mbps**，入方向正常（1.6MB/s）。这组数据
完全不经过 phaethon，直接证明瓶颈在 edge-b 的云主机出口带宽。

**再对照：4 条并行 SSH 流（仍是纯 OS，不经 phaethon）**

| 场景 | 结果 |
|---|---|
| 4 条并行各拉 5MB | 分别 159s / 172s / 185s / 188s，合计约 120 KB/s |
| 同期 edge-b eth0 TX | 450–674 KB/s |

并行流没有让聚合吞吐变大（仍 ~120KB/s），说明是**总量上限**而不是单流限制；
而 eth0 TX（~500KB/s）远高于实际有效载荷（~120KB/s），多出的部分是被出口限速器
丢弃后重传的报文——即**超出 1Mbps 的包被直接丢，触发大量重传和 RTO 退避**。

edge-b 主机侧观测：

- eth0 TX 按 1s 采样，**在没有任何 mesh 下载的空闲状态下仍持续 70–160 KB/s**。
- `:8888` 端口有 **255 条 ESTABLISHED 外部连接**，来源包括 203.0.113.31、203.0.113.32、
  203.0.113.29、203.0.113.30 等多个公网 IP，即该业务在持续占用出口带宽。
- 该主机是多业务共享的<CLOUD_A> ECS：`<BUSINESS_SERVICE>`、<PANEL_SOFTWARE>、mariadb、redis、docker 等
  同时在跑；load average 2.39，内存 3.5GB 仅剩约 580MB，swap 已用约 1GB。
- 直连公网 IP 测试（绕过 mesh）不可达（admin 不对外暴露），说明控制台流量必须和上述业务
  共用同一条窄公网出口。

## 结论（已实锤）

1. **不是 MESH 腿 / gVisor 分片 bug**：同一版本、同一条 qg mesh 出网路径，edge-a 2.4–2.7 MB/s，
   edge-b 仅约 100 KB/s；且 edge-b 路径全程无 UDP 腿。
2. **瓶颈在 edge-b 主机的公网出口**：纯 SSH scp 实测出方向仅 ~107 KB/s（入方向 1.6MB/s），
   即 ECS 出方向带宽约 1Mbps；同时 `:8888` 业务常驻占用其中 70–160 KB/s。控制台下行的
   TCP 与之争抢，40ms RTT 下 cwnd 被压在 2–10，吞吐约 100 KB/s，并出现数秒级停顿。
3. “首次访问正常、一刷新就卡住”与该出口被前面请求和后台业务流量占满的特征一致。

## 待确认问题清单

### 问题1：停顿发生在 MESH/HT 腿还是本地 gVisor TCP
**假设**：mb↔qgw MESH 腿丢包触发外层 TCP RTO。

**验证结果**：❌ 假设被否定。实际路径不经 mb 的 MESH 腿；同路径对照 edge-a 正常，
edge-b 主机出口饱和，见上节实锤。

- [x] 对照同一路径下载（edge-a vs edge-b）——差 23–25 倍
- [x] edge-b 主机 eth0 TX 空闲基线——70–160 KB/s 持续被业务占用

**当前状态**: ❌ 验证失败（非 MESH 腿问题）

### 问题2：`:8888` 业务归属与带宽上限
**需要验证**：
- [ ] 确认 8888 监听进程（需 root，当前 <user> 无权限读 `/proc/<pid>/exe`）
- [ ] 确认该 ECS 实例的公网带宽规格（<CLOUD_A>控制台）
- [ ] 评估限速/迁移 8888 业务，或把 edge-b 控制台主入口切到 edge-a

**当前状态**: ❌ 未验证

## 结论与修复

根因是 edge-b 主机公网出口带宽不足且被既有业务持续占用，与 phaethon mesh 腿实现无关。
修复方向（待用户决策）：扩容 edge-b 带宽 / 限制 8888 业务出口 / 控制台主入口切 edge-a。
任何涉及 MESH 腿/HT 载体的方案调整仍需先改 `docs/plans/` 并确认。

## 拓扑容量/带宽指标（需求研判，结论：暂缓不做）

**背景**：拓扑现有链路指标只覆盖时延/损失维度，无法体现带宽/容量瓶颈——edge-b 出口
仅约 1Mbps，但拓扑上 SRTT 与 lossRate 都“很好看”。

**现状（代码口径）**：

- `mesh/quality.go` `PeerQuality`：SRTT / jitter / lossRate 来自 `p2p/pingTracker`
  的应用层 ping/pong ACK 被动测量。
- `retransRate`：载体 TCP `TCP_INFO` 重传率（按采样窗口增量）。
- `dropRate` / `sojournMs`：本机出向队列丢包率与“入队→写出”排队延迟 EMA
  （`p2p/p2p.go:sampleEgressWindow`，10s 窗口）。
- `mesh/mesh.go:linkCost = (SRTT + sojourn) / lossEff / confidence`，**无容量项**。

**为什么体现不出带宽**：小探针不打满窄路；拓扑只测节点间 mesh 腿，不覆盖对端主机
出口；瓶颈丢包被 TCP 重传吸收；bufferbloat 表现为延迟而非丢包；10s 采样且空闲窗口衰减。

**候选方案研判**：

1. **实际交付速率 delivery rate —— 合理，但仅适合作观测**
   - 是结果指标，端到端慢（含对端出口窄）能被反映；可复用 p2p 已有的帧/字节计数，成本低。
   - 两个坑：空闲时≈0，会被误判为差节点；只覆盖 mesh 腿，测不到对端主机出口。
   - 若用于选路：**只能作“有负载时的惩罚项”**，必须配套“有负载才采信 + 空闲回退
     SRTT/loss 基线 + 周期性再试探”，不能当容量数值，不能直接塞进 `linkCost`
     （否则空闲误判、路径锁定/正反馈）。
   - 它回答的是“这条路现在慢不慢”，不是“这条链路带宽多大”。
2. **负载 RTT − 空载 RTT —— 部分合理，价值有限**
   - 是拥塞信号而非容量；`sojournMs` 已覆盖本机出向队列，缺的是远端出口排队（测不到）；
     对 edge-b 这类“远端出口窄”不敏感。
3. **主动带宽探测（packet pair / chirp）—— 不合理**
   - 探测打流会加剧窄链拥塞、触发限速器丢包；云主机按流量计费有额外成本；
     且只测 mesh 腿，测不到 edge-b 主机公网出口，测了也不是问题所在。
4. **分层结论**
   - “链路容量”与“节点出口容量”是两层。edge-b 暴露的是节点出口问题，给 mesh 腿
     补带宽项覆盖不了；选路要避开 edge-b 作出口，需要的是“节点出口可用带宽/饱和状态”，
     不是链路容量数值。

**结论**：本阶段**不做**（2026-12-03 用户决定暂缓）。若将来做，范围限于 delivery rate
的观测展示，不进选路 cost；选路容量惩罚项需真实数据验证“不振荡、空闲不误判”后再议；
主动带宽探测不做；节点出口容量单独作为需求讨论。按 MDD，实施前须先出 `docs/plans/`
方案并确认。

## 本次配置调整（2026-12-03，全部走 Admin API）

目标：让 edge-b 只做 P2P 主动端，不再被其它节点经 P2P 主动连接。

- qg / qgw / mb / vm 的 `edge-b_TJ`：
  `PATCH /api/proxies/edge-b_TJ/options {"p2p":false}`；`enabled` 保持 true，代理保留。
- edge-b 新增 `edge-a_TJ`：`p2p=true, trojan, 203.0.113.13:<PORT_edge-a_TJ>`，
  复用 edge-a 已有映射 `Tmp_TROJAN`（password `<REDACTED_PASSWORD>`），让 edge-b 主动连 edge-a。
- gg 上没有指向 edge-b 的代理；拓扑 `edge-b→gg` 是 edge-b 自身 `GGDYSV_TJ` 主动连 gg，保留。
- 验证：四节点 `edge-b_TJ p2p=false`；edge-b `edge-a_TJ runtime.nodeId=edge-a, status=upToDate`；
  拓扑中 qg/qgw/mb/vm→edge-b 边消失，新增 edge-b→edge-a 边。

## 更新日志

- 2026-12-03：初版。拓扑选路采集（13 节点/56 边）、窄路 UDP 排除、停顿与对照采样。
- 2026-12-03：复现实锤。路径更正为经 qg 旁路网关；同文件 edge-b 92.5s vs edge-a 3.5s；
  edge-b 空闲出口 TX 70–160 KB/s 且 :8888 常驻 255 条外部连接；否定 MESH 腿假设。
- 2026-12-03：决定性对照。纯 OS SSH scp 20MB：qg→edge-b 13s（1.6MB/s），
  edge-b→qg 196s（107KB/s）→ edge-b 出方向带宽被硬限约 1Mbps，与 phaethon 无关。
- 2026-12-03：4 条并行 SSH 流聚合仍约 120KB/s（不随并发扩展），同期 eth0 TX 450–674KB/s，
  证实为总量带宽上限 + 超限丢包重传。
- 2026-12-03：容量指标需求研判完成，结论暂缓不做。delivery rate 仅适合作观测（进选路须配
  “有负载才采信 + 空闲回退基线 + 再试探”）；主动带宽探测不合理；链路容量与节点出口容量分层。
- 2026-12-03：配置调整（API）：qg/qgw/mb/vm 的 `edge-b_TJ` 关 p2p 开关；edge-b 新增
  `edge-a_TJ` 主动连 edge-a `Tmp_TROJAN:<PORT_edge-a_TJ>`；拓扑验证 4 条主动指向 edge-b 的边消失。


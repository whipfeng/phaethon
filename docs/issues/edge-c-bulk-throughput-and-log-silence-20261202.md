# edge-c 大流量吞吐崩塌 + 全网日志静默（双问题跟踪）

**创建时间**: 2026-12-02
**状态**: 已解决（edge-a 重启恢复）——遗留：劣化状态的具体构成与无重启检测/清除手段
**优先级**: 高

## 问题描述

### 问题1：经 gg 入口访问 edge-c 控制台/大流量极端缓慢（用户报"浏览器特别卡顿"）
- 浏览器访问 edge-c 控制台页面（25KB）：**6.2~8.4 秒**（稳定复现 4 次）；小响应（1.6KB）仅 0.38~0.73s 正常
- 9.4MB 包下载经 `mb→gg→edge-c` 组合：**655 B/s**（300s 仅传 196KB）
- 用户实测：**从 edge-a 入口进入很快**（对照：mb→edge-a→edge-c 路径健康）

### 问题2：全网主日志静默（系统性，阻碍诊断）
- mb / qg / gg / edge-c 四节点主日志在**每次重启后仅写入启动几行即永久静默**
- 日志文件 100MB~282MB（10MB 轮转从未成功，无任何轮转副本）
- edge-c 的 stdout 日志（v165.log）同样仅启动几行

## 核心流程（正确理解）

- 浏览器路径：LAN 客户端 → **QG bypass（唯一 TUN 节点）** → QG netstack → mesh 多跳 → edge-c
- 实测路径（mb 无 TUN）：mb → **GG_TJ 隧道** → gg →（**GGSV_TJ 隧道**，经中继 203.0.113.15）→ edge-c
- 快路径：mb → edge-a_TJ 隧道（中继 203.0.113.13）→ edge-a → edge-c

## 已实锤的测量（2026-12-02，状态留存时点）

| 段 | 吞吐 | 备注 |
|----|------|------|
| mb→gg（API pin） | 65ms | 正常 |
| mb→gg（9.4MB 下载） | **262 KB/s** | 劣但活着 |
| mb→edge-a（9.4MB 下载） | **1.12 MB/s** | 好 4 倍 |
| mb→gg→edge-c（9.4MB） | **655 B/s** | 灾难性，比任一单段都慢 |
| edge-c 页面 25KB | 6.2~8.4s | 稳定复现 |
| gg↔edge-c 链路 retrans | **0.0026~0.0033** | edge-a↔edge-c 同期 0.00001，**300~700 倍** |
| edge-a↔edge-c retrans | 0.00001 | 健康 |

## 已排除/确认

- ✅ 用户假说部分修正：实测路径 mb（**无 TUN**）同样崩塌 → TUN 大包分片**不是主因**（QG TUN 是浏览器路径独有，非共有因素）；共有因素是 **gg↔edge-c 隧道（GGSV_TJ，中继 203.0.113.15）的大流量质量**
- ✅ 传播层计数器干净：mb/gg/edge-c 全部代理 legOversize=0、legDrops=0（TCP 隧道不记 oversize，该计数仅 UDP 腿有）
- ✅ 拓扑层证据：gg↔edge-c srtt 正常（17~22ms）、loss=0，但 retrans 显著高于对照段——**丢包率低但重传高 → 疑似隧道内 MSS/缓冲交互问题（嵌套 TCP 自-clocking 崩塌）而非链路丢包**
- ✅ edge-c 本机健康：版本 v0.8.4-24、控制台可达、小响应正常

## 待确认问题清单

### 问题1.1：GGSV_TJ 中继（203.0.113.15）带宽/质量是否为瓶颈
**假设**：中继限速或拥塞导致 bulk 崩塌
**验证方法**：
- [ ] 绕开中继直测 203.0.113.15 的上下行（从中继可达的节点）
- [ ] gg↔edge-c 与 edge-a↔edge-c 换用同一中继对比
**当前状态**: ❌ 未验证

### 问题1.2：嵌套 TCP（三层）自-clocking 崩塌是否主导
**假设**：curl-TCP → mb↔gg TCP 隧道 → gg↔edge-c TCP 隧道 → edge-c，三层 TCP 相互作用 + 0.3% 重传引发吞吐指数级衰减
**验证方法**：
- [ ] 在 gg↔edge-c 段单跳直测 bulk（不经 mb），隔离层数变量
- [ ] 观察 retrans 随 bulk 负载的增长曲线
**当前状态**: ❌ 未验证

### 问题1.4（2026-12-02 追加）：末段隧道预算相同、差异在中继底座
**实锤**：gg 与 edge-a 到 edge-c 的路由条目 **pathMTU=1200 / innerBudget=1109 完全相同**（各自 /api/mesh 实测），排除了"分片预算差异"作为快慢分界
- 差异项只剩中继底座：GGSV_TJ（203.0.113.15 <CLOUD_B>）retrans 0.3~0.7% vs edge-a_TJ（203.0.113.13 <CLOUD_A>）retrans 0.001%
- **结论倾向**：GGSV 中继路径的 bulk 质量（丢包/抖动/限速）是崩塌主因；嵌套 TCP 放大了它
- **"怎么会走到 gg"**：数据面 Dijkstra 以 srtt 为代价——gg↔edge-c 末段 srtt 最小（17~22ms），路由代价表把 gg 选为去 edge-c 的最优方向；**srtt 指标不反映 bulk 能力**（重传率不在代价公式里），这是路由设计缺口
- **候选修复（需授权）**：链路代价并入 retransRate/吞吐信号，让重传高的隧道自动降权
**当前状态**: ⏸ 假说修正完成，修复待用户授权

### 问题1.3：用户假说——TUN 大包在 gVisor netstack 分片
**假设**：QG TUN 1500 大包在转发时被 gVisor 分片，碎片丢失致重组超时
**验证方法**：
- [ ] LAN 客户端（198.51.100.88）直接下载对照（经 QG TUN 路径）与 mb 路径对比
- [ ] QG 抓 TUN 入口包大小分布（tcpdump，需用户授权）
**当前状态**: ❌ 未验证（注：mb 无 TUN 路径同样崩塌，此假说降级为次要因素）

### 问题2.1：日志静默根因（四节点同款）
**假设**：10MB 轮转在大文件（100MB+）上失败/挂起，logger goroutine 阻塞，缓冲写完后全部丢弃
**证据**：所有节点重启后仅 admin Start 几行（约 4KB ≈ 缓冲大小）落地；无任何轮转副本产生
**验证方法**：
- [ ] 读 util 日志轮转代码路径（SetupLogFile/rotate）
- [ ] 本地复现：大日志文件 + 重启观察
**当前状态**: ❌ 未验证

## 诊断日志位置

- gg: `/home/<user>/phaethon-gg/data/logs/phaethon.log`（**已静默**，最后条目 2026-12-01 01:12）
- edge-c 活动实例: `<DATA_VOLUME>/<user>/data-migrated/logs/`（`phaethon-v165.log` stdout 也静默；主日志 `<DATA_VOLUME>/<user>/data/logs/phaethon.log` 为旧实例遗留）
- mb: `/Users/<user>/phaethon-test/data/logs/phaethon.log`（**已静默**）
- qg: `/root/data/logs/phaethon.log`（**已静默**，文件 282MB）
- 状态快照: `/tmp/evidence-topology-*.json`（mb 本地）

## 结论与修复
### 2026-12-02 定案：edge-a 转发枢纽累积劣化状态，重启清零恢复
- 修复部署后仍 28KB/s → 门/ID 非根因；**edge-a 带 debug 端点重启后，全网多跳吞吐即刻恢复**
- 对照组：mb→desk-a（2 跳经 qg，不经 edge-a）613~744 KB/s 始终健康——排除架构级 TCP-in-TCP，坐实 edge-a 单点状态劣化
- 触发因素：当晚大规模批量操作（429 风暴 + 全网拉取/激活转发均过 edge-a）
- **transitMTUBypass 计数（edge-a=56466）可作为劣化健康指标**——后续加监控阈值
- 遗留问题：
  1. 劣化状态的具体构成（重组器内存/隧道会话/lane 状态？）——下次复现时用 pprof 堆对比定位
  2. 无重启的清除手段（reload/管理端点）或自动检测告警

### 2026-12-02 定论：逐跳隧道转发是吞吐崩塌根因（A/B 实锤）
同源（edge-a）、同包（9.4MB linux）、同测试机（vm，TUN 路径）：

| 隧道跳数 | 吞吐 | 
|----------|------|
| 1 跳（vm→edge-a） | **3.0 MB/s** |
| 2 跳（vm→edge-a→edge-c） | **34 KB/s**（~88 倍衰减） |
| 3 跳（mb→qgw→edge-a→edge-c） | 4~52 KB/s |

- 中继底座差异（GGSV vs edge-a）是次级因素；主因是**每跳一次 TCP-in-TCP 嵌套 + netstack 转发拷贝，逐跳数量级衰减**
- 顺带实锤：mb→qgw→edge-a→edge-c 在路由表已换道（现路径不经过 gg）后仍只有 3.8KB/s——与 gg 无关，跳数才是主变量
- **修复方向（需授权，MDD）**：
  1. 短期：路由代价并入跳数/吞吐惩罚，bulk 流量优先单跳
  2. 架构：端到端数据面（QUIC Datagram/类 QUIC 流）替代逐跳 TCP 链——与用户既有的 QUIC 预判一致
  3. 运维缓解：控制台访问选单跳入口

### 2026-12-02 后续：门/ID 修复部署后未恢复 → 收窄到嵌套 TCP 动力学
- 门修复（下一跳 LegMTU）+ 分片 ID 修复部署到 qg/edge-a/qgw 三转发节点后，全链仍 28KB/s → 两修复是正确卫生但非根因
- 三段独立全快（11.6MB/s / 2.4MB/s / 0.8MB/s），链式转发恒崩 → 崩塌在**多层 TCP 嵌套动力学**（e2e TCP + 3 层隧道 TCP，任一隧道 sees 内层 sawtooth 为丢包 → 窗口乘法收缩）
- qg CPU profile：下载期间 CPU 仅 5.23%（等网络，非算力瓶颈）✓
- LANE-LOWAT target=0KB 排除（有 64KB 地板兜底，良性）
- **快速实验候选**：`PHAETHON_CWND_BDP_GAIN=16`（fork cubic 的 BDP 增益旋钮，默认保守 4x）加到隧道端点（edge-a/edge-c/qgw）观察吞吐——单节点重启即可验证
- **根治方向**：TCP-in-TCP 是架构级问题，端到端 QUIC/UDP 数据面才是出路（与用户既有 QUIC 预判一致）

### 2026-12-02 最终状态：门/ID 修复部署后未恢复（28KB/s）→ 崩塌随跳数缩放
- 三转发节点（qg/edge-a/qgw）全部升级含两修复的版本后，qg→edge-c 全链仍 28KB/s
- 崩塌严格随**隧道跳数**缩放（每跳 10~40x），与中继选择/预算/TUN/分片门/分片 ID 均无关
- 定性：TCP-in-TCP 嵌套动力学（架构级）。修复项保留（正确性卫生）
- **待用户提供**：历史上 2 跳以上 bulk 快速的实测记录（若有将推翻本结论，重启 MTU 方向排查）

### 2026-12-02 补正：7e88c5e 的"分片 ID 修复"只加了注释，未生效
- 复核 gvisor-fork 7e88c5e diff：`writePacketPostRouting` 的 DF 清除分支只加了
  "应分配唯一 ID"的注释，**没有任何 `SetID` 调用**；`handleFragments`/
  `buildNextFragment` 继续复制原头，分片全部沿用 ID=0
- 原回归测试走本地 UDP Write → `addIPHeader` 已先分配 ID，覆盖不到真实转发
  入口（InjectInbound → forwardPacketWithRoute → writePacketPostRouting
  (headerIncluded=true)），所以测试一直"通过"
- 这解释了"门/ID 修复部署后未恢复"：门的修复（55ff311b）真实生效，ID 修复
  从未生效；edge-a 重启后瞬时恢复也与重组键串包/积压状态被清零一致
- 真实修复 d8cda84：清 DF 后 `if h.ID()==0 { h.SetID(e.getID()) }`；测试改为
  注入 DF=1/ID=0 的满尺寸包走真实转发路径，移除修复行即失败

### 2026-12-02 19:30 验证：d8cda84 上线后多跳冻结消失（6 节点）
- 部署：`v0.8.4-45-g4b0dffa5`（pkg 构建 19:10:51，晚于 gvisor d8cda84 19:08:59）
  经批量拉取+激活上线 mb/qg/qgw/vm/edge-a/edge-c；edge-a/edge-c 原为
  `v0.8.4-42-g16d7da5a`（不含真修复）
- 方法一（短流，9.5MB 签名包 HTTPS 下载，mb 侧发起）：
  qgw 直连单流 6.8MB/s、4 并发合计 ~8.4MB/s；edge-a 1 中转单流 2.2MB/s、
  4 并发合计 ~3.4MB/s；edge-c 2 中转单流 1.9~3.0MB/s、4 并发合计 ~2.4MB/s
- 方法二（持续流，内建 SSH `dd` 零流，mb 侧发起）：
  edge-a 1 跳 128MB 单流 52.5s（2.44MB/s）、4x64MB 合计 ~2.6MB/s；
  edge-c 2 跳 128MB 单流 53.2s（2.41MB/s）、4x64MB 全部完成
  （139~154s，每流 ~0.43MB/s，合计 ~1.7MB/s）
- 同 edge-c 路径 18:03 旧版实测为 4 并发 49/117/117/49 KB/s（70s 仅 3.4MB），
  修复后同等并发持续 256MB 无冻结，提升约 8~20 倍
- 中转计数（测试后）：edge-a fast=519755、ipipReframe=0、mtuBypass=0，
  qg/edge-a/edge-c 的 meshInboundDrops/nicTxDrops/tunWriteDrops 均为 0；
  mb mtuBypass=10415（办公线 1280 路径预期）
- **结论**：转发清 DF 分片复用 ID=0 导致跨流重组键串包，是 2+ 跳冻结的直接
  根因；d8cda84 修复有效。此前"门/ID 修复后仍 28KB/s"的定论建立在 7e88c5e
  空操作之上，作废
- 残留：2 跳 4 并发聚合 1.7MB/s 比 1 跳 2.6MB/s 低约 1.5 倍，但两者单流同为
  2.4MB/s；剩余差距是并发下每跳排队/公平性问题，不再是冻结，另行评估

## 更新日志
- 2026-12-02 初稿：量化测量 + 用户假说修正（mb 无 TUN 路径同样崩塌）+ 日志静默问题并入跟踪
- 2026-12-02 补正：7e88c5e 分片 ID"修复"为注释级空操作，真实修复见 gvisor-fork d8cda84

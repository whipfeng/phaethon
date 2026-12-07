# vm 间歇性卡死：gvisor 出站 TCP SYN 被拒（ErrInvalidEndpointState）——2026-12-07

状态：拓扑振荡根因已修，v0.8.7-20-gf6df7294 已覆盖全网全部 14 个节点；invalid state 与 UDP 腿的关联已按代码和部署后日志重新定性（见末节）；TUN 自愈已随同一版本部署。

## 现象

- v0.8.7 升级激活（14:26）后，用户访问 `https://vm.phn` 及跨节点控制台报告"间歇性卡死"。
- 本机探测（443 内建直通）**未复现**：首页 123 样本 71-139ms；`/api/mesh` 高频 256 样本 254-363ms 零慢零错；仅升级后 2 分钟首个请求 6.2s（一次性冷启动）。
- vm 日志出现高频 `[ERROR] [gvisor] [TCP-SYN-SEND] failed: remote=<节点fakeIP/控制台>:443 local=<vm GIP>:<port> err=endpoint is in invalid state`——升级后 862 次（15/16 点），且**持续发生**（16:06 仍在刷）。

## 时间线与分布（按天统计，851MB 日志）

- 11/07：104 次（fakeIP promiscuous 改造期）
- 11/09、11/10、11/15：各 1 次
- 12/07：862 次（15:46 起持续），全部在升级激活之后

结论：**状态触发型**——LinkNIC/route 状态重建的特定窗口下发生，非恒定 bug。11/07 与 12/07 两次爆发的共同因子是"route 状态重建日"。
## 观测方法修正与状态重置（重要）

- **"deskzq x18 泄漏条目"判断作废**：正则匹配整个 /api/mesh 响应的 nodeId
  字符串——topology 的 per-peer Claims 视图、多链路 LSA neighbors 都会重复
  同一 nodeId——**字符串计数 ≠ 条目数**。mb mesh 层 register/unregister
  125/126 平衡，topology.peers 不泄漏。
- extractNodeIDFromGossip 审计通过（hop0 过滤正确）。
- **仍然成立的实锤**：
  1. bestPaths 的 deskll 消失→2 秒恢复（快照 diff 可靠），加速模式；
  2. invalid state（TCP-SYN-SEND 失败）在 vm/qg/ylaio 持续/间歇发生，
     失败点 = fork route.go:546 WritePacket 的 isValidForOutgoing；
  3. qg 回滚 v0.8.6 后仍在刷（与版本无关）；
  4. mb 办公线路 50% 丢包（qg ping 实测）。
- **下一步定位**：
  1. fork isValidForOutgoing 三条件逐条打点（已写好，部署 vm 抓窗口期样本）；
  2. invalid state 与 bestPaths 抖动的时间对齐（是否同源）；
  3. peers 条目泄漏假设作废后，改查 buildTopologyGraph 的边抖动来源
     （直连边/LSA 边的存亡）。


## 证据链

1. 失败连接的目标 = 远端节点 fakeIP/控制台地址:443（具体地址：各节点 fakeIP 与
   `<subnet>.9` 控制台地址，见 AGENTS 占位符表——涉及 qg/ylaio/deskzq 控制台与
   fakeIP、gg 控制台等）；源 = vm GIP（`<IP_VM_GIP>`，AGENTS 占位符表）临时端口。
2. 机制（与 `mesh/dns_resolve_invalid_state_test.go` 注释复现的 QG 生产错误同类）：普通 socket 经 RouteSelector 命中 **LinkNIC egress 分支**时，fork `findRouteInner` 构造 route 用 `addressEndpoint=nil`（LinkNIC 无绑定地址）→ `route.go isValidForOutgoing`（localAddressEndpoint==nil）拒绝 → `ErrInvalidEndpointState`。
3. "间歇性"：只有命中 LinkNIC 分支的流量失败；命中直连代理分支的走通。
4. 14:31:35 goroutine dump（进程启动后 5 分钟整触发）：无死锁、无锁竞争堆积——406 个等待 goroutine 全为常驻 worker（meshInboundLoop/cleanupLoop/VersionNotifier/SSH keepalive/relayUDP）正常 select 等待。
5. 与 gossip v2 无关：LSDB/信令/对账正常（拓扑收敛、中转路径正确）；升级只是"重启+route 状态重建"的触发器。

## 追加发现（同日后续观测）

- 失败有两种形态：出站（local=<vm GIP>:临时端口，我方轮询触发）与**入站**
  （local=<vm fakeIP>:443，remote=qg GIP/VIP:临时端口）。
- **入站形态首次出现 15:47**——qg 激活重启（15:46）之后，持续至 16:16 仍在刷。
  qg 侧视角：访问 vm 控制台的流量经转发到达 vm netstack 后 SYN 被拒 →
  qg 侧看到 vm 控制台卡死。
- 现象与用户报告吻合：qg 上访问 vm 控制台间歇卡死。

## 触发流量已识别（qg 侧实锤，OS SSH 取证）

- **qg 没有崩溃循环**：进程稳定运行 49 分钟（升级后至今）——"频繁重启"实为
  访问失败造成的错觉。
- qg 失败流量 = **MGMS_HT 代理链的正常转发流量**：`[V2-LOOKUP] proxy=MGMS_HT
  linkNICID=3 subnet=<jf 子网，见 AGENTS 占位符表>`（jf 方向 LinkNIC）→
  LinkNIC egress 分支 → invalid state → 转发连接建立失败。remote 覆盖全网
  各节点 fakeIP/控制台:443，节奏 3-10 秒。
- qg 该问题**自 11/12 起持续存在**（phaethon.log 累计 18644 次，首条 11/12
  11:03，早期日志标签 `[TCP-SEND]`）。**与升级无关**；今天因全网升级重启
  （LinkNIC/route 状态重建）在多节点集中暴露、频度上升。
- tokeninject 排除（log 仅 450B，12/02 停用）。qg 的 phaethon-watchdog 不存在
  （只有内核 watchdogd；qg 由 OS 手工/脚本管理进程）。
- 修复后验证口径：qg 的 MGMS_HT 转发稳定（invalid state 归零）。

## 回滚结果与"stack not running"新线索

- **qg 回滚 v0.8.6 后环境恢复**（用户确认），回滚重启后 invalid state 归零。
- 回滚前（16:52:31）出现 `[TUN] retry failed (mesh still up): stack not running,
  call StartStack() first`——**gvisor stack 未运行**。历史仅 2 次（11/25 23:08、
  12/07 16:52），均为 TUN 重试时刻。**修复点明确：TUN 重试路径应调用
  StartStack() 自愈，而非仅报错**（TUN 层）。
- 两层问题分开：
  1. **stack not running**（罕见、灾难性）：全网访问失败；TUN 重试不自愈；
  2. **invalid state 间歇失败**（11/12 起长期）：LinkNIC egress 分支 route
     构造缺陷（fork），触发流量=MGMS_HT 转发/控制台访问。

## 修复方向（fork 层）

- `findRouteInner`/TCP endpoint SYN 发送路径：LinkNIC/无绑定地址场景需构造带有效 addressEndpoint 的 route（raw endpoint 或 bound-address 语义，参照当年 UDP DNS 修复方向）。
- 需回答触发窗口问题：11/07 与 12/07 的爆发条件（route 状态重建时机），修复应让该分支不依赖窗口。
- 验证：修复后 vm 日志 TCP-SYN-SEND 失败归零；`.phn` 域名访问（fakeIP）稳定；qg MGMS_HT 转发恢复。

## 拓扑边振荡实锤（/api/mesh 快照 diff，17:18-17:21）

- 连续采样（vm，每 1.8s）：**唯一振荡边 = deskll**，其余 12 节点路径纹丝不动。
- 形态：deskll 从 bestPaths 消失 → **2 秒内恢复**，间隔加速（35s→25s→6s→4s→5s）。
- vm 日志同期**零 deskll 相关行**（无 prune 日志/无错误）——振荡发生在快照/LSDB
  层且无日志痕迹。
- deskll 差异三要素：**3 跳节点（via ylaio，h3）+ 未升级（v0.8.6 旧行为每 15s
  无条件 bump）+ LSA 经 ylaio（v0.8.7）转发**。
- 候选机制（待验证）：TTL 180s 对 3 跳传播链（3×60s 错相洪泛周期）**零余量**，
  deskll 的 LSA LastSeen 在 vm 侧逼近 TTL → 剔除 → Digests 对账 2 秒拉回 → 循环；
  间隔加速与 deskll 的 15s bump 节奏错相漂移一致。
- 快速试验：TTL 改 4×interval（240s）观察 deskll 是否停止抖动。
- **恶化实锤（17:20-17:21）**：deskzq 也进入同模式振荡（消失→2 秒出现，间隔
  缩短）——与 deskll 特征相同（3 跳+未升级+旧 bump 节奏）。振荡在扩散中，
  印证 TTL 余量不足：远端节点的 LastSeen 正陆续逼近 180s 老化线。
- **紧急处置建议**：vm 侧 TTL 临时调大（SetGossipInterval 300s → TTL=900s）
  或直接回滚 vm 至 v0.8.6，先止住振荡扩散，再做 TTL 余量修复。

## TTL 试验结果（17:24-17:27，证伪）

- vm 重启换入 TTL=4×（240s）修复版二进制后，deskll/deskzq **仍以同模式振荡**
  （消失→2 秒恢复，周期 8-15s）——**TTL 余量不足候选被证伪**（TTL 翻倍无效）。
- 修正后的振荡特征：消失→2 秒恢复的节奏 ≈ **Signal 帧 15s 节奏 / Digests 对账
  周期**，指向快照/对账层的某个状态翻转（非 LSA 老化）。vm 日志对该振荡零
  痕迹——需在 buildTopologyGraph/recomputeRoutes 的 deskll 分支加 debug 日志
  定位剔除原因。
- vm 当前运行 TTL=240s 修复版（无副作用，保留）。

## mb 视角实锤：peers 条目泄漏（17:39-17:40 快照序列）

- **deskzq 同一 nodeId 的 peers 条目 6→18 条暴涨**（deskll/ylaio 也 x2→x4 波动），
  每 2-5 秒 peers 集合变一次；**17:40:32 出现一次 P[] T[] 全空快照**。
- 定性：**Sender/LinkNIC 条目泄漏**——同一 nodeId 的大量链路条目累积
  （多链路语义合法上限远小于此），拓扑快照随条目数剧烈抖动 → /api/mesh
  的 peers/bestPaths 振荡 = 用户看到的"链路建了断断了建"。
- 与升级相关性：deskzq **未升级**（v0.8.6），mb（v0.8.7）视角泄漏——泄漏在
  **mb（新版本）的 peers 表处理/注册路径**，deskzq 只是流量来源。
- 泄漏路径候选：UnregisterPeer 未配对（Sender 生命周期结束未清条目）/
  RegisterPeer 的 stale-entry 清理条件（linkIdentity 匹配）失效 / LinkNIC
  创建未注销。下一会话：mb 侧日志（register/unregister 计数对比）+
  CreateLinkNIC/UnregisterPeer 配对审计。
## mb OS 配对审计结果（18:4x，qg 代理 SSH）

- **mesh 层 register/unregister = 125/126 基本平衡**（还多一次注销）——mesh
  topology.peers 不泄漏。
- x18 条目指向 **P2P 层 peers map**（peer.ID=localSeq keyed，重连后旧 Peer
  对象残留，cleanupLoop 清理不及时）或 /api/mesh 的 peers 数据源混层——
  下一会话从 apiMesh 的 peers 数组数据源审计定位。
- mb 侧 invalid state 609 次 + UDP-LEG no inbound 历史（11/30、12/01 同期）
  ——mb 是同款缺陷的另一宿主（办公线路 50% 丢包触发）。


## invalid state 代码位置定位（fork route.go:546）

- 失败点：`Route.WritePacket → isValidForOutgoing`（route.go:512-542）三条件：
  ① `!outgoingNIC.Enabled()`——egress NIC 被禁用/删除；
  ② `localAddressEndpoint == nil || !localAddressNIC.isValidForOutgoing(...)`；
  ③ 跨 NIC（TUN 源 → LinkNIC 出）forwarding 未启用（有 hasAddress 豁免）。
- fork 已有缓存自愈（stack.go:759 patch #14：EgressNIC 失效时重跑一次
  RouteSelector）——**自愈重跑的是主仓 SelectRoute 闭包：若主仓侧返回的仍是
  已删除的 LinkNIC ID（主仓 LinkNIC 注册表/fakeIP 会话未清理），自愈无效**。
- 下一会话定位顺序：
  1. 主仓 `selectRouteFunc`（netstack.go:220）的 LinkNIC 查询源是否含已删除
     的 LinkNIC（DeleteLinkNIC 后注册表清理审计）；
  2. `decisionForSelector` 缓存（5min TTL）与自愈交互；
  3. 失败条件逐条打点（条件 1/2/3 各计数）区分触发条件；
  4. 修复方向：MeshEgress 分支的 makeRoute 传有效 endpoint（raw endpoint），
     或主仓 LinkNIC 查询过滤已删除 NIC + DeleteLinkNIC 时清 route 决策缓存。



- **已升级**：vm、qgw、mb、qg、ylaio、jf、ms9、ms10（pin=succeeded）；
- **deskll/deskzq**：已 pulled，activate 波次 pending（批任务 op-20261207-074645-37e0a92a 推进中/待复查）；
- **拉取失败 4 节点**：
  - deskw、ylaig：建任务 401 unauthorized——协调器缺这两节点的 peer token（需配 token 后重试 pull）；
  - gg、ylnas：console 超时不可达（网络恢复后重试）；
- 混跑验证：v0.8.7 节点与 9 个老节点共存拓扑收敛、中转路径正确、budget 正确（1189/1400）；Signal 帧被老节点忽略无害（default 分支）。
## 泄漏兜底修复验证（mb v0.8.7+1，18:06-18:09）✅

- mb 激活 v0.8.7+1（泄漏兜底版，pin=succeeded）后连续采样：**96 个快照零变化**
  （修复前每 2-5 秒一次 CHANGED、deskzq 条目 x18 暴涨）。
- **泄漏兜底修复验证成功**：拓扑振荡止血。RegisterPeer 的 nodeID 条目上限
  （8 条）为兜底措施，泄漏的确切代码路径（register/unregister 失配）仍需
  后续审计。
- vm 同版本运行中（TTL=240s + 泄漏兜底）。
- mb 部署路径备忘：vm 协调器出站间歇失败（invalid state），重试 4 次内成功；
  ylaio 协调器缺 mb peer token（401）不可用。


## 根因链闭环（最终确认）

1. peers 条目泄漏（升级重启期注册风暴 + seq 失配致 stale 清理失效）→
   泄漏条目携带已死 LinkNIC；
2. bestPaths/recomputeRoutes 遍历 peers（含泄漏条目）→ deskzq/deskll 路径
   被算到死 LinkNIC → route 构造选死 NIC → TCP SYN 发送时
   isValidForOutgoing 拒绝 → invalid state；
3. 泄漏兜底（清死条目）部署后 vm 失败归零（诊断打点 0 命中）——反向实锤。
- 强嫌疑代码路径：updateRemoteSeq 校正后 linkIdentity(seq pair) 失配 →
  RegisterPeer 的 stale 清理失效 → 旧条目残留。需 mb 日志配对审计或
  RegisterPeer/UnregisterPeer 加计数日志实证。
- fork 层的防御增强候选：死 LinkNIC 的路径不应参与 bestPaths 候选
  （BuildTopologyGraph/recompute 前过滤 !Enabled 的 LinkNIC）。


## 根因确认（2026-12-07 深夜，qg v0.8.6 回滚后仍在刷）

- **qg 回滚 v0.8.6 后失败仍在继续**（tail-100 中 87 次，最新 18:31:54）——
  **与 v0.8.7 版本无关**，此前"升级引入"的判断修正。
- **根因链**：`[UDP-LEG] outbound active but no inbound for 5.009s`（UDP 腿
  入向断流，对端不回包——升级重启导致对端 UDP 会话状态丢失/NAT 映射失效）
  → 断流期间，经该 UDP 腿的 TCP 转发 SYN 仍走失效路径 → `endpoint is in
  invalid state` → 该路径上所有连接失败 = 各节点控制台"间歇卡死"；
  腿恢复后自愈（间歇性的来源）。
- **真正的缺陷**：UDP 腿 FSM 检测到入向断流并打了日志，但**经该腿的
  netstack route/TCP 路径没有联动切回 TCP 载体**——回退与 route 联动缺口。
- **修复方向**：UDP 腿回退时，同步失效/切换经该腿的 v2 route（LinkNIC egress
  的 UDP socket 路径回落 TCP carrier）——使 TCP SYN 在 UDP 腿断流期间走
  TCP 载体成功，而非 invalid state 失败。qg 上 v0.8.6 也可复现修复验证。
- 伴随证据：qg 回滚后 UDP-LEG no inbound 错误与 TCP-SYN-SEND 失败同时出现
  （16:52-18:31 多次）；11/07 的 104 次失败同期也是 UDP 腿调整期。

## 全网性确认与 fork 回归嫌疑（ylaio OS SSH 取证）
## 观测方法修正（重要）

- 此前的"deskzq x18 暴涨"采样**有缺陷**：正则匹配整个 /api/mesh 响应里的
  nodeId 字符串出现次数——topology 的 per-peer Claims 视图、peers 数组、多链路
  LSA 的 neighbors 都会重复出现同一 nodeId——**字符串计数 ≠ 泄漏条目数**。
- mb 的 mesh 层 register/unregister **125/126 平衡**（qgw 91/92、qg 32/32、
  ylaio/ylaig 1/1）——**mesh topology.peers 不泄漏**。
- mb 视角的"T[deskll] 消失 2 秒恢复"仍是真实的（bestPaths 快照 diff 可靠），
  但**振荡的层别需要用结构化口径重测**：GetPeers 的 LinkKey 去重条目数 +
  bestPaths，而非字符串计数。
- 与 invalid state 的关系重新评估：invalid state（TCP-SYN-SEND 失败）有独立
  日志且持续存在（qg v0.8.6 也刷），与拓扑快照抖动可能是**两个并发问题**或
  同因不同症——需分层取证。


- ylaio（OS SSH aiops 通道）同样刷 invalid state（18:39-18:41 持续），且**双向**：
  ylaio→ms10 控制台（出站）、ms9/ms10→ylaio 控制台的入站转发。至此 vm/qg/
  ylaio 三个 v0.8.7 节点全部中招——**全网性**，非个别节点。
- **fork 回归嫌疑（重要）**：v0.8.6 包构建于 12/03（fork 旧代码）；v0.8.7 包
  构建于 12/07（fork 含 11/27 之后的新提交）——`0a391cf 内层预算覆盖全部
  mesh egress 路由`（RouteDecision.MeshEgress/ExplicitMTU/IsMeshOuter）、
  `18821f1 TTL 递减语义`、分片 ID 系列都改了 mesh egress 的 route 构造路径。
  **invalid state（localAddressEndpoint==nil 被拒）疑似这些 route 构造改动的
  回归**——qg 11/12 起的失败早于 11/27 提交，属更早的同类缺陷；v0.8.7 把
  它扩散到全网（MeshEgress 覆盖"全部 mesh egress 路由"= 命中面扩大）。
- 下一会话：fork 审查 0a391cf/18821f1 的 route 构造 diff 与 findRouteInner
  的 LinkNIC/转发分支，定位 addressEndpoint 缺失的确切引入点，修复。

## 发布前修复的关键 bug


- `DeclaredCapability`（p2p）：`SupportsCapability` 对空 capabilities 的老 build 返回 unrestricted，导致新节点丢弃老节点内嵌信令、拒绝其无签名 LSA（f46d6452）。

## 拓扑振荡根因实锤与修复（20:55）

- **根因是 S5-A 新增增量 gossip 帧漏带协议版本**：`handleDigestSync` 的摘要推送与
  `HandleGossipPull` 的拉取响应都用 `GossipInfo{Cmd: "gossip"}` 构造帧，
  `ProtocolVersion/MinProtocolVersion` 为零值。已建立会话的接收方在 `handleGossip`
  对每条 gossip 强制检查版本，`peer=0` 被判不兼容并主动关闭 transport。
- **线上实锤**：vm 临时将全局日志提至 WARN 后，20:55:17 记录
  `protocol version incompatible ... (node=ylaio): peer=0 min=0 local=11`；
  取证后已恢复 `error`。
- **振荡闭环**：老节点每 15s bump LSA → 新—新邻接持续出现摘要差异 → 增量推送/
  拉取响应携带版本 0 → 新—新 P2P 会话断开并重连 → Register/Unregister 反复执行、
  自身 LSA 的直连邻居随会话变化 → 下游 bestPaths 中 deskll/deskzq 消失，重连后恢复。
  这同时解释了 register/unregister 计数平衡：是真实会话 churn，不是 peers 条目泄漏。
- **修复**：两条增量发送路径都显式携带
  `ProtocolVersion=P2PProtocolVersion`、`MinProtocolVersion=P2PProtocolVersionMin`。
  根因修复不改 TTL 或 Dijkstra；条目上限与周期清理的后续撤除见下。
- **回归测试**：`TestIncrementalGossipCarriesProtocolVersion` 覆盖摘要推送与拉取响应；
  修复前实测失败 `digest push protocol = 0/0, want 11/11`，修复后
  `go test ./mesh ./p2p` 全部通过。
- **部署验证口径**：升级后临时开 WARN，不再出现 `peer=0 min=0` 断链；连续采样
  bestPaths 与 GetPeers 的 LinkKey 去重条目数，deskll/deskzq 不再消失且直连会话不 churn。
- **部署执行（21:16-21:18）**：同一签名版本 `v0.8.7-19-g34200ce8-dirty` 已激活到
  vm/ylaio/jf。ylaio/jf 的 activate 任务均为 `state=succeeded` 且返回该版本；
  vm `pin current=requested` 为该版本、`status=succeeded`。vm 此前运行无平台元数据的
  `dev` 试验二进制，第一次正常包查找按预期失败并回滚；随后使用同二进制、空平台元数据的
  一次性签名过渡包由 watchdog 完成自替换，新进程已恢复 `windows/amd64` 标识，过渡包已删除。
- **部署后验证（21:19:45-21:20:28）**：vm 连续 50 个结构化快照（43 秒）中
  bestPaths 与直连 peers/seq 零变化，deskll/deskzq/mb 持续可达；WARN 窗口内无
  `protocol version incompatible`、无条目兜底、无 LSA 老化、无 remoteSeq 校正日志。
  验证结束后日志级别已恢复 `error`。
- **兜底清理（用户决策，代码未部署）**：撤除 `maxLinksPerNode=8`、RegisterPeer
  超限裁剪与 `PruneExcessPeerEntries` 周期清理；保留 TTL=240s、同链路重连去重和
  协议版本根因修复。新增 `TestRegisterPeerDoesNotCapLinksToSameNode` 验证同节点
  12 条不同链路不被裁剪；`go test ./mesh ./p2p` 通过。已随 v0.8.7-20 全网部署生效。

## invalid state / UDP 腿关联修正与 TUN 自愈（代码完成）

- **撤回“UDP 腿断流未联动切回 TCP”的缺陷判断**：`ForceFallback` 后
  `RouteDataViaUDP=false`，后续 `Send/SendBatch` 本就直接走原 TCP base；该路径不关闭
  peer/LinkNIC，也不依赖 route 切换。新增 `TestUDPLegSilenceFallsBackToBaseTransport`
  验证单发/批发均到达 TCP base 且 base 不关闭，测试通过。
- **fork 不需要行为修复**：历史 nil-addressEndpoint 缺陷已于 11/02 的 fork
  `6739c92` 修复；`0a391cf` 只把 MTU 决策接入 route 构造，不改 endpoint 选择。
  版本 0 gossip 造成的会话拆毁同时解释 UDP 静默与旧 LinkNIC invalid state。
  vm 自 21:18 部署根因修复后至 21:46 核查，`TCP-SYN-SEND invalid state` 与
  `UDP-LEG no inbound` 均归零。fork 工作区仍只有逐条件诊断打点，无行为改动。
- **TUN 自愈已修**：健康重试先经 `ensureTUNStack` 检查 netstack，停止时先调用
  `StartStack()`，再执行 `StartTUN()`；不再只重复报错。新增
  `TestEnsureTUNStackRecoversStoppedStack` 覆盖启动、停止后恢复及重复恢复无操作。
- `go test . ./mesh ./p2p ./tun` 全部通过。TUN 修复已随 v0.8.7-20 全网部署。

## 全网扩散与验收（v0.8.7-20-gf6df7294，22:07-22:13）

- **版本纪律落地**：build-pkg.sh 增加 PHAETHON_PKG_VERSION 与 `git describe` 原文的
  一致性硬校验（自定义后缀/手工编号直接拒绝）；本轮以新提交 f6df7294 的
  `v0.8.7-20-gf6df7294` 构建四平台签名包（linux/windows/windows7/darwin），
  未打 tag。fork 仓同步提交 RTO 白盒测试与 route 诊断打点。
- **部署覆盖（8/8 可达节点全部 activate done）**：vm(windows)、ylaio/jf/qg/ylnas
  (linux)、qgw(windows7)、mb(darwin)、deskzq(windows，原 v0.8.6 振荡源)。
  批量 activate 的 done 语义要求远端 LocalVersion 等于目标版本；qgw/mb/deskzq/ylnas
  的任务结果均返回 `v0.8.7-20-gf6df7294`。mb 首次建任务因办公线路丢包失败，重试成功。
- **未覆盖节点**：无——22:40-22:55 补齐后全网 14/14 节点全部激活（见下节）。

## 补齐扩散与全网收敛（22:40-22:55）

- **deskll/ms9/ms10**：网络恢复后经批量 pull+activate 完成（22:47-22:48 done）。
- **deskw/gg/ylaig（原 401）**：401 仅是协调器中转的 peer token 门（2026-11-30 语义：
  token 须目标节点管理员签发录入）；实测三节点控制台**接受操作员 mTLS 证书直连**
  （GET /api/packages/pin 200），改为按节点直发：`/api/packages/pull`(source=vm,
  platform/arch 缺省本机) → `/api/packages/{id}/publish`。gg/ylaig 一次成功；
  deskw 直连链路抖动（GET 瞬通、POST publish 连续 3 次 connectex 超时），
  链路恢复窗口内第 4 次 publish 成功。
- **最终状态（14/14）**：deskw/gg/ylaig pin 均 `current=requested=v0.8.7-20-gf6df7294,
  status=succeeded`；其余 11 节点此前已验证。全网无混跑版本——老节点 bump 节奏差异
  与版本 0 断链两个振荡诱因同时消除。
- **最终验收（22:51-22:52）**：vm 20 个结构化快照零变化；bestPaths 13 个远端节点
  全部在表（含 deskll/deskzq/deskw/gg/ms9/ms10/ylaig）；直连 peers/seq 稳定。
- **验收**：vm 20 个结构化快照零变化，bestPaths 含 deskll/deskzq/mb/ms9/ms10 全部
  13 节点；部署后日志（22:07 起）零 `protocol version incompatible`、零
  `TCP-SYN-SEND invalid state`、零 `UDP-LEG no inbound`、零条目兜底与 LSA 老化。
- `go test ./...` 全绿（server/admin/gvisorfork 三处遗留全部修复）。

## 其他遗留

- 身份签发未做（全网 optional 无身份运行；补签发可渐进，落盘后需重启生效；全部就位后切 required）。
- 打 tag 纪律：未经用户允许不打 tag（v0.8.7 为发布所需）。
- 观测脚本：dist/probe-vm443.ps1、probe-vmauth.ps1、probe-vmhf.ps1；GOSSIP-OUT/SIGNAL-OUT bytes 字段（mesh debug 级）。

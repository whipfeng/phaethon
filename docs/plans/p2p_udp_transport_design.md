# P2P 数据面 UDP 腿设计（链路级协商 + SOCKS5 首版）

**状态**: DRAFT（v3：用户定稿——链路级能力宣告、gossip 协商端口、0.0.0.0:P 寻址、TCP 兜底）
**创建**: 2026-11-03
**修订**: 2026-11-04 实现修订 R1——所有 gossip 构建路径都必须注入 udp/udpPort（见 §3 末"协商字段注入路径"）；实现修订 R2——三条注入路径收敛为一条（mesh 层单构建路径 + normalCh 立即触发）
**目标版本**: v1.0.0（首版仅 SOCKS5）
**关联文档**: [p2p_mesh_data_frame_loss_design.md](p2p_mesh_data_frame_loss_design.md)、[htunnel_p2p_direct_mode.md](htunnel_p2p_direct_mode.md)

## 1. 设计总则

- **UDP 腿是既有 TCP P2P 链路的可选叠加数据腿，松耦合**：TCP 腿永存且唯一承载 gossip（广播+协商+会话引导）；UDP 腿只承载 LinkPing/LinkPong/FrameMeshPacket，可随时整体回落 TCP，会话不中断、不死亡
- **链路级粒度**：能力宣告、端口分配、腿状态全部按"一条 TCP 会话（一个代理腿）"独立进行，与节点级无关
- **不新增帧类型**：协商借 gossip JSON 加两个字段；数据面帧格式不变
- **首版仅 SOCKS5**，但配置与机制对未来协议可扩展（§5）

## 2. 现状关键事实

- `FrameTransport` datagram 语义（`frame/transport.go:20-32`）：允许丢/乱/重，UDP 丢包契约天然满足，消费方零改动
- 帧格式 `[type:1B][len:2B][payload]`（gossip 0x12 / ping 0x14 / pong 0x15 / mesh 0x20）
- 客户端 `DialPacket()` 全类型已有（`dialer/dialer.go:86`）；SOCKS5 = `Socks5UDPAssociate`（`dialer/socks5_udp.go:231`），返回通用中继 PacketConn，每次 `WriteTo(payload, dst)` 带标准 SOCKS5 UDP 封头
- 服务端收包点：SOCKS5 `socks5UDPRelay.run()`（`server/socks5.go:342`）——datagram 在此解析目标并决定转发，**UDP 腿交付分支就加在这里**
- 会话入口：客户端 `P2PDialer.DialP2P()`（`dialer/socks5.go:81`）；服务端 `p2p.HandleP2PTransport(t, address)`（`p2p/p2p.go:2336`）
- gossip 构建**本来就是逐 peer 的**：mesh 周期循环每 peer 新建 `GossipInfo`、独立 split-horizon 过滤路由/域名/子网、独立 marshal（`mesh/mesh.go:2724-2737`）；`broadcastGossipToPeer` 同样逐 peer（`p2p/p2p.go:2055`，含每链路 Seq/FriendlyName）→ **加链路级 UDP 字段零架构改动**
- LinkNIC MTU=1600（`mesh/link_nic.go:49`，为 IPIP 外层头预留空间）；UDP 腿的端到端预算由 `tun.OverlayMTU=1400` + fork 广告 MSS clamp 1360 保证：内层 1400 + IPIP 20 + frame 3 + UDP 8 + outer IP 20 = 1451 ≤ 1500。**修订 R3（2026-11-13，推翻 v3.2）**：实测内层 ~1500B 时每个数据报被外层 IP 分成 2 片，丢一片整报作废（承载一个完整内层 TCP 段），内层 TCP 退避到 19~21s 停顿/BrokenPipe；因此必须做 MTU 预算，且应在**源头**做（TUN 适配器 MTU 与端点 MSS 钳位），而不是按帧大小切换载体

## 3. 协商与数据通路

**角色**：一条 TCP 会话的拨号侧 = 主动端，监听侧 = 被动端（每条链路独立协商）。

```
主动端                                                     被动端
─────                                                     ─────
gossip(udp:true) ──TCP────────────────────────────────────► 见宣告：
                                                            分配端口 P（每链路独立），
                                                            登记 P→会话逻辑监听
                ◄────────────────────gossip(udpPort:P)───  回带端口
DialPacket() 建标准 UDP ASSOCIATE（透明，零改动）
WriteTo(frame, 0.0.0.0:P) ──UDP通道──► 收包分支：dst=0.0.0.0:P
                                        命中登记 → 帧入会话
                ◄──UDP回包(src=0.0.0.0:P)── 条件满足才走 UDP 回：
                                        gossip 仍有宣告 且 收到过对方 UDP
```

- **datagram 目标 `0.0.0.0:P`**：unspecified 地址不可能与真实互联网目标冲突；SOCKS5 回包封头 src 原样回显目标（`server/socks5.go:593` 现有机制），主动端可校验 src 端口 == P
- **载荷** = 现有帧格式一字节不变
- **MTU 预算在源头保证（R3，2026-11-13）**：不做应用层分片，也不按帧大小切换载体；而是把内层包限制在 1400B（`tun.OverlayMTU`，三平台下发到 TUN 适配器 + gvisor fork 广告 MSS clamp 1360），使每个 UDP 数据报（1451B）天然低于 1500 路径 MTU。这样整条流始终留在 UDP 单载体、有序、无分片。超预算帧只计数/告警（`legOversize`），仍走 UDP 由 IP 层重组——出现即说明有内层包绕过了 MTU/MSS 约束，是 bug 而非路由依据
- **加密按链路复用代理凭据（R6，2026-11-19）**：没有全局 `p2p-key`。UDP leg 直接复用所属代理链路的自身凭据派生 AEAD 密钥（域分隔 `phaethon-udp-leg-v1:`）：h_tunnel/Trojan 用其密码（Trojan 两端统一用 `SHA224(password)`，与服务端认证值一致），SOCKS5 配置了密码则复用、未配置则明文。两端各自从本地同一代理配置派生，无需额外密钥分发。P2P 帧层不再有全局 PSK；主载体由载体协议自身保护（h_tunnel/Trojan 加密，SOCKS5 依赖链路环境），lane 亦然。加密后单报最大 1491B（1400+20+3+40+8+20），仍 <1500，但 1492 的 PPPoE 路径只剩 1B 余量
- **直连 UDP，弃用 UDP ASSOCIATE（R5，2026-11-13）**：代理只负责可靠控制通道，不再借用 SOCKS5/Trojan 的 UDP relay。
  - 主动端 A：本地 bind 一个临时 UDP socket，目标 = 控制链路对端 IP（`proxy.Server` / `proxy.URL` 的 host）+ 被动端 gossip 回来的 `udpPort:P`。
  - 被动端 B：从 `dialer.ListenUDP()`（与 SOCKS5 relay 相同的配置端口范围）bind 真实 socket :P，收到 A 的包后用包源地址回。
  - 先 ping 探测：A 在 Negotiated 态用 LinkPing 走 UDP；收到回包后才把数据从 TCP 切到 UDP；K 秒无回包则回退 TCP 并退避。
  - 控制链路断开 → leg 的 `Close` 关闭 socket，端口释放。
  - 开关：代理的 `p2p-udp`（控制台“UDP 直连”），仅对 P2P 兼容类型（SOCKS5/Trojan/H_TUNNEL）生效；用户根据对端 UDP 可达性决定是否开启。
  - 旧路径删除：`udp_leg_registry`、SOCKS5 relay 的 leg 拦截、`dialer.UDPDialer` 依赖。
  - 打洞/中继是另一个课题，本版不实现。
- **回路径准入（被动端）**：必须同时满足 ①该链路 gossip 仍有 `udp:true` ②确实收到过该链路 UDP 消息——才记住对端返回地址并选择 UDP 回；否则一律 TCP

### 协商字段注入路径（实现修订 R2，2026-11-04 收敛）

`udp/udpPort` 是**查询式**注入：发送侧构建 gossip 时向本端 leg FSM 查询当前宣告状态。**构建路径唯一、注入点唯一**：

| 项 | 内容 |
|---|---|
| 唯一构建路径 | mesh 层 gossip 构建器（`mesh.go` gossipWorker，逐 peer 构建并做 split-horizon 过滤） |
| 唯一注入点 | `info.UDP, info.UDPPort = peer.Sender.GossipFields()`（PeerSender 接口扩展） |
| 触发方式 | ① 15s 周期 ticker（现有）；② 腿 FSM 进/退宣告态 → `MeshManager.TriggerGossip()` 向 normalCh 入队 `gossipBroadcast` 事件——与周期广播**共用同一构建器**，变更即时补发一帧，不另建发送路径 |

会话建立的 p2p 层一次性 gossip（`broadcastGossipToPeer`）是**引导帧**：此刻对端尚未注册进 mesh，无法经 mesh 构建器发送，只能由 p2p 层直发。它只携带连接建立所需字段（Seq/Routes/Subnets/DomainSuffixes），**不带** udp 字段——此刻双方 FSM 均在 None，对端收到"无 udp 字段"无副作用；进入宣告态后由触发②立即补发带字段帧。

**R2 删除的路径**（R1 时共三条，同一字段三处维护、语义易漂移；用户裁定"三条路径变为一条路径"）：
1. p2p 层 5s 周期重通知机制（`SetGossipNotify` + tickLoop 节流块）——职责由触发②取代
2. `broadcastGossipToPeer` 内的 leg 字段注入——构建职责收归 mesh 层唯一出口
3. `BroadcastGossipToAll`（p2p 层，无任何调用方，死代码）

**事故记录（R1 动因）**：首版实现只在 p2p 层两条路径注入。mesh 层 15s 周期 gossip 不带 udp 字段 → 接收侧 FSM 每 15s 看到一次 `udp:false` → 被动端立即 withdraw 解端口、主动端清 peerPort → 双方协商状态被周期性强拆（实测 QG 每 15s 重新 allocate 递增端口、VM 周期性退避重拨，UDP 腿永远无法激活）。修复（R1）= mesh 层同样经 `PeerSender` 接口查询注入，gossip 帧格式与接收侧解析零改动。

## 4. 状态机与 fallback（设计核心）

每链路独立状态机：

```
                配置开 p2p_udp（本端）
   无腿 ────────────────────────────► 宣告中( gossip 带 udp:true )
     ▲                                    │
     │                              DialPacket 成功
     │                                    ▼
     │                              有通道 ──gossip 收到 udpPort:P──► 已协商
     │                                    │                            │ 发送数据 dst=0.0.0.0:P
     │                                    │                            ▼
     │                                    │                         待激活
     │                                    │                            │ 收到首个 UDP 回包
     │                                    │                            ▼
     └────── K秒无UDP回流◄──── 激活 ◄──收到UDP且条件满足────── 被动端
              (TCP gossip 正常)              │
              撤回宣告,数据回TCP                │ UDP 腿静默死亡(同左 K 秒判定)
              退避 R 秒后重试 ─────────────────┘
```

fallback 规则：
1. **会话生死永不依赖 UDP 腿**：gossip 恒走 TCP，UDP 腿任何异常最坏结果是回到今天的纯 TCP 行为
2. **建不起来**（DialPacket/ASSOCIATE 失败）：保持宣告，退避重试（R=60s）；对端永远走 TCP，无感
3. **单向不通**（能发收不到回，如入向 UDP 被封）：主动端"待激活"状态 K=10s 内收不到任何 UDP 回包而 TCP 正常 → 撤回宣告、数据回 TCP、退避重试；被动端因条件②不满足从未走 UDP，无感
4. **中途静默死亡**（运营商限速断流）：同 3 判定（激活态 K 秒无 UDP 回流）
5. **对端关开关**：宣告字段从 gossip 消失 → 本端解除监听、数据回 TCP（被动端可选立即解除，在途帧丢失可容忍）
6. **回落期间 ping/pong 自动回 TCP**（与数据帧同路由函数），链路质量测量不中断；UDP 激活时 ping/pong 走 UDP（测的就是数据真实通路）

## 5. 配置与扩展性

```json
{ "name": "qg", "type": "socks5", "p2p": true, "p2p_udp": true }
```

- `p2p_udp` 挂 Proxy 配置（链路级），缺省 false = 与今天 bit 级一致
- 首版：非 SOCKS5 类型返回"unsupported"，等同关闭（info 日志）
- **未来协议扩展点**（现在不实现，接口先定好）：
  - 客户端：只要该类型的 `DialPacket()` 是真 UDP 线上 + `WriteTo` 可携带自定义目标，即可复用整套机制
  - 服务端：各服务器收包处实现同一交付分支（模式：解析 datagram → dst 为 unspecified → 查 p2p 端口登记 → 命中交付/未命中走原路径）。Trojan/h_tunnel 可加但无性能收益（其 UDP 线上仍是 TCP），故首版不做
  - Shadowsocks 等外部服务器（非 phaethon 进程）无法本地交付，永不支持

## 6. 改动面

| 层 | 位置 | 内容 |
|----|------|------|
| 配置 | `config/config.go` | `Proxy.P2PUDP *bool` + IsP2PUDP() |
| p2p 层 | `p2p/p2p.go`（会话/peer 结构） | 每会话 UDP 腿对象：状态机、端口登记、收发路由、gossip 字段注入（按会话构建载荷）、K/R 定时器 |
| 帧层 | `frame/packet_leg.go`（新） | datagram⇄帧 编解码（纯函数，纯本地单测）；无分片概念 |
| 客户端 | `dialer/socks5.go` `DialP2P` | `p2p_udp` 分支：DialPacket → 包 UDP 腿；失败走现有 TCP（行为不变） |
| 服务端 | `server/socks5.go` `socks5UDPRelay.run()` | 解析后加分支：`dst.IP.IsUnspecified()` → 查 p2p 端口登记 → 命中交付，未命中走原路径 |
| admin | 会话列表 | 会话行显示 udp/tcp 传输形态徽标 |

## 7. 实施步骤

- **Phase 0**：`frame/packet_leg.go` 编解码 + 腿状态机纯逻辑单测（不碰网络）
- **Phase 1**：p2p 层腿管理 + gossip 字段 + SOCKS5 客户端/服务端分支 + 配置开关
- **Phase 2**：VM↔QG 实链路验证（含关 UDP 防火墙模拟 fallback）+ iperf3 TCP/UDP 腿吞吐对比基线入 docs/issues/
- **Phase 3**（未来）：其它真 UDP 协议接入（Shadowsocks/Hysteria2）

## 8. 验证标准

- `p2p_udp` 关闭/未配置：全部行为与现状 bit 级一致（现有 e2e 原样通过）
- 开启：VM↔QG mesh 数据面正常，admin 会话显示 udp 形态
- fallback：阻断 UDP 后自动纯 TCP 运行、业务无感；恢复后自动重新协商
- 不侵入阻塞调用、不拿业务锁（与 StallMonitor 兼容）；无 TUN 绕排他性

## 9. 未决问题

1. gossip 字段最终命名（`udp`/`udpPort` 或 `ulp`/`ulpPort`），Phase 1 前与现有 GossipInfo 字段风格统一
2. ~~UDP 腿满载包的外层 IP 分片损耗（初判可容忍），Phase 2 iperf 实测验证；数据差再议对策~~
   （2026-11-26 已定稿，见 §10）
3. 双会话（同对端两条链路）各自独立协商端口，互不干扰——gossip 逐 peer 构建天然支持

## 10. 入口侧 UDP 尺寸约束结论（2026-11-26 定稿）

**结论：modeb（代理 server 入口：trojan / socks5 / htunnel 的 UDP ASSOCIATE）不做任何 MSS 或尺寸
控制，payload 原样透传。这是正确现状，不修改、不加兜底、不监控告警。**

代码事实：

- `server/trojan.go:309-326`：读 2 字节 length（≤65535）后整包读入 payload，无裁剪无检查；
  socks5 / htunnel 同构，读缓冲统一 65535。
- DIRECT 分支 `server/trojan.go:349-350`：`udpLn.WriteTo` 直发，分片交给本机 OS 按出口 MTU。
- 走代理/mesh 分支 `server/trojan.go:362` → `dialer.NewUDPDialer(proxy).DialPacket()`；
  `dialer/dialer.go:475-482` meshAwareDialer 仅委派到底层协议的 UDP ASSOCIATE。
- 唯一尺寸约束在 leg 层：`p2p/udp_leg_transport.go:22` `legFragmentLimit = 1500-20-8 = 1472`，
  超过则外层 IP 分片并累加 `legOversize`（`:257-264`，健康时恒为 0）。
- 对照 TUN 入口：overlay MTU 1400 + fork advertised-MSS clamp 1360（`mesh/netstack.go`）；
  MSS 是 TCP 选项，对 UDP 不生效。
- 理论上限：overlay MTU 1400 → 应用层 UDP payload ≤ 1372（1400-28）。实际应用远低于此
  （DNS <512、QUIC 默认 1200），大包场景本就依赖 IP 分片，属正常工作方式。

不处理的理由：

1. UDP 没有 MSS 是协议事实，不是实现缺陷；等价物只能由应用自己做（QUIC 的 1200 即此意）。
2. 入口无从得知出口 MTU：截断破坏报文语义（UDP 不是流，不可重切），丢弃会把本来能通的应用搞挂；
   违背既定原则——该失败就失败，不在核心路径加阻塞或兜底。
3. 应用发大包且分片成功、业务正常 → 与 mesh 无关，不主动排查、不追查应用。

`legOversize` 仅作诊断计数器（真出故障时判断是否为分片放大丢包），不监控、不告警。

## v4（2026-12-17）：UDP 主力数据腿的稳定性修复（ADR）

**背景**：UDP 腿是主力数据通道。现网复现（qg↔qgw 直连 UDP）：
- 浏览器冷加载 DOMContentLoaded 18.5s / LCP 22.8s / load 104.8s；
- qgw 侧 `[LANE-INFLIGHT] inflight=2KB cap=64KB rtt=666ms srtt=648ms minRTT=39ms rate=5.2KB/s`；
- QG 侧历史上多次 `[UDP-LEG] outbound active but no inbound for ~5.9s`；
- qgw 运行版本落后（v0.8.7-133），缺少最近的 lane/RACK/容量修复。

**决策**：

1. **lane 速率采样只接受"实际交付"区间**：`rx == rateAcked` 的区间视为 app-limited（无在途数据）或 ACK-stall（有在途但对端交付未前进），不再把 0 写入 `rate` EMA 与 `paceRate` 窗口；保留最近一次有效交付率。真实降速仍以正样本进入，并在 2s 窗口内收敛。这样一次停顿不会把整流器永久压到几 KB/s。
2. **UDP 腿黑洞检测 5s → 1s**：仅当本端在 3s 内持续出流、且 1s 内没有任何 UDP 入流时触发；立即撤回到 TCP，同时 `ForceFallback` 以 2s/4s/8s…（上限 60s）快速重建；收到 UDP 入流后计数复位，恢复后自动切回 UDP。
3. **保留 TCP 兜底与 gossip 协商**；不改变 UDP 报文语义与端口注册机制。
4. lane ACK 继续走 base 控制通道（可靠且优先），不占用 UDP 数据腿。

**影响**：只影响 p2p lane 速率估计与 UDP 腿 FSM 的回退节奏；路由、E2E、TUN 转发不变。

**验证**：单测覆盖"零交付区间不塌缩/恢复"与"ForceFallback 2s→4s 快速重建"；现网 qg↔qgw UDP A/B（单流 1MB、6×7MB、浏览器冷加载 LCP/DCL）。

## v5（2026-12-17 晚）：UDP 腿 pacer 速率自锁修复

**背景**：v4 之后现网仍复现 UDP 腿吞吐被压在 ≈80–114KB/s（qg↔qgw 单流 1MB）。
A/B：临时关闭 qgw `POST /api/p2p/pacing {"enabled":false}` 后同命令立即 1.1–1.9MB/s（约 15×）；恢复后短时仍快，静默几十秒又跌回 ~80KB/s。根因：

1. `laneFlow.onAck` 只要 `rx` 有增长就把 `(rx 增量)/dt` 记为一个容量样本，但空闲小流量（约 7 个小包/s 的保活/API）也会产生非零低样本；跨空闲的 `dt` 还会被拉大，使样本更低。
2. `paceRing` 只保存最近 10 个样本且不按时间过期（无新样本时旧样本也不老化）；`paceRateLocked = max(ring)` 很快被这些小流量样本淹没，pacer 落到下限 64KB/s。
3. pacer 按该低速率发送又使对端交付率 ≈ paceRate，样本于是始终等于低速率，形成自锁，无向上探测。

**决策**（简化 BBR 速率估计 + probe_bw）：

1. **样本有效性（app-limited 过滤）**：仅当本速率窗口内发送端确实饱和（`tx 增量/dt ≥ 0.5 × 当前 pace 速率`；尚无估计时要求单窗口 offer ≥ 64KiB）、`rx` 有增长、且窗口 `dt ≤ 500ms` 时，才记录 `rx增量/dt` 为容量样本；跨空闲/ACK 停顿的窗口只重置基线，不采样。`rate` EMA 同步只吃有效样本。
2. **样本时间戳与过期**：`paceRing` 样本带时间戳，窗口最大值只统计最近 2s 的样本；窗口内没有有效样本时保留上一次有效 `paceTarget`，不塌缩为 0。
3. **向上探测**：`paceTarget = windowed max`；当交付速率贴近目标（`s ≥ 0.85 × m`）时，以 `1.25×` 增益做 200ms 短探测（pacer 仅平滑突发，不充当吞吐上限）。探测使窗口最大值提高则保持 500ms 探测周期继续上探；否则周期翻倍退避到 4s。真实容量下降时，旧高样本 2s TTL 过期后 `paceTarget` 回落到新的窗口最大值。
4. 运行时开关（`/api/p2p/pacing`）语义不变。

**影响**：仅 `p2p/lane_flow.go` 的 legFlow 速率/pace 目标计算与单测；不改报文格式、路由、E2E、TUN 转发。

**验证**：单测覆盖「空闲小样本不污染」「跨空闲不计样本」「真实降速 2s 内收敛」「低值锁定可被 probe 解锁」；现网 qg↔qgw A/B 与 github 下载复测。

## v6（已回退，2026-12-17 晚）：Dijkstra 带宽加权

**提案**：Dijkstra 松弛时按带宽加权（effCost = rawCost × maxCap / hopCap），让高带宽路径优先。

**实验与结论（v151 全网灰度后撤回）**：
1. 容量是**端到端投递速率**（per-peer session）。同一目标的多条路径最后一跳经常落在同一出口：实测 ylaig 的公网 EIP 出向仅约 1Mbps，qgw/vm/qg 到 ylaig 经不同下一跳都只有 ~100–118KB/s；带宽加权无法改善。
2. `dijkstraResult.Cost` 被改成带宽加权值（例如 ylaig 路径显示 1229，而原始延迟 cost 仅几十），破坏 `/api/mesh` 的 cost 语义，影响控制台与既有消费者。
3. 与 `docs/plans/mesh-link-capacity-routing.md` §6 的明确否决冲突（容量进 link cost 会重建 load→cost 反馈，历史事故 `8d8c6644`）。
4. 未知容量（0）按“无约束”处理，会让从未跑过 bulk 的慢链路被当成好链路。

**处置**：精确 revert 提交 `38d1553`（新提交 `44acbce`，代码与 `545de66` 字节一致）；容量测量能力保留，只用于 owner 选择（设计原状）。ylaig 慢的根因是 EIP 出向带宽，见 issue 文档。

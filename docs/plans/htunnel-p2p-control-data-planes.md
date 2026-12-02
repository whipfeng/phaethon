# h_tunnel P2P 控制面 / 数据面分离（BIND 控制 + MESH 数据）

| | |
|---|---|
| 版本 | v1.0 |
| 状态 | 已定稿，实施中 |
| 日期 | 2026-12-02 |
| 关联 | `docs/plans/htunnel_p2p_direct_mode.md`（MESH 直发通道起源，v2 开关特例在此被取代）；`docs/plans/mesh-multilink-stripe-design.md`（stripe 多腿与 StripeAttach 协商）；`docs/plans/p2p_udp_transport_design.md`（UDP 腿） |

## 一、决策来源（用户拍板，2026-12-02）

1. **WS 可用路径完全不动**：WS 持久帧传输仍是单通道承载控制+数据。本次只改 WS 不可用时的形态。
2. **WS 不可用时按角色拆两个面**（不是"双流"）：
   - **BIND 面 = 控制面**：控制帧固定走它；本身可以有多条 BIND 腿。数据面能力不够时，数据帧可临时借 BIND 腿溢流。
   - **MESH 面 = 数据面**：承载数据帧，**ping 帧计入数据**。可以建多条 MESH 腿，按负载经 BIND 控制面协商增减。
   - **MESH 面不可用 → 回落**：控制+数据都由 BIND 面承载。
3. **v1/v2 语义上移**：不再表示"P2P 用 MESH 还是 BIND 握手"，而是和其他代理一致——只表示**代理本身走 mesh 网络还是走 OS 出网**。是否成为 mesh 节点由 **p2p 开关**决定，与 v1/v2 无关（`IsV2()` 本身就要求 `IsP2P()`，`config/config.go:164-172`）。
4. **抽象统一、继承多态**：BIND ≈ TCP 腿，MESH ≈ UDP 腿。没有 UDP 腿时 TCP 自己 stripe/lane 多条；有 UDP 腿时数据走 UDP 腿。不得在 h_tunnel 分支里硬编码"MESH 还是 BIND"。

## 二、现状与问题

现状（WS 不可用时的 P2P 握手，`dialer/htunnel_carrier.go:90-99`）：

| 条件 | 形态 | 问题 |
|---|---|---|
| `v2=true` | 只建 MESH 直发通道（`dialP2PDirect`，HEAD `//0` + POST/GET 池） | 控制帧与数据帧混跑一个池；没有 BIND 控制面；`p2p.go:2094-2099` 又把它排除出 stripe，动态加腿完全失效 |
| `v2=false` | 只建 v1 BIND 流（三次 HEAD，`PORT=P2P`），包成 `frame.NewStreamTransport` | 数据帧只能在一个有序流上排队；无数据腿可用 |

由此产生三个结构性毛病：

1. **v2 身兼两职**：既决定"数据出网走 mesh 还是 OS"（`dialer/dialer.go:366` `meshAwareDialer`），又兼职"P2P 建不建 MESH 流"（`htunnel_carrier.go:91`）。用户明确要求拆开。
2. **ht 被排除在 stripe 之外**（`p2p.go:2099`），导致 ht 会话无法按负载加腿，控制帧也拿不到 stripe 的控制优先队列。
3. **无数据面降级**：MESH 作为 base 失败时整条会话失败，只能等重连循环；没有"数据回落 BIND"的路径。

## 三、目标架构

### 3.1 WS 可用（不变）

```
Peer ── WSTransport（控制 + 数据，单通道）
```

### 3.2 WS 不可用（本次改动）

```
Peer ── stripeTransport
          ├─ primary/base : BIND 流（控制帧；无数据腿时的数据帧；数据溢流）
          └─ data lanes   : MESH ×N（按需加腿，经 BIND 协商）
                            └─ MESH 拨号失败时，该腿退化为 BIND ×N
```

- **控制帧**：`Send(..., isControl=true)` → 固定 primary BIND（stripe 现有语义，`p2p/stripe_transport.go:837-839`）。
- **数据帧**：
  - 有数据腿且帧可切分 → 走数据腿（`stripe_transport.go:840-845`）；
  - 无数据腿 / 不可切分 → 走 primary BIND（`stripe_transport.go:841-843`），即"临时借 BIND 溢流"。
- **加腿协商**：复用 `FrameStripeAttach`（`frame/frame.go:31`）+ `stripeTransport` 动态控制器（`p2p/stripe_transport.go:1415-1515`）。新腿拨通后先在腿上发 `FrameStripeAttach(nodeID, seq, stripeID)`，被动端 `HandleP2PTransport` 首帧识别并 attach 到既有会话（`p2p/p2p.go:1630-1654`、`p2p/p2p.go:1811-1839`）。**这就是"在 BIND 流中协商"的现成实现，不需要新帧类型、不需要协议版本升级。**
- **多腿**：`stripeMaxLanes` 内按负载增减；MESH 腿和 BIND 腿都是同一 `attachLane` 路径，区别只在拨号器。
- **回落**：某一数据腿拨号失败（含 MESH 不可用）时，该次加腿退化为 BIND 腿；若一条腿都加不上，数据继续走 primary BIND。整条会话不失败。

### 3.3 与现有原语的映射（不新造抽象）

| 目标概念 | 现有原语 |
|---|---|
| 控制面多腿 | stripe primary（BIND）+ 控制优先队列 |
| 数据面多腿 | stripe `lanes`（MESH 或 BIND） |
| 腿协商 | `FrameStripeAttach` over primary（BIND） |
| 数据腿选择 | `stripeTransport.Send`：控制→primary，数据→lanes |
| 数据腿拨号 | 新增可选接口 `P2PDataLaneDialer`（dialer 包），ht 实现选择 MESH 或 BIND |
| UDP 腿优先级 | `udpActive` 时控制器停止加腿（现有语义，`stripe_transport.go:1453-1457`） |

## 四、v1 / v2 语义（目标）

| | v1 | v2 |
|---|---|---|
| 业务数据出网 | 走代理协议 → 代理服务器 → **其本机 OS 栈** | 跳过代理协议 → mesh IPIP → **对端 netstack → 对端物理网卡**（域名走对端 DNS，裸 IP 走 IPIP） |
| 是否 mesh 节点 | 是（由 p2p 开关决定） | 是（由 p2p 开关决定） |
| P2P 链路形态 | BIND 控制 + MESH 数据腿（WS 可用时仍是单 WS） | 同左，**与 v1 完全相同** |
| 代码落点 | `dialer/dialer.go:366-369` 选 `meshAwareDialer` | 同左 |

结论：**v2 只回答"数据从哪出去"，不回答"P2P 链路长什么样"**。`dialHTP2PHTTP` 里的 `p.IsP2P() && p.V2` 分支删除。

## 五、实施切片

### 切片 1：base 恒为 BIND（dialer）

- `dialHTP2PHTTP` 删除 `p.IsP2P() && p.V2 → dialHTunnelMeshDirect` 分支，恒走 v1 BIND 流包 `frame.NewStreamTransport`。
- `dialHTunnelMeshDirect` 保留，降级为"数据腿拨号器"。
- 记录每个代理 P2P base 的实际载体（WS / BIND），供数据腿选择使用；未知默认按 WS 处理，保证老行为。

### 切片 2：数据腿拨号多态（dialer）

- 新增 `P2PDataLaneDialer` 可选接口：`DialP2PDataLane() (frame.FrameTransport, error)`。
- `HTunnelDialer` 实现：
  - base 是 WS → 返回 `DialP2P()`（新 WS 腿，WS 路径零变化）；
  - base 是 BIND → 先 `dialP2PDirect()`（MESH 腿）；失败则 `dialHTP2PHTTP()`（BIND 腿）。
- `meshAwareDialer` 透传该接口，v2 代理同样适用。
- 不实现该接口的代理类型（trojan/socks5 等）由调用方回退 `DialP2P()`，行为不变。

### 切片 3：stripe 统一接线（p2p）

- 删除 `p2p.go:2099` 的 `htPool` 特例与 `!htPool || streamCarrier` 守卫：主动端会话一律包 `stripeTransport`。
- `dialStripeLane` 优先调用 `P2PDataLaneDialer.DialP2PDataLane()`，未实现或失败则回退 `DialP2P()`。
- 被动端不变（无 `dialLane`，不加腿）。

### 切片 4：测试与验证

- 单测：
  - base 载体记录/默认值；
  - `dialStripeLane` 优先使用数据腿拨号器、失败回退 base 拨号器；
  - 现有 `stripe_transport_test.go`、`htunnel_*_test.go` 全绿。
- 实验环境（mb / qg / qgw / vm）：`PHAETHON_HT_WS=0` 下分别用 v1/v2 代理建 P2P，检查：
  - 控制帧只走 BIND（stripe 控制队列计数）；
  - 有流量时出现 `[STRIPE] add lane` 且腿为 MESH；
  - 人为阻断 MESH（如服务端不支持 / HEAD 失败）时出现 BIND 腿，数据不断流；
  - 吞吐与 MTU 相关指标不回退。

## 六、兼容性与降级

- **旧服务端不支持 MESH**：`dialP2PDirect` 失败 → 本次加腿落 BIND；会话正常。
- **WS 可用**：`DialP2PDataLane` 走 WS 腿；与现状一致。
- **无 stripe 能力的老对端**：`dialStripeLane` 的前置检查直接拒绝加腿（`p2p.go:1814-1817`），数据走 primary BIND，与现状 v1 一致。
- **协议**：不新增帧类型、不改握手、不升版本。
- **回滚**：二进制回滚即可；v2 代理在新版本下的 base 从 MESH 变为 BIND+MESH 腿，属预期语义修正。

## 七、观测

- 日志：沿用 `[HT-WS]`、`[STRIPE] add lane stripeID=...`、`[STRIPE] diag lanes=...`；数据腿失败新增一条 warn（`mesh data lane unavailable, falling back to bind lane`）。
- 控制台：`HTCarrierLabel` 现有 `WS / HTTP (WS 回退) / HTTP` 不变；后续可按需追加"数据腿"信息，本次不做。
- 指标：`stripe` 的 lane 数、gauge、控制队列深度现有诊断已覆盖。

## 八、明确不做

- 不改 WS 路径。
- 不改 v1/v2 的数据出网实现（`meshAwareDialer` 不动）。
- 不为 MESH 数据腿新增独立帧类型或独立会话；一切复用 StripeAttach。
- 不动被动端的加腿能力（被动端始终由主动端协商加腿）。

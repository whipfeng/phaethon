# h_tunnel P2P 控制面 / 数据面分离（BIND 控制 + MESH 数据腿）

| | |
|---|---|
| 版本 | v2.8 |
| 状态 | 已评审修订（seq 直接寻址，无通道建立；GET/POST 双通道 + 下行并发自适应；控制模型 §3.9 评估完成；v2 就绪失败回退 v1 §4.1），实施中 |
| 日期 | 2026-12-21 |
| 关联 | `docs/plans/p2p_udp_transport_design.md`（UDP 腿协商范式）；`docs/plans/htunnel_p2p_direct_mode.md`（MESH 通道起源）；`docs/plans/mesh-multilink-stripe-design.md`（StripeAttach / lanes） |

## 0. 修订记录

- **v2.7（2026-12-03，用户要求重新推导）**：补 §3.9，先把"谁控制下行"评估清楚，再由评估结果推导协议形状：控制模型为**客户端执行 + 服务端需求信号 + 客户端预算/服务端上限**，不存在服务端单边独控；据此保留 GET/POST 分离，且 POST 响应不顺带下行数据。同时修正 v2.6 中"合并只是可读性收益"的表述——统一 POST 的真实代价是**两个独立控制环共用执行器**，把结构性隔离降级为运行时策略。
- **v2.6（2026-12-03，用户拍板）**：**保留 GET/POST 双通道，不合并成单一 POST**。下行（GET 长轮询）与上行（POST 推送）的需求来源和控方不同，合并会引入槽位仲裁（上行预留）却省不下连接数和 X-B 重排，且把幂等的下行轮询变成带副作用的请求。阻塞权责：数据可用即返回（服务端事实）、空等时长由客户端 `X-W` 预算、服务端只做上限保护。新增 **下行 GET 并发自适应**（§3.8，`X-N` 提示），只调 GET 循环数，不动上行、批大小和等待时长。
- **v2.5（2026-12-03，用户拍板）**：**pong 恒走 BIND 控制面**，不随 MESH 腿。MESH 腿的健康判据改为"腿内发出的 ping 得到经 BIND 返回的匹配 pong"，写成功一律不算健康。主动端状态机增加 `probing` 相位：ping 上腿、数据留 BIND；首个匹配 pong → `active`（数据上腿）；K 内无匹配 pong → 整腿撤回 BIND 并退避。**两段式收缩**：腿失败只回退承载（会话不断），只有 BIND 也收不到 pong 才由 P2P 判死。被动端不建状态机：ping/pong 恒走 BIND，数据上腿只看"腿入流是否在 K 内"的无状态健康门。K=4s，R=60s。不保留旧版"pong 走腿"的兼容路径。
- **v2.4（2026-12-02，用户校正）**：状态机只属于主动端。被动端**没有相位、没有状态机、没有记账**：BIND base 恒宣告 `mesh:true`（等同已有的 `meshCapable` 静态位），收到匹配 `p.Seq` 的 `X-L` 就投递。删掉 v2.3 草案里的 `advertising` 相位、`OnInboundRequest`、"首个请求→active" 记账，以及 `StartAdvertise/StopAdvertise` 动作。主动端只保留 `none → active → backoff` 的最小迁移（`mesh:true` + 非零 `RemoteSeq` + base=BIND + UDP 未活跃才开；失败/K 回落；R 重试）。
- **v2.3（2026-12-02，用户校正）**：数据腿**没有"通道建立"这一步**。数据腿直接用被动端 `Seq` 作为地址：POST/GET 带 `X-L: Seq`，服务端按 `p.Seq` 命中并投递帧。不新造 token、不分配/登记、无额外握手头。`mesh:true` 只作"我能收数据腿"的意愿位。
- v2.2（2026-12-02，已否决）：把 `meshLeg` 当"端口"单独分配/释放。多余——MESH 没有 kernel socket 要预留，`Seq` 已经是双方都认识的每链路号。
- v2.1（2026-12-02，已否决）：借用链路 `Seq` 但保留了额外的"通道建立"步骤（HEAD 协商）。拥抱了不该有的建立步骤。
- v2.0（2026-12-02，已否决）：`meshData` 布尔 + 主动端盲拨 + `FrameStripeAttach(stripeID=0)` 认亲。把 stripe 概念带进了本应模仿 UDP 的腿。
- v1.0（2026-12-02，已否决）：把 MESH 当作 stripe lane 动态加腿。

## 一、决策来源（用户拍板，2026-12-02）

1. **WS 可用路径完全不动**：WS 持久帧传输仍是单通道承载控制+数据。
2. **WS 不可用时按角色拆两个面**：
   - **BIND 面 = 控制面**：控制帧、gossip、StripeAttach 固定走它；数据面能力不够时数据可借它溢流。
   - **MESH 面 = 数据腿**：只承载数据帧，**ping 帧计入数据路径**。
   - **MESH 不可用 → 回落 BIND**：整条会话不失败。
3. **v1/v2 语义上移**：只表示"业务数据走 mesh 网络还是代理服务器本机 OS 出网"，与 P2P 链路形态无关。是否成为 mesh 节点由 **p2p 开关**决定。
4. **MESH 腿是单条数据腿，不是 stripe lane**：不得让 stripe 控制器批量添加多条 MESH 腿，也不得把 MESH 和 BIND 腿混在同一个 lane 池里按流 hash 分摊。
5. **协商形状与 UDP 腿同构**：per-link gossip 通告（意愿位 + `Seq`）+ 主动端最小状态机（开/失败回退/R 退避重试）。被动端无状态机：宣告与收帧都是静态行为。
6. **地址就是被动端的 `Seq`**：UDP 用被动端绑的端口 `P`，MESH 用被动端该链路的 `Seq`（已在每轮 gossip 的 `Seq` 字段里）。主动端写进请求头 `X-L`，服务端按 `p.Seq` 命中。**没有独立的"通道建立"步骤**。
7. **不引入 stripe/lane/Attach 语义**：数据腿只在 HTTP 头里声明归属，帧就是普通 `FrameMeshPacket`/`FrameLinkPing`，不是 Attach 帧。
8. **完全复用现有帧协议**：不新增帧类型、不升协议版本；新增的只是 gossip 的 `mesh` 布尔位和 HTTP 头 `X-L`。

## 二、为什么不是 stripe lane（v1.0 否决原因）

- stripe lane 的语义是"同一会话可加 N 条**同质**腿，按流 hash 分摊，腿间允许乱序"。它解决的是 BIND/WS 这类可并行多开的流。
- MESH 是一条**数据面替换腿**（和 UDP 腿一样）：激活时数据整体走它，未激活时数据继续走 stripe(BIND)。它不是和 BIND 腿并列分摊。
- 塞进 lane 的后果：① 多条 MESH 腿 = 多个 HTTP 请求集 + 多份 P2P 队列，纯放大；② 与 UDP 腿的 `udpActive` 抑制门语义冲突；③ 无法表达 "UDP > MESH > BIND" 的清晰优先级。
- 正确形状：MESH 是会话 transport 栈里的一个**可选承载层**，和 `udpLegTransport` 平级。

## 三、目标架构

### 3.1 WS 可用（不变）

```
Peer ── WSTransport（控制 + 数据，单通道）
```

### 3.2 WS 不可用

```
peer.transport
  └─ udpLegTransport        UDP 数据腿：Active 时数据全走 UDP，并抑制 MESH
       └─ meshLegTransport  MESH 数据腿：按被动端 Seq 寻址；Active 时数据全走 MESH
            └─ stripeTransport  BIND 控制面 / 无数据腿时的数据面（lanes）
```

- 控制帧、gossip、`FrameStripeAttach` 恒走 BIND（stripe 现有控制优先队列）。
- MESH 腿只承载 `FrameMeshPacket` 与探测 `FrameLinkPing`；`FrameLinkPong` 恒走 BIND 控制面（带外回执，腿断不会带走会话）。
- 数据路由优先级：**UDP(Active) → MESH(Active) → stripe(BIND base/lanes)**。
- 站点**对称**：主动端、被动端都包 `meshLegTransport`；被动端不主动发请求，只按 `X-L` 接收 POST/GET。

### 3.3 与 UDP 腿的同构对照

| 维度 | UDP 腿 | MESH 腿 |
|---|---|---|
| 心意/能力位 | `udp:true` | `mesh:true` |
| 地址（"端口"） | 被动端绑的端口 `P` | 被动端该链路的 `Seq`（gossip 已有） |
| 主动端寻址 | 往 `peerIP:P` 发 datagram | POST/GET 带 `X-L: RemoteSeq` |
| 服务端命中 | 按目的端口 | 按 `p.Seq == X-L` |
| 建链步骤 | 无（端口在即可发） | 无（首个 POST/GET 直接带帧，无 HEAD/`X-I`） |
| 被动端状态 | 无（端口在即收） | 无（BIND base 恒宣告 `mesh:true`；`X-L` 命中即投递）；数据上腿只看腿入流是否在 K 内 |
| 探测回执 | pong 走 UDP | **pong 恒走 BIND 控制面**（带外回执） |
| 可用判据 | 首个回包 | 腿内 ping 得到经 BIND 返回的匹配 pong（`probing → active`） |
| 回退判据 | K=10s 无回流 | K=4s 无匹配 pong 或请求硬失败 → **整腿撤回 BIND** |
| 重试 | R=60s 后重绑新端口 | R=60s 后重试（同一 `Seq`） |
| 优先级 | 最高 | UDP 活跃时不使用 |
| 帧协议 | 复用现有 | 复用现有；**不使用 StripeAttach** |

> 关键点：UDP 的"端口"是可达地址；MESH 的"端口"就是被动端链路 `Seq`。两者都不需要额外的握手——存在即可发送。差别只在承载：UDP 是无连接 datagram，MESH 是 HTTP 请求体（POST 上行 / 长轮询 GET 下行）。`mesh:true` 只回答"我能不能收这条数据腿"，不参与寻址。**状态机只在主动端**：被动端宣告与收帧都是静态行为，没有 `advertising`/`active` 相位，也不记录"首个请求"。

### 3.4 交互时序（WS 不可用）

```
A(active/dialer)                          B(passive / htunnel server)
  │ BIND 控制会话已建                       │
  │ gossip {mesh:true, seq:S}               │  seq 每轮 gossip 本来就带
  │◄───────────────────────────────────────│
  │ A 记 RemoteSeq=S                        │
  │                                         │
  │ POST  X-L:S  body=数据帧                 │ A 按 p.Seq==S 命中链路
  │────────────────────────────────────────►│ → PushBatch 进该链路 MESH 腿
  │ GET   X-L:S                             │
  │◄────────────────────────────────────────│ ← 从 MESH 腿 Outbound 取帧
  │                                         │
  │ probing：ping 只走腿，数据仍走 BIND      │
  │ POST  X-L:S  body=ping                   │ → 按 p.Seq 命中投递
  │◄────────────────────────────────────────│ ← pong 从 BIND 控制面回来
  │ 匹配 seq 的 pong → Active（数据上腿）     │
  │ FrameMeshPacket ═══════════════════════►│
  │◄═══════════════════════════ FrameMesh.. │
  │ K 内无匹配 pong / 请求失败 → 整腿撤回 BIND │
  │ 只有 BIND 也收不到 pong → 会话判死        │
  │ R 后重试（仍用 X-L:S）                    │
```

### 3.5 请求路由（按 `X-L` 命中，不分配通道）

- HTTP 处理器分支：请求带 `X-L` → 不做普通目标拨号、不分配通道；直接按 `X-L` 在 `m.peers` 里找 `p.Seq == X-L` 的链路，把 POST 解出的帧投进该链路的 MESH 腿入队，把 GET 长轮询挂到该链路的出队。
- POST 乱序用现有 `X-S` 内容序号 + 服务端 `postNext/postPending` 重排，**按链路（`Seq`）维护**，不引入新机制。
- 命中不到 `p.Seq`（链路已不存在）→ `410`；主动端停用该腿、数据回 BIND，R 后重试。
- MESH 只有 `X-L` 一个入口：没有 `X-L` 的请求按普通 HTTP 请求处理，不进入任何 MESH 分支，也没有其它 MESH 入口或兼容路径。
- 安全边界：`X-L` 只是链路号（等价于 UDP 端口），可达性由登录取证（BIND 会话已认证）和 htunnel 端点密码决定；不因知道 `Seq` 就获得额外权限。

### 3.6 启用条件

- 主动端同时满足：base=BIND、看到 `mesh:true`、`RemoteSeq` 非零、活跃 UDP 腿不存在；缺一即数据走 BIND。
- `probing` 相位只把 ping 放腿，数据留 BIND；首个匹配 pong（经 BIND 回）才把数据切上腿，避免未验证的腿吞数据。
- 被动端只在请求带 `X-L` 且能命中 `p.Seq` 时投递，其余请求不进 MESH 路径；数据上腿只看腿入流是否在 K 内，ping/pong 恒走 BIND。

### 3.7 边界与前提

- **直连前提**：MESH 腿由 dialer 所连的 htunnel 端点**本地终止**。只有"proxy 端点 = 对端本机"时才是真 P2P；经第三方 relay 时 `X-L` 命中不到链路即 `410` 自动回落 BIND，不额外探测。
- **MTU**：MESH 走 HTTP/TCP，不存在帧级 IP 分片问题；链路预算沿用 BIND 会话的声明值与 confirmed PMTU（`GetLegMTU` / `GetConfirmedPMTU`），MESH 腿不单独声明或探测 MTU。
- **保序**：与 UDP 腿相同的"只在失效时切换承载，不按帧切换"。跨承载瞬间的在途帧可能乱序，由内层 TCP 恢复；MESH 请求体自身由 POST 序号 + 单 GET 流保序。

### 3.8 下行并发自适应（`X-N`）

下行 GET 的并发数不写死、也不靠调测值，由服务端按实际积压驱动：

- **提示语义**：被动端在每条成功 GET 响应（含空轮询、retired 200）带 `X-N`，值 = 已生成但尚未被任何 GET 取走的批次数 + 1。也就是"排队中的工作 + 一个空等者"，对应 Little 定律下的最少在途数；没有积压时恒为 1。
- **增长是即时的**：主动端收到 `X-N` 后，若大于当前 GET 数，立刻补齐到建议值（上限 `pool-size`），不做步进、不做时间窗。建议值直接来自真实积压，补多少就有多少批可回，不会凭空过冲。
- **收缩只认空轮询**：仅当一条 GET 以"空轮询超时"返回、且 `X-N` 小于当前 GET 数时，该循环才退休；当前数不低于 1。批次响应永不触发收缩，避免"刚拿到数据就把并发砍掉"的振荡。空轮询本身是服务端"没有东西给你"的明确信号，天然就是收缩的采样点，不需要额外定时器。
- **旧服务端兼容**：响应里没有 `X-N` 时既不扩也不缩，保持最小并发。
- **边界**：该机制只调下行 GET 循环数；上行 POST 并发、单批字节上限、`X-W` 等待预算都不随之变化。上限取 `pool-size`，与 HTTP 传输层 `MaxIdleConnsPerHost`（32）的容量一致（GET 与 POST 合计不超过该值）。

### 3.9 控制模型与协议形状（评估结论）

本节记录"先评估控制模型、再由模型推导协议形状"的结论，避免把协议偏好当成前提。

#### 3.9.1 谁控制下行

| 决策 | 所需信息 | 信息归属 |
|---|---|---|
| 现在有没有数据可发 | 队列状态 | 只有服务端 |
| 开几个在途请求 | 服务端积压、客户端消费速率、客户端上行需求、链路容量 | 双方各有一半 |
| 空请求挂多久 | 客户端槽位压力、客户端上行需求、服务端资源成本 | 双方各有一半 |

两条硬约束：

1. **单边控制必然次优**：没有任何一方同时拥有并发与等待时长的全部信息。
2. **客户端是唯一执行器**：HTTP/1.1 下服务端不能主动开请求，只能"挂住"或"放行"；即使由服务端"决定并发"，也必须由客户端执行。

结论：**服务端提供需求信号（`X-N`：有没有数据、积压多深），客户端执行并发与等待预算（GET 数量、`X-W`、`pool-size`），服务端保留上限保护与放行权。** 不存在"服务端单边独控阻塞时长"的合理模型。

#### 3.9.2 为什么不合并成单一 POST

- 下行的执行器是 GET 数，上行的执行器是 POST 并发，各自构成一个独立控制环。
- 合并后两个控制环共用一个槽位池：服务端 `X-N` 与客户端上行需求必须在客户端折算和仲裁，执行器不再与单一被控量对应。
- 拆分提供的**结构性隔离**（下行再堵也不占上行槽位）在合并后降级为"客户端调度策略 + 服务端 hold 时长"，恰恰在下行最堵时最容易失效。
- 合并省下的只是一个动词和一个 handler 分支；连接数、X-B 重排、X-S 去重都不减。
- **推翻条件**：若上行只是稀疏 ACK、不承载隧道反向数据，合并才合理。本项目双向都跑业务数据，不成立。

#### 3.9.3 为什么 POST 响应不顺带下行数据

- **执行器唯一性**：顺带会让 `X-N` 的"积压 + 1"失真——服务端不知道哪些 POST 会取走批次。
- **可用性独立**：POST 只在有上行数据时发出，顺带会让下行交付节奏跟随上行突发；下行可用性不能依赖另一个方向的流量。
- **两种顺带都不划算**：不阻塞地顺带收益约等于 0（窗口仅存在于 POST 发出到返回之间），却要让批次分发与 X-B 计数把 POST 也算进去；阻塞地顺带等于把 POST 变成双向请求，退回统一 POST 的全部代价。
- **推翻条件**：下行极稀疏且没有常驻 GET 等待者时，顺带才合理。设计保证至少 1 条 GET 常驻等待，不成立。

## 四、v1 / v2 语义（目标）

| | v1 | v2 |
|---|---|---|
| 业务数据出网 | 走代理协议 → 代理服务器 → **其本机 OS 栈** | 跳过代理协议 → mesh IPIP → **对端 netstack → 对端物理网卡**（域名走对端 DNS，裸 IP 走 IPIP） |
| 是否 mesh 节点 | 是（由 p2p 开关决定） | 是（由 p2p 开关决定） |
| P2P 链路形态 | BIND 控制 + MESH 数据腿（WS 可用时仍是单 WS） | 同左，**与 v1 完全相同** |
| 代码落点 | `dialer/dialer.go:366-369` 选 `meshAwareDialer` | 同左 |

结论：**v2 只回答"数据从哪出去"，不回答"P2P 链路长什么样"**。

### 4.1 v2 就绪失败自动回退 v1（2026-12-21，P0）

**问题**：`meshAwareDialer.Dial` 在 `mesh.V2RouteLookup` 失败时直接返回错误。对端 LinkNIC 缺失/已关闭属于**正常重连窗口**（对端重启、carrier 重拨、会话刚结束、启动顺序），此时 v1 h_tunnel 明明可用，却需要人工关闭 v2/p2p 才能恢复。

**语义**：v1/v2 只决定业务数据出网路径；v2 依赖对端 LinkNIC 才成立。LinkNIC 未就绪时，v1（经代理协议到**同一代理服务器**、由其本机 OS 出网）仍是合法路径，目标节点与安全边界不变。

**回退条件（仅“v2 通道未就绪”）**：

| 条件 | reason |
|---|---|
| `GlobalNetstackDialV2Func == nil` | `netstack-v2-not-initialized` |
| `mesh.V2RouteLookup == nil` | `route-lookup-not-initialized` |
| lookup `ok=false` / `peerSubnet=nil` / `linkNICID==0` | `peer-link-not-ready` |
| 域名分支 `GlobalRemoteDNSResolverFunc == nil` | `remote-dns-not-initialized` |

**不回退（保持报错）**：
- 远程 DNS 解析失败 / 空结果——真实解析失败，回退只会重复失败并掩盖错误；
- v2 netstack 拨号返回错误——端到端连接失败，不属于“通道未就绪”。

**行为**：回退调用 `d.underlying.Dial(dstAddr, dstPort)`，与 v1 完全一致；日志 `[V2-DIAL-FALLBACK] proxy=... dst=... reason=...`，每个代理 30s 最多一条；累计计数供后续观测接入。

**不做**：v2 拨号报错后不自动重试 v1（避免重复建连、掩盖目标错误）；UDP/控制/反向路径不改（本就委托 v1）。

**测试**：lookup 失败 / lookup 为 nil / linkNICID=0 / netstack 未初始化 / 远程 DNS 未初始化 → underlying 被调用；lookup 成功 → v2 被调用且 underlying 不被调用；underlying 失败 → 返回其错误。

## 五、实施切片

1. **回退 v1.0/v2.0 的接线**：`dialStripeLane` 恒用 `DialP2P()`；删除 `P2PDataLaneDialer` / `htP2PBaseState` 及其测试；`HandleP2PTransport` 不新增 `stripeID=0` 分支。
2. **gossip 意愿位**：`mesh.GossipInfo.Mesh bool`；在 mesh 单一 gossip 构建路径与 `GossipFields` 并列注入。被动端在其 MESH 腿可接收时返回 `true`；主动端不需要宣告。p2p `handleGossip` 记录对端 `Mesh` 意愿并驱动本链路 MESH FSM。
3. **`meshLegFSM`（仅主动端，薄）**：`none → probing → active → backoff`。`none → probing` 条件：base=BIND（`enabled`）+ 看到 `mesh:true` + 非零 `RemoteSeq` + UDP 未活跃；probing 只把 ping 放腿、数据留 BIND；腿内 ping 得到经 BIND 返回的匹配 pong → `active`；K=4s 无匹配 pong 或请求硬失败 → `backoff`（整腿关、数据回 BIND），R=60s 后重试（仍用同一 `Seq`）。**写成功不算健康，只有匹配 pong 才续 K**；K 必须远小于 P2P 判死窗口（ping 5s 超时 + 10 连丢）。被动端**不建状态机**：`mesh:true` 由 BIND base 静态宣告，`X-L` 命中即投递；ping/pong 恒走 BIND，数据上腿只看腿入流是否在 K 内。无分配/释放动作，timings 用 `defaultMeshLegTimings`。单测锁定迁移。
4. **`meshLegTransport`**：主动/被动对称；`Send` 按 UDP > MESH > BIND 路由（gossip/控制/pong 恒走 base；`FrameLinkPing` 仅 probing/active、`FrameMeshPacket` 仅 active 走 MESH）；`Recv` 合并 base + 腿（控制优先）；按 ping `seq` 配对 pong 作为腿健康回执（只认真正上腿发过的 ping，避免在途老 pong 误确认）；被动侧提供"按 `Seq` 投递入队/出队"的接口供 HTTP 层调用；`transportForm()="mesh"`。单测锁定路由/合并/两段式回退。
5. **服务端路由**：HTTP 处理器在请求带 `X-L` 时分支——按 `p.Seq == X-L` 命中原有链路；POST 帧投进该链路 MESH 入队（`X-S` 按链路重排），GET 挂到该链路出队；命中不到回 `410`。**不分配 `htChannel`、不调 `handleP2PTransport`**。不带 `X-L` 的请求不进 MESH 分支。新增 `X-L` 头常量，无帧协议改动。
6. **会话接线**：栈改为 `udp(mesh(stripe))`；stripe 的 `udpActive` 门泛化为 `dataLegActive`（UDP 或 MESH 活跃时抑制加腿）；MESH FSM 每 tick 轮询 `udpActive`，UDP 激活时停用 MESH、数据回 BIND。`peer` 同时持有 `leg`（UDP）与 `meshLeg`（MESH）供 gossip 注入与 admin。
7. **dialer**：新增 `P2PMeshLegDialer { DialP2PMeshLeg(seq uint16) (frame.FrameTransport, error) }`；`HTunnelDialer` 在 base 为 BIND 时构造"直接带 `X-L: seq` 的 POST/GET 传输"（**不发 HEAD**），base 为 WS 时返回错误表示不支持；`meshAwareDialer` 透传；p2p 层只从 FSM 拿 `RemoteSeq` 启用。
8. **验证**：编译 + 定向单测 + 四节点（mb/qg/qgw/vm）小范围验证；**不部署现网**。

## 六、兼容性与降级

- 对端不通告 `mesh`（含旧版本）：主动端不启用 MESH，数据走 BIND，会话正常。
- WS 可用：`DialP2PDataLane` 已删除；WS 会话的数据 lanes 仍由 `DialP2P()` 提供，行为与改动前一致。
- 无 stripe 能力的老对端：加腿前置检查拒绝；MESH 也不会启用；数据走 primary BIND。
- 协议：不新增帧类型、不改握手、不升版本。
- 回滚：二进制回滚即可。

## 七、观测

- 日志：`[MESH-LEG]` 前缀（enable/active/fallback/backoff）；gossip 日志可见 `mesh`。
- 控制台：`Peer.Transport` 增加 `mesh` 形态；`HTCarrierLabel` 的 `WS / HTTP (WS 回退) / HTTP` 不变。
- 计数器：MESH 腿的 in/out/drops 与请求失败次数（无 oversize：HTTP 载体不存在 IP 分片记账）。
- 下行并发：GET 循环数变化时打 `[MESH-LEG] GET loops grow/shrink -> N (X-N=M)`，可直接对照服务端积压提示与实际循环数。

## 八、明确不做

- 不改 WS 路径。
- 不改 v1/v2 的数据出网路径选择（`meshAwareDialer` 仅新增 §4.1 的就绪失败回退，其余不动）。
- 不新增帧类型 / 不升版本 / 不做逐跳分片重组。
- 不做 MESH 多腿（单条数据腿）。
- 不让控制帧、gossip、StripeAttach 走 MESH 腿。
- 不让 pong 走 MESH 腿：pong 是带外回执，恒走 BIND。不保留旧版"pong 走腿"的兼容路径。
- 不为 MESH 腿单独做 MTU 声明或 PMTU 探测。
- 不为 MESH 腿做"通道建立"（无 HEAD、无 `X-I`、无独立会话）。

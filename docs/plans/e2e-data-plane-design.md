# 端到端数据面加密（E2E）设计

**状态**：草稿（待评审）
**目标版本**：v0.8.8+
**关联**：`docs/plans/mesh-node-identity-pki-design.md`、`docs/runbooks/new-node-onboarding.md`

## 1. 背景与威胁模型

当前数据面只有逐跳加密（外层 carrier + 内层链路 mTLS）。被攻破的中转节点可以：

- 读取/篡改未做应用层 E2E 的明文；
- 把本应交给 egress 的流量截流，冒充出口；
- 诚实转发控制面通告、数据面作弊（P2 出口真实性缺失）。

E2E 要根除：

| 性质 | 目标 |
|---|---|
| P1 内容机密性 | 中转看不到、改不了原始 IP 包 |
| P2 出口真实性 | 源能确认终点就是目标 nodeID，中转不能顶替 |
| P3 完整性/重放 | 中转不能注入、重排、重放 |
| P4 可用性 | **不保证**，中转仍可丢弃/延迟 |

不解决：被攻破的 ingress/egress 仍是端点，能看到该端点终端的明文。

## 2. 分层

```
原始 IP 包（TCP/UDP/ICMP 统一）
        │  AEAD（每包）
        ▼
E2E 信封：version | sessionID | FlowID | seq | keyPhase | flags
        │
        ▼
交付 IP 头：proto=E2E，src=ingress EIP，dst=owner EIP
        │
        ▼
P2P frame：逐跳加密、链路认证、FlowID→lane/DRR
```

- E2E = 安全信封；交付头 = 路由；P2P frame = 逐跳传输与调度。
- 两者正交：E2E 不绑定 IPIP，也不依赖某条链路。

## 3. 线路格式

### 3.1 交付头

- 新 IP protocol：`253`（RFC 3692 实验/测试号段；只在 phaethon 内部使用，外层 IP 头装在 P2P frame 里过 carrier，不暴露给中间网络）。
- `src = ingress EIP`，`dst = owner EIP`；TTL 由各跳递减。
- 载荷 = E2E 信封。旧路径继续用 `proto=4`（IPIP）作为 legacy 回退。

### 3.2 E2E 头（基础 20B + 可选片段/扩展）

固定热路径 20B，后面按 flag 追加分片头和 TLV 扩展；`hdrLen` 覆盖整个头。

| 偏移 | 字段 | 长度 | 说明 |
|---|---|---|---|
| 0 | version | 1 | 当前 1 |
| 1 | flags | 1 | bit0=分片，bit1=控制，bit2=有扩展 |
| 2 | hdrLen | 1 | 整个头长度（含分片/扩展），上限 255 |
| 3 | keyPhase | 1 | rekey 代次 |
| 4 | sessionIndex | 4 | 线上会话索引（64 位仅本地日志用） |
| 8 | flowID | 4 | 跨跳稳定，供 lane/DRR |
| 12 | packetNumber | 8 | 单调递增，用于 nonce/重放 |
| 20 | fragment header（可选） | 12 | groupID u32 / fragIndex u16 / fragCount u16 / fragOffset u32 |
| 32 | extensions（可选） | 变长 | TLV：type u8（bit7=critical）/ len u8 / value |

扩展规则：

- 未知非 critical 扩展：跳过/保留，不影响解密；
- 未知 critical 扩展：直接拒绝（`ErrUnknownExt`）；
- AAD = `[0:hdrLen]` 整个头，扩展字段不可被中转篡改；
- 兼容性变更走 version，兼容性新增走扩展。

**能力协商放在握手，不放在每包头**：AEAD 算法、FlowID 方案、分片上限、E2E 版本等，
在确认包里协商；MTU 属于路径/会话属性，不是每包字段。

随后是 `AEAD(原始完整 IP 包)`，tag 16B。

- AAD = E2E 头（不含交付头的 TTL/checksum）。
- nonce = 4B 固定 + 8B packetNumber（每方向独立密钥）。
- 算法：AES-256-GCM（有 AES-NI）或 ChaCha20-Poly1305；按平台能力选择，默认 AES-GCM。

### 3.3 被加密的明文

- **一个完整的原始 IP 包**（分支 2/3 都是）。内层 TTL/目的 IP/端口都在密文内。
- MTU 不足时做 **E2E 层分片**：原始包切块、每块带 fragment 头后单独 AEAD，在 egress 重组后再转发；不建议先 IP 分片再加密。
- 中转永远不解析内层。

## 4. 会话与密钥

1. ingress 选中 owner 后，在 mesh 控制通道上发起 **TLS 1.3 双向证书**握手：
   - 客户端证书 = ingress 节点证书；服务端证书 = owner 节点证书；
   - 校验 CN == 期望 owner nodeID，指纹在 roster 内（复用 `mesh.PeerAuthorized`）。
2. 在已认证的 TLS 通道内交换 `Capabilities`：
   - `version`、AEAD 算法偏好列表、能力位（分片/FlowID/控制）、最大 E2E 载荷；
   - 取交集：版本必须相同，AEAD 取本地偏好中双方都支持的第一个，flags 取 AND，MaxPayload 取非零最小值。
3. 用 TLS exporter 导出双向密钥：
   - `phaethon-e2e c2s v1` / `phaethon-e2e s2c v1`，32B；
   - 64 位会话 ID 仅本地使用，线上传 32 位 `sessionIndex`（按 ingress EIP 作用域唯一）；
   - 缓存键 `(localNode, ownerNode, sessionID)`。
4. rekey：每 30 分钟或包号接近上限触发新握手；旧 sessionIndex 保留 2 分钟
   供在途包使用，随后淘汰。
5. 重放：每会话滑动窗口（≥1024），拒绝重复/过旧包号。
6. 空闲淘汰：Manager 10 分钟无流量回收；owner 切换时旧会话立即失效；
   服务端 Store 会话 10 分钟老化。
7. 握手后确认：双方各发一个密封控制包（client 先发），载荷绑定协商结果；
   TLS 1.3 中被动侧可能在 initiator 完成握手后才拒绝，确认包让 initiator 也能感知失败，
   并防止能力降级。

## 5. FlowID 与调度

- 入方向由 ingress 在加密前生成 32 位 FlowID：规范化五元组哈希（双向一致）或随机按流分配；同一流生命周期内稳定。
- 每跳用 `hash(FlowID)` 选 lane/队列；现有 per-flow DRR / `LaneFairQ` 保持不变。
- **禁止**把所有流合并成一条有序流/单队列：否则大象流会饿死小流，并引入队头阻塞。
- rekey 不改变 FlowID；owner 切换可沿用 FlowID，但会话重建、TCP 流会断。

## 6. 分支统一

`route_selector` 的 4 个分支收敛为：

| 分支 | 处理 |
|---|---|
| 1 本机 subnet | 本地栈，不变 |
| 2 mesh 网段 | 选定 owner，E2E 交付头到 owner EIP |
| 3 非 mesh 宣告路由 | 选定 owner，E2E 交付头到 owner EIP |
| 4 无路由/未知 | 丢弃或本地代理，不变 |

- `NeedIPIP` 语义改为 `NeedEnvelope`：分支 2/3 都需要交付头。
- owner 选择沿用现有 sticky/`SelectMeshOwner`；E2E 会话绑 owner，不绑下一跳。
- 链路/下一跳变化不影响 E2E；owner 变化按会话重建。
- 过渡期保留 `proto=4` IPIP：对端不支持 E2E 时回退；全网升级稳定后下线。

## 7. MTU / 分片 / PMTUD

- 开销：交付 IP 头 20B + E2E 基础头 20B + tag 16B = 56B；分片时再 +12B（含 groupID）；
  扩展区按实际长度另算。
- 预算公式：
  ```
  E2EPayload = min(PathMTU) - 56            // 不分片、无扩展
  E2EPayload = min(PathMTU) - 68            // 分片
  TCP MSS    = E2EPayload - 40              // IPv4 + TCP
  ```
- `innerBudget/path-mtu` 必须计入该开销；基线 1280 需重新实测；未声明路径取保守值。
- **源头钳制**：TCP 用上面的 MSS；UDP/ICMP 超预算则走 E2E 分片。
- **E2E 分片**：加密前切块，每块带 groupID/index/count/offset 后独立 AEAD；
  egress 重组（乱序缓存、超时、最大分片数/内存上限、重复拒绝），再转发完整原始 IP 包。
  - **当前实现**：E2E 启用时由 seal hook 按 `route.MTU()` 做分片，seal 返回多个
    片段包，egress 在注入前重组；未启用 E2E 的 legacy IPIP 才走内层 IP 分片。
  - 重组上限：每 peer 64 组 / 256KB，5s 超时；分片组 ID 由入口单调分配。
- **中转不解析内层**：不再“解 IPIP 读内层做 MTU 重封装”。超预算优先 drop + ICMP PTB/控制面反馈；
  兜底才对外层交付 IP 包做标准分片（DF=0），egress 先重组外层再解密。
- ICMP：中转对密封包无法生成引用内层的错误；由 egress 负责向源侧回 ICMP，文档记录该边界。

## 8. 安全边界

- 中转可见：`ingress EIP / owner EIP / sessionID / FlowID / 包号 / 长度/时序`。
- 交付头未做 AEAD：改 dst 到别的节点会因无密钥解不开而丢弃（可用性），不会冒充成功。
- owner 必须校验自己确实是目标（session 查找 + 内层目的），避免被诱导解错包。

## 9. 配置、灰度与回退

E2E 模式是 `MeshConfig` 的正式配置项（内嵌 DB，`GET/PUT /api/config/mesh`）：

- `e2e-mode: off`：不启用 E2E，保持 legacy 明文交付（未部署/回滚）；
- `optional`：启用 seal/open 和 `proto=253`；无会话时回退明文（灰度）；
- `required`：启用且 fail-closed；无会话/无法映射即丢，入向只放行 26909 控制握手；
- `required ↔ optional` 热生效；`off ↔ on` 需要重启（会话管理器与 netstack hook 只在启动时创建/销毁）；
- 启动解析优先级：DB `e2e-mode` > 旧 env/标记文件（仅一次性迁移）> identity 已部署时缺省 `required` > `off`。首次启动把 legacy 值或 identity 已部署时的 required 缺省写回 DB（未部署 identity 的 off 不落库，入网后再解析）；之后 DB 是唯一真源，旧开关只告警。

实现要点：

- 握手控制端口 `e2e.ControlPort=26909`，拨号地址为 **LIP**（控制台静态地址 `subnet+9`，`ConsoleAddrForSubnet`），走普通 TCP over IPIP；该 TCP 流（源或目的端口为 26909）**豁免 E2E 封装**，否则会递归依赖尚未建立的会话。数据交付头始终用 EIP（`src=ingress EIP`、`dst=owner EIP`），LIP 只用于握手，不参与数据封装。
- 返回流量优先复用对端主动建立的会话（`e2e.Store.Latest`），避免二次握手；本端主动会话由 `e2e.Manager.Lookup` 提供。
- 会话失效恢复（2026-12-09）：对端进程重启会丢失全部会话，而本端缓存会话被持续使用时不会因空闲淘汰，只有 30 分钟 rekey 才刷新——期间发往对端的密封包全部因“未知 sessionIndex”被丢弃（required 模式即黑洞）。修复：`openE2E` 遇到未知 sessionIndex 时丢弃该 peer 的 Manager/Store 缓存并重新发起握手（每 peer 10s 节流，`e2e.rehandshake` 计数）。会话是双向的，接收侧重新握手即可同时修复两个方向：对端 Store 收到新会话后，其封包路径优先使用最新接受的会话而非旧缓存。
- `frame.FlowHash` 识别 `proto=253`，直接使用 E2E 头里的 FlowID 做 lane/DRR，保证加密后仍按流公平调度。
- `e2eInnerBudget = InnerBudgetForPath - 36`（E2E 头 20 + tag 16），MSS/分片据此收缩。
- 分支 2 在 E2E 开启时也置 `NeedIPIP=true, EgressEIP=owner EIP`，与分支 3 统一。
- 首包处理（2026-12-17 修订，取代 2026-12-09 的 16 包/2s 排队）：稳态由三处保证会话常驻——required 模式启动时 `prewarmE2E`、路由表更新后 10s 节流预热、`e2eMaintenance` 每分钟对 route-table peer 做 `Ensure` + 密封空帧保活；Manager 空闲 10 分钟才淘汰。无会话属于异常路径：`sealE2E` 只触发异步 `Ensure(peer)`，required 模式立即丢包（`sealDrop` 计数），optional 模式回落 IPIP；**不在包路径缓存或等待握手**。首包恢复交给传输层（TCP 初始 RTO、QUIC PTO）与下一条的 recovery replay。旧队列已删除：固定 2s TTL 与 30s 握手超时不自洽，实测多为“延迟 2s 再丢”，反而吞掉 TCP 首次重传（QG 计数 `queued=14/flushed=1/dropped=13`）；`/api/mesh` 的 `queued/queueFlushed/queueDropped` 字段一并移除，仅保留 `keepalive` 与 `sealDrop` 观测。
- 陈旧会话首包补齐（2026-12-10）：`recoverUnknownSession` 在发起恢复握手时置 `Recover` 请求；发送侧在 `ServeE2EConn` 接受握手后，把该 peer 最近 2s 内 ≤512B 的小包（DNS 查询/TCP SYN）按新会话重放一次（`e2e.replayed`），消除“对端重启后第一包必丢”。正常 rekey 不带 `Recover`，不会重放。
- 隧道解封语义（2026-12-17）：`stack.TunnelProtocol.Decapsulate` 返回显式 `TunnelResult`（`Unhandled`/`Consumed`/`Delivered`）。凡被隧道认领的包（保活、E2E 分片等待重组、认证失败、IPIP 空/坏内层、策略丢弃）一律返回 `Consumed`，由 IPv4 层静默丢弃，**禁止落穿到未知传输协议处理**——落穿会对每个保活帧和非末片回 ICMP protocol-unreachable。`Delivered` 的内层 `PacketBuffer` 必须继承外层 `NICID`。回归测试见 `gvisor-fork/pkg/tcpip/network/ipv4/tunnel_disposition_test.go` 与 `mesh/tunnel_disposition_test.go`。

灰度步骤（已完成，留作回滚参考）：

1. canary 节点设 `e2e-mode: optional` 并重启，验证互访、TCP/UDP/ICMP、MTU、吞吐与公平性；
2. 外层节点先切，逐层内推；每层验证连通性后再进下一层；
3. 稳定后逐层切 `required`；
4. 回退：设 `e2e-mode: optional`（热生效）恢复明文回退；完全关闭 E2E 设 `off` 并重启；
5. 下线 IPIP：全网 required 且稳定运行后，先删除数据面明文回退；`proto=4` 仍须保留为 E2E 握手的引导通道（握手无法自加密，删除后无法建立会话）。若要彻底删除，需先把引导迁移到 versioned 明文引导帧（例如复用 `proto=253` 的 bootstrap 类型、仅放行 26909），双栈灰度并全网升级验证后再删。

## 10. 测试计划

- 单测：头部编解码、AEAD 篡改、重放窗口、E2E 分片/重组、FlowID 稳定性。
- 集成：
  - 2/3 节点多跳；中转抓包确认只看到外层字段；
  - 错误 owner/错误证书/roster 不匹配 → 解密失败；
  - TCP/UDP/ICMP、满 MTU、分片；
  - owner 切换、链路切换、rekey；
  - 混合版本（E2E + legacy）。
- 性能：吞吐/延迟/CPU 对比；大象流与小流公平性 A/B。

## 11. 待定项

- FlowID 生成：规范化哈希 vs 随机按流；是否需要每会话盐。
- 加密算法选择策略（AES-GCM vs ChaCha20）。
- 分片上限与重组策略。
- 交付头是否需要对不可变字段做 AAD。
- 控制通道复用手势 vs 独立握手流。

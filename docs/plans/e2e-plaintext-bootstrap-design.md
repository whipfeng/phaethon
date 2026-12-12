# E2E 明文引导帧（替代 IPIP 引导通道）

> 版本: 0.1.0
> 日期: 2026-12-12
> 状态: ACTIVE
> 负责人: Phaethon Dev

## 1. 目标

E2E 握手（TCP → 对端 LIP:26909）无法用正在建立的会话加密，目前走明文 IPIP
（proto=4）。本方案把引导通道迁移到 **E2E 信封的明文类型**：

- 除载荷不加密外，头格式、分片、FlowID/DRR、重组与 E2E 完全一致；
- 引导流不再需要内层 IP 分片和内层队列粘性；
- 保留 IPIP 作为未声明能力对端的回退，稳定后删除引导发送。

## 2. 信封格式

- 沿用 proto=253 与现有 `e2e.Header`，新增 `FlagPlaintext`（1<<3）。
- `SessionIndex` 在明文帧中作为“发送方伪会话号”（进程启动随机生成，非零），
  仅用于重组器 demux；不参与任何密钥/会话查找。
- 明文帧 = Header（base + 可选 fragment header）+ 明文载荷，**没有 AEAD tag**。
- 发送：`e2e.SealPlaintext`；接收：`ParseHeader` 后若 `IsPlaintext` 直接取
  `payload[consumed:]`，不进入 AEAD/重放路径；`e2e.Open` 显式拒绝明文标志。

## 3. 准入（接收端）

明文帧只允许承载 E2E 握手控制流：

- 重组完成后，内层必须是 TCP 且源/目的端口 `e2e.ControlPort=26909`
  （复用 `isE2EControlPacket`）；
- 其它内层流量在 required 下一律拒绝并计数；
- 分片/重组复用现有上限与超时；明文路径独立计数。

## 4. 能力通告（发送端选择）

在拓扑 LSA 上增加**非签名**字段 `Caps []string`（与 `SignedV3` 并列）：

- 本节点通告 `e2e-bootstrap-plaintext-v1`；
- 洪泛/摘要/pull 路径原样携带；旧节点忽略未知 JSON 字段；
- 发送握手控制包前，按目标节点 LSA 的 `Caps` 选择：
  - 有该能力 → 发明文 E2E 信封；
  - 无/未知 → 继续发 IPIP（现有 fallback）。

为什么放签名域外：两种格式在 mesh 层都是明文，机密性由握手 TLS 提供；伪造该
能力位最坏导致格式选择错误/建链失败（可用性），不构成泄密。这样避免“新增
SignedV3 字段会让旧节点验签失败”的兼容问题。

## 5. 过渡与回退

- 能力位门控使新-新立即使用明文引导、新-老继续 IPIP，无需 flag day；
- IPIP 接收与发送路径保留到全网确认 `plaintextSent/Opened` 正常后再删除；
- 删除顺序：先停在网节点全部具备能力，再删发送，最后删接收。

## 6. 观测

`/api/mesh` 的 `e2e` 增加：

- `plaintextSent`：本端发出的明文引导帧（含分片）；
- `plaintextOpened`：本端成功接收的明文引导内层包；
- `plaintextRejected`：明文帧内层不是 26909 而拒绝。

`/api/mesh` 顶层增加 `caps`；拓扑 peer claims 增加 `caps`，用于确认能力传播。

## 7. 非目标

- 不改变已封装数据的 AEAD/重放语义；
- 不改变握手 TLS 本身；
- 不新增 IP 协议号（复用 proto=253）。

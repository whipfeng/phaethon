# 升级包增量通告与按需拉取的预留口子设计

> 版本: 0.1.0
> 日期: 2026-11-30
> 状态: DRAFT（仅调研与方案，未改任何代码，待评审/授权）
> 负责人: Phaethon Dev

## 变更记录

| 版本 | 日期 | 变更内容 | 作者 |
|------|------|----------|------|
| 0.1.0 | 2026-11-30 | 初始版本：梳理现有包分发模型、全量扩散代价、增量通告的预留扩展点 | Phaethon Dev |

---

## 1. 背景与目标

### 1.1 背景

- 当前发版流程：一个节点上传 `.pkg` → 管理员点击激活 → 该节点把**整个包体**逐个
  POST 给所有已连接 peer（`admin/package.go:455-461`、`751-813`）；同时每个节点
  在 peer 连接时和每 5 分钟，会拉取各 peer 的包**元数据**并下载缺失的完整包体
  （`admin/package.go:887-1019`、`main.go:2580-2594`）。
- 结果是“一次发版 = 全量包体在 mesh 上 N 路复制”。包体本身有签名校验
  （`pkg/signing/signing.go:216-224`），但**没有整包摘要**，集群只能靠
  `platform/arch@version` 判断“是否已有”（`admin/package.go:835-839`）。
- 任务诉求：为未来的“增量通告（只通告元数据，按需再拉）”预留口子，避免下次发版
  又必须把升级包全量扩散到每个节点。

### 1.2 目标

1. 用代码事实说清现有分发/同步模型与全量扩散的代价。
2. 给出可**后向兼容**的预留扩展点（协议字段、capability、HTTP 命名空间、帧类型保留位）。
3. 给出分阶段路线：先只“预留不改行为”，再灰度启用“通告 + 按需拉取”。
4. 全程不改变现有签名校验与激活语义；任何行为改动需评审授权。

### 1.3 非目标

- 不把包通告塞进 LSA（会污染拓扑版本与老化语义）。
- 不改变 `.pkg` 的签名格式与“管理员显式激活”流程。
- 本文不实施代码。

---

## 2. 现状（代码实测）

### 2.1 包身份与存储

| 项 | 现状 | 代码 |
|---|---|---|
| 唯一键 | `platform/arch@version` | `admin/package.go:835-839` |
| 包元数据 | `ID/Filename/Size/UploadedAt/SignatureValid/Version/Platform/Arch/BuildTime/GitCommit/GoVersion/BuildTag/Published` | `db/models.go:18-33` |
| 整包摘要 | **无**（仅 asset 有 SHA256） | `pkg/signing/signing.go:43-46` |
| 保留策略 | 每 platform/arch 保留 3 个版本，当前运行版本永不删 | `admin/package.go:39-41,1103-1133` |
| 单包上限 | 默认 100MB | `admin/package.go:37,119-125` |

### 2.2 分发链路（推）

- 激活即推送：`apiPackagePublish` 读整包 → `distributePackage(pkgData, info, 60s)`
  → 对每个 peer 先 `peerHasPackage`（GET 元数据）预检，缺失才 POST 整包到
  `https://<node>.phn/api/packages/receive`（`admin/package.go:745-813`）。
- 激活会**同步等待**最多 60s，避免 watchdog 重启进程中断上传（`package.go:451-461`）。
- 接收端整包落盘后才按 `platform/arch@version` 去重（`package.go:649-657`）。

### 2.3 同步链路（拉）

- peer 注册回调 + 5 分钟定时器触发 `SyncFromPeer`（`main.go:2564-2594`）。
- `syncFromPeer` 先 GET `https://<node>.phn/api/packages` 拿**元数据列表**，
  计算保留集合，再对缺失项 GET `/api/packages/{id}/download` 下载**完整包体**
  （`admin/package.go:887-998`）。
- 下载端点用 `http.ServeFile`（`package.go:382-384`），**天然支持 HTTP Range**，
  但当前没有任何调用方使用 Range/断点续传。

### 2.4 签名与摘要的边界（关键约束）

- 签名 = `ed25519(sha256(binary + meta.json 原始字节))`
  （`pkg/signing/signing.go:216-224`）。
- 这意味着：
  1. 给 `meta.json` **新增可选字段是后向兼容的**：验证方对原始字节做哈希、
     `json.Unmarshal` 默认忽略未知字段，旧包缺字段也能验证通过。
  2. **整包 SHA256 不能写进 `meta.json`**——会造成自引用（摘要包含包含摘要的
     元数据）。整包摘要只能作为**外部属性**存在本地 DB / 通告里，用于去重/续传/
     完整性，**不承担真实性**（真实性仍由签名保证）。

### 2.5 帧协议的可扩展性

- `P2PProtocolVersion = 11`，`P2PProtocolVersionMin = 11`
  （`mesh/topology.go:169-175`），已有能力门控先例 `CapabilityStripe`（D25）。
- gossip 走 TCP 的 `FrameGossip`；UDP leg 仅允许
  `FrameLinkPing/FrameLinkPong/FrameMeshPacket`（`frame/packet_leg.go:44-46`）。
- 未知帧类型在收端 `default` 分支只打日志并丢弃（`p2p/p2p.go:2539-2540`），
  因此新增帧类型对旧节点是安全忽略；控制帧区 `0x19-0x1F` 目前空闲
  （`frame/frame.go:26-33`）。

---

## 3. 问题定义

1. **N 路全量复制**：激活一次，包体被推给所有 peer；叠加每 5 分钟的同步，
   一个 100MB 包在 15 节点环境可产生 GB 级重复流量。
2. **提前复制**：很多节点并不会激活该版本（非本平台/架构，或管理员根本不升级），
   包体却被预取到本地，白占磁盘与带宽。
3. **无法判断“字节是否相同”**：只有 `platform/arch@version` 身份，若同版本重编，
   集群无法区分；也没有摘要用于断点续传校验。
4. **无增量/分块**：接收端一次性读完整 body；虽 `ServeFile` 支持 Range，但没有
   协商、没有分块清单、没有续传状态。
5. **推送耦合激活**：激活要等分发完成（最多 60s），拉长升级窗口。

---

## 4. 预留口子设计（不改现有行为）

原则：**只加可选字段/命名空间/能力位，默认关闭**；混跑期间旧路径照常工作。

### H1. 整包摘要（本地属性）

- `db.PackageMeta` 增补 `SHA256 string json:"sha256,omitempty"`，
  在 upload/verify/receive 成功时计算并落库。
- 不写入 `.pkg` 内部（见 §2.4），仅本地存储 + 通告使用。
- 作用：去重、续传校验、比较“同版本不同字节”。缺失时按 `unknown` 处理，
  旧行为（按 version 去重）不变。

### H2. 通告通道（capability 门控）

- 新增 capability `pkg-hint`（与 `CapabilityStripe` 并列，
  `mesh/topology.go:184-188`）。
- `GossipInfo` 增补**可选**字段：

```go
type GossipPackageHint struct {
    NodeID      string `json:"nodeId"`               // 持有者/发布者
    Platform    string `json:"platform"`
    Arch        string `json:"arch"`
    Version     string `json:"version"`
    Size        int64  `json:"size,omitempty"`
    SHA256      string `json:"sha256,omitempty"`     // 缺失=未知
    Published   bool   `json:"published,omitempty"`
    // 为后续增量包预留，当前不使用
    BaseVersion string `json:"baseVersion,omitempty"`
    PatchKind   string `json:"patchKind,omitempty"`  // ""=full, "bsdiff"...
}
// GossipInfo 内：
Packages []GossipPackageHint `json:"packages,omitempty"`
```

- 只在双方 capability 交集包含 `pkg-hint` 时携带/采用；未声明则完全忽略。
- **不放 LSA**：LSA 是拓扑真源，包通告会推高 LSA 版本、干扰老化与收敛判断。
- 通告是“提示”不是“承诺”：收端只记录“某节点有某版本”，不自动下载。

### H3. 按需拉取（复用现有端点 + 预留版本化命名空间）

- 现状已有 `GET /api/packages` 与 `GET /api/packages/{id}/download`（支持 Range）。
- 预留（本期只登记、不实现）：
  - `GET /api/packages/v1/manifest`：返回带 `sha256` 的包清单；
  - `GET /api/packages/v1/blob/{platform}/{arch}/{version}`：支持
    `Range` + `ETag`/`If-Range` 的包体获取；
  - `GET /api/packages/v1/chunks/{platform}/{arch}/{version}/{index}`：分块（可选）。
- v1 阶段直接复用现有 download 端点即可完成“拉取”，无需新端点。

### H4. 帧类型保留位（可选，谨慎）

- 保留 `0x19`（包通告）、`0x1A`（拉取请求）、`0x1B`（分块应答），当前不实现。
- 仅在需要“控制面直传、绕开 HTTP”时才启用；**只能走 TCP**，不得进入 UDP leg
  （`frame/packet_leg.go:44-46` 会过滤）。
- 旧节点收到未知帧走 `default` 忽略（`p2p/p2p.go:2539-2540`），无兼容风险。

### H5. 增量包（patch）预留

- 用 H2 的 `BaseVersion/PatchKind` 表达“从 X 到 Y 的补丁”。
- 约束：`.pkg` 的 `assets/` 允许名单是封闭的、总上限 32MB
  （`pkg/signing/signing.go:60,65-68`），补丁**不能**直接塞进现有 assets。
- 因此补丁必须满足其一：独立的签名补丁封装，或“应用补丁后整包再验签”。
  **建议**：无论哪种，最终都以目标版本整包签名验证为准，补丁本身只做传输优化。

---

## 5. 分阶段路线

**阶段 0（本文）**：只登记扩展点，不改行为。

**阶段 1（低风险，可先做）**：
- 落库 `SHA256`（upload/verify/receive 计算）；
- 增加 `pkg-hint` capability 与 `GossipInfo.Packages` 字段，但**只发不消费**，
  用于验证字段可被旧节点安全忽略、观测通告体量。

**阶段 2（灰度启用“通告 + 按需拉取”）**：
- 激活时改为：向 peer 发通告（gossip 可选字段或轻量 HTTP 通告），
  由接收方在**管理员激活/显式预取**时再拉取包体；
- 保留“全量推送”作为旧 peer（无 `pkg-hint`）的回退路径；
- 用配置开关控制，默认仍走旧路径，按集群逐步打开。

**阶段 3（可选）**：分块/断点续传（复用 Range）、增量补丁、预取策略。

---

## 6. 兼容性矩阵

| 发布方 | 接收方 | 行为 |
|---|---|---|
| 新（有 `pkg-hint`） | 新 | 发通告；接收方按策略拉取 |
| 新 | 旧（无 `pkg-hint`） | 旧方忽略可选字段；仍走全量推送回退 |
| 旧 | 新 | 收不到通告；靠现有 5 分钟元数据同步兜底 |
| 旧 | 旧 | 完全维持现状 |

- 不需要提升 `P2PProtocolVersion`：字段可选 + capability 门控；即使将来启用保留帧，
  旧节点 `default` 忽略即可。
- 数据面/选路零影响。

---

## 7. 验证方法与所需证据

1. **字段兼容**：新节点发带 `packages` 的 gossip，旧节点日志无解析错误、拓扑不变。
2. **摘要正确**：上传/接收后本地 `SHA256` 与实际文件一致；同版本重编能被区分。
3. **按需拉取**：3 节点（2 新 1 旧）发布后，新节点仅在激活时产生下载流量，
   旧节点仍收到全量推送；统计各节点出/入流量对比改造前。
4. **回退**：关闭开关后行为与当前完全一致（全量推送 + 5 分钟同步）。
5. **断点续传**（阶段 3）：中断后带 Range 续传，最终 SHA256 一致。

---

## 8. 风险与回退

| 风险 | 影响 | 缓解 |
|---|---|---|
| 通告字段被误当“已同步” | 中 | 通告只记“可用”，是否拉取由显式策略决定 |
| 摘要在接收端计算增加 IO | 低 | 流式哈希，边写边算 |
| 阶段 2 改变激活时延语义 | 中 | 默认开关关闭；保留推送回退；灰度 |
| 补丁方案与签名格式冲突 | 中 | 补丁只做传输优化，最终以整包验签为准 |
| 旧节点无通告导致漏升级 | 低 | 5 分钟元数据同步兜底不变 |

回退：任一阶段都可通过配置开关回到“全量推送 + 元数据同步”，无需回滚协议。

---

## 9. 验收标准

- [ ] 评审确认是否采用 `pkg-hint` capability + `GossipInfo.Packages` 可选字段。
- [ ] 评审确认整包 SHA256 只存本地 DB、不写入 `meta.json`（自引用约束）。
- [ ] 评审确认阶段 2 的默认开关与灰度方式。
- [ ] 实施后：混跑集群无解析错误，按需拉取流量可被实测证明下降，回退路径可用。

---

## 10. 待决问题（需用户授权）

1. 通告走 gossip 可选字段（省事、随周期刷新）还是独立轻量 HTTP 通告（更实时）？
2. 阶段 2 默认策略：仅激活时拉取，还是允许“预取最近 N 个版本”？
3. 是否需要为将来预留控制帧 `0x19-0x1B`（当前仅登记、不实现）？

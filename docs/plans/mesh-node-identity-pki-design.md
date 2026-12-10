# Mesh 节点身份与互信 PKI 设计

状态：设计评审通过（2026-12-07 会话拍板）；**实施完成 S1-S9**（2026-12-07，
提交 19fb4c6b/054b472d/4ee0949a/c2a85bf0/a84ba221/18c18c92/d4311771/1618f097），
现网部署未执行——按 §10 混跑顺序：步一（全网签发并放置 identity/，旧版本即
支持 TLS 监听）→ 步二（升级新版本，optional 协商）→ 步三（全网确认后切 required）。
关联：`docs/plans/node-task-orchestration-design.md`（控制台通道）、`admin/mesh_proxy.go`（跨节点反代）。

## 0. 背景与威胁模型

现状三个事实：

1. **nodeID 自报**：gossip/hello 里的 nodeID 来自对端自行申报，无密码学绑定；
2. **准入靠共享口令**：P2P/HTunnel 只验代理口令（XChaCha20-Poly1305 加密通道），
   "有口令 = 合法节点"，口令不区分是谁；
3. **控制面无身份校验**：console 传输 `InsecureSkipVerify` + TLS 失败自动降级明文
   （`mesh/console_transport.go`），token/密码可能送错人、可能被持有链路口令的中转读取。

威胁与对策对应：

| 攻击 | 防线 |
|---|---|
| 新节点自称 nodeX 接走控制台流量/收 token | 节点互信（mTLS + CN 核对 + 白名单） |
| 宣告"nodeX 的网段在我这"劫路由 | gossip LSA 原始作者签名 + subnet 归属校验 |
| 中转/假目标读 token、登录密码 | 控制面禁明文降级 + 端到端证书校验 |
| 合法节点作恶 | 身份可溯源（私钥签名），作恶行为可归属到 nodeID |

不在范围内（明确接受）：反代节点作为 L7 MITM 能看到经它中转的登录密码——
这是 L7 反代的固有属性，信任边界 = "入口节点可信"；用户通过"直连/反代"双入口
自行判断（`83382758` 已落地）。

## 1. 拍板决策记录

| # | 决策 |
|---|---|
| D1 | **离线 CA**：CA 私钥只在部署机（与 pkg 签名密钥同一信任模型），mesh 内无节点持有 CA 私钥。签发离线，吊销在线（名单下发走 gossip）。 |
| D2 | **身份与包解耦**：发布包保持通用；节点身份是工作目录下 `identity/` 三个 PEM 文件。 |
| D3 | **nodeID 唯一来源 = 证书 CN**：config/db 中的 nodeID 字段删除，全部只读展示。改名 = 换证流程。 |
| D4 | **一套密钥双用**：节点证书 EKU = serverAuth + clientAuth；admin TLS 配置指向 `identity/`。 |
| D5 | **同一个 CA，证书按角色分权**：节点证书（互信+API）、运维万能证书（保留，仅"人/工具→API"，不参与互信）。靠 CN 命名空间 + EKU + 白名单分权，不开第二个 CA。 |
| D6 | **禁明文降级**：控制面只走 TLS，无证书 = 报错提示补证书，绝不静默退回 http。 |
| D7 | **混跑三步走**：先补证书（旧版本即支持 TLS 监听）→ 新版本能力协商（optional，untrusted 标记）→ 全网升级后切 required。 |
| D8 | **证书传播不做周期刷屏**：变更触发广播 + 握手带版本号对账补漏。 |
| D9 | **吊销 = 白名单删除**：名单带 CA 签名 + epoch 单调递增，不做黑名单/CRL/OCSP。 |
| D10 | **存量迁移顺序**：先签发放置 identity/（旧版本节点放着不影响运行），再批量升级新版本；不存在"新版本读不到身份"的窗口。 |

## 2. 信任根与证书体系

```
离线 CA（部署机保管，永不入网）
  ├─ 节点证书      CN=nodeID   EKU: serverAuth+clientAuth   → 节点注册表
  ├─ 运维证书      CN=运维名   EKU: clientAuth              → 不进节点表
  └─ （未来可加）只读运维证书
```

- CA 证书公钥随二进制内嵌（延续 `defaultClientCA` 的做法）+ `identity/ca.crt` 双保险；
- **命名空间隔离**：运维名不得与 nodeID 重名，注册表只收节点名 → 运维证书冒充不了节点；
- **一 nodeID 一张有效证书**：补发新证书时旧证书必须先从名单移除（换证即吊销）。

## 3. 身份文件（identity/）

```
工作目录/identity/
  ├─ node.key   # 私钥，0600，永不出节点/不进 db/不进包
  ├─ node.crt   # CN=nodeID，CA 签发
  └─ ca.crt     # 信任锚
```

- 三个标准 PEM，可 openssl 直接检查；轮换只动 `node.crt`；
- admin TLS（`TLSCert/TLSKey`）缺省指向 `identity/node.crt` / `identity/node.key`；
- bbolt 只存证书指纹供页面展示，私钥不进数据库；
- 启动校验：证书链验 CA → CN 提取为 nodeID → 证书在白名单内；
  失败行为见 §5。

## 4. 签发与部署流程（离线 CA）

```
部署机（CA 工作台，与 scripts/.env 同级保管 ca.key）
  1. 注册清单登记 nodeID（查重、命名空间校验）
  2. 本地生成节点密钥对 + CA 签发（EKU 双用）
  3. identity/ 三文件经内建 SSH/admin API 推到节点工作目录
  4. 之后 deploy-pkg.py 照常升级二进制（包保持通用）
```

- 新增节点：脚本一键完成"登记→签发→推送"；
- 存量节点迁移：对现名批量执行 1-3（nodeID 沿用现名，见 D10 顺序）；
- 换证/吊销：部署机改注册表 → 签发新名单 → admin API 推给任一节点 → gossip 广播。

## 5. 节点启动与 nodeID 来源

| 启动时状态 | 行为 |
|---|---|
| identity/ 完整且校验通过 | nodeID = cert.CN，入网；config 不再有 nodeID 字段 |
| identity/ 缺失/校验失败 | optional 模式：进首次向导（向导只处理"导入身份"，不再问 nodeID）；required 模式：拒绝入网 |
| 配置文件残留 nodeID 字段 | 忽略并告警（迁移残留清理项） |

## 6. 节点互信协议

**通道认证（mTLS，连接级）**——TLS 握手自带私钥证明，无需应用层挑战：

1. 双方出示证书，互验 CA 链；
2. 查白名单：对端证书指纹在当前名单内；
3. **核对 CN == 期望的 nodeID**（防"真证书错名字"顶替）；
4. TLS 私钥签名握手（协议自带）。

四步全过，通道才成立；token/控制台流量只走此类通道。

**节点间 admin API 授权**：目标节点只认对端节点证书身份（CN=nodeID），
peer token（`db.BucketPeerTokens` 的 X-Admin-Token 中转）逐步退役为外部工具专用。

**运维边界**：万能证书不参与上述任何一步（CN 不在节点表）。

### 6.1 链路级 P2P mTLS 落地约束（2026-12-08 定稿）

现有 carrier（SOCKS5/Trojan/h_tunnel/WS）各自有传输加密或口令，但没有节点
身份认证；P2P 首帧 gossip 会直接接受自报 nodeID。修正方案是在 carrier 的
BIND/PORT=2 成功后、frame transport 前增加 **P2P inner TLS**：

- 主动端按 `config.Proxy` 的 `p2p-identity-optional` 执行，缺省 required；
- 被动端按 `config.Mapping` 同名字段执行，缺省 required；被动端以本地
  Mapping.Name 作为策略键，不使用主动端自报 FriendlyName/nodeID 选择降级；
- required：无本地 identity 直接失败；服务端 `RequireAndVerifyClientCert`；
  客户端出示节点证书并校验 CA/CN；禁止 CN=all 运维证书；
- optional：仅用于具名旧链路。允许无证书的旧节点明文 P2P；若主动端发起
  TLS，则仍要求完整有效 mTLS。错误/过期/未知 CA 证书即使 optional 也拒绝；
- TLS 与旧协议区分必须检查 TLS record 头（`16 03 xx`），不能只看 `0x16`
  （StripeAttach 也是 0x16）；
- 认证完成后，证书 CN 必须与首帧 gossip 的 hop-0 nodeID 一致，之后不允许
  同一会话改 nodeID；证书 SHA-256 指纹还必须命中 CA 签名 roster，required
  模式下 roster 缺失即 fail-closed；
- roster 持久化保存，required 重启后无需先接受未授权连接即可恢复信任锚；
- 不禁用 Trojan 外层 listener 的普通客户端访问；inner TLS 只包 P2P 会话；
- 策略矩阵：required/required 成功；required/optional-new 走 mTLS；
  optional/optional 允许旧明文；optional/required 失败；required 缺身份失败。
- 两阶段迁移：链路未显式配置时继承节点级 `p2p-identity-mode`；升级发布版
  默认 optional，保证外层节点可先升级而不与旧 peer 失联；全网覆盖并验证
  身份后统一切 required。显式 `p2p-identity-optional=false` 始终强制 required。
- 身份策略是**本机安全配置**，不写入订阅发布内容；远端订阅/发布值一律忽略，
  只有本机 `LinkOverride` 能显式设置 optional 例外。

### 6.2 信任模式边界

- 链路 mTLS 解决“直连邻居是谁”，不证明多跳 LSA 作者。
- 不可信中转场景必须使用 **origin v3 签名**；链路 mTLS 与 origin 签名互不替代。
- 严格 `domain`（信任合法中转）与 `origin-signed`（不信任中转）不在同一
  洪泛域混跑；v56 起只接受 v3，v1/v2 兼容与 unsigned 迁移路径已删除。
- 应用数据端到端加密由应用负责，mesh 不重复实现数据面加密。

## 7. 统一 gossip 状态同步底座（2026-12-07 会话补拍板）

gossip 不为每类负载各建机制，而是抽成一个**版本化状态同步底座**，拓扑 LSA 与
证书/名单只是两类负载。可靠控制帧传输只保证"链路活着时"的有序投递，不保证
断链期间的事件与重启后的状态——因此三类触发共存，缺一不可：

| 触发 | 职责 |
|---|---|
| 事件触发洪泛（已有 gossipBroadcast） | 变更秒级收敛 |
| 建链握手版本向量对账（新增） | 重启、分区恢复的一次 hello 补齐 |
| 低频周期刷新（已有 15s tick，对账落地后放慢） | 兜底 + 老化驱动 |

**两类负载的差异**（per-store 老化语义）：

| | 拓扑 LSA | 证书/名单 |
|---|---|---|
| 版本语义 | per-node version | 全局 epoch |
| 老化 | TTL 到期（`pruneStaleLSAs`，下线唯一可靠信号，不可替代） | 无 TTL（身份靠显式吊销 + epoch，不靠"消失"） |

纯事件触发不可行的根因：**"下线"是不可靠事件**（崩溃发不出撤销、分区吞掉撤销），
无 TTL 的系统必然积累幽灵路由。周期通告保留但降级为兜底。

**LSA 类型化（OSPF 风格 LSDB，扩展性根基）**：

LSA 头带 `type` 字段，全部状态走同一条洪泛/对账/老化管线。新增状态 =
新 type + 声明"签名者 + 老化策略"，管线零改动：

| type | 负载 | 签名者 | 老化 |
|---|---|---|---|
| 0x01 topology | 节点拓扑通告（nodeID/subnet/routes/neighbors） | origin 节点私钥 | TTL 刷新老化（下线唯一可靠信号） |
| 0x02 cert-roster | CA 名单（nodeID→证书指纹快照） | 离线 CA 私钥 | 无 TTL：显式吊销 + epoch 单调 |
| 0x03+（预留） | 包增量通告等未来状态 | 各自声明 | 各自声明 |

**标准邻接三段式映射**（OSPF Hello/DBD/LSR/LSU/LSAck → 现有控制帧）：

- Hello（已有）：协商 seq，**新增携带 LSDB 摘要**（每 type 每 origin 的最高版本
  组成的版本向量）；
- DBD/LSR/LSU：对账后按需请求缺失 LSA、增量下发；
- LSAck：可靠通道下省略，seq 判重即确认；
- Aging：origin 周期刷新驱动，`pruneStaleLSAs` 按类型挂策略钩子。

**拓扑与证书一步迁移**：两类 LSA 同时进统一 LSDB，不留双轨过渡态。

**LSA 签名（原始作者，端到端）**：

```
sig = Sign(typeSigner(type), type ‖ nodeID ‖ version/epoch ‖ seq ‖ Hash(LSA body))
```

- type=0x01 用 origin 节点私钥；type=0x02 用离线 CA 私钥；
- 转发者只原样搬运，改一字节即验签失效；
- 验签统一入口：从本地证书表按签名者取公钥验签 → 查白名单 → 核对归属；
- 验不过的 LSA 丢弃，不进 LSDB/路由表；untrusted（optional 模式，见 §10）的
  LSA 仅限直连邻居且打告警，不参与多跳转发信任。

**证书表（type=0x02）传播**（D8）：

- 名单变更 → CA 签发新名单（epoch）→ 事件洪泛，几个心跳收敛；
- Hello 版本向量 + 按需拉取负责重启/分区恢复；
- 周期 tick 只做兜底重播与 LSA 老化，不做高频全量刷屏。

## 8. 白名单与吊销

- 白名单 = `nodeID → 证书指纹` 快照，CA 签名 + epoch 单调递增；
- 节点只接受 epoch 更高且签名有效的名单，防伪造/重放旧名单；
- 吊销 = 从名单删除；怀疑失陷 → 部署机一条 API → gossip 收敛 → 全网拒收；
- 恢复 = 新密钥重签 + 加回名单，nodeID 身份不变。

### 8.1 授权策略（node policy，2026-12-10）

三平面分工，避免把授权塞进证书或名单：

| 平面 | 回答的问题 | 载体 | 变更频率 |
|---|---|---|---|
| 证书 | 你是谁 | `identity/node.crt`（CN=nodeID） | 年 |
| roster | 你能不能入网 | `RosterLSA`（nodeID→指纹） | 入网/吊销 |
| policy | 入网后能宣告什么 | `PolicyLSA`（nodeID→subnet/prefixes/domains） | 授权变更 |

**数据结构**（`identity/policy.go`）：

```json
{
  "epoch": 1710000000,
  "signer": "mesh-ca",
  "entries": [
    {"nodeId": "qg", "subnet": "192.0.2.0/24",
     "prefixes": ["10.0.0.0/8"], "domains": ["svc.phn"]}
  ],
  "issuedAt": "...", "caSig": "..."
}
```

**语义**：

- `subnet` 必须与节点拓扑 LSA 精确一致，且在 entries 内唯一（地址归属无歧义）；
- `prefixes` 精确匹配 origin 宣告的前缀；`domains` 为后缀授权（声明值等于或属于授权后缀）；
- 空 `prefixes`/`domains` 表示“该类不允许宣告”，不是“不限制”；
- **mesh 地址归属硬不变量**：宣告的 prefix 落在 mesh `network` 内时，不得与
  另一节点的授权 subnet 相等、包含或被包含；违反的 prefix 在路由计算期丢弃并告警，
  声明 subnet 与他人的 subnet 重叠时整条 LSA 在入库期拒绝。`allowAny` 不放宽
  这条规则。外部前缀（`0.0.0.0/0`、`10.0.0.0/8` 等）属于 egress 路由，不受限；
- `allowAny: true` 显式允许该节点宣告任意 prefix/domain（`subnet` 仍精确匹配），
  与显式 `prefixes/domains` 互斥；规范字节只在 `allowAny=true` 时追加标记，
  不含该字段的旧策略在 v53 及更早节点上仍可验签。使用 `allowAny` 需要接收方
  ≥ v54；发布前必须确保全网已升级（否则旧节点按签名不匹配拒收该策略）；
- **多 owner 合法**：同一 prefix/domain 可出现在多个 entries；不做全局唯一性检查，
  多归属由 CA 显式逐节点授权，最小权限；
- `LSA ⊆ policy` 子集校验；不在 policy 的 prefix/domain 在路由计算期丢弃并告警。

**分发与校验**：

- 与 roster 同一套管线：CA 签名、epoch 单调、DB 持久化、gossip 洪泛/摘要对账/pull、
  admin `GET|POST /api/identity/policy`；
- 入库硬校验：策略在场时 subnet 不符 → 拒绝 LSA；`policy-mode=required` 时
  策略缺失或节点无条目 → 拒绝 LSA；
- prefix/domain 过滤放在路由计算期（不修改 LSA 原文），保持 v3 的 wire/blob
  相等约束，多跳转发仍可原样验签；
- `policy-mode=optional`（缺省）：有策略就执行；无条目节点保留拓扑可见性但不放行路由；
- `policy-mode=required`：fail-closed，热生效。

**入网顺序**（与 roster 相同，名单/策略先行）：

1. CA 签发新 epoch roster（含新节点）；
2. CA 签发新 epoch policy（含新节点条目）；
3. 先把 roster + policy 推给现有集群（admin API），等 epoch 收敛；
4. 再给新节点放置 onboarding bundle：`identity/{node.key,node.crt,ca.crt}`（必备）
   + `identity/{roster.json,policy.json}`（DB 为空的首启必需）；
5. 最后启动新节点。

启动期信任面恢复顺序：DB 持久化副本优先，其次 `identity/roster.json|policy.json`；
两者都取 epoch 更高的有效副本。这样 required 模式的新节点首启就有本地白名单，
不会出现“拒绝所有对端 → 无法建立会话 → 拿不到 gossip roster”的死锁。
已有 DB 的节点不依赖引导文件。

**启动期 subnet 解析**（`mesh.ResolveOwnSubnet`，在创建 MeshManager 之前）：

- 显式 `subnet` 配置：必须与 policy 条目一致；`policy-mode=required` 不一致拒绝启动，
  optional 告警并保留配置；
- 配置为空：直接采用 policy 条目的 `subnet`，写回 mesh 配置，不再随机分配；
- policy 缺失或本节点无条目：required 拒绝启动；optional 回退旧流程（自动分配）并告警。

这样新节点的地址归属由 CA 签发的 policy 决定，onboarding 包无需额外携带网段配置。

## 9. 控制面通道加固（D6）

- `consoleTransport` 删除明文回退与 schemeCache，只走 TLS；
- 客户端校验：CA 链 + `CN == 目标 nodeID`（替换 `InsecureSkipVerify`）；
- 客户端认证：出示本节点证书（mTLS），服务端按 §6 授权；
- 无证书目标 → 显式报错"节点未部署身份，请先签发"，绝不静默降级；
- 反代（`admin/mesh_proxy.go`）上游自动继承同一传输与校验。

## 10. 混跑与能力协商（D7）

gossip/握手新增身份能力位（延续意愿位先例）。三步：

1. **步一（不换二进制）**：全网签发并放置 identity/，节点配置 TLS 证书路径——
   旧版本 admin 已支持 TLS 监听，此后全舰队控制面已是 TLS；
2. **步二（新版本，optional）**：删明文降级 + 加验签。能力协商：双方支持 → 强制验签；
   对端不支持 → 通道可用（TLS 已有）但标 untrusted + 告警，数据面照常；
   LSA 带签名新字段对老节点向后兼容（JSON 忽略未知字段，需验证解析宽容性）；
3. **步三（required）**：全网升级确认后配置切换——无身份建链拒绝、无签名 LSA 不进路由表。

每步可独立回退；步二期间安全属性 = "TLS 全覆盖 + 可验者验之 + 不可验者明示"。

**步二修订（2026-12-08 全网事故）**：S7 实现的"双方声明能力位 → 强制验签"存在
致命前提缺口——**证书自举只分发发送者自己的证书（一跳）**，多跳中继 LSA 的
原节点证书永远到不了接收方 → 强制验签在多跳场景**逻辑上不可能通过** → 拓扑
塌缩为 1 跳邻域（qg 加载身份 07:53 起开始、11:40-12:15 全网加载后全面爆发）。
修订：(a) 步二混跑期验不过一律 untrusted 接受 + 告警（不拒绝，S9 required 语义保留）；
(b) **证书束多跳分发**——GossipInfo.Certs[] 随 LSA 洪泛携带本帧全部 LSA origin
的节点证书，接收方 CA 链+CN/名单核对入库 → 端到端验签真正可行。

**签名 v2 与证书目录（2026-12-08 安全方案定稿）**：

- 旧 `sig`（lsatop1）保持不变，只覆盖 origin/version/subnet/routes/domains/邻居
  链路标识；新增 `sigV2`（lsatop2）覆盖 **Cost、LegMTU、SRTT/loss 等全部
  选路回退字段**。新节点双签，required 只接受有效 v2。
- 已验签 v2 LSA 只能使用签名体中的 per-LSA routes/domains，top-level flat
  字段仅用于旧节点兼容，防止未签名路由注入。
- 切换到 required 时清除所有 `!V2Verified` 拓扑 LSA 并把版本写入 floor，
  防止旧副本在证书缺失窗口内复活。
- 证书分发改为 `cert-sync-v1`：新-新洪泛只发 `CertDigests`，对端发现缺失/不匹配
  后发 `CertRequests`，响应 `Certs` 仅含被请求 DER；旧节点继续收兼容束。
- 已验证 DER 持久化到 `mesh-node-cert-cache`（仅公开证书）；名单更新/吊销时
  立即清理证书及对应 LSA。证书仍由 CA 链、CN 和名单共同准入。
- 严格 A/B 信任模式不在同一洪泛域混跑；迁移期只有显式 v1/unsigned 兼容。

**签名 v3 父字段（2026-12-10，双签迁移）**：

- 新增 `signedV3`（`format=lsatop3`）父字段 + `sigV3`：签名覆盖整个 `signedV3`
  blob，wire 的 `hop/sig/sigV2/展示字段` 不在父字段内。新节点同时签 v2/v3；
  旧节点验 v2，新节点优先验 v3、回退 v2。
- 旧 relay 不认识 `signedV3` 会丢弃，新 relay 原样保留；过渡期 required
  接受 v2 或 v3。全网升级到 v55、确认 v3 端到端到达后，**v56 已完成 v3-only**：
  `sig/sigV2` 字段与 v1/v2 验签/回退代码全部删除，required 只认 v3。
- 字段新增规则：进 `signedV3` 的字段属于签名 schema；新增选路字段必须 bump
  format/双签迁移；纯展示/中继字段放父字段外，避免改变签名体。
- v56 起验签顺序：**只认 v3**；v3 在场但验签失败直接拒绝，不再回退 v1/v2。
  `SetIdentityRequired`/证书晚到重验签同样只处理 `V3Verified`。
- `/api/mesh` 的 `signatureCoverage` 保留原字段（`v3/v2Only/v1Only/unverified/total/v3Percent`）
  以兼容既有展示；v56 起 `v2Only/v1Only` 恒为 0，`v3Percent` 是健康度指标。

## 11. CN=all 万能证书边界（D5 补充）

- 保留，服务"运维工具/人 → 任意节点 admin API"；
- EKU 仅 clientAuth、CN 不进节点注册表、不参与节点互信与 LSA 信任；
- 增加有效期（一年）+ 可吊销；私钥只存部署机，不进仓库/包；
- 后续可选签发只读证书供日常查询。

## 12. 实施切片与单测计划

| 切片 | 内容 | 单测 |
|---|---|---|
| S1 | `identity/` 加载与启动校验（CN 提取、链验、缺失/失败行为） | 加载成功/缺文件/坏证书/CN 缺失 |
| S2 | 离线签发工具 `tools/ca-issue`（Go 实现，init/issue/revoke/list；登记→查重→签发→输出三文件；`scripts/.ca/` 整目录不入库） | 签发→identity.Parse 验链、查重/换证拒绝、命名空间与保留名校验、吊销后重签 |
| S3 | admin TLS 指向 identity/（缺省路径 + EKU 双用证书生成） | 配置缺省、证书加载 |
| S4 | console 传输加固：TLS-only + 客户端验链核 CN + mTLS 出示 | 无证书目标报错、错 CN 拒绝、好证书通过 |
| S5 | gossip 升级为 OSPF 风格统一 LSDB：LSA 类型化头（type/签名者/老化策略钩子）+ Hello 携带 LSDB 摘要版本向量 + 按需增量拉取 + 统一洪泛/老化管线；拓扑与证书两类 LSA 一步迁移，证书表 type=0x02（CA 签名单） | 摘要对账增量收敛、epoch 回退拒绝、重启状态经 Hello 对账补齐、TTL 老化与 roster 无 TTL 并存 |
| S6 | LSA 签名与验签（optional 模式 + subnet 归属校验） | 篡改检测、错身份拒绝、归属不符拒绝 |
| S7 | 建链能力协商 + untrusted 标记（optional 全链路） | 新-新强制、新-旧降级、告警路径 |
| S8 | 部署脚本接线（签发前置 + identity/ 推送 + 批量迁移命令） | 脚本 dry-run、幂等 |
| S9 | required 模式开关与存量 config.nodeID 清理 | required 拒绝路径、残留字段告警 |

依赖顺序：S1←S2←S3→S4→S5→S6→S7→S8→S9；S4/S5 可并行。
每片全绿后提交推送；现网部署在步一/步二边界另行确认。

## 13. 验收标准

1. 无 nodeX 私钥的节点（含持口令者）无法以 nodeX 身份建立互信通道或让 LSA 入路由表；
2. 控制面无任何明文路径（代码级删除，单测锁定）；
3. 全网模拟混跑（新/旧节点混合）功能不回退，untrusted 有告警；
4. 吊销一个节点后 ≤ 心跳收敛周期内全网拒绝其通道与公告；
5. 存量节点按 D10 顺序迁移，nodeID 全部沿用现名，零手工配置。

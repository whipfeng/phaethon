# 批量包操作：全网包清单 + 批量拉取/激活（拉式分发）

**创建时间**: 2026-11-30
**状态**: 已评审（会话内确认：方案 A、批量拉+批量激活、两阶段门禁、分波收敛）
**优先级**: 高

## 1. 背景与动机

现行分发是"推"式：任一节点**激活**升级包时，激活节点把包推给全部 mesh 邻居
（`distributePackage`，60s 限时），邻居被动存入 `packages-pending/`。缺陷：

1. **接收方无自主权**：敏感环境（如 JF/dataresservice）磁盘上被动积累他人推来的
   带签名二进制（pending 积压，清理后随全网激活再次出现）；
2. **N² 放大**：一次激活向所有邻居推送，多轮激活重复传输；
3. **激活者越权**：A 节点的激活动作决定 B 节点磁盘内容，违反"节点自主"。

## 2. 目标设计（拉式，节点自主）

- **取消主动推送**（全网升级到本版本后）：包只在"上传/拉取到达"的节点存在。
- **全网包清单（方案 A，按需查询）**：节点要装包时向可达邻居逐个
  `GET /api/packages` 聚合清单（持有者矩阵），零协议改动、混跑期无风险。
- **批量拉取**：操作员在清单矩阵勾选缺失节点、选源节点（默认 LS cost 最优），
  一次触发；**每个目标节点自己执行拉取**（控制台以操作员身份逐个通知目标节点的
  admin API，不是节点间私相转发）。
- **批量激活**：目标节点先各自预检投票（P1），通过后按**波次**异步激活（P2），
  逐节点验证 pin、失败隔离、子集重试。

## 3. 两阶段协议（关键修正：P1 严格门禁，P2 无法全回滚）

激活 = 重启换二进制，**已重启无法取消**，严格 2PC 的 Abort 不成立。采用：

| 阶段 | 语义 | 保证 |
|---|---|---|
| P1 Prepare | 每目标自检投票：包在位？验签？平台/架构匹配？版本比较（防降级）？ | **严格全有全无**：有 no 时一个未开始，操作员可见全部票与理由后决定 |
| P2 Commit | 按波次逐节点异步激活（每节点写自己的 upgrade-request，watchdog 自主完成） | 逐节点隔离失败；失败节点原地保留旧版本；对失败子集重试（补偿非回滚） |

一致语义 = **P1 门禁全有全无 + P2 逐节点最终一致 + 全程状态可见**。
批量拉取不重启，P1（源有包/目标空间）/P2（并行拉取+验签落库）都轻量。

## 4. 任务编排承载（2026-12-02 架构归位，操作员拍板：协调器零持久化）

> 原 §4 设计的协调器持久化 Job（DB `BucketBatchJobs`）已退役。它违背操作员
> 确立的架构原则——"驱动端不维护状态，只是展示和触发的通道；状态机在节点上"。
> 原设计只做到"可保留"没做到"可恢复"：驱动 Job 的裸 goroutine 随协调器进程
> 消亡，协调器自激活重启后记录永久卡中间态（2026-12-02 vm 卡单实锤），且
> retry 端点对非 partial 相位直接拒绝，无任何解卡入口。

新承载方式（复用节点任务编排系统，`node-task-orchestration-design.md`）：

- **触发**：`POST /api/batch/pull|activate` 经控制台通道（gVisor socket，
  `consolePost`，带目标 token）在**目标节点**创建任务（type=pull/activate），
  幂等键防重投，建成功即返回；
- **波次 = 跨节点依赖编码**：全部波次任务一次性预创建。波 N 的 activate 任务
  `DependsOn` 波 N-1 **全部** activate 任务的 `nodeID/taskID` 引用；各节点
  调度器求解依赖自行推进——上游失败级联 `skipped`（等价失败隔离 + 后续波
  自动跳过），对端不可达原地等待（不级联）；
- **权威状态 = 各节点任务表 + pin**。任务在节点上持久化并自愈：协调器重启、
  浏览器关闭、节点自激活重启（任务幂等出口 + 调度器 ScanInterrupted）都不
  丢不卡；
- **协调器仅持内存 op 视图**（聚合展示用）：`{id, kind, version, source,
  phase, targets[{node, task_id, state, reason, updated_at}]}`，进程重启即失。
  控制台对 op 消失（404）静默——节点实际状态以全网包清单/pin 为准；
- **展示刷新**：op 内后台刷新循环（5s）查各目标任务状态（`/api/tasks/{id}`），
  状态变化 bump `batch` topic；GET `/api/batch/{id}` 同步刷新一次后返回；
- **retry**：`POST /api/batch/{id}/retry {targets}` 对 failed/skipped 子集
  **重新创建任务**（幂等键追加 `-r{序号}`，activate 保留原 DependsOn），
  更新内存 op 视图；
- **退役迁移**：`db/batchjob.go` 删除，启动时 `PurgeBatchJobs()` 清空
  `BucketBatchJobs`（这些记录从头到尾只是展示缓存，清掉即修复全部历史卡单）；
- 节点侧端点（`/api/packages/pull`、`/api/packages/validate-activate`）与
  任务 handler（TaskPullHandler/TaskActivateHandler）不变。

## 5. API

| 端点 | 方法 | 说明 |
|---|---|---|
| `/api/packages/network` | GET | 方案 A：聚合自身+全部可达邻居的包清单 → 持有者矩阵 |
| `/api/packages/pull` | POST | 节点侧：`{source, version}` 自己从源拉取**本机平台**的工件（平台缺省本机；源侧 ID 经公开清单解析；验签落 packages） |
| `/api/packages/validate-activate` | POST | 节点侧：`{version}` 本地预检投票 `{ok, reason, local_id}`（P1；平台缺省本机） |
| `/api/batch/pull` | POST | 发起节点：`{version, source, targets[]}` → Job（**版本为中心**：每个目标拉取它自己平台的工件） |
| `/api/batch/activate` | POST | 发起节点：`{version, waves [][]string}` → Job（P1 投票→全 yes 自动 P2；有 no 进 blocked；激活=每个目标激活它自己平台的同版本包） |
| `/api/batch/{id}` | GET | Job 状态 |
| `/api/batch/{id}/commit` | POST | blocked 时按子集 `{targets[]}` 放行 P2 |
| `/api/batch/{id}/abort` | POST | blocked 时中止 |
| `/api/batch/{id}/retry` | POST | `{targets[]}` 失败子集重驱动 |

节点侧复用：`GET /api/packages/{id}/download`（既有）作为拉取源端点；
拉取落库复用 receive 的防护（并发信号量、磁盘检查、**验签后才落库**）。

## 6. 状态机与并发

- Job runner：每 Job 一个 goroutine；目标级并发信号量（默认 4）；单请求带超时。
- 激活 P2：波内并行触发，逐目标轮询其 pin 至目标版本（超时 120s 记 failed），
  波完成（全部 done/failed）后进下一波。
- 失败重试：`retry` 重置目标子状态为 pending 并重入对应阶段。

## 7. 推模式退役与单目录布局（2026-12-02 操作员拍板，提前执行）

原 §7 计划"全网 ≥ 拉式版本后再退役 pending/receive"，实际提前执行——全网已达
v0.8.4-42，拉式批量操作已是唯一分发路径，推模式只剩残留副作用：

1. **删除推模式发送端**：`distributePackage` 及激活时的调用一并删除。激活是
   本地事务，不再有任何全网副作用；"60s 同步等待分发 vs watchdog 2s 重启"
   的时序耦合随之消失，N² 推送与去重探针（peerHasPackage）一并删除；
2. **删除推模式接收端**：`POST /api/packages/receive` 端点（含 mTLS 前的公开
   豁免）整体删除，顺带消掉一个未认证上传面。混跑窗口内旧版本节点激活时的
   推送只会收到 404（旧节点日志一条 error，无功能影响）；
3. **单目录布局**：`data/packages-pending` 退役。所有入口（控制台上传/批量
   拉取/peer 同步）统一落 `data/packages`，`Published=false` 表示"在位未生效"。
   **授权门 = upgrade-request + 验签**：watchdog 只在升级请求存在时按版本找包，
   目录里的包自己永远不会触发升级——目录不再承担安全语义，activate 不再做
   文件搬移；
4. **激活语义统一**：手动 API（`/api/packages/{id}/activate`）与任务系统
   activate handler 共用同一激活函数（置 Published + retention，激活版本受
   保护），消除"任务激活不置 Published / 不跑 retention"的历史分叉；
5. **迁移**：worker 启动时把遗留 `data/packages-pending/*` 原子搬入
   `data/packages` 后删除遗留目录（幂等，可重试）；watchdog 侧
   `findPkgForVersion` 保留对遗留目录的兜底扫描（迁移失败时的保险），
   全网 ≥ 本版本一个完整周期后移除；
6. `syncFromPeer`（peer 上线/周期性自动拉同步**已发布**包）是拉式，保留，
   落盘位置随单目录调整。

## 8. 控制台交互（package 页新增卡片）

- 「网络包清单」：按钮加载持有者矩阵（版本 × 节点，含自身）；
- 选中某包 → 显示缺失节点勾选列表 + 源节点（自动选优/手动）→「批量拉取」；
- 「批量激活」：选目标 + 波次编辑（默认单波）→ 发起 → 进度面板轮询 Job →
  blocked 时展示各节点投票与理由 + 「按子集继续」「中止」；
- 拉取/激活均不自动串联：激活永远是显式独立动作。

## 9. 安全与边界

- 拉取/接收的包**验签通过才落库**（复用 signing.VerifyPkg）；
- 拉取目标端点与全部 batch 端点都在 admin mTLS 认证之后；
- 磁盘空间与并发信号量沿用 receive 防护；
- 拒绝降级：预检发现目标版本 > 包版本时投 no（原因注明），不阻断强制路径——
  操作员可对子集强制（本期不做强制，记录为后续）。

## 13. 研判结论（2026-11-30 实现后评审）

**合理**：拉式+显式授权语义正确（mesh 连通≠管理授权）；两阶段结构（P1 严格
门禁/P2 失败隔离）与分波收敛匹配"先边缘后核心"实践；协调器无单点依赖
（目标激活自驱动）；与控制台版本通知体系一致。

**不方便（实测后改进项，按优先级）**：
1. 凭据缺口提示——清单矩阵标出"哪些节点未授权"（帮助一次性配齐 14 台）；
2. retry 前预查目标 pin——轮询超时但实际成功的目标重试时不再假告警
   （已实现于 c1ba637）；
3. 批量激活自动分波建议（LS 拓扑层级数据现成）；
4. Job 列表视图（GET /api/batch 列表端点 + 近期批次 UI）。

**必须知情的权衡**：协调器持有 N 张目标全权限 token——协调器被攻破=全网
被攻破。缓解路径：API token scope 化（"仅包操作"）为独立排期；短期靠
协调器库 hardenPrivateFile + 敏感协调器少暴露端口。

**边界情形（已修）**：pin 轮询超时但实际升级成功的目标，retry 时 P1 投
"already running" 进 blocked 造成困惑——retry 前预查 pin 已规避（c1ba637）。

## 10.1 版本为中心的寻址（2026-11-30 操作员反馈修正）

包 ID 是节点本地随机值，不可跨节点引用。批量操作的寻址键 = **版本**：
操作员只选版本与目标节点，平台/架构由目标节点自报（缺省编译值）——每个目标
拉取/激活**它自己平台**的同版本工件。清单矩阵按版本分组、平台细分为信息展示。
若源节点缺少某目标平台的工件，该目标 P1 投 no（原因注明"源不含此平台"），
操作员先补源再放行。

## 11. 节点间认证（2026-11-30 操作员拍板：per-node token 手动分发）

**语义**：mesh 连通不构成管理授权。token 由目标节点管理员在目标节点控制台生成
（API 密钥页，明文仅显示一次）、**手动**分发给协调器操作员录入凭据管理
（`/api/peer-tokens`，掩码显示）。拿到某节点的 token = 该节点显式授权协调器
操作它；未录入 = 未授权，批量操作预检直接拒绝并注明"未授权"。

- 协调器→目标的指令调用（拉取执行/预检投票/激活/pin 轮询）统一携带
  `X-Admin-Token: <目标自己的 token>`；目标复用现有 verifyAPIToken（哈希校验）。
- 包文件下载（`GET /api/packages/{id}/download`）与邻居包清单
  （`GET /api/packages`）保持公开（只读已签名文件/元数据；receive 接收端点
  已随推模式退役删除，见 §7）。
- token 存储：协调器库 `BucketPeerTokens`（明文——协调器库本身含代理凭据，
  同一敏感级别，受 hardenPrivateFile 保护）。
- 收回授权 = 目标删除自己的 API 密钥，或协调器侧 DELETE 凭据。

## 12. 版本号通知集成

批量功能接入控制台统一的版本号通知体系（不使用私有轮询）：

- 后端：拉取/接收落库 → `BumpRuntimeVersion("packages")`（包列表自动刷新）；
  Job 目标状态与阶段变化 → `BumpRuntimeVersion("batch")`（经 SSE 推送）。
- 前端：BatchOps 经 `onPageBusinessVersion('batch', ...)` 订阅——版本变化时
  重拉当前 Job 进度；SSE 断线时 app.js 自带回退轮询 `/api/versions`。
- PackagePage 原有 `packages` topic 订阅（package.html:76）不动。

## 13. 实施切片

1. 节点侧三端点（pull / validate-activate / network 聚合依赖的 download 复用）；
2. BatchJob 存储与 Job runner；
3. batch 协调端点（pull/activate/commit/abort/retry + network 清单）；
4. 控制台卡片与进度面板；
5. QG/JF 双节点端到端验证（清单聚合 → 批量拉取 → 批量激活 JF v147→v148）。

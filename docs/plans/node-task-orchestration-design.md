# 节点任务编排系统（Node Task Orchestration）设计

**创建时间**: 2026-12-01
**状态**: 设计评审中 v2（待用户确认后实施）
**优先级**: 高
**前置背景**: 2026-12-01 全网 v0.8.4-x 扩散实战。批量拉取已下放（目标端拉取，~45s/6 节点），但批量激活仍是驱动端中心式同步编排：发指令 → 跨 mesh 轮询目标 pin 至收敛（≤120s）→ 记结果。实测暴露：activate 响应超时与目标重启竞速产生假阴性（edge-a/edge-b）、假阴性触发失败隔离暂停整条流水线等人工重试（7 分钟里约 4 分钟是等待）；且 mesh 域名 HTTP 路径依赖 DNS 解析（当晚 edge-a/edge-b 因 mesh DNS 瞬时解析失败重试）。

## 0. 设计原则（用户 2026-12-01 确认）

1. **驱动端零状态**：驱动端/控制台只是**展示与触发的通道**——投递任务、聚合展示、转发取消，不持久化任何编排状态。权威状态永远只在目标节点的任务表里。
2. **控制面走 gVisor socket 直连控制台地址**：不新增帧协议。控制台地址固定为 **subnet+9**（`100.×.×.9`，地址计划保留区 `.5-.9=future` 内，fakeIP 池 skip=9 不变，零范围改动——mesh.go:521 实锤）。用本节点 gVisor netstack socket 直接拨目标 subnet+9 的控制台 API，HTTP over netstack；nodeID→subnet 是本地 topology 纯计算——节点间控制面彻底无 DNS。
3. **任务是一等抽象**：可扩展做任何事情，拉取/激活只是内置两个。
4. **支持执行时间、取消、依赖 DAG**；不需要波次。

## 1. 目标与非目标

### 目标
1. **投递即返回**：创建请求到达目标并落库即成功，投递方不等执行结果。
2. **目标端自治执行**：节点自己定时扫描任务表、推进状态机、自己确认自己的执行结果。
3. **跨重启续跑**：任务表持久化在节点 db；激活任务跨自身重启后由新 worker 续跑确认。
4. **幂等与可重投**：幂等键去重；重复投递无害；失败任务可显式重新武装。
5. **控制面免 DNS**：按 subnet+9 地址经 gVisor socket 直达，mesh DNS 故障不再影响任务控制。

### 非目标
- 不做跨节点分布式事务（激活是幂等收敛操作）。
- 不改 peer token 授权模型（帧载荷携带 token，语义与现有一致）。
- 本期不做控制台任务页完整重设计（帧协议+节点端先行，页面跟随）。

## 2. 总体架构

```
控制台(浏览器)
   │  HTTP（本机 admin，唯一 OS 路径，仅本节点中转）
   ▼
本节点中转 relay（无状态：转发帧、聚合应答）
   │  HTTP over gVisor socket → 目标 subnet+9 控制台 API（nodeID→subnet 本地计算，无 DNS）
   ▼
目标节点 mesh 层 ──▶ 本地任务系统（唯一权威状态）
                      任务表(db) + 调度器(10s tick) + TaskHandler 注册表
```

- **节点端**：任务表 + 调度器 + 类型注册表。控制台 API 同时服务浏览器与本节点 gVisor socket 拨入（同一套 /api/tasks）。
- **驱动端/控制台**：仅通道。浏览器 → 本节点 admin HTTP（中转）→ mesh 帧到各目标 → 聚合应答原样返回。中转不落库、不编排、不缓存。
- **跨节点依赖**：依赖引用形如 `<nodeID>/<taskID>`，由**依赖所在节点自己在到期时经查询帧检查依赖任务状态**——满足则跑，未满足继续等（对端不可达≠失败，下轮再查）。

## 3. 任务模型

### 3.1 数据结构（db/tasks.go，bolt 桶 `tasks`）

```go
type NodeTask struct {
    ID             string            // uuid
    IdempotencyKey string            // 唯一索引；同 key 重投返回既有任务
    Type           string            // "pull" | "activate" | 扩展类型
    Params         json.RawMessage   // 类型自描述参数，存储层不解释
    State          string            // 见 3.2 状态机
    NotBefore      time.Time         // 零值=立即；按目标节点本地时钟解释
    DependsOn      []string          // 本地 "taskID" 或跨节点 "nodeID/taskID"
    Group          string            // 可选分组标签（展示聚合用，驱动端零状态的关键）
    Attempts       int
    MaxAttempts    int               // 类型默认（pull=3, activate=3），可覆盖
    NextRetryAt    time.Time
    Checkpoint     string            // 跨重启续跑检查点（如 activate 的 request-written）
    CancelFlag     bool              // 协作式取消标记
    Progress       string
    Result         json.RawMessage
    LastError      string
    CreatedAt, StartedAt, FinishedAt, UpdatedAt time.Time
}
```

`Group` 字段让控制台按标签聚合展示（"12-01 全网升级"），而驱动端无需持有计划状态——分组信息在任务本身上。

### 3.2 状态机（完整枚举）

**状态集合**：`scheduled` / `running` / `succeeded` / `failed` / `cancelled` / `skipped`
（终态：succeeded、failed、cancelled、skipped；`cancel_requested` 是 running 上的标志位，非独立状态）

| # | 当前态 | 触发条件 | 迁移到 | 执行者 |
|---|--------|----------|--------|--------|
| T1 | —（创建） | 任务创建请求校验通过（类型已注册、参数合法、依赖引用格式合法）（类型已注册、参数合法、依赖引用格式合法） | scheduled | 目标节点 |
| T2 | scheduled | tick：NotBefore 已到 **且** 依赖全部 succeeded **且** 无退避限制 | running | 调度器 |
| T3 | scheduled | tick：依赖中任一处于 failed/skipped/cancelled | skipped("依赖失败") | 调度器 |
| T4 | scheduled | tick：NotBefore 未到 / 依赖未满足 / 对端查询失败 / 退避未到 | scheduled（原地等待） | 调度器 |
| T5 | scheduled | 收到取消请求 | cancelled | 目标节点 |
| T6 | running | handler 返回成功 | succeeded(Result) | handler |
| T7 | running | handler 返回错误 且 attempts<MaxAttempts | scheduled(NextRetryAt=now+30s×2^attempts) | 调度器 |
| T8 | running | handler 返回错误 且 attempts≥MaxAttempts | failed(LastError) | 调度器 |
| T9 | running | CancelFlag 置位 且 handler 在**可中断边界**（pull 的下载分块间；activate 的写请求之前） | cancelled | handler |
| T10 | running | 进程重启后扫描：Checkpoint 有值 | running（按检查点续跑；如 activate=request-written → 读自身 pin 确认） | 重启后调度器 |
| T11 | running | 进程重启后扫描：Checkpoint 无值（被重启腰斩） | failed("interrupted by restart") | 重启后调度器 |
| T12 | running | cancel 请求 但已过不可中断点（activate 已写 upgrade-request） | 拒绝（409 "已提交不可取消"），状态不变 | 目标节点 |
| T13 | failed/skipped | 同幂等键重投 | scheduled（attempts 归零，显式重新武装） | 目标节点 |
| T14 | succeeded/failed/cancelled/skipped | 保留期到期（7 天或 200 条） | （删除） | 调度器清理 |

**依赖语义细则**：
- 依赖引用 `nodeID/taskID`：到期时经控制台 API 查对端任务状态（gVisor socket 拨对端 subnet+9）。对端 `succeeded`→算满足；`failed/skipped/cancelled`→T3 级联；对端不可达/超时→按 T4 原地等待（**通信失败不产生级联失败**，下轮再查）。
- 依赖环：创建时校验拒绝（同节点环直接检测；跨节点环由创建方声明保证，节点端不做全局环检测——文档明示）。

### 3.3 类型注册表（扩展点）

```go
type TaskHandler interface {
    Type() string
    Validate(params json.RawMessage) error
    Execute(ctx context.Context, params json.RawMessage,
        report func(progress string)) (json.RawMessage, error)
    DefaultMaxAttempts() int
    // Cancelible 阶段边界由 handler 内部自行检查 ctx/取消标记
}
```

- 内置：`pull`（从 source 拉取对应本机平台的包→验签→落 pending；Result={package_id}）、`activate`（验证本地包→写 upgrade-request→重启后自确认；Result={version}）。
- 后续可挂：`gc-packages`、`collect-diagnostics`、`restart-service` 等，存储与调度层零改动。

## 4. 调度与执行语义

### 4.1 调度器
- 单 goroutine，10s tick（常量可调）。
- 每轮按 T2/T3/T4 扫描；**activate 执行期独占**：运行 activate 时该轮不再启动其他任务（激活会重启节点）。
- 跨节点依赖查询：每任务每 tick 至多一次查询帧，对端不可达不计失败。

### 4.2 激活任务的两阶段跨重启自确认（核心）

```
阶段一（本次存活期内）：validate 本地包 → 落检查点 Checkpoint=request-written
  → upgrade.WriteRequest(...) → 本阶段结束（进程即将被 watchdog 重启）
阶段二（重启后新 worker，T10）：
  扫描到 running 且 Checkpoint=request-written 的 activate 任务
  → 读自己 pin：==目标版本 → succeeded(Result={version})
  → !=目标版本 → attempts+1 重写请求（上限内）；超限 → failed
```

- **顺序保证**：先落任务检查点、再写 upgrade-request——任何时刻崩溃都能由重启后的扫描接续。
- watchdog 应用成功后自身会清 request 文件；任务确认只以 pin 为准。

### 4.3 重试与幂等
- 退避：`NextRetryAt = now + 30s × 2^attempts`。
- 幂等键重投：同 key 在途→返回现状；同 key 终态 failed/skipped→重置 scheduled（T13）。未带 key→type+params 规范化 JSON 生成默认 key。

### 4.4 取消
- scheduled→cancelled 立即（T5）；running→协作式（T9/T12）。
- 取消传播由投递方对组内任务逐一发取消请求（驱动端无计划状态，按 Group 标签枚举任务后逐个发）。

### 4.5 执行时间
- NotBefore 按**目标节点本地时钟**解释；跨节点错峰由投递方换算或用依赖表达。

## 5. 控制面传输与地址规划

**控制台地址**：每节点 `subnet+9`（如 qg=100.0.0.9、gg=100.79.0.9）。地址计划（mesh.go:521）：`.0=网络、.1=VIP、.2=hostIP、.3=GIP、.4=EIP、.5-.8=保留、.9=控制台、.10+=fakeIP 池`（池 skip=9 不变）。

**接收端静态规则**（需实现）：handleConn/RouteSelector 增加 `dst == 本subnet+9 → localNodeDomain → adminHandler.ServeConn`（现靠 fakeIP 域名反查识别，静态地址查不到会漏；同 VIP/GIP 例外模式）。

**拨号端**：gVisor socket RoundTripper——nodeID→subnet（本地 topology/gossip 纯计算）→ 拨 `subnet+9`，HTTP over netstack；目标不可达=连接失败，投递方按幂等键重试。

**为何不用控制帧**：leg 控制帧（0x10-0x1F）只在直连邻居链路上跑，无多跳转发语义（gossip 是泛洪广播，非定向 RPC），定向控制非邻居节点需自建逐跳中继。socket/API 方案经 RouteSelector 天然跨节点多跳（含中继）——全网任意节点直达。

**兼容**：`nodeID.phn` 域名路径（浏览器）保持不变，两套并存。

## 6. API（控制台↔本节点，唯一 OS HTTP 路径，中转无状态）

| 方法 | 路径 | 语义 |
|------|------|------|
| POST | `/api/tasks` | 经本节点向目标 subnet+9 发创建请求 `{target, type, params, ...}` → 转发应答 |
| POST | `/api/tasks/batch` | 向多目标原子发一组创建请求（逐目标应答汇总返回） |
| GET | `/api/tasks/network` | 对多目标发查询并聚合（`?targets=&group=&state=`），原样返回，不落库 |
| POST | `/api/tasks/{id}/cancel` | 经本节点向目标转发取消 |

## 7. 存储与保留

- bolt 桶 `tasks`：ID 索引 + 幂等键唯一索引 + Group 二级索引（展示聚合）。
- 保留：每节点最近 200 条或 7 天，终态才可清理（T14）。
- **无驱动端 plans 桶**（v1 草案已删除）：驱动端零状态原则。

## 8. 兼容与灰度

1. **旧目标节点**（无任务 API，如 v0.8.3-178）：创建请求 404 → 控制台直接报错提示"先升级目标"，不做兼容分支。
2. **控制台批量页**：本期 API/帧先行；批量页切到 `/api/tasks/network` 聚合视图作为后续 UI 任务，期间旧端点保留 deprecated。
3. **上线顺序**：随版本发布，边缘→核心。

## 9. 边界与风险

| 风险 | 处置 |
|------|------|
| 激活重启腰斩其他任务 | 激活独占调度（4.1）；被腰斩任务 T11 标 failed 可重新武装 |
| 目标时钟偏移导致 not_before 失准 | 按目标本地时钟解释；精确顺序用依赖表达 |
| 跨节点依赖查询风暴 | 每任务每 tick 至多一帧；summary 帧支持批量 |
| params 超大 | 创建时校验，超限 400 |
| 控制台聚合查询慢（N 节点×往返） | 查询批量 + 并发扇出；前端增量刷新 |
| 已知 watchdog 异常（handoff 子代 4h 后不消费 upgrade-request，未复现） | 与本设计正交；v0.8.4-8 诊断已部署，复发时 upgrade.log 定位 |
| 控制链路全断 | 投递按幂等键自动重试；已落库任务不受影响，本地继续执行 |

## 10. 实施切片

1. **切片 1**：db/tasks.go（存储+幂等键+Group 索引）+ TaskHandler 注册表 + 调度器 + 状态机单测（T1-T14 全覆盖）
2. **切片 2**：内置 pull / activate handler（activate 两阶段自确认+跨重启续跑）+ 单测
3. **切片 3**：subnet+9 静态规则（接收端识别）+ gVisor socket RoundTripper + 单测
4. **切片 4**：控制台中转 API（/api/tasks 系列）+ 认证 + 单测
5. **切片 5**（后续 UI 任务）：控制台批量页切任务聚合视图

**更新日志**
- 2026-12-01 v3：控制面定为 gVisor socket 拨 subnet+9 控制台地址（不新增帧协议）；动作语义由 handler 幂等性承担（去掉激活两阶段特例与旧节点兼容分支），重启打断走通用重试
- 2026-12-01 v2：驱动端零状态（删除 plans 桶与驱动端编排器）、补全 T1-T14 状态机枚举、Group 标签替代计划分组
- 2026-12-01 v1：初稿

# 节点任务编排系统（Node Task Orchestration）设计

**创建时间**: 2026-12-01
**状态**: 设计评审中（待用户确认后实施）
**优先级**: 高
**前置背景**: 2026-12-01 全网 v0.8.4-x 扩散实战。批量拉取已下放（目标端拉取，~45s/6 节点），但批量激活仍是驱动端中心式同步编排：发指令 → 跨 mesh 轮询目标 pin 至收敛（≤120s）→ 记结果。实测暴露：activate 响应超时与目标重启竞速产生假阴性（edge-a/edge-b）、假阴性触发失败隔离暂停整条流水线等人工重试（7 分钟里约 4 分钟是等待）。

## 1. 目标与非目标

### 目标
1. **投递即返回**：触发方（驱动端/控制台）只在目标节点**创建任务**，落库成功即返回（毫秒级），不等待执行结果。
2. **目标端自治执行**：节点自己定时扫描任务表、推进状态机、自己确认自己的执行结果（激活任务由目标自己读自己的 pin 确认收敛）。
3. **任务是一等抽象**：拉取/激活只是两个内置类型；类型注册表可扩展做任何事（清包、重启、诊断采集……）。
4. **调度语义**：任务可指定执行时间（not_before）、可被取消、可声明依赖（DAG），依赖满足才执行。
5. **跨重启续跑**：任务表持久化在节点 db；激活任务跨自身重启后由新 worker 续跑确认。
6. **幂等与可重投**：幂等键去重；重复投递无害；失败任务可显式重新武装。

### 非目标
- 不做跨节点的分布式事务/两阶段提交（激活本来就是幂等收敛操作）。
- 不替换 peer token 认证体系（任务投递复用现有 authedRequest）。
- 不在本期做控制台任务页的完整重设计（API 先行，页面跟随）。

## 2. 总体架构

```
驱动端/控制台                     目标节点
──────────────                  ─────────────────────────────
POST /api/tasks      ────────▶  任务表（db 持久化，跨重启）
  （投递，毫秒级 202）              │
GET /api/tasks/{id}  ◀────────  调度器 goroutine（10s tick）：
POST /api/tasks/{id}/cancel         ① 到时（not_before）且依赖满足 → running
  （取消）                          ② 按 TaskHandler 执行
                                    ③ succeeded / failed(reason) / 重试
                                    ④ 激活任务：两阶段跨重启自确认
```

- **节点端**：任务表 + 调度器 + 类型注册表（TaskHandler）。节点不知道其他节点的存在。
- **驱动端**：轻编排器——投递任务、聚合查询状态、按需释放被跨节点依赖阻塞的任务、转发取消。**永不执行、永不久等**。
- **跨节点依赖**：由驱动端编排器解析（轮询依赖任务的远端状态 → 满足则"释放"被阻塞任务）。同节点依赖由节点本地解析（不经过驱动端）。

## 3. 任务模型

### 3.1 数据结构（db/tasks.go，bolt 桶 `tasks`）

```go
type NodeTask struct {
    ID             string            // uuid
    IdempotencyKey string            // 唯一索引；同 key 重投返回既有任务
    Type           string            // "pull" | "activate" | 扩展类型
    Params         json.RawMessage   // 类型自描述参数，存储层不解释
    State          string            // scheduled/running/succeeded/failed/cancelled/skipped
    NotBefore      time.Time         // 零值=立即；按目标节点本地时钟解释
    DependsOn      []string          // 仅允许同节点任务 ID（本地 DAG）
    Attempts       int               // 已执行次数
    MaxAttempts    int               // 类型默认（pull=3, activate=3），可覆盖
    NextRetryAt    time.Time         // 失败退避后可重跑
    Progress       string            // 最近一次进度摘要（控制台展示）
    Result         json.RawMessage   // 成功产物（如 pull: package_id；activate: 版本）
    LastError      string
    CreatedAt      time.Time
    StartedAt      time.Time
    FinishedAt     time.Time
    UpdatedAt      time.Time
}
```

### 3.2 状态机

```
scheduled ──(到时+依赖满足)──▶ running ──▶ succeeded
    │                            │
    │──(取消)──▶ cancelled       ├──(失败且 attempts<max)──▶ scheduled(NextRetryAt)
    │                            └──(失败且达上限)──▶ failed(reason)
    └──(依赖 failed)──▶ skipped("依赖失败")   // 显式，不静默
```

- `skipped` 是终态：依赖链失败后，下游任务不执行也不重试，等操作员重新武装。
- running 任务被取消：协作式——执行器在步骤边界检查取消标记；**已写入升级请求的激活任务视为不可中断**，标 `cancel_requested`，走完当前阶段（重启后确认或失败）后落终态。

### 3.3 类型注册表（扩展点）

```go
type TaskHandler interface {
    Type() string
    Validate(params json.RawMessage) error            // 创建时校验，拒绝未知/非法
    Execute(ctx context.Context, params json.RawMessage,
        report func(progress string)) (json.RawMessage, error)
    DefaultMaxAttempts() int
}
```

- 注册表 `map[string]TaskHandler`；`POST /api/tasks` 对未注册类型直接 400。
- 内置：`pull`（从 source 拉取指定版本对应本机平台的包→验签→落 pending；Result={package_id}）、`activate`（验证本地包→写 upgrade-request→重启后自确认；Result={version}）。
- 后续可挂：`gc-packages`、`collect-diagnostics`、`restart-service` 等，无需改存储与调度层。

## 4. 调度与执行语义

### 4.1 调度器
- 单 goroutine，10s tick（常量可调）。
- 每轮：`state=scheduled && (NotBefore 到期 || attempts>0 到 NextRetryAt) && DependsOn 全 succeeded` → 置 running → 调 handler。
- **激活任务执行期独占**：activate 会重启节点，运行 activate 时暂停其他任务调度（该轮 tick 跳过新任务启动），避免其他任务被重启腰斩。

### 4.2 激活任务的两阶段跨重启自确认（核心）

```
阶段一（本次存活期内）：
  validate 本地包（版本+平台+验签+防降级） → 检查点写库（checkpoint=request-written）
  → upgrade.WriteRequest(...) → 本阶段结束（进程即将被 watchdog 重启）
阶段二（重启后新 worker）：
  调度器扫描到 running 且 checkpoint=request-written 的 activate 任务
  → 读自己 pin：==目标版本 → succeeded(Result={version})
  → !=目标版本 → attempts+1 重写请求（上限内）；超限 → failed
```

- **顺序保证**：先落任务检查点、再写 upgrade-request——任何时刻崩溃都能由重启后的扫描接续。
- watchdog 应用成功后自身会清 request 文件；任务确认只以 pin 为准，不依赖 request 文件状态。

### 4.3 重试与幂等
- 失败退避：`NextRetryAt = now + 30s × 2^attempts`，达到 MaxAttempts 终态 failed。
- 幂等键重投：同 key 且终态 failed/skipped 的任务 → 重置为 scheduled（显式重新武装，attempts 归零）；同 key 且在途 → 直接返回现状（无副作用）。
- 未带 key：由 type+params 规范化 JSON 生成默认 key，天然防重复投递。

### 4.4 取消
- `POST /api/tasks/{id}/cancel`：scheduled → cancelled；running → 置取消标记，handler 在步骤边界检查（pull 的下载分块间、activate 仅在写请求之前）；已写升级请求的激活任务不可中断，按 3.2 落 `cancel_requested` 转终态。
- 取消传播由投递方负责：驱动端编排器对计划内未终态任务逐一转发取消。

### 4.5 执行时间
- NotBefore 按**目标节点本地时钟**解释（投递方不做换算，文档明示；跨节点错峰由投递方按各节点时间预算，或直接用依赖关系表达顺序）。
- 依赖优先于时间：依赖不满足时即使到时也不启动；依赖满足后到时即启动。

## 5. 跨节点依赖与驱动端编排

- **同节点依赖**（常见：pull→activate 链）：任务创建时声明 DependsOn（本地 ID），节点本地解析，驱动端无感知。投递方可以一次 POST 创建整链（`POST /api/tasks/batch`，原子落一组任务）。
- **跨节点依赖**（如"核心节点等全部边缘 succeeded"）：驱动端编排器持有计划（持久化 db，重启安全）：
  - 轮询各节点 `GET /api/tasks/summary`（每 15~30s，单请求多任务聚合）；
  - 依赖全部 succeeded → 向下游节点 POST 释放（创建被阻塞的任务）；
  - 任一依赖 failed/skipped → 下游标 skipped 并在计划中呈级联状态；
  - 计划级取消 → 逐节点转发取消。
- **时间错峰替代**：跨节点顺序也可以纯用 NotBefore 表达（边缘 22:00、核心 22:10），零编排开销。两种方式并存，操作员自选。

## 6. API（全部走现有 token 认证；mesh 直连强制认证语义不变）

| 方法 | 路径 | 语义 |
|------|------|------|
| POST | `/api/tasks` | 创建任务 `{type, params, not_before?, depends_on?, idempotency_key?}` → 202 `{task_id, state}` |
| POST | `/api/tasks/batch` | 原子创建一组带本地依赖的任务（拉+激活链） |
| GET | `/api/tasks` | 列表（`?state=&type=`过滤，分页） |
| GET | `/api/tasks/{id}` | 详情（状态/进度/结果/错误/时间戳） |
| POST | `/api/tasks/{id}/cancel` | 取消 |
| GET | `/api/tasks/summary` | 聚合摘要（驱动端轮询用：各状态计数+最近任务） |

## 7. 存储与保留

- bolt 桶 `tasks`，按 ID 索引 + 幂等键唯一索引。
- 保留策略：每节点保留最近 200 条或 7 天（可配），清理在调度 tick 内顺带执行；终态任务才可清理。
- 驱动端计划（跨节点编排）沿用 BatchJob 的持久化模式，新桶 `plans`。

## 8. 兼容与灰度

1. **旧目标节点**（无 `/api/tasks`，如 v0.8.3-178）：驱动端创建任务收到 404 → **回退现有同步 instruct 路径**（instructPull / instructAndVerifyActivate），行为与今晚一致。全网升级到含本特性的版本后自然消亡。
2. **控制台批量页**：本期后端先行 + API 打通；批量页改造（创建计划→展示任务状态流）作为后续 UI 任务，期间现有页面继续用旧端点（保留 deprecated）。
3. **上线顺序**：与版本发布一致——先驱动端可达节点，边缘→核心。

## 9. 边界与风险

| 风险 | 处置 |
|------|------|
| 激活重启腰斩其他任务 | 激活独占调度（4.1）；被腰斩的 running 任务由重启扫描标 `failed("interrupted by restart")`，可重新武装 |
| 目标时钟偏移导致 not_before 失准 | 按目标本地时钟解释（4.5）；文档明示；操作员用依赖表达精确顺序 |
| 任务风暴（一次投递几百个） | batch 创建原子落库；调度器串行消费；拉取带宽由现有 packageUploadSem 全局限流 |
| 驱动端编排器与目标端状态不一致 | 编排器只做"轮询+释放/取消"，不缓存权威状态；权威永远在目标节点 |
| db 膨胀 | 7. 的保留策略 |
| 已知 watchdog 异常（handoff 子代 4h 后不消费 upgrade-request，未复现） | 与本设计正交；升级诊断（poll tick）已在 v0.8.4-8 部署，复发时 upgrade.log 直接定位 |

## 10. 实施切片

1. **切片 1**：db/tasks.go（存储+幂等键）+ TaskHandler 注册表 + 调度器 + 单测（状态机/退避/依赖/取消/独占锁定）
2. **切片 2**：内置 pull / activate handler（activate 含两阶段自确认+跨重启扫描续跑）+ 单测
3. **切片 3**：API（/api/tasks 系列 + summary）+ 认证接线 + 单测
4. **切片 4**：驱动端编排器（计划持久化、轮询释放、取消传播、旧节点回退）+ 单测
5. **切片 5**（后续 UI 任务）：控制台批量页切到任务模型

**更新日志**
- 2026-12-01：初稿（依据 2026-12-01 全网扩散实战痛点 + 用户设计意图复述确认）

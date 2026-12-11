# mesh 规模化：地址池与 gossip 分层设计

> 状态：Phase 1（增量洪泛）已实现（2026-12-11）；Phase 2（区域分层）与
> Phase 3（多池地址）暂不实现。当前为 flat LSDB + 增量洪泛，不改变数据面语义。

## 1. 现状与瓶颈

- 地址：缺省 `100.0.0.0/8`。policy/required 部署由 policy 逐条指定 subnet，前缀
  按地址规划决定；无策略的自动分配固定 `network 前缀 + 8`（即 /16，256 个子网）。
  前缀越细，单节点 fakeIP 越少（`/24` 约 247 个）。
- 控制面：flat LSDB；洪泛只发自身 LSA + 变化项 + `Digests`（Phase 1），
  bootstrap 与未声明 `gossip-incremental-v1` 的对端仍收全量。N 很大时
  带宽/CPU/JSON 解析仍是主要成本。
- 路由：每次拓扑变化重建全图并跑 Dijkstra（`O(E log V)`）；数百节点可接受。
- LSA TTL/floor 仍按 origin 独立老化，不依赖层级。

## 2. 分阶段方案

### Phase 1：增量洪泛（已实现，2026-12-11）

- 实现：`Topology.ChangedSince` 维护 LSDB 变更水位；事件/周期洪泛只发
  自身 LSA + 水位之后变化的 LSA + `Digests`。自身 LSA 每帧都带，兼作周期
  refresh（内容未变时版本不变）。
- 缺口修复：对端按 `Digests` + `FrameGossipPull` 拉取（已有机制）。
- 协议：无新增帧/字段、无签名变更；`gossip-incremental-v1` 能力位门控。
  未声明该能力的对端继续收全量 LSDB，新老可混跑，不需要版本 bump。
- bootstrap（建链）仍走全量；分区恢复由 `Digests` / pull 补齐。

### Phase 2：区域/分层（暂不实现）

- 仅 >~2k 节点且 Phase 1 仍不足时再评审。
- 属协议级变更：新增汇总 LSA/区域字段、两段选路、签名域扩展；不能新老
  混跑（老节点消费不了汇总，远端区域路由会消失），需版本门禁 + 分层灰度
  与整层回退。

### Phase 3：多池/异构地址（暂不实现）

- 纯地址规划问题：subnet 由 policy 指定，无协议改动。
- 单 `network` 仍是最简单、最可预测的方案；确有多个不连续地址池需求时再议。

## 3. 建议

- 现在：保持 flat；自动分配固定 /16（256 个子网），policy 部署按地址规划选择前缀，
  不提前做层级。
- 下一步：观测增量洪泛的帧字节与收敛时间，以 1k 节点模拟压测作为 Phase 1 验收门槛。
- Phase 2/3 暂不排期。

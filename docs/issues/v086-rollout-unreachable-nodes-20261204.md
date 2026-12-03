# v0.8.6 扩散：不可达节点与版本“兼容性”辨析

**创建时间**: 2026-12-04
**状态**: 已定位（win 已升级；desk-b/desk-c 待上线）
**优先级**: 中

## 问题描述

v0.8.6 全网扩散尾声，控制台/巡检里仍有两类异常：

1. `desk-b`、`desk-c` 健康检查 000，不在任何节点的 topology / p2p peer 表里；
2. `win` 在线，但版本停留在 `v0.8.3-164-g1fad6dd`，不支持新的节点任务编排
   （`/api/tasks*`），批量拉取/激活看不到它。

需要确认：这是不是“新旧版本不可达/不兼容”导致的。

## 结论（实锤）

### 1. desk-b / desk-c 是节点离线，不是协议不兼容

- 当前全节点探活：`desk-b`、`desk-c` 均 `000`；其余 13 个节点全部 200。
- 最后在网时间（主日志 INFO 期）：
  - `desk-b`：2026-12-03 14:44:55 还出现在 qg 的 `domain trie count=13`，之后消失；
  - `desk-c`：2026-12-03 02:14:10 还出现在 mb 的 `domain trie count=14`，之后消失。
- 两者都从 topology 中被 LSA TTL 剪除（无 path、无 peer 会话），是“机器/进程没在跑”的
  表现。它们都是办公 Windows 桌面机，没有开机自启服务，历史上就依赖人工启动。
- 反证：同一时期的旧版本 `win`（v0.8.3-164）全程在线且 mesh 可达
  （qg 有到 win 的 bestPath，win 侧 peer=edge-a/gg），旧 P2P 协议可正常互通。
  因此“版本老”本身不会造成不可达。

### 2. win 的“兼容性”只在管理面，不在数据面

- `v0.8.3-164` 早于节点任务编排系统，缺 `/api/tasks*`，批量任务无法定位它；
  这是管理面能力缺口，不是网络不可达。
- 该版本仍保留单节点包接口：`/api/packages/pull`、`/api/packages/validate-activate`、
  `/api/packages/{id}/activate`（`git show 1fad6dd:admin/batch.go` 可证）。
- 已走旧接口完成升级（源节点 mb）：
  - `POST /api/packages/pull {"source":"mb","version":"v0.8.6","platform":"windows","arch":"amd64"}`
  - `POST /api/packages/{id}/activate`
  - 结果：pin `current=v0.8.6`，Dashboard `v0.8.6`，`/api/tasks` 返回 200。

### 3. “旧核心网关与新版本不兼容”的旧判断不成立

- 旧网关 QG 为 `v0.8.4-57-g2d443cef`，新版本 `v0.8.6` 为 `6cf0ba90`；
  `git log 2d443cef..6cf0ba90` 只有一个 docs 提交，**mesh/p2p 代码完全一致**。
- 因此升级前 QG 的两次 stall 快照不是版本兼容问题，而是滚动重启期间的收敛窗口：
  - `goroutine-dump-20261203-235830.log`：trigger `auto:A-rising-D-frozen(outbound-blackhole)`，
    `uturn=1611`，`peer=mb data-drops=1175`，`disposition=ping-healthy`；
  - 与新版本无关：u-turn split horizon 抑制 + 邻居入向通道突发丢帧，属于路由视图
    短暂不一致；QG 自身重启后拓扑收敛即恢复，后续 13 节点全部 v0.8.6 健康。

## 当前版本状态（2026-12-04 07:5x）

| 节点 | 版本 | 状态 |
|------|------|------|
| qg/qgw/mb/vm/jf/gg/ms9/ms10/edge-b/edge-a/edge-c/desk-a/win | v0.8.6 | ✅ 已升级 |
| desk-b | — | ❌ 离线（最后在网 12-03 14:44） |
| desk-c | — | ❌ 离线（最后在网 12-03 02:14） |

## 后续

1. desk-b/desk-c 重新上线后先探活与 pin；若版本早于任务编排系统，仍用
   `/api/packages/pull` + `/{id}/activate` 旧接口升级，升级后再纳入批量通道。
2. 排查“不可达”时先区分：数据面连通（topology/p2p/health）与管理面能力
   （`/api/tasks*` 是否存在），避免把版本能力差距误判成网络不兼容。

# 代理组健康检查与故障切换（标准语义）

## 组类型

| 类型 | 语义 |
|---|---|
| `select` | 人工选择；有 active 用 active，否则第一个成员。健康只做展示，不自动切换。 |
| `best` | url-test：在存活成员中选平滑延迟最低者，`health-check-tolerance` 做滞回。 |
| `fallback` | 优先级故障切换：按列表顺序返回第一个健康成员，失败用下一个。 |
| `load-balance` | 存活成员间轮询；不看延迟。 |

规则出口推荐：同供应商内层用 `best`，跨供应商外层用 `fallback`（如 Country → LaoYu 优先、LittleLong 备用）。

## 探测

- 每个组配置 `health-check-url`（推荐 `http://www.gstatic.com/generate_204`）与
  `health-check-interval`。
- 经该成员真实链路发起 `GET`，任何 2xx/3xx 视为可达；超时 5s。
- 未配置 URL 时只做 TCP 端口探测，结果标记 `checkMode=tcp`，面板显示 `tcp` 徽标，
  不应视为协议健康。

## 判定与恢复

- 单次探测失败立即标记不健康，单次成功立即恢复（标准 url-test/fallback 语义）。
- 抗抖由 EWMA 平滑延迟与 tolerance 完成，而不是“连续 N 次失败”。
- 全部成员不健康时返回空选路，规则落到下一条（通常 `MATCH,DIRECT`）。

## 指标

每次检查记录：最近延迟、平滑延迟（EWMA）、抖动（EWMA |Δ|）、成功率（EWMA）、
检查方式（http/tcp）。面板悬浮延迟可见明细。

## 移动端

组员表使用统一 `.data-table` 响应式布局（单元格 `data-label`），窄屏转卡片；
桌面与宽表使用横向滚动容器，避免列被压扁。

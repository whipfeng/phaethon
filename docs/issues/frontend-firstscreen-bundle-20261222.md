# 目标前端首屏慢：dev 构建约 132MiB + 单连接 h2 窗口敏感（2026-12-22）

**状态**: 已定位；根因在目标侧前端构建，不在 mesh
**影响**: 从 mesh 入口访问目标业务页面时，首屏网络约 12–14s；之后还需解析约 132MiB 未压缩 JS。
若客户端 HTTP/2 流控窗口偏小，可退化到 50s+
**结论先行**: 转发栈与链路健康；慢的本质是目标应用部署了未压缩的 dev 构建（主包约 62MiB、
带 `sourceMappingURL`），且子站首屏资源全部压在一条 HTTP/2 连接上，对客户端流控窗口极其敏感。

## 1. 现象

访问目标业务页面的某个报表视图明显卡顿，而同一环境下其它页面正常。

该视图本身只是外层 shell：它在挂载时创建一个 iframe，指向一个独立的 SPA 子站（登录路由带
token/username/projectId 查询参数）。真正的重资产与接口都在子站里。

## 2. 方法

- 入口：vm（入口侧 mesh 地址，`<INGRESS_MESH_IP>`）；owner 由路由选出，观测为 deskw；中转经 ylaio。
- 链路侧：0.5s 轮询 owner 与中转节点的 `/api/mesh`，取目标前缀的流，
  记录 `cwnd/sndBufUsed/outstanding/srttUs/sndWnd/reoWndMs/dsackCount/reord`，
  并做节点级 `tcpStats/channelDropStats/linkNICStats` 差分。
- 目标侧：子站首屏 8 个 JS，分别测 `gzip` 传输量与耗时；用同一资产集做三种并发模型：
  1. HTTP/2 多路复用、客户端窗口 64KiB（h2 客户端默认值）
  2. HTTP/2 多路复用、客户端窗口 16MiB（主流浏览器量级）
  3. HTTP/1.1 六并发
- 说明：本文只测网络段，不含 JS 解析/渲染耗时。

## 3. 首屏资源（子站）

| 资源（泛化） | 原始大小 | gzip 后 |
|---|---|---|
| 入口脚本 | ~34 KiB | ~0.01 MiB |
| UI 组件 | 8.7 MiB | 1.7 MiB |
| 图表库 | 9.5 MiB | 2.2 MiB |
| 表格组件 | 2.3 MiB | 0.44 MiB |
| 编辑器 | 3.2 MiB | 1.0 MiB |
| 可视化 | 27.9 MiB | 6.8 MiB |
| 公共依赖 | 18.5 MiB | 4.2 MiB |
| 应用主包 | 61.6 MiB | 9.3 MiB |
| **合计** | **~132 MiB** | **~26 MiB** |

- 服务端 `Content-Encoding: gzip`；`Cache-Control: max-age=250000`、`ETag` 正常。
- 请求 `Accept-Encoding: gzip, br` 时仍回 gzip，未见 brotli。
- 主包内容为可读代码并带 `sourceMappingURL`，判定为 **dev（未 minify）构建**。

## 4. 并发模型对照（gzip 约 26 MiB）

| 模式 | 总耗时 | 聚合速率 | 备注 |
|---|---|---|---|
| h2 多路复用，客户端窗口 64KiB | **~53s** | ~0.5 MiB/s | 窗口被限死；owner 侧 `sndBuf` 峰值仅 ~47 KiB |
| h2 多路复用，客户端窗口 16MiB | **~12s** | ~2.1 MiB/s | `cwnd` 约 141→512、`sndBuf` 峰值约 1.2 MiB |
| HTTP/1.1 六并发 | **~14s** | ~1.9 MiB/s | `sndBuf` 峰值约 1 MiB |

owner 侧流观测（16MiB 窗口）：`srtt` 75–236 ms、`sndWnd` 256 KiB–1 MiB、
`reoWnd` 约 228 ms、DSACK 约 91，节点 `DataDrops/LaneDrops/DataQueueDrops` 全 0。

## 5. 分析

1. **mesh 不是瓶颈**：在浏览器量级窗口下，h2 单连接也能达到约 2.1 MiB/s，
   owner 内层 TCP 的 `cwnd` 可涨到 512、`sndBuf` 到约 1.2 MiB，RACK/DSACK 窗口正常跟随 srtt，
   全链路零丢帧。
2. **h2 单连接对客户端流控窗口极敏感**：8 个资源共享一条内层 TCP 与一个 h2 连接窗口。
   窗口 64 KiB、RTT 约 75 ms 时聚合上限约 0.85 MiB/s（实测约 0.5），退化为串行；
   窗口放大后恢复到约 2.1 MiB/s。任何窗口偏小的客户端都会放大该问题。
3. **网络只是一半**：约 132 MiB 原始 JS 的解压、解析、编译在客户端执行；
   在虚拟化/低配客户端上这段通常比 12s 的网络更贵，且子站 iframe 每次重建都会重新解析。
4. 早前同一目标出现的“半截/协议错误”属于目标 `send_timeout` 判据问题，
   已单独处理（见 `wifi-loss-rtt-tcp-collapse-20261215.md` §13.9/§13.11），与本文的“慢”不是同一件事。

## 6. 建议（目标侧应用，按收益排序）

1. 用 production 构建重新打包（minify + code split），把约 132 MiB 降到个位数 MiB——决定性一步。
2. 开启 brotli（主包 gzip 约 9.3 MiB 仍可再降约 20%）。
3. 子站 iframe 保持存活（keep-alive/复用），不要每次进入都重建 `src`。
4. 若客户端 h2 窗口偏小，服务端可评估调大 h2 窗口，或对该路径回退 HTTP/1.1 六并发（实测更稳）。

## 7. 非目标

- 不修改 mesh 转发逻辑：本文没有发现转发栈缺陷。
- 不调整环境上的目标服务配置（仅只读测量与资源拉取）。
- 不把“网络 12s”当作全部；JS 解析/渲染成本需目标侧自测。

## 8. 复现方法（脱敏）

1. 在入口节点用浏览器语义的客户端（支持 HTTP/2 且可指定窗口，如 Node `http2` 设置
   `settings.initialWindowSize` 并 `setLocalWindowSize`）并发拉取子站首屏的 8 个 JS，
   记录总耗时与每资源字节数。
2. 同期以 0.5s 粒度轮询 owner 的 `/api/mesh`，按目标前缀过滤 `tcpFlowDebug`，
   观察 `cwnd/sndBufUsed/srttUs/sndWnd/reoWndMs/dsackCount`。
3. 对照：同一资产集用 HTTP/1.1 六并发；以及把客户端 h2 窗口调到 64KiB 复现退化。

注：若入口为无线客户端，需叠加空口劣化窗口（见 `wifi-loss-rtt-tcp-collapse-20261215.md` §9）。

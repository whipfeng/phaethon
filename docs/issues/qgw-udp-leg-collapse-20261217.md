# qgw 中转 UDP 腿并发下停摆导致内网报表站冷加载 70 秒+

**创建时间**: 2026-12-17
**状态**: 已定位并修复（残留 HTTP/2 小响应停顿待跟进）
**优先级**: 高

## 问题描述

从办公终端（经 QG 旁路网关）用浏览器冷加载内网报表站，登录页与报表页均出现 10~30 秒级停顿：

- 登录页：导航 TTFB 0.56s，DOMContentLoaded 10.2s，LCP 10.4s；多个几 KB 的 SVG TTFB 11~16s。
- 报表页冷刷新（HTTP/2）：导航 TTFB 13.2s，DOMContentLoaded 19.0s，load 81.1s，LCP 20.1s；1.9KB 的 API 响应体传输耗时 9.8s。
- 同一页面普通刷新（走缓存）：LCP 0.88s，load 4.6s，说明应用与目标服务本身正常。
- 强制 HTTP/1.1 冷刷新：load 70.3s，LCP 18.9s，慢的形态变成 6 连接排队 + 单连接 90~170KB/s。

## 核心流程

```
办公终端 → QG 旁路网关 → QG 路由选择(nextHop=qgw) → qgw(Win7, SOCKS5, P2P over UDP)
        → JF(H_TUNNEL/TCP) → deskll(WS/TCP) → 目标内网报表站
```

QG 的前缀路由决策（`[SELECT-ROUTE]`）：

```
dst=<目标内网地址> branch=ipip target=deskll nextHop=qgw linkNIC=11 pathMTU=1500
```

即全部目标流量被 Dijkstra 选中经 qgw 中转；QG↔qgw 的 P2P 腿当时承载在 **UDP over SOCKS5** 上。

## 证据

1. QG 本机 6 并发 HTTP/2 7MB range：6 条均约 60s，单流约 116KB/s；单流 1MB 请求 8.5~11s。
2. QG/qgw 日志反复出现 UDP 腿单向黑洞：

   ```
   [p2p] [UDP-LEG] outbound active but no inbound for ~5.9s (...) - one-way leg black hole?
   ```

3. A/B：仅把 QG 的 `WIN7_VPN` 代理改为 TCP 承载（`p2p-udp=false`），其余不变：

   | 指标 | UDP 腿 | TCP 腿 |
   |------|--------|--------|
   | 办公终端单流 1MB | 8.5~11s | 0.8s |
   | 6 并发 7MB（每流） | ~60s / 116KB/s | 24~36s / 190~293KB/s |
   | 浏览器冷加载 LCP | 18.9s(h1.1) | 4.1s(h1.1) / 4.4s(h2) |
   | DOMContentLoaded | 13.7s | 2.7~3.0s |

   同时验证：临时完全停用该 P2P 链路、改走其它节点中转时，单流 1MB 约 1.1s，6 并发 24~33s，说明问题集中在 qgw 的 UDP 腿而非目标服务。

## 结论与修复

- **根因**：qgw 的 P2P 腿以 UDP over SOCKS5 承载，在并发流量下出现持续数秒的单向黑洞；而 QG 的选路把目标前缀的全部流量固定经 qgw 中转，导致所有内网访问一起被拖慢。
- **修复**：QG 上将该代理的承载方式由 UDP 改为 TCP（只改链路选项，不动代理本身）：

  ```bash
  PATCH /api/proxies/WIN7_VPN/options   {"p2p": true, "p2p-udp": false}
  ```

  配置写入节点数据库并持久化；修复后 QG 与 qgw 两侧均显示该 peer `upToDate`、`transport=tcp`，QG 到目标节点的路径保持 `nextHop=qgw`。

## 残留问题

HTTP/2 下仍有少量小响应体停顿（如 `queryUserMenus`、`getToken` 的响应头已到、响应体延迟 ~20s；HTTP/1.1 同接口 <1.5s），但不再阻塞主内容 LCP。该现象与目标侧 OpenResty 的 h2 实现/`send_timeout` 及路径交互有关，后续可在目标侧调整或继续单独定位。

## 更新日志

- 2026-12-17：定位 qgw UDP 腿并发停摆；切换为 TCP 承载并完成 A/B 验证；记录残留 h2 小响应停顿。

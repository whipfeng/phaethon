# qgw 中转 UDP 腿并发下停摆导致内网报表站冷加载 70 秒+

**创建时间**: 2026-12-17
**状态**: 跟踪中（v146 拉平后复测见文末「补充复测」：报表站慢=办公出口上行瓶颈；qgw UDP 腿复现仍低速）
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

## 补充复测（2026-12-17 下午，全网拉平 v146 后）

### A. 内网报表站冷加载：根因是办公出口上行 ~1.4MB/s，不是 qgw UDP 腿

- 全网拉平 v146 后，QG 到目标前缀的选路变为 `nextHop=jf`（不再经过 qgw；此时 `WIN7_VPN` 的 `p2p-udp` 已重新打开、UDP 腿 active，但 qgw 方案成本 61 > 直走 jf 54）。
- 隔离无头浏览器（独立 profile）清缓存冷加载报表页：load 24.6 / 35.5 / 55.1 / 57.2s；普通缓存刷新 ~5s；禁用 HTTP/2 冷加载 89s（h2 反而更快）。页面 gzip 后总资源 ~41MB（最大单文件 gzip 9.77MB / 原始 64.5MB）。
- 绕过 phaethon 的裸 TCP 对照（直连 jf 节点）：
  - deskll / deskw / deskzq → jf 上传 20MB：1.26 / 1.40 / 1.45 MB/s（三个 desk 节点共用办公出口）
  - jf → deskll 下载 20MB：3.9MB/s（反向上传不受限）
  - deskll 本机直连目标站 19.4MB：0.32s（~60MB/s）
  - 端到端单流（办公终端经旁路网关）：~1.1~1.8MB/s，偶发 56.7s（342KB/s）
- 数据方向 `目标站 → deskll → 办公出口上行 → jf → qg → 终端`，41MB ÷ 1.4MB/s ≈ 29s，与实测吻合。三个 desk 节点换 owner 也无效（同出口）。
- 说明：MTU 根治时对办公线路代理声明的 `path-mtu=1280` 仍生效（E2E 开销后内层预算 1153、TCP MSS 1113），符合设计；与本次慢无关。

### B. qgw UDP 腿复现：v146 后吞吐仍只有 ~90–150KB/s

- 打开 `WIN7_VPN` 的 `p2p-udp` 后，QG 到 ylaig 的选路为 `nextHop=qgw`（`bandwidthBps=150000`）。
- 现象：从办公终端/QG 下载 GitHub release（go-legacy-win7 darwin 包；域名经 fake-IP 走 ylaig 出口）仅 70–110KB/s；而 ylaig 节点本机直连 GitHub 17MB/s、下载后再同步回本地很快。
- 分段实测：
  - 办公终端经 mesh ssh 到 qgw 取 2MB（仅跨 QG↔qgw UDP 腿）：22.2s ≈ 0.09MB/s；
  - QG↔qgw UDP 腿采样：`legPhase=active`，20s 内 legIn +1711 / legOut +1140（未黑洞断流，单纯低速）；
  - peer 质量：qg↔qgw `srtt 4.6~26.7ms、jitter 8~39ms、loss 0.8~1.5%`（同 LAN 应亚毫秒）；qgw→ylaig 链路 loss 5.4%、路径容量 150KB/s；qgw 对其余 peer 的路径容量也都在 150~266KB/s。
- 结论：v146 的“UDP 腿快速黑洞恢复 + lane rate 跨停摆保持”只缩短了黑洞后的卡死时间，**未解决 UDP 腿吞吐被压到 ~100KB/s 的问题**（疑似 leg pacer 速率被低值锁死，或 qgw 侧瓶颈）。
- 待验证（需授权）：临时关闭 QG 的 leg pacing 开关，或把 `WIN7_VPN` 改回 TCP 承载，观察 QG→qgw 吞吐是否恢复 MB/s 级。

### C. QG 为何绕路 qgw + UDP 腿为何只有 ~100KB/s（2026-12-17 晚，已定位）

**1) QG → ylaig 走 qgw 的原因（选路 + 拓扑）**

- github 等域名的静态 domain route owner 是 ylaig（`/api/mesh` 的 `domainRoutes`：github.com / githubusercontent.com / google.com / openai.com 等 owners 均为 `['ylaig']`），所以 QG 必须把该域名连接交给 ylaig 出口。
- QG 的直连 peer 只有 ylaio / jf / mb / qgw；`YLAIG_TJ` 在 QG 上 `p2p=false`，没有直连 ylaig 的 P2P 链路。
- Dijkstra 比较：经 qgw 成本 57（qg→qgw ≈7 + qgw→ylaig 51）；经 ylaio 成本 ≈113（qg→ylaio 35 + ylaio→ylaig 78）。故选中 `nextHop=qgw`。qgw 与 QG 在同一 LAN（一跳），问题不在“绕路”，而在 qgw 这一跳的承载。

**2) UDP 腿慢根因：leg pacer 速率被低速样本污染并自锁**

- A/B（`POST /api/p2p/pacing {"enabled":false}` 临时关闭后恢复）：
  - 开启（原状）：办公终端经 mesh ssh 取 qgw 1MB ≈ **78~114KB/s**；
  - 关闭：同命令立即 **1.1~1.9MB/s**（约 15 倍）；重新开启后短时间内仍 ~1MB/s，静默几十秒后又跌回 ~80KB/s。
- 机制：UDP 腿空闲时仍有约 7 个小包/s 流量（实测 30s 内 `legIn +210 / legOut +152`）。`laneFlow.onAck` 只要 `rx > rateAcked` 就把 `(rx 增量)/dt` 记为一个 delivery-rate 样本（跨空闲期的 `dt` 还会被拉大），但 `paceRing` 只保留最近 10 个样本且不按时间过期，`paceRateLocked = max(ring)` 很快被这些小流量样本淹没 → 跌到 pacer 下限 64KB/s；pacer 以该速率发送又使交付率≈paceRate，形成自锁。
- v146 的 “lane rate across stalls” 修复只跳过了 `rx==rateAcked` 的零交付区间，没有排除 app-limited（小流量）样本，也没让 paceRing 样本随时间过期。
- 待修方向（需方案评审）：paceRing 按时间窗老化；只在发送端饱和（tx 速率接近 paceRate）时采样；增加向上探测/解锁机制。
- 另：pacer 恢复后从 QG 下载 GitHub 仍只有 ~87KB/s，此时瓶颈在下一段 **qgw→ylaig 的 TCP P2P 链路**（容量评估 ~130KB/s，链路 loss ~1%），与本次 UDP 腿问题分开处理。

**修复与验证（v0.8.7-149-g0468aa8，部署 qg/qgw）**：
- 设计见 `docs/plans/p2p_udp_transport_design.md` v5 ADR；代码改 `p2p/lane_flow.go`（饱和采样门控 + 样本 TTL + 慢启动探测/退避），新增 `p2p/lane_flow_pacer_test.go` 单测（空闲小样本不污染、跨空闲不计样本、真实降速 2s 收敛、低值锁定可解锁）。
- 实测：部署后经 mesh ssh 取 qgw 1MB 连续 5 次 340→650→1271→1546→1103 KB/s；静默 45s 后 1404/928/1226 KB/s；20 次小 API 请求后再测 565 KB/s（后续 2MB×3 稳定 892–959 KB/s），不再跌回 ~80KB/s；QG/qgw 互相的路径容量评估由 130KB/s 升到 ~2.8MB/s。
- 复测 GitHub 下载仍 ~109KB/s：此时瓶颈在下一段 qgw→ylaig 链路（该 peer srtt 175ms、loss 8.7%，bestPath 容量 0），与 UDP pacer 问题无关，另案跟进。

## 更新日志

- 2026-12-17：定位 qgw UDP 腿并发停摆；切换为 TCP 承载并完成 A/B 验证；记录残留 h2 小响应停顿。
- 2026-12-17（下午）：全网拉平 v146 后复测。报表站慢定位为办公出口上行 ~1.4MB/s（不经 qgw，非 UDP 腿）；重开 qgw UDP 后复现 UDP 腿吞吐仅 ~90–150KB/s（GitHub 下载 70–110KB/s，ylaig 本机 17MB/s）。
- 2026-12-17（深夜）：实测 ylaig 公网 EIP 出向≈1Mbps（入向 5MB/s），确认 GitHub 慢为出口带宽问题；v151 带宽加权 Dijkstra 实测无效且破坏 cost 语义，已精确回退（44acbce）。
- 2026-12-17（晚）：实现并部署 UDP leg pacer 自锁修复（v0.8.7-149-g0468aa8，qg/qgw）：实测吞吐稳定在 ~0.9–1.5MB/s，静默/小流量后不再回落；qgw→ylaig 链路另案。
- 2026-12-17（晚）：定位 QG→ylaig 走 qgw 的选路原因（domain route owner=ylaig；qgw 路径成本 57 < 经 ylaio 113）；定位 UDP 腿慢根因为 leg pacer 被空闲小流量样本污染自锁（关闭 pacing 1MB 传输 78KB/s → 1.1~1.9MB/s）；记录待修的 paceRing/采样缺陷与 qgw→ylaig 链路瓶颈。

### D. ylaig 出向带宽实锤（2026-12-17 晚）

GitHub 下载 ~100KB/s 的下一段瓶颈已定位到 ylaig 的公网出口：

**多源到 ylaig / ylaio 的实测带宽（经各自节点的 mesh 路径，单位 KB/s，各 2 次）**

| 源 | → ylaio | → ylaig |
|---|---|---|
| qgw | 1328 / 1221 | 114 / 106 |
| vm | 1110 / 444 | 97 / 102 |
| qg | 1170 / 1241 | 118 / 116 |
| mb（本地） | 1372 | 109 |

所有源到 ylaio 0.8~1.3MB/s，到 ylaig 一律 ~100~118KB/s，与下一跳选择无关。

**绕过 mesh 直连 ylaig 公网 EIP（mTLS admin，同端口）**

| 方向 | 测试 | 实测 |
|---|---|---|
| 入向 | 上传 10.3MB 包 | **5.0 MB/s** |
| 入向 | ylaig 本机拉 GitHub | 1~17 MB/s |
| 出向 | EIP 直接下载 10.3MB 包 | **128 KB/s（81s）** |
| 出向 | 经 mesh 下载同一包 | **109 KB/s（94.6s）** |

结论：**ylaig 公网 EIP 是非对称限速，出向约 1Mbps**。此前“60 秒下完 62MB”是 ylaig 从 GitHub 的**入向**；从 ylaig **取包**（出向）实测只有 ~128KB/s。这解释了 GitHub 下载慢，与 mesh 选路、UDP pacer 均无关。

另：容量测量能力已验证可用（持续 20MB 传输后 ylaio 侧测到 ~2.48MB/s，约 30s 内经 gossip v4 合并到 qg 侧 ~2.5MB/s）；但容量进 Dijkstra 的试验（v151）实测对 ylaig 无效且破坏 `cost` 语义，已精确回退（`44acbce`），容量维持仅用于 owner 选择。

**后续可选项（待定）**：升级 ylaig EIP 出向带宽；或把 github 等域名出口迁到出向更好的节点（ylaio 拉 GitHub 实测 1.1MB/s）。

### E. 对照实验：关闭 QG→jf 的 p2p，强制走 qgw UDP 腿（2026-12-18 下午）

- 方法：Mac（默认网关 = QG 旁路）下载 `https://<TARGET_HOST>/<ENV>/chunk-vendors.js`（19,412,611 B），同一 URL 连续测速。
- 基线（`nextHop=jf`，pathMTU 1280）：68.2 s（首个冷启动，284 KB/s）、10.53 s（1.84 MB/s）、11.60 s（1.67 MB/s）。
- 关闭 `MGMS_HT` 的 p2p（`PATCH /api/proxies/MGMS_HT/options {"p2p":false}`），确认 `target=deskll nextHop=qgw cost=62 pathMTU=1500` 后复测：
  36.49 s（532 KB/s）、9.90 s（1.96 MB/s）、26.08 s（744 KB/s）、17.35 s（1.12 MB/s）、
  26.96 s（720 KB/s）、8.53 s（2.27 MB/s）、9.11 s（2.13 MB/s）。
- 结论：v149 pacer 修复后的 qgw UDP 腿不再是 ~100 KB/s 级黑洞；最好 8.5 s / 2.27 MB/s，中位约 17 s，最差 36.5 s，7 次全部 200 且完整 19.4 MB。与 jf 路径热态（10.5~11.6 s）同量级，但波动更大；未复现旧版 70 s+ 的异常慢。
- 已恢复 `MGMS_HT p2p=true`，QG 路由回到 `nextHop=jf, cost=55, pathMTU=1280`。
- 备注：单文件、样本有限。容量加权选路已在 v151 判定不合理并回退（44acbce）；`CapacityBps` 仅用于 owner 选择与展示，不参与 Dijkstra，其数值偏低不作为选路问题跟踪。

### F. 12-21 复盘：真实报表页冷加载（owner 已变为 deskw）

- 环境变化：`deskll` 已不在拓扑，`<TARGET_PREFIX>` 的 owner 变为 `deskw`；当前路径 `QG → jf → deskw`，`deskw` 版本 `v0.8.7-146`（落后 7 个提交）。
- 方法：独立 profile Chrome（登录后）经 QG 旁路，`Network.clearBrowserCache` + `setCacheDisabled(true)`，冷加载 `#/<ENV>/13065/17345/<ENV>/index`。
- HTTP/2 结果：302 请求 / **41,835,170 B**；FCP 2.50 s、LCP 3.37 s、DOMContentLoaded 2.19 s、load 32.55 s、全部请求完成 20.30 s（≈2.06 MB/s）；41 个请求 wait >5 s（最大 20.6 s）；3 个 502。
- HTTP/1.1 对照（同 profile 加 `--disable-http2`）：121 请求 / 36,854,373 B；全部完成 32.44 s（≈1.14 MB/s），21 个 wait >5 s，最大 32.5 s。**不比 h2 好**，说明慢不是 h2 独有，而是 41 MB 体积 + 办公出口上行 + 连接内排队。
- 登录页小样本 h2/h1 交替测试波动很大（3.3–20 s），两组都会在坏窗口变慢，不能归因于单一协议。
- 结论：冷加载下限 ≈ 41.8 MB ÷ 1.5–2 MB/s ≈ 21–28 s，实测 20–32 s，符合物理上限；未复现旧版 70 s+ 的异常慢。应用侧没有可稳定改进项，剩余杠杆只有目标侧资源瘦身/压缩策略或办公出口带宽（目标侧变更需授权）。

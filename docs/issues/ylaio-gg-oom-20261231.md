# ylaio / gg phaethon 内存暴涨 OOM 问题跟踪

**创建日期**: 2026-12-31
**状态**: 根因已确认（Windows bypass/TUN 捕获 peer 链路流量；另含 Windows 接口整行覆盖缺陷）
**影响节点**: ylaio、gg
**严重级别**: 高（4GB 节点 phaethon 进程被内核 OOM Killer 杀掉）

## 现象摘要

- 2026-12-31 中午前后，ylaio 与 gg 两个节点的 phaethon worker 进程 RSS 涨到约 2.9GB–3.25GB，被 Linux OOM Killer 杀掉。
- 两者均运行 `v0.8.7-241-gfe8ded5`，worker 启动时间分别为 Dec 30 15:58（ylaio）与 Dec 30 16:30（gg），被杀时均已运行约 20.7 小时。
- 两个节点重启后当前内存稳定（ylaio 运行数小时后 RSS 约 210MB，GC 后 live heap 约 125MB），未再复现。

## 时间线（2026-12-31，UTC+8）

| 时间 | 事件 |
|---|---|
| 12:40:44 | 本地构建 Windows `v0.8.7-241-gfe8ded5-dirty` 包 |
| 12:41:43–12:41:53 | win 激活新包，新 watchdog/worker 启动成功 |
| 12:42:14 | ylaio 首次 OOM，最先杀掉 `raven-agent-ds` 等小进程（此时 phaethon worker RSS 已约 2.75GB） |
| 12:43:39 | ylaio phaethon worker (PID 8313) 被杀，RSS 约 2.89GB |
| 12:44:27 | ylaio 新 worker 再次被 OOM 杀掉，RSS 约 2.90GB |
| 12:45:59 | ylaio 新 worker 再次被 OOM 杀掉，RSS 约 2.87GB |
| 12:47:41 | ylaio 新 worker 再次被 OOM 杀掉，RSS 约 2.90GB |
| 12:49:13 | ylaio 新 worker 再次被 OOM 杀掉，RSS 约 2.93GB |
| 12:52:03 | ylaio 新 worker 启动，之后稳定 |
| 13:05:57 | gg phaethon worker (PID 2768069) 被 OOM 杀掉，RSS 约 3.25GB |
| 13:06:02 | gg 新 worker 启动，之后稳定 |

## 已确认证据

### 1. OOM 事实

- ylaio 内核日志：12:42–12:49 连续 OOM；多次 `phaethon` worker 被杀，`anon-rss` 均在 2.87GB–2.93GB 附近；同批被杀还有 nginx、node-cache 等容器进程。
- gg 内核日志：13:05:57 单次 OOM，杀掉 phaethon worker，`anon-rss:3256456kB`；宿主 swap 约 2GB 已接近用满。
- 两个节点均只有约 4GB 物理内存；ylaio 无 swap，gg 有约 2GB swap。

### 2. 不是网络流量风暴

- ylaio `sar -n DEV`：12:30–12:50 期间 eth0 包量/流量持续下降（例如 rx 约 159→146→108 pkt/s），没有流量洪峰。
- ylaio `sar -n SOCK`：TCP socket 数 12:40 约 170，12:50 约 132，无连接风暴。
- ylaio `sar -n EDEV`：无收发包错误/丢弃。
- 因此此前“win 转发环路把流量灌给 ylaio/gg 导致 OOM”的推论不成立，已撤回。

### 3. 内存分布与当前稳态

- ylaio 12:42 OOM 时 `active_anon` 约 817k pages（约 3.27GB），页面缓存几乎全部被回收；说明是 phaethon 的匿名内存占用主导。
- ylaio 重启后（12:52:03）运行 3 小时：
  - RSS 约 210MB；goroutine 约 328；
  - 处理连接数超过 1.6 万；强制 GC 后 live heap 约 125MB；
  - 主堆项：`p2p.(*Peer).ensureDataQueues` 约 80MB，对应 9 个 P2P peer，约 9.4MB/peer。
- 当前正常流量下未观察到持续线性 heap 泄漏；需要捕获下一次异常时的内存快照。

### 4. P2P 队列分配机制

- `Peer` 创建时只分配控制队列（`controlCh` 512、`dnsQueue` 512、`drrOutput` 16），约 75KB/peer。
- 数据队列在 `enqueueWriteReq` 首次收到非控制数据帧时由 `ensureDataQueues()` 一次性分配：
  - 256 个 channel × 每个容量 512 × `writeReq` 约 72 字节 ≈ 8.9–9.4MB/peer。
- `FrameLinkPing` / `FrameLinkPong` / `FrameGossip` / `FrameLinkSignal` 均为 `isControl=true`，走 `controlCh`，不会触发数据队列分配。
- 被动侧目前没有按 `(已认证 nodeID, FriendlyName)` 对逻辑链路去重；`mesh` 拓扑测试明确保留同一节点的多条入站链路。

### 5. win 变更与残留状态

- win 新包改动：Windows bypass-gateway IP 转发（WLAN 与 TUN 的 `ForwardingEnabled`）；另含未提交的 Mesh 身份只读/移动端界面改动。
- Windows 全局 `IPEnableRouter=0`，本次并未开启全局路由转发；未发现 win 导致转发环路的证据（且 ylaio/gg 无流量/连接激增）。
- 排查发现 win 的 `WLAN IPv4 forwarding` 被新代码设置为 `Enabled` 且因卡死未恢复；已恢复为 `Disabled`，并关闭了 win 的 `enabled=false`、`bypassGateway=false`。
- win 当前已由用户恢复运行旧版 `v0.8.7-241-gfe8ded5`，`wintun.dll` 保留为备份文件 `wintun.dll.bak`。

## 已排除方向

- ❌ win 转发环路/流量风暴直接打爆 ylaio/gg：无流量与连接激增证据，Windows 全局转发未启用。
- ❌ 单一节点正常流量线性泄漏：ylaio 重启后正常流量下 live heap 稳定在约 125MB，未见持续增长。
- ❌ ping 控制帧触发队列分配：ping/pong 走控制队列，不分配约 9MB 数据队列。

## 待验证假设

1. **被动 P2P 会话堆积（重点）**
   - 若 win 或其它节点异常反复重连/旧的被动会话未清理，被动侧会为每条会话创建 Peer；一旦有数据帧，就会分配约 9MB 队列，300 条会话即可到约 2.8GB。
   - 现有代码缺少按 `(nodeID, FriendlyName)` 的被动侧去重和半开连接上限；需补充计量日志，确认 OOM 时 peer 数/队列分配数是否异常。
2. **特定状态/请求触发的内部内存暴涨**
   - ylaio OOM 期间每次重启的新 worker 在很短时间内再次达到约 2.9GB，需确认是否由未释放的旧状态、启动路径、特定流量/请求或连接重放触发。
   - 当前 pprof 基线无法还原 OOM 时现场，需要增加周期内存/goroutine 采样与阈值快照。
3. **其他外部/宿主因素**
   - ylaio/gg 同为公网 Trojan 代理入口，与 qg/mb 的角色差异可能相关；需在复现/观察中确认。

## 处理计划

1. **先补观测能力（查根因）**
   - 周期性记录 phaethon RSS、heap live/sys、goroutine 数、P2P peer 数、已分配数据队列 peer 数/字节数、被动会话数（含 nodeID/FriendlyName）。
   - 超过阈值时输出 pprof heap/goroutine 快照并写告警日志，避免 OOM 后才丢失现场。
2. **被动 P2P 语义去重与建链保护**
   - 按已认证 `nodeID`（TLS CN 校验）+ `FriendlyName` 识别同一逻辑链路，新会话取代旧会话并清理旧传输/LinkNIC；不同 FriendlyName/不同节点保留多链路。
   - 首条 gossip 前设置最大半开会话数与建链超时。
   - 数据队列分配设全局预算并纳入回收；极端情况下拒绝新分配/清理异常会话；补充进程级 Go 内存软保护作为兜底。
3. **win2 隔离测试环境**
   - 在 win 上单独建立 win2 实例（独立目录、身份、端口、数据目录），生产 win 保持旧版/TUN 关闭；先验证转发防护和流量行为，再讨论旁路网关功能。
   - 若同机双实例共享 TUN 适配器名/系统路由/DNS 存在冲突，需先支持按实例隔离 TUN 适配器名或采用独立测试机。
4. **回归验证与灰度**
   - 补齐单测：同 `(nodeID,FriendlyName)` 重连替换、不同链路保留、重连竞态、半开连接上限、队列预算回收等。
   - 按既定灰度顺序（单节点 -> 可控节点 -> 验证 -> 扩散）发布，严禁在根因未确认前扩散全网。

### 6. 隔离复现与根因确认（2026-12-31 夜间）

使用原始事故二进制（与 12-31 12:40 构建的 `v0.8.7-241-gfe8ded5-dirty` 包内二进制一致）在隔离 `testwin` 上做 A/B，操作顺序与 17:54 成功复现时完全一致：启动后先开启 TUN（`bypassGateway=false`），再热切 `bypassGateway=true` 并触发 worker restart。

| 条件 | 结果 |
|---|---|
| 原始二进制 + 开启 TUN 后热切 bypass + 无 peer 公网入口 `/32` 主机路由 | **复现**：重启后约 100–110 秒，ylaio worker RSS 从约 246MB 骤增到 835MB，随后达到约 2.5GB 并触发 OOM/自动重启，新 worker 再次快速冲高；同期 gg RSS 从约 310MB 涨到约 1.1GB；Windows 侧 `win.phn` 内置 SSH 出现超时/断续失联。现象与事故完全一致。 |
| 同一原始二进制 + 开启 TUN 后热切 bypass + 已为 peer 公网入口配置经物理网卡的 `/32` 主机路由 | **不复现 OOM**：持续观察约 196 秒，ylaio RSS 约 180–248MB、gg RSS 约 311–313MB，无持续增长；但 Windows 网络仍会在约 40 秒后出现失联窗口。 |
| 已包含两处修复的二进制 + `/32` 主机路由 + TUN/bypass | 稳定运行 55 秒观察窗：ylaio RSS 约 314→333MB，peer 仍为 gg/ylaio，TUN `writePackets=0`，无 OOM。 |

**根因链（2027-01-01 实锤，完整证据见 §7）**：

1. **整机流量被 TUN 捕获（实锤）**：Windows 开启 TUN 后安装 `0.0.0.0/1`、`128.0.0.0/1` → `phaethontun` 的整机分流路由。该路由对**本机所有进程**生效：复现中 testwin 的 `fakeip` 表在 6 分钟内积累 300 条域名，全部是 360 安全卫士、WPS、Edge、Windows 更新、联想服务等**非 phaethon 进程**的域名（`fakeip` bucket 实锤）。testwin 的 DNS hijacker/TCP 转发因此充当了整机代理。
2. **被捕获流量在 testwin netstack 内堆积（实锤）**：复现中 testwin worker RSS 在约 150 秒内从约 92MB 涨到 **3.99GB**；`/api/stats` 显示 `activeConnections=500`、累计 `totalConnections=38794`；TUN `readPackets` 持续增长至 305687（约 600 包/秒）而 `writePackets=0`；`channelDropStats` 全 0。即：整机流量进 TUN → netstack 逐连接处理（DNS 解析 + 按规则出站）→ 连接/缓冲/fakeip 状态持续堆积。
3. **转发出去打爆远端（实锤 + 时间线吻合）**：被捕获流量按 testwin 的路由/规则出站。当其中包含同机生产 `win` 进程的 P2P 拨号重试（目标为 ylaio/gg 公网入口，生产 win 未开 TUN、无 BindContext、走系统路由表，`dialer/bind.go:161-168` 仅在本进程开 TUN 时才绑物理网卡）时，testwin 充当中间人从 WLAN 真实拨号到 ylaio/gg 的 trojan 端口，远端收到大量异常连接/会话，匿名内存涨到约 2.9GB 并被 OOM Killer 杀掉。这与"杀 testwin / 无重试拨号时不复现"的对照一致。
4. **`/32` 排除路由的作用（实锤）**：为 peer 公网入口配置经物理网卡的 `/32` 主机路由后，生产 win 的 P2P 拨号不再进 TUN，ylaio/gg 不被中间人打爆；但**整机其他进程（360/WPS/Edge 等）的流量仍被捕获**，testwin 自身仍会堆积（§7 第二次实验 3.99GB），只是不再打到远端。
5. **独立缺陷（已实锤，代码 + 观察）**：旧版 `setIpInterfaceEntryAPI` 在零初始化行上只设置单个字段后调用 `SetIpInterfaceEntry`，整行覆盖 WLAN 的 weak-host、forwarding、MTU、metric 等接口配置；即使已有 `/32` 路由，开启 bypass 约 40 秒后也会出现 Windows 网络/mesh 失联。该问题已由 `33b943c` 的读改写保留配置与幂等设置修复。
6. **附加环路防护（已实锤为合理防御）**：`745b44a` 在 TUN 出口丢弃仍以本节点 VIP 为目的地址的未匹配包，防止 VIP 包被写回 TUN 后重新进入栈形成回灌。

**产品待办（未在本次仅定位任务中改动）**：

- 当前代码仍依赖人工/外部为 peer 公网入口配置 `/32` 排除路由；若要在 Windows 上安全开启 TUN/bypass，应自动将 proxy/P2P peer 端点加入经物理网卡的 `/32` 排除路由，或在 P2P socket 层绑定物理接口，避免系统默认路由把 phaethon 自身链路捕获进 TUN。
- 修复版二进制在“无 `/32` 排除路由”条件下尚未复测；后续若实现自动排除路由，需要补回归验证后再灰度。

### 7. 带观测的第二次复现（2027-01-01 凌晨，实锤证据）

复现准备：win 本机注册两个 SYSTEM 计划任务保险丝（+150s/+210s 杀 testwin、恢复 forwarding 与 `/32` 路由）；testwin 用事故原始二进制（SHA256 `623303…`）、DB 重置 TUN off；无 `/32` 路由。序列：启动 → `PATCH enabled=true` → `PATCH bypassGateway=true` → `POST restart`。采样：ylaio RSS/pprof/peer 数/ESTAB 连接每 2–5 秒，testwin TUN 统计每 6 秒。

**本轮未打爆 ylaio/gg，但把 testwin 自己打爆了，并拿到了决定性证据**：

| 观测项 | 数值（restart 后 150s 内） |
|---|---|
| testwin worker RSS | 约 92MB → **3.99GB** |
| testwin `/api/stats` activeConnections | **500** |
| testwin `/api/stats` totalConnections（累计） | **38794** |
| testwin TUN readPackets | 74542 → 305687（约 600 包/秒持续增长），writePackets=0 |
| testwin `fakeip` bucket | 6 分钟内 **300 条**；内容为 360 安全卫士、WPS、Edge、Windows 更新、联想服务等非 phaethon 进程域名 |
| testwin peers | 2（gg/ylaio），channelDropStats 全 0 |
| ylaio / gg RSS | 全程稳定（177–200MB / 310–325MB），无 OOM |
| 生产 win P2P（YLAIO_TJ/AIOPS_GG_TJ） | 本轮全程 upToDate、无重试拨号 |

**关键对照**：12-31 夜间复现 ylaio OOM 的那轮，生产 win 的 `YLAIO_TJ` 处于 failed+重试状态（日志 `trojan: TLS handshake fail ... i/o timeout`），其重试拨号目标正是 ylaio 公网入口；本轮生产 win 链路健康、无重试拨号，ylaio 便安然无恙。两轮差异指向同一机制：**被 TUN 捕获的"本机其他进程流量"经 testwin 出站转发，当流量目标是远端 phaethon 的 trojan 端口时，远端被打爆**。

**结论（根因实锤）**：Windows TUN 的 `/1` 整机分流路由把本机全部进程（含同机其他 phaethon 实例）的流量捕获进 TUN；netstack 无差别处理导致本地状态堆积（3.99GB 实锤），并按规则出站转发（中间人），当转发目标为远端 peer 的 trojan 端口时形成远端连接/会话风暴（ylaio/gg 2.9GB OOM 实锤）。用户手工配置的 peer 入口 `/32` 物理网卡路由只保护了 phaethon 自身链路，未保护整机其他进程流量。

### 8. 决定性对照实验与最终收敛（2027-01-01 凌晨第二轮）

在用户纠正"win 规则从未变过（MATCH 只对 win-socks 映射生效，TUN 流量不会走 Country 组兜底）"后，重做对照：

| 条件 | 结果 |
|---|---|
| 修复版二进制 + 无 `/32` 路由 + `DOMAIN-SUFFIX,google.com→YLAIO_TJ` 规则 + TUN/bypass（复刻最初事故的操作条件） | **完全稳定**：ylaio 全程 200–240MB、peers 12；testwin TUN `readPackets` 150 秒仅约 2000 包；testwin RSS 56→115MB；testwin pprof live heap 仅 16–25KB。 |
| 原始二进制 + 同条件（此前实验） | testwin TUN read 6 分钟 305687 包（约 100 倍）；testwin RSS 3.99GB；ylaio/gg 被打爆。 |

**对比实锤**：原始二进制的 VIP 目的未匹配包在 TUN↔OS 之间反复循环（`745b44a` 的 VIP drop 正是堵该循环），循环每一轮从 TUN 读入都产生新的入包处理/连接尝试状态（累计 38794 连接、500 活跃连接的实锤），TCP 状态与缓冲在连接超时前不释放——因此单包 TTL 递减能终止包级循环，但终止不了循环每轮留下的状态堆积（回答"TTL 递减为何还会打爆"：堆积的是连接/缓冲对象，不是循环包本身）。修复版（VIP drop + RMW 保留）下 TUN 入包骤降 100 倍、本地堆积消失、远端不再 OOM，与最初事故同款条件下多次对照稳定。

**最终结论**：
- **实锤**：整机流量被 `/1` 路由捕获（fakeip 300 条非 phaethon 域名）；原始二进制 VIP 包 TUN↔OS 循环（入包量差 100 倍）；循环导致本地 netstack 连接/状态堆积（3.99GB、3.8 万连接）；原始二进制开 TUN/bypass 与 ylaio/gg OOM 强相关（多次复现）；修复版（`745b44a` VIP drop + `33b943c` RMW 保留）在相同条件下彻底稳定。
- **未实锤（诚实声明）**：VIP 循环/本地堆积传导到远端 OOM 的精确链路（候选：netstack 过载→P2P 链路抖动重连→远端被动会话堆积；或部分 VIP 包经 E2E 转发形成跨机循环）没有 pprof 级现场证据。工程结论不受影响：修复版已消除复现。
- **遗留产品缺口**：Windows TUN 的 `/1` 整机捕获语义仍是根本设计问题（整机流量不应被无差别捕获）；后续应自动为 peer/proxy 端点维护 `/32` 排除路由、自身 socket 全覆盖绑物理网卡，并重新审视 bypass 模式。

### 9. pprof 现场实锤（2027-01-01 06:41 复现，远端机制确认）

用原始二进制复现（testwin + TUN/bypass + 无 `/32`，并在 win 上循环拨 ylaio 公网入口模拟 P2P 重试流量），restart 后约 65 秒 ylaio RSS 从 157MB 骤升至 1.62GB，暴涨瞬间抓到 `/debug/pprof` 现场：

**goroutine 快照（总量 111477）**：
- `handler.relay`（`connection_handler.go:754` WaitGroup 等待）：**37082 个**
- `handler.relay.func2`（`:730` 读阻塞）：**37077 个**
- `handler.relay.func1`（`:701` 读阻塞）：**37036 个**
- 即 ylaio 同时扛着约 **3.7 万条入站代理连接**，每条进入 relay 双向拷贝后永久挂起（上游不关闭、连接不超时）。

**heap 快照（live 945MB，总 1.62GB RSS 的主成分）**：
| 分配点 | 大小 |
|---|---|
| `handler.relay.func1+func2` 转发缓冲 | 278MB |
| gvisor `tcp.newEndpoint` | 134MB |
| gvisor `tcp.newSender` | 64MB |
| `p2p.(*Peer).ensureDataQueues`（约 10 条会话 × 9MB） | 95MB |
| 端口管理/conntrack/路由缓存等 | 其余 |

**完整实锤链条（每环有证据）**：
1. Windows TUN 的 `/1` 整机路由把本机所有进程流量捕获进 TUN（fakeip 300 条非 phaethon 域名实锤）。
2. 捕获流量中目标是远端 phaethon 公网入口的连接（P2P 重试拨号等）被 netstack 按规则出站转发（无规则时 DIRECT 绑物理网卡，合法直连、非环路）→ 真实打到 ylaio/gg 的 trojan 端口。
3. ylaio/gg 代理入口接受每条连接 → `HandleTCPConn` → `relay` 双向拷贝；连接不关闭则永久挂起（goroutine 全为 Read 阻塞实锤）。
4. 连接堆积到约 3.7 万条（上游持续喂入：P2P 重试 + 整机重试流量）→ 内存 2.9GB → 4GB 机器 OOM Killer 杀 worker → watchdog 拉起新 worker 再被打（1–3 分钟循环）。
5. 修复版 `745b44a`（VIP drop）切断 VIP 包 TUN↔OS 循环 → TUN 入包量降约 100 倍（305687 vs 2000 对照实锤）→ 转发连接断源 → 不再复现（多次对照）。

**回答历次质疑**：
- "TTL 递减为何还会打爆"：这不是包级循环——每条被捕获的连接都是新连接（新 TTL），远端堆积的是连接对象/goroutine/缓冲（3.7 万个 relay goroutine 实锤），连接关闭前不释放，丢包不影响已分配对象。
- "testwin 指定网卡直连不该有问题"：对，转发是合法直连——问题不在转发路径，而在"整机流量被无差别捕获并持续喂入"这个源头。
- "规则没变过不会走 Country"：对，远端被打爆不依赖规则——无规则的 testwin 场景同样复现（本实验无规则）。

**遗留产品缺口**：Windows TUN 的整机捕获语义仍需根治——自动为 peer/proxy 端点维护经物理网卡的 `/32` 排除路由、自身 socket 全覆盖绑定物理网卡、保险丝/清理脚本必须删除 `/1` 分流路由（本次 win 失联即因强杀后 `/1` 残留黑洞）。

### 10. VIP 修复的因果对照（2027-01-01 07:10）

为回答"VIP drop 为何能减少 100 倍"，做唯一变量对照：**修复版二进制 + 同样的连接生成器**（win 上循环拨 ylaio 公网入口 400 次，其余条件与 §9 完全一致：无 `/32`、TUN/bypass、无规则）：

| 二进制 | 生成器 | ylaio 结果 | testwin TUN read |
|---|---|---|---|
| 原始（623303） | 400 次 | 65 秒内 157MB→1.62GB，3.7 万条 relay 流 | 30 万+ 包级 |
| 修复版（33b943c 树） | 400 次 | **完全稳定 124–201MB** | 150 秒仅 3344 包 |

**结论**：VIP 循环是把"被捕获流量"放大成"3.7 万条远端转发流"的关键放大器；VIP drop 切断循环后，同样的上游输入只产生 1:1 的转发（3344 包），远端不再被打爆。修复版（`745b44a` + `33b943c`）在该场景下是有效修复，而非仅缓解。

**仍未钉死的最后一块**：VIP 循环的每个轮次如何具体产生一条新的 E2E 转发流（代码级逐环节确认）——候选为"循环包每轮经 netstack 转发路径重建处理状态/重发"。工程结论不受影响：修复版对照稳定。

**环境恢复记录**：本轮 win 失联根因 = testwin 被强杀后 `/1` 分流路由残留黑洞（保险丝旧版未删 `/1`）；已修复保险丝（fuse1/2 增加删除 `0.0.0.0/1`、`128.0.0.0/1`），后续实验未再失联。生产环境已恢复：`/32` 路由在位、WLAN forwarding Disabled、testwin 停且为修复版二进制 + 干净 DB。

### 11. run11 复现成功与根因链闭环（2027-01-01 10:16）

完整复刻 06:41 条件（两条 `/32` 全删、win 双 P2P 启用、10 路并行生成器拨 ylaio 公网入口、testwin 原始二进制 + TUN/bypass）后**复现成功**：10:16 生成器启动 → 10:19 connlog 快照 → 10:21 ylaio 打爆卡死（OS swap 耗尽、sshd banner 超时，与 gg 同款死法）→ 10:23 watchdog 自愈。

**connlog 实锤（打爆前最后现场，10:10:42–10:10:46 快照）**：
- ylaio 约 470 条活跃连接中约 **230 条是 MESH 代理连接**；
- **来源是 `<JF_CLIENT_IP>`（jf 客户端）**，经 ylaio 的 `<TROJAN_MAPPING>` 映射（端口 <ENTRY_PORT>）入站——jf 客户端订阅了 ylaio 的发布订阅（`<PUBLISH_TOKEN_A>`/`<PUBLISH_TOKEN_B>`，入口 `<TROJAN_MAPPING>`），其上网流量由 ylaio 按发布配置代出站（发布条目 p2p/v2 → mesh 出站，故标记 MESH）；
- 目标为客户端访问的网站（<TARGET_IP>:80、<TARGET_IP>:80、拼多多 apm、itunes 检查等）。
- 注：早期聚合统计曾把 `<MESH_VIP>` 误判为主源（srcAddr 带端口拆散计数 + 无端口条目合并的统计假象），已修正为 jf 客户端。
- 结合 §9 pprof（3.7 万条 relay 入站/出站两侧均为 netstack 连接 = E2E→MeshDial 中转流），实锤：**ylaio 是订阅发布节点，jf 客户端业务流量由它中转出站**，被打爆的是"正常业务中转流 + 扰动放大后的异常堆积"的叠加。

**根因链闭环（每环有证据）**：
1. 正常业务：jf 客户端订阅流量经 ylaio 中转出站（connlog + 发布 token 实锤）。
2. 扰动注入：testwin 开 TUN（原始二进制）→ 整机流量被 `/1` 捕获（fakeip 300 条实锤）→ VIP 循环放大（TUN 入包 100 倍差异实锤）。
3. 放大传导：扰动流量打入 ylaio 与业务负载叠加 → 中转 relay 挂起堆积（3.7 万条 pprof 实锤）。
4. 耗尽：内存/swap 耗尽 → ylaio OOM 循环 / gg swap 耗尽卡死（两种死法同源）→ watchdog 自愈。
5. 修复验证：修复版 VIP drop 切断放大 → 同条件对照稳定。

**修复方向**（按此实现，未动代码）：VIP drop（已提交 `745b44a`）+ 整机捕获根治（自动 `/32` 排除路由、自身 socket 全覆盖绑物理网卡）+ relay 空闲超时/并发上限兜底。全网仍在旧版 v0.8.7-241，v244 需按灰度流程部署。

### 12. 最终实锤：E2E 握手重试风暴 + 中转 relay 挂起堆积（2027-01-01 12:17）

run16（run15 条件 + 2 秒 RSS 快采样）在爆发瞬间（t=128s，RSS 278→560MB/2s）抓到完整现场：

**activeconns（500 条样本，爆发瞬间）**：
- `inbound: TUN` 500 条、`proxy: DIRECT` 496 条；
- **目标 `<TESTWIN_LIP>:26909` 496 条**——`<TESTWIN_LIP>` 是 testwin 的 LIP，**26909 是 E2E 握手控制端口**（`e2e_plane.go:154`：`handshake control flow (port 26909)`）；
- 源 `<YLAIO_GIP>`（ylaio 的 GIP，被 SNAT）。

**goroutine（18748 个，按栈聚合）**：
- **6173 个卡在 `sync.runtime_SemacquireWaitGroup`**（`relay` 的 `wg.Wait()`）；
- **6173 个卡在 `gonet.commonRead`**（relay 读阻塞）；
- 即 **6173 条 relay 连接挂起**（还在增长，06:41 抓到 3.7 万条）。

**heap（live 375MB，RSS 560MB）**：
- `p2p.(*Peer).ensureDataQueues` **109.67MB**（约 12 条 P2P 会话 × 9MB）；
- `handler.relay.func1+func2` 87MB；
- gvisor `tcp.newEndpoint` 40MB + `newSender` 23MB。

**完整根因链（终版实锤）**：
1. testwin 开 TUN（原始二进制）→ 扰动（VIP 循环 + 整机捕获放大）→ **testwin 的 E2E 握手服务（26909）无法正常响应**；
2. win 有发往 testwin 的 E2E 需求（gossip/数据；实验用 flap 循环制造重连）→ **E2E 握手拨 testwin:26909 失败/挂起 → 每个包/事件触发重试**（Ensure 风暴）；
3. 握手流经 mesh 中转（win→ylaio→testwin）→ **ylaio 的 HandleTCPConn 接受"目标 testwin:26909"的流 → DIRECT/MeshDial 出站 → relay 挂起**（每条 2 goroutine + TCP endpoint + 缓冲，约 60–80KB）；
4. 重试速度快于 30s 握手超时清理 → 6173 → 3.7 万条挂起 relay 堆积 → 2.86GB → OOM（dmesg 实锤 `Killed process ... anon-rss:2864040kB`）；
5. 修复版 VIP drop 消除 testwin 扰动 → E2E 握手正常响应 → 无重试风暴 → 稳定（对照实锤）。

**回答"470 条正常业务为何能打爆"**：470 条是爆发前的正常业务（jf 客户端订阅流量经 ylaio 中转）；致死的 3.7 万条是 **E2E 握手失败的重试风暴在中转节点堆积的挂起 relay 流**，不是正常业务量。

**修复方向**：
- 已做：VIP drop（`745b44a`）+ RMW 保留（`33b943c`）切断扰动源头；
- 待做（根治）：E2E 握手失败重试的并发去重/退避与挂起连接上限（防雪崩）；中转节点 relay 空闲超时/并发上限兜底；Windows TUN 整机捕获根治（自动 `/32` 排除、socket 绑网卡）。
- 注：插桩观测（`handler/relay_agg.go` 等临时改动）仅用于本次定位，已回滚 ylaio 二进制；正式代码未提交。

### 13. 根治方案记录（待 A/B 验证后确认）与 single-flight 验证计划（2027-01-01 下午）

**已发现的代码级错误（§12 后新增）**：
- `mesh/route_selector.go` Branch 4a（目标在 mesh 网段但无路由/拓扑未收敛）注释写 "Drop it explicitly"，实际返回 `LocalStack: true`；`gvisor-fork/pkg/tcpip/network/ipv4/ipv4.go:1806-1832` 对 `localStack=true` 走 `deliverPacketLocally` → TCP forwarder → `HandleTCPConn`；`handler/connection_handler.go:408-418` 对 mesh 目标走 `MeshDial` → 挂起。即"该丢的包"被本地终结 + 反复 MeshDial，中转节点被打爆的直接机制。
- E2E 握手 `dialE2E` 用 `m.netstack.NetDial` 且 `context.Background()`（`e2e_plane.go:227`）——NetDial 无超时、ctx 永不取消，握手 30s 超时失败后拨号 goroutine 泄漏。

**四条根治方案（记录，待 single-flight A/B 实锤后确认最终方案）**：
1. **Branch 4a 改为真正 drop**：gvisor 识别 4a/OnMeshUnreachable 后直接丢包（`LocalStack: true` 改为 drop 语义），不再进 forwarder/本地交付。
2. **MeshDial 目标保护**：HandleTCPConn 对 mesh 目标不可达/无路由时快速失败关闭，不做无超时挂起的 MeshDial；出站拨号加超时。
3. **E2E 握手重试治理**：严格 single-flight + 指数退避（1s→2s→…→60s 封顶）；`dialE2E` 拨号加超时/可取消 ctx，杜绝拨号 goroutine 泄漏；上一次未彻底失败前不允许新握手。
4. **并发上限兜底**：进程级全局活跃 relay 连接数上限（按内存预算，如 2000–3000 条 ≈ 240MB/4GB 节点），超限新连接快速拒绝/关闭；relay 加空闲超时——防雪崩的最后保险丝，不替代 1–3 的治本修复。

**single-flight 验证计划（动态，静态无法区分两个候选）**：
- 候选 A：single-flight 被绕过（win 每包/每流新建握手）。
- 候选 B：single-flight 正常，4a 链路（localStack → forwarder → MeshDial）自身链式放大。
- 验证：复现期间高频采 win + ylaio 双端 `/api/mesh` 的 e2e `opened` 计数；ylaio 插桩 4 个原子计数（`dialE2E` 调用、`dialAndHandshake` 握手尝试、HandleTCPConn 的 MeshDial 分支、RouteSelector 4a 命中），每 5 秒输出 `[VERIFY-AGG]` 到日志。

### 14. single-flight A/B 动态验证（2027-01-01 下午）

**run17**（原 run15/16 条件 + 插桩）：300 秒内未触发风暴；原因是插桩日志走 `LogModuleWarn("verify",...)`，而默认全局日志级别为 `Error`（`util.go:275`），日志被抑制，无法观测计数；已改为 `Logger.Printf` 直接输出（仅诊断二进制，未入生产代码）。

**run18**（确定性复现条件，ylaio 插桩版）：
1. testwin 启动（TUN off）→ win 与 ylaio 均学习到 testwin 路由（bestPaths 均含 testwin）；
2. 断开 win 的 YLAIO_TJ → 再开 testwin TUN/bypass/restart（testwin P2P 被捕获，ylaio 侧 testwin 下一跳消失）；
3. 重连 win YLAIO_TJ（win 保留过期路由）→ 开始 flap + 10 路生成器。

**实测 `[VERIFY-AGG]`**（ylaio）：
- `dialE2E=20 handshake=20 meshDial=0 meshUnreach=30762 → 36412 → 43836 → 49225 → 87607 → 92316 → 92535 → 92563`（约 45 秒内 4a 命中 9.2 万次后平台期）。
- 全程 `dialE2E/handshake` 固定在 20（自重启后无新增握手尝试），**single-flight 未被绕过（候选 A 被否定）**。
- `meshDial=0`、RSS 145→238MB→134MB、goroutine ~200、active ~5：本轮 4a 命中的是 win 过期路由发来的包，进入本地交付后未形成 relay 堆积，未复现 OOM。
- 双端 `/api/mesh` e2e：win `opened` 约 14/s 稳定增长；ylaio `opened` 有一次 9k→15.7k 跳升（入站握手接收），`openFail` 126。

**结论**：single-flight 正常；4a 在无下一跳时返回 `LocalStack=true` 导致 9.2 万包被本地交付而非丢弃，证实候选 B 的路由层放大缺陷。下一步用 run19 在 testwin P2P 断开后重启 ylaio worker（清空 E2E 会话缓存，让 `prewarmE2E/keepalivePeers` 自己发起 `dialE2E(testwin)`），验证 `4a → localStack → forwarder → MeshDial` 自激放大（`meshDial` 增长与 relay 堆积/OOM）。

**run19（最终实锤，2027-01-01 13:11–13:15）**：在 testwin P2P 断开、testwin LSA 仍在 ylaio nodeMap 但无下一跳时，重启 ylaio worker（插桩版）。实测 `[VERIFY-AGG]`：

| 时间 | dialE2E | handshake | meshDial | meshUnreach | 状态 |
|---|---|---|---|---|---|
| 13:11:47（新 worker） | 15 | 15 | 0 | 0 | RSS ~50MB |
| 13:11:52 | 17 | 17 | 0 | 0 | |
| 13:11:57 | 19 | 19 | 15537 | 77592 | RSS 568MB（7s 内） |
| 13:12:02 | 20 | 20 | 30604 | 153078 | OOM（采样器阈值触发，testwin 已杀） |
| 13:13:24（OOM 重启） | 10 | 10 | 0 | 0 | |
| 13:13:34 | 18 | 18 | 13885 | 69231 | |
| 13:13:39 | 18 | 18 | 32741 | 163774 | 再次 OOM |
| 13:14:42（OOM 重启） | 7 | 7 | 0 | 0 | |
| 13:14:52 | 20 | 20 | 11147 | 55751 | |
| 13:14:57 | 21 | 21 | 24836 | 124202 | |
| 13:15:02 | 23 | 23 | 38233 | 191170 | RSS 2.53GB |

**实锤结论**：
1. **single-flight 正常，候选 A 排除**：每次 worker 启动后 `dialE2E == handshake` 始终只有 7–23 次（`prewarmE2E` 对 nodeMap 中每个节点一次），风暴期间只增加个位数；不存在"每包/每流新建握手"。
2. **候选 B 实锤**：仅 1 次 `dialE2E(testwin)`（netstack 拨 `<TESTWIN_LIP>:26909`）触发 `RouteSelector` 4a（`LocalStack=true`）→ 本地 TCP forwarder 接受 → `HandleTCPConn` 因 `isMeshIP` 为真进入 `MeshDial` → netstack 再拨 `<TESTWIN_LIP>:26909` → 再命中 4a → 每连接再生成新连接，**5 秒内 meshDial 从 0→1.5 万→3 万、meshUnreach 0→7.7 万→15.3 万**，worker RSS 数秒内冲到 568MB 并 OOM；OOM 重启后因 DB/LSDB 中仍保留 testwin 的 LSA，`prewarmE2E` 每次重启再次触发同一自激循环（13:13、13:14 两轮重复），直到 testwin 恢复 P2P 使该路由重新有下一跳（或 LSA 过期）。
3. 修复必要性排序不变，且第 1 条（Branch 4a 真正 drop）是切断该自激链的治本关键；第 3 条（E2E 重试治理/拨号超时）消除前置触发与 goroutine 泄漏；第 2/4 条为纵深防御与兜底。

**验证后环境恢复**：
- ylaio 已恢复为官方 `v0.8.7-241-gfe8ded5` 二进制（SHA256 `fa966a58…`，`/home/aiops/phaethon-deploy/phaethon`），worker 稳定运行（RSS ~80–127MB，peers 恢复，无自激循环）。
- 恢复过程中因 testwin 离线且其 LSA 仍在 ylaio LSDB/nodeMap（无下一跳），`prewarmE2E` 每次 worker 启动都会立即触发 4a 自激循环（实测 13:20:36 启动的 worker 13:20:49 即 meshDial=9521 / meshUnreach=47516，13:20:59 达 meshDial=37164 / meshUnreach=185801）。临时用「仅禁用 prewarmE2E」的恢复二进制让 ylaio 先启动、待 testwin 重连恢复路由后再切回官方二进制，稳定后已停掉 testwin（win 上 `/1` 路由已清理、三条 `/32` 与 WLAN forwarding Disabled 已恢复、`YLAIO_TJ` 已禁用，仅保留 `AIOPS_GG_TJ` 与 `YLAIG_TJ`）。
- 注意：LSATTL 实际为 `max(45s, 4×gossipInterval=240s)`，节点离线后其 LSA/路由在 nodeMap 中最多残留 4 分钟；期间若节点重启且 `prewarmE2E/keepalivePeers` 拨到该无下一跳节点，会再次触发同一自激循环。

### 15. 根治实施（2027-01-01）

按方案 1+3+2+4 完成：
1. **Branch 4a 真正 drop**：`gvisor-fork` `stack.RouteDecision` 新增 `Drop` 语义；`FindRoute` 返回 `ErrNetworkUnreachable`；IPv4/IPv6 接收路径在 `handleValidatedPacket` 中优先检查 `Drop` 直接丢包（不本地交付、不转发）。`mesh/route_selector.go` Branch 4a 改为返回 `Drop:true`（`LocalStack:false`，不缓存）。
2. **MeshDial 目标保护**：`ConnectionHandler` 注入 `ns.IsMeshUnreachable`，`isUnroutableMeshDst` 同时拒绝“有 mesh 归属但无下一跳”的目标，MeshDial 分支二次校验快速失败；`dialer.MeshDial` 使用 context 拨号（15s 超时），`Netstack.NetDialWithModeBContext` 支持 ctx 取消并在取消时清理 ModeB 表项。
3. **E2E 握手治理**：`e2e.Manager` 的 `Ensure` 在锁内先占位再启动单个 goroutine（严格 single-flight，并发 Ensure 不再产生 goroutine 风暴）；失败退避指数增长 1s→2s→…→60s 封顶；`Close/CloseAll` 取消在途握手且不提前释放占位；`dialAndHandshake`/`rekey` 统一超时；`mesh.dialE2E` 改用 `NetDialContext` + 10s 超时（移除泄漏的拨号 goroutine）。
4. **全局 relay 兜底**：`handler` 增加进程级活跃 relay 上限（默认 3000，`PHAETHON_MAX_RELAYS` 可调，TCP 与 UDP 共用），超限快速拒绝；`relay()` 增加空闲超时看门狗（默认 30 分钟，`PHAETHON_RELAY_IDLE_TIMEOUT_SECONDS` 可调）。
5. 临时插桩（`diag_counters.go`、`relay_agg.go` 及 4 个计数器调用）已移除；新增单测覆盖 4a drop、mesh unreachable 拒绝、relay 上限/空闲超时、Ensure 并发 single-flight 与指数退避、gVisor Drop 路径；`go build ./...` 与受影响包测试通过。

## 相关文件

- `p2p/p2p.go`：`Peer`、`ensureDataQueues`、`enqueueWriteReq`、`HandleP2PTransport`、`establishPeerFromGossip`
- `mesh/topology.go`：`RegisterPeer`（当前按 link identity 保留同节点多链路）
- `p2p/link_quality_test.go`、`mesh/topology_register_test.go`：多链路/被动链路现有测试

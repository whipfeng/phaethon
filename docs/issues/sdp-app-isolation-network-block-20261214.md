# ggw 节点开启 SDP 开关后整机断网（应用隔离 fail-closed）

**创建时间**: 2026-12-14
**状态**: 已定位（两条独立事实：① 公网被阻断 = `AppIsolated:1` + WFP 默认 `local action:block`，与隧道是否可用无关；② 账号无第三方隧道配置 = `tunnel_policy` 为空 → ThirdTun 失败，**实测不影响 SDP 内网访问**）
**优先级**: 高

## 问题描述

Windows 节点 ggw 上安装的亚信 SDP 客户端，界面中有一个开关：打开后可访问 SDP 提供的内网地址。
现象：打开开关后整机对外网络中断（浏览器、飞书等全部失败，Winsock 报 10013 Permission denied），关闭开关后恢复。

关键纠正：断网发生在**打开开关**之后，恢复发生在**关闭开关**之后；不是"关 SDP 时断网"。

## 核心流程（正确理解）

以下为开关打开后客户端实际执行的**时序**（箭头仅表示先后，不代表因果）：

```
打开开关
  → 认证/取虚拟 IP：POST virtualIp = <虚拟IPv4> / <虚拟IPv6>，200 OK
  → 拉隧道策略：GET /enclient/api/users/terminal/tunnel_policy
        → 200 {"multi_tun":false,"tunnel_list":[{}]}   ← 服务端返回空隧道列表
  → [error][ThirdTun]load user rules failed
  → ThirdTun gateway count:0 / User rules is empty / 状态 1==>3（失败）
  → 客户端仍继续：ENSetOffLineMode=ONLINE + ENFilterSetAppIsolated=1
  → 驱动装载默认规则：SetFilterDefaultRules ScopeName: local action:block
        放行仅 controller 网段（<controller网段>、<SDP内网网段> 等）
  → 其余所有出站（公网/浏览器/飞书/phaethon UDP）一律拒绝
  → 应用层：connect() 返回 WSAEACCES(10013)，整机表现为断网
关闭开关 → OFFLINE 清理 → 规则撤销 → 网络恢复
```

关键点：**这是两条独立的事实，不能串成一条因果链。**

- **公网被阻断**的直接原因，是开关打开时 ENFilter 下发的 `AppIsolated:1` +
  `SetFilterDefaultRules ScopeName: local action:block`。这是客户端的 kill-switch 行为：
  开关一开就把本机切成"只允许 SDP 通道"，凡是没在 NetPolicy 白名单里的出站（公网直连）一律拒绝。
  它与隧道是否可用**无关**——即使 tunnel_list 正常、隧道建起来了，只要默认 action=block，
  公网直连一样会被拦（区别只是流量有没有可能改走隧道，取决于是否 full-tunnel）。
- **tunnel_policy 为空 / ThirdTun 失败**是同期发生的另一件事。实测开关打开后
  **SDP 内网地址仍可正常访问**，所以它既不是"公网为什么被拦"的原因，也不是"内网不可达"的原因；
  它只说明该账号没有配置第三方隧道（`multi_tun:false`）。

换句话说：开关的语义不是"只给内网加一条路由"，而是"把本机置为仅 SDP 通道出网"；
公网直连被拦是默认 `action:block` 本身决定的。SDP 内网访问走的是 controller 通道/NetPolicy
放行规则，不依赖 ThirdTun，因此隧道起不来不影响内网访问。

## 实锤证据

### 1. 内核 WFP netevents（19:18:01–19:21:55 窗口）

- `FWPM_NET_EVENT_TYPE_PUBLIC_CLASSIFY_DROP` 共 941 条，全部为出站（`MS_FWP_DIRECTION_OUT`）
- 其中 918 条由同一过滤器终结：
  - filterId `68510`
  - name `FWPM_LAYER_ALE_AUTH_CONNECT_V4`
  - description `ENFilter Callout for AUTH CONNECT V4`
  - action `FWP_ACTION_CALLOUT_TERMINATING`
  - subLayer/filterType GUID 前缀 `{b2c1937x-f766-11f1-...}`，创建时间等于本机开机时间（开机即加载，非系统自带、非临时规则）
- 被拦进程：主要 pid 8268（796 次）、飞书 pid 10616（92 次）；目标均为公网 443（移动 CDN 段）

### 2. 驱动归属

- 服务名 `ENFilter`，`C:\Windows\System32\drivers\ENFilter64.sys`，Running
- 微软 WHQL 签名；属 EnUES（亚信终端安全套件）的 WFP 控制驱动
- 对应日志目录：`C:\Program Files\EnUES\log\`

### 3. 驱动日志（`ENFilterDll-2026-12-14.log`）

开关打开时：

```
ENFilterGateWayClean
ENEnableNatIPv6 TRUE
ENFilterSetTunSrvCommit
ENSetOffLineMode: ONLINE
ENFilterRulesClean / ENFiltetDomainClear / ENFiltetDefaultRuleClear
ENEnableForwardFilter: FALSE
ENEnableAddDns: FALSE
ENFilterSetDefaultRules [0] objectid:0, action:0
ENSetOffLineMode: ONLINE
ENFilterSetAppIsolated: AppIsolated:1     ← 应用隔离开启（kill switch）
```

之后隧道/网关断开时：

```
ENSetOffLineMode: OFFLINE  (×3)
[ERR] SendThreadProc:thread exit
ENFilterGateWayClean
```

16:43 那轮为同一模式：16:42:59 清规则 → 16:43:02 `AppIsolated:1`，与当时 SDP 日志
`gateway disconnected` / `disconnect controller` 时间对齐。

### 4. 已排除的假设

- 默认路由未发生变化（全程 WiFi 网关 <本地网关>，静态路由未生效）
- 非 phaethon mesh / TUN 问题；非 OS 路由表被劫持
- 非 ICMP 层：阻断期间 mesh ping 仍通，TCP 连接全部被 WFP 拒绝

### 5. UEBM 客户端日志（决定性证据，`C:\Program Files\EnUES\log\UEBM-2026-12-14.log`）

19:05 这一轮开关打开，前后 10 行：

```
[19:05:45][policy]DetectGatewayList: ip [<controller地址>], port [<port>], connect [true]
[19:05:46][API]Request Body: {"virtualIp":"<虚拟IPv4>","virtualIpV6":"<虚拟IPv6>"}
[19:05:46][API]Response: {"code":"200","messages":"OK"}
[19:05:47][ThirdTun]user.Name: <user>
[19:05:47][API]Request: GET https://<controller地址>:<port>/enclient/api/users/terminal/tunnel_policy
[19:05:47][API]Response: {"code":"200","messages":"OK","data":{"multi_tun":false,"tunnel_list":[{}]}}
[19:05:47][error][ThirdTun]load user rules failed
[19:05:48][driver]Insert rule:ANY;0.0.0.0/0;ANY;0;0
[19:05:48][driver]SetFilterDefaultRules ScopeName: local action:block Success
[19:05:48][driver]NetPolicy IPRule:ANY;<controller网段>;ANY;0&1;
[19:05:48][driver]NetPolicy IPRule:ANY;<SDP内网地址>;ANY;0&1;
[19:05:49][TunTime]Connect tunnel ok, latest cost time:3.3016875s
[19:05:49][Tunnel]ReadPacketChan.Done, Stop ReadPacket on Offline
[19:05:49][ThirdTun]gateway count:0
[19:05:49][ThirdTunStatusChanged]1==>3
[19:05:49][error][ThirdTun]User rules is empty
```

- `tunnel_policy` 返回 `tunnel_list:[{}]`（空对象，无 address/port/rules）→ 客户端无第三方隧道配置；
  但实测开关打开后 SDP 内网地址可正常访问，说明内网访问不依赖该隧道
- 同一现象在 19:01 那轮完全复现（`load user rules failed` → `gateway count:0` → `User rules is empty`）
- 控制面本身是通的：MQTT/SPA 到 `<controller地址>:<port>` 正常，虚拟 IP 分配 200 OK
- 因此 18:58/19:18 那两轮 WFP 全阻断的根因是隔离模式的 fail-closed 默认阻断（`local action:block`）；
  当轮 `tunnel_policy` 为空是同期另一件事（该账号未配第三方隧道），**不影响 SDP 内网访问**，
  也不是公网被拦的原因

### 6. 附带观察：一次与隔离无关的短时断网（19:36–19:39）

隔离已关闭（ENFilter 最后事件 19:18:10 OFFLINE）的情况下，19:36:13 起 MQTT 报
`pingresp not received` → `dial tcp <controller地址>:<port>: ... unreachable host`，
同一时段从 QG ping ggw mesh IP 也 100% 丢包；19:39:18 MQTT 自动重连成功、mesh 同时恢复。
说明该 3 分钟窗口是本机上行网络（WiFi/运营商）瞬断，与 SDP 应用隔离无关，不应混为一谈。

## 结论

1. 断网的执行者是 **SDP/EnUES 的 `ENFilter64.sys` 应用隔离（callout, fail-closed）**，
   不是路由、不是默认网关、不是 phaethon。
2. 两条独立事实（均已实锤到 API/内核报文），不存在因果串联：
   - **公网被阻断**：开关打开 → `AppIsolated:1` + `SetFilterDefaultRules local action:block`
     → 除 controller 网段外全部出站被拒 → 整机断网。执行者是 ENFilter 的默认阻断规则，
     与隧道是否可用无关。
   - **第三方隧道未建立**：`tunnel_policy` 返回空 `tunnel_list` → `load user rules failed`
     → `gateway count:0` → ThirdTun 失败（1==>3）。实测 SDP 内网地址仍可访问，说明内网
     不依赖 ThirdTun；该失败只代表账号未配第三方隧道，与公网阻断无因果关系。
3. 控制面（MQTT/SPA、虚拟 IP 分配）全程正常，SDP 内网访问也正常，因此断网不是可达性/
   链路问题。唯一被破坏的是**非 SDP 通道的出站**（公网直连），这是隔离模式 fail-closed 的固有行为。
4. 修复方向（按目标区分）：
   - **SDP 内网**本来就可用，无需处理；若还需要第三方隧道（multi_tun），才需管理侧下发
     `tunnel_list`。
   - 要让 **公网恢复正常**：需 SDP 侧关闭"应用隔离/断网隔离"，或把需要的目标/进程
     加入放行白名单，或改为 full-tunnel 让公网流量从 SDP 隧道出。
   - 在策略调整前，不要打开该开关（打开即触发默认阻断，且会连带 phaethon mesh 掉线）。

## 待确认问题清单

### 问题1：SDP 隧道为什么在开关打开后起不来

**结论**：已确认。服务端 `/enclient/api/users/terminal/tunnel_policy` 返回
`{"multi_tun":false,"tunnel_list":[{}]}`，无第三方隧道配置，ThirdTun 因"用户规则为空"失败。
不是 UDP 可达性、源 IP 或客户端握手 bug。**该失败不影响 SDP 内网访问**（实测开关打开后内网地址可通），
只是该账号没有 multi_tun 隧道。

**当前状态**: ✅ 已验证（日志原文见第 5 节）

### 问题2：phaethon 能否与 SDP 应用隔离共存

**结论**：默认规则是 `SetFilterDefaultRules ScopeName: local action:block`，且 NetPolicy 只放行
controller 网段（<controller网段>、<SDP内网网段> 等）。phaethon 的出站 UDP/TCP 不在放行集合内，
因此隔离期间 phaethon 也会被拦（表现为 mesh 掉线），**应用层任何代理都绕不过去**。
只有两种可能：SDP 策略显式放行 phaethon 进程/目标网段，或走 SDP 自己的隧道出口。

**当前状态**: ✅ 已验证（驱动规则日志）

## 诊断日志位置

| 组件 | 路径 |
|------|------|
| ENFilter 驱动日志 | `C:\Program Files\EnUES\log\ENFilterDll-YYYY-MM-DD.log` |
| UEBM 客户端主日志（隧道/策略） | `C:\Program Files\EnUES\log\UEBM-YYYY-MM-DD.log` |
| EnUES 插件/管理日志 | `C:\Program Files\EnUES\log\EnPluginManager_*.log`、`Plugins_*.log`、`UECM_*.log` |
| WFP 事件导出 | `netsh wfp show netevents file=...`（内存中保留，恢复后仍可取） |
| WFP 过滤器导出 | `netsh wfp show filters file=...` |
| 旧版 SDP 客户端日志 | `C:\Windows\LVUAAgentSDPInstBaseRoot\log\`（本次未用到） |

## 更新日志

- 2026-12-14：完成 WFP netevents 与 ENFilter 日志取证，确认阻断执行者与 AppIsolated:1 触发链。
- 2026-12-14：从 UEBM 日志取到决定性证据——`tunnel_policy` 返回空 `tunnel_list`，
  ThirdTun `load user rules failed` → `gateway count:0` → `User rules is empty`，
  驱动随后 `local action:block`。据此分别闭环两条独立事实（公网阻断＝隔离默认阻断；
  账号无第三方隧道＝`tunnel_list` 为空，实测不影响 SDP 内网访问）。附带发现 19:36–19:39 一次与隔离无关的
  上行瞬断（MQTT unreachable + mesh 丢包，3 分钟后自愈）。
- 2026-12-14：复核并修正因果表述——公网被拦与 tunnel_policy 为空是开关打开后的两件独立事，
  不能串成因果链；对外地址/用户名已脱敏。
- 2026-12-14：复核 ggw 当前状态——开关关闭时 mesh ICMP/TCP 22/外网 443 均正常；
  此前"ggw 不可达"的判断不成立（撞上了切换窗口/瞬时断网）。
- 2026-12-14：按实测纠正——开关打开后 SDP 内网地址**可正常访问**，`tunnel_list` 为空
  只代表没有第三方隧道，不是内网不可达的原因；同时把全部环境地址/端口/用户名替换为占位符。

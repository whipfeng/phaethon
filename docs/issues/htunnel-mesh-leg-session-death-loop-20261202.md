# htunnel MESH 腿激活导致 BIND 会话死亡循环

**创建时间**: 2026-12-02
**状态**: 诊断完成，待修复方案评审
**优先级**: 高（阻塞 ht 改造的 MESH 腿功能验证，htunnel_p2p_control_data_planes.md 落地功能不可用）

## 问题描述

按 `docs/plans/htunnel-p2p-control-data-planes.md` v2.4 实现的 MESH 数据腿
（X-L 直寻址）在真实双节点拓扑上验证时发现：**一旦 MESH 腿 FSM 激活，
承载它的 BIND base 会话在 6-16 秒内死亡，随后重连、再激活、再死亡**，
形成稳定的会话死亡循环。MESH 腿永远无法持续承载数据（meshIn/Out 恒 0）。

## 测试拓扑（本次验证环境）

| 节点 | 角色 | 版本 |
|---|---|---|
| mb (darwin, 198.51.100.88) | h_tunnel 服务端（MB_HT_TEST :39001，PHAETHON_HT_SERVER_NO_WS=39001 强制拒 WS） | v0.8.4-49-g8f24c326 |
| qgw (windows7, 198.51.100.100) | h_tunnel 客户端（主动端，proxy MB_HT → http://198.51.100.88:39001，p2p:true） | v0.8.4-48-ge7810533 |
| vm (windows) | 旁证节点（未参与本问题） | v0.8.4-48 |

qg 环境按操作员指令冻结未动。

## 证据链（全部日志实锤）

### 1. MESH 腿激活与会话死亡一一对应

qgw 客户端日志（每条 `[MESH-LEG] active seq=N` 后 6-16 秒必然出现下一号
会话，即 N 号会话死亡）：

```
22:59:57 [htunnel] [MESH-LEG] X-L request set started: proxy=MB_HT seq=77
22:59:57 [p2p]    [MESH-LEG] active seq=77
23:00:13 [MESH-LEG] active seq=78    ← 16s，新会话
23:00:40 [MESH-LEG] active seq=79    ← 27s
23:00:56 [MESH-LEG] active seq=80    ← 16s
（持续循环，无一例外）
```

### 2. 会话死亡原因（客户端视角）

```
[P2P-DIAG] session ending for peer.ID=94 proxy=MB_HT status=upToDate
  lastError=io: read/write on closed pipe duration=16.06s
（连续多条，duration 恒定 16.06~26.06s）
```

### 3. 死亡机制（服务端视角，mb）

```
[P2P-DIAG] read error for peer.ID=72 nodeID=qgw:
  reverse_frame: read header fail: EOF          ← base 帧流读到 EOF
[htunnel] channelID=187000000066 contentSeq=299: EOF → 410
  ← BIND 通道的 POST 帧流被客户端关闭（EOF），服务端按通道死亡处理 → 410
```

### 4. 下一跳心跳验尸

```
23:03:35 [htunnel] heartbeat PUT sending (...082/3)
23:03:42 [WARN] heartbeat PUT 410 (seq=...): server closed channel  ← 7s 后
23:03:52 heartbeat PUT sending (...083/3)   ← 新会话
23:03:58 heartbeat PUT 410                   ← 再死
```

服务端把通道标死（410）→ 客户端心跳发现 → c.Close() → 会话终结。

## 因果推断

MESH 腿 FSM 激活（none→active，条件满足：base=BIND + 对端 mesh:true +
RemoteSeq 非零 + UDP 未活跃）→ 会话数据帧改经 X-L POST/GET → **BIND 通道的
POST 帧流随之断流/结束** → 服务端把"POST 流 EOF"当作通道死亡（410）→
心跳 PUT 验尸 → 客户端关闭通道 → 整个 p2p 会话终结。

即：**htunnel channel 生命周期与 MESH 腿激活存在语义冲突**——通道 POST 流
EOF（可能只是"该批次无帧"或"写循环正常收尾"）被服务端当作通道终止，
而 MESH 腿激活恰恰会造成 BIND 通道写流断流。

疑点边界（尚未完全实锤的部分）：
- 客户端为何在 mesh 腿激活后关闭通道 POST 流（写循环主动收尾？还是
  meshActOpen 路径上的副作用？）——需读 dialer 侧 channel 写循环代码定位；
- 服务端把 POST EOF 判 410 的语义（`server/htunnel.go` channel 读循环）是否
  应区分"优雅收尾"与"异常断流"。

## 复现方式

1. mb 起 h_tunnel 服务端并 `PHAETHON_HT_SERVER_NO_WS=<port>` 拒 WS；
2. qgw 建 H_TUNNEL 代理指向 mb（**必须用 `url` 字段**，server/port 形态
   拨号会拼出 `//0` 直接失败——见附带发现 #2）；
3. 观察 qgw 日志 `[MESH-LEG] active` 与 `session ending` 的 16-27s 循环。

## 附带发现（本次验证顺手实锤）

1. **PHAETHON_HT_SERVER_NO_WS 布尔形态会误伤同机其他 h_tunnel 服务**——
   mb 置 =1 时 qg 既有代理指向 mb:<HT_PORT> 的 WS 也被拒。已修为端口作用域
   （commit 8f24c326）：`=39001` 只拒指定端口，`=1` 仍全局。
2. **H_TUNNEL 代理必须用 `url` 字段**（如 `http://host:port`）；
   用 server/port 字段创建的代理拨号拼出 `//0` 直接失败
   （`htunnel: connection request fail: Head "//0": unsupported protocol scheme`）。
   控制台/API 创建 ht 代理时应校验或自动转换。
3. **qgw 的 v48 worker 主日志停在升级时刻**——worker 默认 error 级别 45 分钟
   不产生任何日志行，`/api/diagnostics` 的 logHealth 显示 path/size 但无法
   区分"没日志"与"没写日志"；排查时需先经 `/api/log-levels` 提级再取证。
4. 心跳日志 fmt 参数错位（`seq=%!d(string=MB_HT)`）——纯外观，顺手修。

## 修复方向（待评审）

方向 A：服务端区分通道 POST EOF 的语义——优雅收尾（客户端显式结束批次）
不判死，只有心跳超时（30s 无任何请求）才判死；
方向 B：客户端侧——mesh 腿激活后保持 BIND 通道 POST 流不断（空批次心跳帧
或保持长连接写循环）；
方向 C：两者结合 + 为 `[MESH-LEG]` 失败路径补日志（当前 feedResult(false)
静默，故障不可观测）。

## 更新日志

- 2026-12-02: 初稿，含完整证据链与复现步骤（mb/qgw LAN 拓扑实测）。

# Mesh fake-IP 入站被误判为本地 mesh 服务（修复方案）

> 版本: 0.1.0
> 日期: 2026-12-12
> 状态: ACTIVE
> 负责人: Phaethon Dev

## 变更记录

| 版本 | 日期 | 变更内容 | 作者 |
|------|------|----------|------|
| 0.1.0 | 2026-12-12 | 初始版本：根因、修复与验证方案 | Phaethon Dev |

## 1. 现象

TUN 模式下，任何被 mesh DNS 分配 fake-IP 的域名，从本机发起的 TCP 连接快速失败：

- `https://example.com`（未被 hosts 固定）解析到本机 subnet 内的 fake-IP；
- `curl` 在 0.03s 内返回 `HTTP 000`，或建立后 TLS 证书不匹配；
- 连接日志中该连接呈现 `originalDstAddr=<domain>`、`dstAddr=localhost`、
  `proxy=LOCAL`、`status=ok`。

## 2. 根因（日志实锤）

1. fake-IP 池按**本节点 subnet** 创建（`mesh/mesh.go` `NewFakeIPPoolWithSubnet(subnet, 9)`），
   因此任意 fake-IP 都落在本节点 subnet 内。
2. `2b61632d`（路由按节点 subnet 归属分类）在 `netstack.SetMeshManager` 中把
   `isMeshIPFunc` 接为 `MeshManager.IsMeshSubnetAddress`；该函数对“属于任一已分配
   节点 subnet”的地址返回 true，fake-IP 因此被判为 mesh 内地址。
3. `handler/connection_handler.go` 的本地 mesh 兜底（VIP / 控制台 LIP / 节点 subnet）
   用 `isMeshIP(dst)` 决定 `localNodeDomain`。fake-IP 命中后，连接被直接交给本地
   内置控制台（443）而不是规则匹配与代理拨号。
4. v65 之前 `isMeshIPFunc` 未接线（nil），该分支从不命中，所以问题在 `2b61632d`
   之后出现，属于回归。

补充：启动期日志中的
`[TCP-SYN-SEND] ... <peer-LIP>:443 err=operation aborted`
是 peer 注册后 2s 触发的包同步（`SyncFromPeer`）在链路/路由刚建立时的瞬时失败，
与 fake-IP 入站无关，不在本方案范围内。

## 3. 修复

把本地 mesh 服务兜底收敛为一个分类函数，并明确语义：

- **fake-IP 还原成功（domain 非空）→ 永远不是本地 mesh 服务**，继续规则匹配/代理；
- 仅地址形态（domain 为空）的 VIP、控制台 LIP（subnet+9）、**本节点自己的 subnet**
  才本地服务（见 §7：不得把“任一节点 subnet”都算本地）。

实现：`ConnectionHandler.localMeshServiceKind(dstAddr, domain)` 返回
`vip|console|subnet|""`，`domain != ""` 时直接返回空；`HandleConn` 统一调用，
保留分类日志。UDP 路径不含该兜底，无需改动。

不改 hosts 直连条目、不改静态路由、不改 fake-IP 分配与回收。

## 4. 验证

- 修复前：`https://www.baidu.com`（fake-IP 探针）`HTTP 000`；连接日志
  `dstAddr=localhost / proxy=LOCAL`。
- 修复后：同一探针 `HTTP 200`；连接日志 `originalDstAddr=www.baidu.com`，
  `dstAddr` 为真实目标地址，`proxy=DIRECT` 或规则命中的代理。
- 单测：fake-IP + domain → 不是本地 mesh；地址形态的 VIP/console/subnet
  分别返回对应分类；非 mesh 地址返回空。

## 5. 非目标

- 不改变 fake-IP 分配/回收策略与规则匹配优先级；
- 不处理启动期包同步的瞬时 SYN 失败（已有 5 分钟兜底重试）。

## 6. 验证记录（2026-12-12，本机）

部署版本：`v0.8.7-67-g8724d4e3`（本机 pkg 升级并重启）。

修复前：

- `curl https://www.baidu.com` → `HTTP 000`，约 0.03s 失败；
- 连接日志：`originalDstAddr=www.baidu.com`、`dstAddr=localhost`、
  `proxy=LOCAL`、`status=ok`（被本地控制台接走）。

修复后：

- `curl https://www.baidu.com` → `HTTP 200`，约 0.21s；
- 连接日志：`originalDstAddr=www.baidu.com`、`dstAddr=www.baidu.com`、
  `proxy=DIRECT`、`status=ok`；
- 另取一个未 hosts 固定的域名，同样 `proxy=DIRECT` 并成功建连；
- 拓扑：本节点视角 14 节点 / 58 边 / 25 路由 / 13 路径；`win` 节点离线
  （qg 视角同样缺失，与本修复无关）。

单测：`handler` 包 `TestLocalMeshServiceKind` 通过；全仓 `go test ./...` 通过。

## 7. 2026-12-27 收紧：nodeID.phn 误串到其它节点控制台

现象：目标节点离线时，打开 `https://<node>.phn` 显示的是另一台在线节点（如 ylaio）
的控制台。`.phn` 本身由本机按 LSDB 直接解析为目标 LIP（subnet+9，不走 fake-IP、
不向目标查询），因此解析没问题，问题在“本地服务”判定过宽：

- `IsMeshSubnetAddress` 对“属于任一已分配节点 subnet”的地址返回 true；
- 当时本地服务兜底直接用它，于是**任何节点的 mesh 地址落到哪台机器，就由哪台
  机器的控制台受理**；
- 目标离线时路由被撤回，报文落到了可达节点，就出现了串控制台。

修复（三层）：

1. 归属判定只认**本节点自己的 subnet**（`IsLocalSubnetIP`）——保留整段自有地址
   是为了 VIP/GIP/hostIP/EIP 本地终结、避免 mesh 环路；peer 地址不再本地受理
   （`63b73d4`）。
2. 内建服务（22 SSH / 443 控制台 / E2E 控制口）**只在控制台 LIP 上暴露**；本机
   其它自有地址只走本地 OS 监听，不再冒充控制台（`296d35b`）。
3. mesh 网段内**无 owner 路由**的地址（对端离线/未知）直接拒绝并告警，不进入
   代理规则、不再尝试向外拨号（`d5153a7`）。

验证：`https://<node>.phn` 控制台全部 200；未路由 mesh 地址 `100.99.99.9:443`
0.22s 内失败（无挂起、无串台）；订阅代理健康检查 37/38 正常。

## 8. 2026-12-28 日志字段拆分：dstAddr 不再被实际拨号地址覆盖

此前 DIRECT/LOCAL 拨号会 `SetDst` 覆盖显示目标，导致同一个 `dstAddr` 成功时是
域名、失败时是解析后的 IP（本地服务则是 `localhost`/`127.0.0.1`），语义随结果漂移，
成功连接反而看不到实际拨了哪个 IP。

现在语义固定为三段，互不覆盖：

- `originalDstAddr`：fake-IP/DNS 还原前的原始目标（域名或 IP）；
- `dstAddr`：**规则匹配用的目标**，始终不变；
- `dialAddr`：**实际拨号地址**（DIRECT 解析出的 IP、本地服务的 `localhost`），
  成功与失败路径都会记录。

前端统一渲染为 `原始目标 → 匹配目标:端口 → 实际拨号:端口 → 出口动作`
（各段相同则省略），连接列表、日志页、画中画日志共用同一套拼接逻辑。


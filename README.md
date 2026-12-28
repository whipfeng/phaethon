# phaethon

L4 代理与 Mesh / P2P 覆盖网络工具（Go）。提供正向代理、反向连接、规则路由、代理组与订阅，
也可把多台节点组成 mesh：节点身份（PKI / roster）、E2E 数据面、TUN / 旁路网关、内置 SSH 与
Web 控制台、签名包自升级。

版本由 `git describe --tags --match 'v*' --always` 生成（如 `v0.8.7-N-g<hash>`）。
默认版本号规则对该格式取 `-N` 递增的构建号。

> ### 安全须知
>
> **禁止向仓库提交任何敏感信息**，包括但不限于：
>
> - 私钥、证书、身份/roster/policy 包（`*.key/*.crt/*.p12/*.pfx/*.jks`、`identity/`、`roster.json`、`policy.json` 等）
> - 代理密码、Token、API Key、SSH 私钥
> - 真实公网/内网地址、SSH 端口、用户名、内网域名与网络拓扑
> - 运行时数据库（`data/`，含代理密码与私钥）与部署目录产物
>
> 配置只通过 Web 控制台 / Admin API 写入本地数据库；敏感文件仅存在于部署环境或本地
> 归档目录。`.gitignore` 已覆盖 `data/`、`archive/`、`config.yaml`、身份与证书文件、
> `scripts/.env`、`scripts/signing.key`、本地临时工具目录等路径。

---

## 核心能力

- **代理协议**
  - 出站：DIRECT / SOCKS5 / Trojan / h_tunnel / VLESS（含 REALITY）/ AnyTLS / Hysteria2 /
    Shadowsocks / SSH / HTTP。
  - 入站：SOCKS5 / Trojan / h_tunnel / HTTP / HTTPS / Direct / Reverse，及按 mapping 的入口。
- **规则与调度**：`DOMAIN-SUFFIX` / `IP-CIDR` / `MATCH` 规则（可带 `#MAPPING` 限定）；
  `select` / `load-balance` / `best` / `fallback` 代理组；订阅拉取、按组正则过滤、健康检查
  （EWMA 延迟/抖动/成功率，best 带容差滞回）。
- **订阅**：支持 Clash YAML 与 URI 列表；订阅可携带 `dns.proxy-server-nameserver`，用于
  **按订阅隔离**地解析代理服务器域名（DoH / 普通 DNS，失败回退系统解析），避免公共 DNS
  返回被污染/被墙地址。
- **Mesh / P2P**
  - 节点以 `nodeID` 组网；身份由 PKI 签发（leaf + 可选中间 CA），roster 授权节点与路由声明。
  - gossip 传播直连邻居、链路质量（srtt / loss / TCP 重传 / cost）与路由；支持静态路由、
    静态域名路由与节点自主声明（受 policy 校验）。
  - P2P 会话可跑在 direct TCP、Trojan、h_tunnel（HTTP 长轮询 / WebSocket）等载体上；
    支持 UDP direct leg（`p2p-udp`）、多 lane、流亲和与有界队列。
  - **E2E 数据面**：节点间数据包按链路做 AEAD 封装与重放保护，内层 MTU / 分片由封装层处理；
    IPIP 仅作为握手引导/兼容回退，不作为常态数据面。
- **TUN / 旁路网关**：Linux / Windows / macOS；旁路网关、DHCP、DNS 劫持与 Fake-IP；
  Linux 动态 `tunN` 与 fd 生命周期管理；运行期健康循环。
- **管理面**：Web 控制台（mTLS 或密码）、Admin API、内置 SSH（`<nodeid>.phn:22`）、
  内置 console（`<nodeid>.phn:443`，进程内直通且始终要求认证）。
- **升级**：Ed25519 签名 `.pkg` 上传 → 激活 → watchdog 自替换 → 版本校验；失败自动回滚。

---

## 快速开始

```bash
# 构建当前平台的可执行文件
go build -o phaethon .

# 首次运行（交互式终端会初始化 admin 端口/认证/mesh node-id；非交互用默认值）
./phaethon
```

配置全部持久化在 `data/phaethon.db`（**没有 YAML 配置文件**）。初始化后：

- Web 控制台：`http(s)://<host>:<admin-port>`（默认 `39999`；生产建议启用认证或 mTLS）
- Mesh 内置 console：`https://<nodeid>.phn:443`
- Mesh 内置 SSH：`ssh <nodeid>.phn`

打包与发布使用脚本：

```bash
bash scripts/build-pkg.sh <linux|windows|windows7|darwin> amd64
# 或
bash scripts/build-all.sh
```

Windows 7 目标需要兼容工具链，脚本从环境变量 `GO_LEGACY_WIN7` 读取。

更完整的入门说明见 `docs/`（`docs/specs/`、`docs/plans/`、`docs/runbooks/`）。

---

## 架构概览

```
入站 (socks5/trojan/h_tunnel/http/https/direct/reverse)
        │
        ▼
  规则匹配 + 代理组/订阅 ──► 出站拨号（链式代理 / DIRECT / SSH / 反向）
        │
        ├──► TUN / 旁路网关（DHCP、DNS 劫持、Fake-IP）
        │
        └──► Mesh / P2P（nodeID 身份、gossip、选路、E2E 数据面、lane）
                    │
                    └──► 载体：direct TCP / Trojan / h_tunnel HTTP / WS / UDP direct leg
```

| 目录 | 职责 |
|---|---|
| `admin/` | Web 控制台、Admin API、mTLS、订阅/代理组、包上传/激活、onboarding |
| `handler/` | 入站连接分发、内置 SSH / console、本地 mesh 服务判定 |
| `mesh/` | 拓扑、路由选择、DNS/Fake-IP、TUN 网络栈、链路质量、E2E 握手 |
| `p2p/` | P2P 会话、DRR/流队列、lane/stripe、UDP leg、载体重连 |
| `frame/` | 帧协议、载体内核 backlog/pacing、加密、TCP_INFO 统计 |
| `tun/` | Linux/Windows/macOS TUN 引擎、路由/iptables/DHCP/健康循环 |
| `identity/` | 节点身份 PKI、roster、policy（路由/域名声明授权） |
| `server/`、`dialer/`、`reverse/` | 入站服务器、出站拨号、反向连接 |
| `pkg/upgrade/`、`pkg/signing/` | 自替换升级、签名包 |
| `config/`、`db/` | 配置模型、规则匹配、嵌入式数据库 |

---

## Mesh / P2P

- **地址计划**（每节点一个 subnet，可配置）：
  `.1` VIP（mesh 路由/NAT 源）、`.2` hostIP（TUN）、`.3` GIP（netstack/DNS）、
  `.4` EIP、`.9` 控制台 LIP（console/E2E 握手目标）、`.10+` Fake-IP 池。
  `<nodeid>.phn` 由本机按 gossip 拓扑**直接解析为目标节点的 LIP**，不分配 Fake-IP、
  不向目标节点查询；目标离线（无路由）时连接被明确拒绝。
- **身份与授权**：节点证书由 CA 签发（支持中间 CA 与轮换）；roster 决定哪些节点可入网；
  policy 校验节点声明的前缀 / subnet / 域名后缀路由。证书与私钥只保存在部署环境。
- **拓扑与选路**：gossip 传播邻居与链路质量；路由按代价选择；支持静态与动态路由；
  多 owner 的域名/前缀路由按质量加权选择。
- **E2E 数据面**：按链路 AEAD 封装、重放窗口、内层 MTU/分片；P2P 会话复用已配置的代理
  载体；UDP leg 复用所属链路凭据，不做全局共享密钥。
- **多 lane**：按内层 5 元组流亲和，避免同一流跨路径重排；lane 队列有界，primary 使用
  独立写协程，丢包恢复不阻塞健康 lane。
- **可观测性**：控制台展示 srtt / loss / TCP retrans / cost、leg 计数与 lane/qdepth 诊断；
  代理组展示 EWMA 延迟、抖动与成功率（含 lastError）。

设计文档：

- `docs/plans/mesh-full-topology-design.md`
- `docs/plans/mesh-multilink-stripe-design.md`
- `docs/plans/p2p-architecture-decision.md`
- `docs/specs/protocol_spec.md`

---

## TUN / 旁路网关

- **设备命名**：Linux 内核分配 `tunN`；Windows 使用 Wintun 适配器；macOS 使用 `utunN`。
- **生命周期**：Linux/macOS 由 fd 生命周期控制（`Close` 即销毁）；fd 设 `CLOEXEC`，
  不会被内置 SSH/子进程继承，避免残留接口与路由错位。
- **旁路网关**：可选 bypass gateway，配合 DHCP 与 DNS 劫持；启动自检恢复 FORWARD 规则；
  路由使用 `RouteReplace`，异常重启不会因 `file exists` 失败。
- **健康循环**：运行期检测 TUN 被外部删除/降级，按 operator intent 恢复；TUN 失败时
  mesh 保持运行。

---

## 管理面 / 内置 SSH / 自升级

- **Web 控制台**：本机监听默认 `0.0.0.0:39999`；mesh 内置 console 为
  `https://<nodeid>.phn:443`（仅控制台 LIP 提供，进程内直通，始终要求认证）。
  其他端口经 mesh 域名访问时走本机 OS 监听，行为与本地访问一致。支持 mTLS 或用户名/密码。
- **内置 SSH**：`<nodeid>.phn:22`（同样只在 LIP 上暴露）；支持公钥认证与可配置 shell；
  Windows 交互式 shell 走 ConPTY（不可用回退随包 winpty），统一 UTF-8，不向会话注入 chcp。
- **一键入网 / onboarding**：控制台可签发 onboarding bundle（二进制 + 身份 + roster/policy
  + 默认订阅），新节点在冷启动下用一条命令安装并接入，无需手工拷贝私钥。
- **订阅发布**：控制台可发布 `/sub/...` 订阅给标准客户端；发布内容不包含节点私钥。
- **自升级**：上传签名 `.pkg` → 激活；watchdog 轮询请求，校验签名/平台后暂存 `.new`，
  停止 worker，`exe→.old`、`.new→exe`，重启并校验版本；失败回滚 `.old`。

---

## 配置

所有配置存放在 `data/phaethon.db`，通过 Web 控制台或 Admin API 修改，保存后生效。
字段结构见 `docs/specs/config_spec.md`。

规则示例：

```
DOMAIN-SUFFIX,example.com,ProxyGroup
IP-CIDR,10.0.0.0/8,DIRECT
MATCH,DIRECT
```

规则可带 `#MAPPING_NAME` 限定到特定入站 mapping；目标可以是具体 proxy、proxy-group，
或内置 `DIRECT` / `REJECT`。

订阅中的 `dns.proxy-server-nameserver` 只作用于该订阅自己的节点（按订阅隔离），
不会跨订阅共享解析器。

---

## 构建与版本

```bash
# 单平台签名包
bash scripts/build-pkg.sh linux amd64
bash scripts/build-pkg.sh windows amd64
bash scripts/build-pkg.sh windows7 amd64   # 需要 GO_LEGACY_WIN7
bash scripts/build-pkg.sh darwin amd64

# 全平台
bash scripts/build-all.sh
```

- 版本号：`git describe --tags --match 'v*' --always --dirty`。
- 发布包使用 Ed25519 签名，验签公钥内置（支持多公钥轮换）。
- 升级状态：`GET /api/packages/pin` 返回 `current/requested/status/lastError`；
  `DELETE` 取消尚未开始的升级请求。

---

## 文档索引

| 目录 | 内容 |
|---|---|
| `docs/specs/` | 配置、协议、核心、TUN、反向连接等规格 |
| `docs/plans/` | 架构与专题设计（mesh、身份/roster/E2E、订阅、升级等） |
| `docs/issues/` | 问题定位与修复记录 |
| `docs/runbooks/` | 部署与运维手册（不含敏感信息） |
| `docs/tasks/` | 实施任务与状态 |
| `docs/index.md` | 文档导航 |

---

## 安全与运维

- 敏感信息只通过控制台/Admin API 写入本地数据库；不要提交证书、私钥、roster/policy、
  密码或真实地址/拓扑。
- `data/`、`archive/`、身份与证书文件、`scripts/.env`、`scripts/signing.key` 已忽略；
  本地临时脚本请放 `tools/_scratch/`（已忽略，且 Go 的 `./...` 会跳过）。
- 生产建议启用 Admin mTLS 与认证；节点身份按 roster 收紧；定期轮换 CA/roster，
  轮换期间新旧并存、收敛后再收紧。
- 部署注意事项见 `docs/runbooks/`；发现安全问题请通过内部渠道反馈，不要在公开 issue
  中贴出敏感信息。

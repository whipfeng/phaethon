# 中间 CA 与一键入网 设计

> 版本: 0.2.0
> 日期: 2026-12-13
> 状态: APPROVED（3 项已定）
> 目标版本: v82

## 1. 目标与边界

- 根 CA 私钥离线；在线签发机只持有受限中间 CA。
- 新节点一条命令完成：取包 → 解密 → 校验 → 落 `identity/` → 重启。
- 不改变数据面、路由、roster 语义；旧 CA 永不信任。
- 不做常驻新服务，分发复用现有 `/sub` 面。

## 2. CA 层次与信任模型

```
根 CA（离线封存，现有新根 32:C8:7D:C0:...）
├─ node-issuing 中间（在线签发机）——只签节点 leaf
└─ message-signing 中间（在线签发机）——只签 roster / policy
```

节点侧产物：

| 文件 | 内容 | 作用 |
|---|---|---|
| `identity/ca.crt` | 根证书（单张） | 链信任锚 |
| `identity/node.crt` | leaf + node-issuing 中间（多段 PEM） | 节点身份链 |
| `identity/node.key` | 节点私钥 | 不变 |
| `identity/roster-ca.crt` | message-signing 中间 | 消息验签锚 |

验证规则：

- leaf：`Verify(Roots=ca.crt, Intermediates=node.crt[1:])`，CN 必须等于 nodeID。
- roster/policy：用 `roster-ca.crt` 直接 ECDSA 验签（现有逻辑）。
- roster 仍绑定 `nodeID ↔ leaf 指纹`；中间 CA 不替代授权层。
- 角色隔离：两把中间私钥不同，node-issuing 失陷签不出 roster，message 失陷签不出 leaf。
- 信任锚说明：leaf 链锚是根；roster/policy 的锚是钉住的 message 中间。RFC 5280 允许任意
  CA 证书作为 trust anchor，锚不必是根，这是“作用域化信任锚”的标准做法。
- EKU：node-issuing `pathlen:0` + serverAuth/clientAuth；message-signing `pathlen:0` + 专用 OID。

不采用的方案：

- 只信根、裸链验消息：roster 线格式里没有 signer 证书，无法做链验证与 EKU 判定；
  若坚持“只信根”，需把 signer 证书放进签名负载并全网连动灰度，本版不做。
- 证书里写 ca 指纹：证书标准里没有这种字段；信任来自本地锚。

## 3. PKI 代码改动

- `identity.Parse`：验证 leaf 时补 `Intermediates=chain[1:]`（当前只传 Roots，加中间链会失败）。
- `identity.Load`：不改，已支持 `roster-ca.crt`。
- p2p / console 校验：不改，已构建 intermediates。
- `tools/ca-issue`：
  - `intermediate create --role node-issuing|message-signing`
  - `issue --issuer node-issuing`
  - `roster|policy --signer message-signing`
- `tools/onboarding-bundle`：`node.crt` 链自动入包；`roster-ca.crt` 已自动入包；`ca.crt` 只放根。

兼容与迁移：

- 现有 root 直签 leaf 继续有效；`ca.crt`（根）不变，不需要全网换信任锚或重启。
- 新节点走“根 → 中间 → leaf”，服务端在握手链里带中间。
- 消息签名切换顺序：先给全网推 `roster-ca.crt`（可先放 `[message 中间, 根]` 双证书）→ 重启 → 再改用 message 中间签 roster/policy；收敛后再把文件收紧为只含 message 中间。

## 4. 一键入网

### 4.1 分发面

- 复用现有 `/sub/*` 公网面（已在免认证白名单），新增 `pho_` token 分派，不影响 `phs_` 订阅。
- token 记录只存在于 holder 节点 DB；包只存 holder 节点 `data/onboarding/`（0600，加密态）。
- 任意入口：入口从 token 解析 holder nodeID，经现有 mesh mTLS 控制台客户端反代到 holder；
  只允许 `GET` 与固定文件名，不变成开放代理。

token 格式：`pho_<holderNodeID>~<secret>`（nodeID 字符集不含 `~`）。holder 段只是路由提示，
不参与安全判断；secret 为 32 字节随机数，库中只存 SHA-256(secret)。

### 4.2 公开端点

固定路径（与 token 无关，静态）：

- `GET /sub/install.ps1` / `GET /sub/install.sh`：安装脚本**编译进二进制**，不含 token、入口 URL、证书指纹等任何一次性数据。
  其 SHA-256 由带外安装命令携带，入口因此只是不可信镜像。

token 路径 `GET /sub/<pho_token>/<file>`，file 仅限：

- `ca.crt`：holder 的根证书（PEM），客户端与 `--ca-sha256` 对齐后作为入口 TLS 的带外信任锚。
- `manifest.json`：node_id、bundle{name,sha256,size}、ca_sha256、binary{name,os,arch,version,sha256,size,meta_base64,signature_base64}、expires_at。
- `bundle.enc`：加密 identity 包。
- `<binary 文件名>`（Windows `phaethon.exe`，其它 `phaethon`）：从签名 `.pkg` 的 `binary` 成员流式取出。
- `assets/<name>`：从同一 `.pkg` 的白名单资产成员流式取出（`winpty.dll`、`winpty-agent.exe`）。

统一规则：未知/过期/禁用一律 404；按 token 限流；`no-store`。
非 holder 入口对 `ca.crt`/`manifest.json`/`bundle.enc`/二进制/资产经 mesh 反代到 holder；静态安装脚本各入口本地直出。

信任锚只来自带外下发的安装命令：命令内嵌 `script_sha256`、`binary_sha256` 与 `ca_sha256`，
脚本安装前先校验自身的哈希、再校验二进制的哈希；随后 `onboard` 用运行中的自身字节 + 已签名 `meta` 自证。
脚本与二进制下载不依赖系统根（入口常是私网 CA、无 SAN 的 mesh 节点证书），
TLS 只负责传输，内容正确性由哈希保证；入口被换成恶意脚本/二进制都会在校验处失败。

二进制与资产**不单独落盘**：`/sub` 在请求时按 token 的 OS/Arch/版本钉子解析最新已发布签名 `.pkg`，
`manifest.json` 的二进制段与随后的成员下载都取自同一个 `.pkg`；资产清单只信任已验签的 `meta.Assets`，不信任入口提供的 manifest 列表。

### 4.3 管理 API（mTLS）

- `POST /api/onboarding/bundles`：上传加密包（multipart，带 node_id）→ 按 sha256 落盘。
- `POST /api/onboarding-tokens`：签发 token（绑定 node_id、bundle、ca_sha256；必填 `binary_os`+`binary_arch`，
  可选 `binary_version` 钉子，空 = 最新已发布版本；默认 1h，最大 7d）。创建时即校验存在匹配的已发布签名包。
- `POST /api/onboarding-tokens/<name>/rotate|revoke`，`GET` 列表。

不再提供独立的原始二进制上传接口：二进制只来自 `data/packages` 中经签名校验的 `.pkg`，避免出现
“签名包之外的第二套未签名二进制来源”。

### 4.4 客户端

安装命令由带外渠道（控制台 / OS SSH）给出，形如：

```
# Windows
$s='https://<entry>'; $t='pho_<holder>~<secret>'; $h='<script_sha256>'; $e='<binary_sha256>'; $c='<ca_sha256>'; ...
# Unix
s='https://<entry>'; t='pho_...'; h='<script_sha256>'; e='<binary_sha256>'; c='<ca_sha256>'; ...
```

命令下载静态脚本并校验 `script_sha256`，再以 `--server/--token/--exe-sha256/--ca-sha256` 调用脚本；
脚本下载二进制并校验 `binary_sha256` 后执行 `phaethon onboard --server <url> --token <pho_...> --ca-sha256 <hex> [--workdir <dir>] [--no-restart]`。
两次下载都用跳过系统校验的 TLS + 带外哈希（PowerShell 5.1 的 TLS 线程不支持 scriptblock 回调，统一用 `Add-Type` 静态方法）。

`onboard` 的 TLS 采用双信任锚，任一条通过即接受入口：

1. 系统根 + 主机名标准校验（公网入口，如经 nginx 反代的域名）。
2. 系统根不通过时，先以跳过校验的 TLS 取 `/sub/<token>/ca.crt`（内容由 `--ca-sha256` 锚定），
   再按该 CA 验链、不做主机名匹配（mesh 节点证书 CN=nodeID、无 SAN，入口是可互换镜像）。

manifest 的 `ca_sha256` 若存在必须与 `--ca-sha256` 一致；解包后 `identity/ca.crt` 再与 manifest 指纹对齐一次。

1. 拉 `manifest.json`，校验字段与过期。
2. 二进制自证：读取**当前正在运行的可执行文件**，要求其 sha256/size 等于 manifest `binary`；
   用自身字节 + `binary.meta_base64` 重算 `sha256(binary||meta)`，用内置 `signing.PublicKeys` 校验
   `binary.signature_base64`。任一处不符即失败（引导脚本安装的二进制与 pkg 必须逐字节一致）。
3. 从**已验签的 meta** 取资产清单，下载 `meta.Assets`（如 `winpty.dll`），逐个校验 sha256/size 后暂存内存。
4. 下载 `bundle.enc`，校验 sha256/size。
5. 口令交互输入（不回显、不走命令行/URL），也支持 stdin。
6. OpenSSL 兼容解密：`Salted__` + PBKDF2-HMAC-SHA256(200k) + AES-256-CBC + 严格 PKCS#7。
7. 安全解压：拒绝绝对路径、`..`、盘符、反斜杠、符号链接；限制条目数与总大小；校验 `SHA256SUMS`。
8. 校验：`identity.Load`、`LoadRosterFile`、`LoadPolicyFile`；CN == token node_id；
   `ca.crt` 单张且 DER sha256 == manifest `ca_sha256`；活跃目录不得残留旧 CA。
9. 原子安装：`identity` → `identity.bak-<时间戳>`，新目录改名就位；失败恢复旧目录。
10. 安装资产（如 `winpty.dll`）到可执行文件旁，采用临时文件 + rename 原子替换。
11. 收尾（除非 `--no-restart`）：探测该工作目录的实例锁——
   - 已有实例在跑：写 `data/state/restart-request`，由 watchdog 重启加载新身份；
   - 首次安装（无实例）：直接以脱离父进程的方式拉起服务（Windows `CREATE_NEW_PROCESS_GROUP`，
     Unix `setsid`），输出落到 `data/logs/phaethon.out`。否则一键安装只会落地文件而不会运行。

### 4.5 watchdog

监控循环增加 2 秒轮询：发现 `data/state/restart-request` → 消费文件 → 复用现有
`restartChild` 重启 worker，并写审计日志。该路径只用于“已有实例”的原地换身份；
首装由 §4.4 步骤 8 直接拉起进程。

### 4.6 冷启动分发（仅 OS 通道）

新机器还没入网，`.phn` 不可达，因此**不走公网入口、不需要公网 CA 证书、不跳过校验**：

- 由一台 OS 可达节点（如 ms9）在 OS 地址（公网/LAN IP + admin 端口）上提供一次性随机路径。
- 下发的安装命令由带外渠道（OS SSH / 控制台）给出，内嵌 `URL + sha256 + 根证书指纹`。
- 客户端用内嵌 sha256 校验 `bundle.enc` 与二进制，用内嵌根指纹校验 `ca.crt`。
- 传输即使明文也不泄密（bundle 口令加密），完整性由带外 sha256 保证。
- 安装完成、节点入网后，后续更新统一走 `https://<node>.phn`。

## 5. 安全边界

- 服务端拿不到口令，解不开包；token 是 bearer 凭证，短过期、装完吊销。
- 入口能看到 token 与密文，看不到口令与明文私钥。
- 二进制只来自已签名 `.pkg`；`phaethon onboard` 自证运行中的可执行文件哈希与 pkg 签名，
  链路换包/本地自制二进制都会在安装前失败。
- 私钥、CA、roster/policy、加密包均不入 git；沿用现有敏感物料门禁。
- 旧 CA 不进入任何新包；活跃 `identity/` 只允许新链。

## 6. 发布顺序

1. 代码 + 单测，构建 v82（四平台）。
2. 灰度：vm + ylaio，验证启动、握手链、`/api/mesh` 正常。
3. 可控 8 节点；验证后 desk 3 节点；最后剩余节点。
4. 全网通过后：推 message 中间信任文件 → 收紧 roster/policy 签名角色 → 根私钥离线。
5. 任一层异常立即回退该层版本与 `identity/` 备份；不回退到旧 CA。

## 7. 测试

- leaf→中间→根链验证；缺中间必须失败。
- roster/policy 由 message 中间签、由 node-issuing 中间签必须失败。
- roster 指纹与 leaf 不匹配必须拒绝。
- token：404 不可区分、过期、限流、吊销即时生效。
- 解密：openssl 互操作向量、错误口令、截断、坏 PKCS#7。
- 解压：路径穿越、盘符、软链、超限。
- 安装：原子替换、失败恢复、旧 CA 残留检查。
- restart-request：watchdog 真实重启一次。

## 8. 已拍板

1. roster/policy 签名：离线根 + 双中间（node-issuing / message-signing）；leaf 链锚根，
   roster/policy 锚钉住的 message 中间。根私钥离线。
2. 冷启动分发：只走 OS 通道（OS 可达节点一次性随机路径），命令内 pin sha256 与根指纹；
   不上公网入口、不需要公网 CA、不跳过校验。
3. token：`pho_<holderNodeID>~<secret>`；holder 段仅路由提示，holder 查库验 secret/TTL/吊销。

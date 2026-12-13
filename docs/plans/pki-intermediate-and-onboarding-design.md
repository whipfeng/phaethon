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

`GET /sub/<pho_token>/<file>`，file 仅限：

- `manifest.json`：node_id、bundle{name,sha256,size}、ca_sha256、可选 binary{os,arch,version,sha256,size}、expires_at。
- `bootstrap.ps1` / `bootstrap.sh`：**由当前入口节点生成**（客户端 pin 的是入口证书），内嵌入口 URL、token、入口证书指纹。
- `bundle.enc`：加密 identity 包。
- `phaethon.exe`：token 引用的二进制（可选）。

统一规则：未知/过期/禁用一律 404；按 token 限流；`no-store`。
非 holder 入口对 `manifest.json`/`bundle.enc`/二进制经 mesh 反代到 holder；引导脚本在入口本地生成，
用入口自己的证书指纹，避免“脚本 pin holder 证书、客户端却连入口”的必然失败。

### 4.3 管理 API（mTLS）

- `POST /api/onboarding/bundles`：上传加密包（multipart，带 node_id）→ 按 sha256 落盘。
- `POST /api/onboarding/binaries`：上传原始二进制（os/arch/version）→ 按 sha256 落盘。
- `POST /api/onboarding-tokens`：签发 token（绑定 node_id、bundle、ca_sha256、可选 binary，默认 1h，最大 7d）。
- `POST /api/onboarding-tokens/<name>/rotate|revoke`，`GET` 列表。

### 4.4 客户端

`phaethon onboard --server <url> --token <pho_...> --server-fingerprint <sha256hex> [--workdir <dir>] [--no-restart]`

1. 拉 `manifest.json`，校验字段与过期。
2. 下载 `bundle.enc`，校验 sha256/size。
3. 口令交互输入（不回显、不走命令行/URL），也支持 stdin。
4. OpenSSL 兼容解密：`Salted__` + PBKDF2-HMAC-SHA256(200k) + AES-256-CBC + 严格 PKCS#7。
5. 安全解压：拒绝绝对路径、`..`、盘符、反斜杠、符号链接；限制条目数与总大小；校验 `SHA256SUMS`。
6. 校验：`identity.Load`、`LoadRosterFile`、`LoadPolicyFile`；CN == token node_id；
   `ca.crt` 单张且 DER sha256 == manifest `ca_sha256`；活跃目录不得残留旧 CA。
7. 原子安装：`identity` → `identity.bak-<时间戳>`，新目录改名就位；失败恢复旧目录。
8. 写 `data/state/restart-request`（除非 `--no-restart`）。

### 4.5 watchdog

监控循环增加 2 秒轮询：发现 `data/state/restart-request` → 消费文件 → 复用现有
`restartChild` 重启 worker，并写审计日志。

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

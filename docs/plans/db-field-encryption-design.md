# 数据库敏感字段静态加密设计（字段级、密钥外置）

**状态**: 已评审确认实施
**日期**: 2027-01-01
**范围**: `db/` 存储层、启动流程、离线工具兼容

## 1. 背景与目标

bbolt 数据库（`data/<app>.db`）当前以明文保存代理密码、token、私钥等凭据。
数据库文件一旦被单独拷贝（备份、镜像、误提交），凭据直接泄露。

目标：

1. 敏感字段落盘加密，非敏感字段保持明文可读、可排查。
2. 业务代码无感知：所有读取路径返回明文，不修改 bbolt 引擎与业务结构体。
3. 密钥与数据库文件分离，不进 `data/`、备份、升级包、仓库。
4. 兼容存量明文库，可单版本直接启用；启用后不可回退到不认识密文的旧版本。
5. 迁移后清除文件内旧明文页残留。

非目标：

- 不防范宿主机 root/管理员被完全攻陷（威胁模型与文件权限、磁盘加密一致）。
- 不做整库加密、不替换 bbolt 引擎（bbolt 不支持内建加密且依赖 mmap）。
- 不做全链路/传输层加密改造（同步/发布协议在内存中操作明文，不改变）。
- 本期不做密钥信封（KEK/DEK）与自动轮换，但格式预留版本前缀与 KID。

## 2. 威胁模型

防护对象：数据库文件被单独拷贝/外泄（备份、磁盘镜像、误提交、支持工单附件等）。
不防护：宿主被拿到 root/Administrator 权限后读取密钥与内存明文。

因此硬前提：**密钥不得与数据库文件放在同一个会被一起拷贝的目录/备份/镜像包内**。

## 3. 方案

### 3.1 密钥

- 长度 32 字节（AES-256），支持 64 位 hex 或标准/URL-safe base64 编码文本。
- 加载顺序：
  1. 环境变量 `PHAETHON_DB_KEY`
  2. 环境变量 `PHAETHON_DB_KEY_FILE` 指定的文件（显式指定但不存在/无效 → 启动失败）
  3. 平台默认文件（不存在 → 明文模式）：
     - Unix/macOS: 用户配置目录 `phaethon/db.key`（Linux `~/.config/phaethon/db.key`，macOS `~/Library/Application Support/phaethon/db.key`，受 `XDG_CONFIG_HOME` 影响）
     - Windows: `%ProgramData%\phaethon\db.key`（回退 `C:\ProgramData\phaethon\db.key`）
- 应用只要求密钥文件可读，**不做文件/目录权限位检查**：权限与 ACL 由部署侧负责。
  拿到密钥即可解密库，这是本方案的威胁模型边界（应用层加密不防宿主权限/密钥泄露）。
- 密钥文件由部署侧生成与保管，例如 Linux：`mkdir -p ~/.config/phaethon && openssl rand -base64 32 > ~/.config/phaethon/db.key && chmod 600 ...`。

### 3.2 算法与格式

- AES-256-GCM，每条值独立随机 12 字节 nonce。
- 编码：`phnenc:v1:<base64(nonce || ciphertext || tag)>`。
- 落盘仍是同名字符串字段，值变为密文；无前缀的值按明文读取（存量兼容）。
- AAD 绑定 `bucket + "\x00" + recordKey + "\x00" + fieldPath`，防止跨记录/跨字段搬运密文。
- 空字符串不加密；已是密文的值再次加密为幂等跳过（跳过写入）。
- 内存中明文，落盘/出盘在 `db/` 序列化边界统一转换。

### 3.3 加密字段白名单（按 bucket）

| bucket | 加密字段（JSON key，大小写不敏感） |
|---|---|
| `admin-config` | `token` `username` `password` |
| `proxies` | `username` `password` `private-key` `private-key-passphrase` `uuid` `url` `health-check-url`，以及 `ws-opts.headers.*` 全部值 |
| `proxy-groups` | `health-check-url` |
| `subscriptions` | `url` |
| `subscription-nodes` | 同 `proxies`（嵌套在 `proxies` map 内） |
| `mappings` | `username` `password` |
| `reverse-configs` | `registry-user` `registry-password` `listener-user` `listener-password` |
| `publish-tokens` | `username` `password` `url` |
| `bindings` | `identity` |
| `webhooks` | `url` `secret` `token` `password` `username` |
| `certificates` | `private-key` `key` `password` `token` `secret` |

特殊原始值（非 JSON 字段/字节型）：

| bucket / key | 形式 |
|---|---|
| `peer-tokens` | 整个 value（原始 token 字节），带前缀密文 |
| `runtime-state` / `session-secret`、`tls-key` | JSON 字符串（`[]byte` 的 base64 兼容格式），带前缀密文 |
| `ssh` / `host_ed25519` | JSON 字符串（PEM 私钥的 base64 兼容格式），带前缀密文 |

不加密：`tls-cert`（公开证书）、SSH 公钥、API key/发布/入网 token 的 SHA-256 哈希与明文前缀、
FakeIP、规则、代理组、解析器、版本/审计/任务等无凭据数据。

### 3.4 元数据与校验

新 bucket `crypto-meta`，key `meta`，JSON：

```json
{"version":1,"kid":"<sha256(key) 前 8 字节 hex>","check":"phnenc:v1:...","compacted":false}
```

- `check` 为固定校验串的密文，用于验证密钥可用。
- 启动时：
  - 无 key 且无 meta → 明文模式（兼容旧库）。
  - 有 key 且无 meta → 写入 meta，进入加密模式。
  - 有 meta 且无 key → 启动失败（明确报错，避免带着读不懂的库运行）。
  - 有 meta 且有 key → 校验 KID 并解 `check`，失败（密钥不匹配/损坏）→ 启动失败。
- 错误密钥/密文认证失败时读取返回明确错误（包含 bucket/key/path），不静默当明文。

### 3.5 迁移与清理（单版本启用）

不要求先发一个“兼容但不加密”的版本。带加密能力的版本天然兼容明文：

- 读取：明文、密文都接受。
- 写入：有 key 即写密文，无 key 保持旧行为写明文。
- 混跑：节点间同步/发布传的是内存明文；旧节点收到后写回明文，新节点仍可读。
- 约束：启用加密后不可回退到不认识密文的旧版本（旧版会把密文字符串当凭据值用）。

首次携带 key 启动时，主流程在 `db.Init` 之后、业务启动之前调用
`db.EnsureEncryptedAtRest()`：

1. 单事务重写所有白名单 bucket 中仍是明文的敏感字段（幂等）。
2. 同步迁移 `peer-tokens`、`runtime-state` 秘密键、`ssh` host key 的存量明文。
3. 关闭 DB → `bolt.Compact` 生成临时文件 → 原子替换 → 重新打开。
   目的：bbolt 不擦除已释放页，不压缩则旧明文仍残留在文件里。
4. 成功后置 `crypto-meta.compacted=true`；之后启动不再压缩。
5. 压缩失败：日志告警，保持 `compacted=false`，下次启动重试；重加密本身已生效。

迁移成功后首次启动不再次迁移；后续新写入由 `Put` 层直接加密。

### 3.6 实现落点

- 新增 `db/crypto.go`（密钥加载、加解密、策略遍历、原文/字节秘密读写、迁移与压缩）。
- 新增平台差异文件 `db/crypto_key_unix.go` / `db/crypto_key_windows.go`（默认密钥路径与权限检查）。
- 接入序列化边界：`db.Put/Get/ForEach`、`getTx/listTx`、`putJSON`、`readScalarInto`、
  `GetRawKeyValue/PutRawKeyValue`（debug API 读写同样走加解密）。
- 专用访问器：`peertoken.go`（原始字节）、`runtime_state_extended.go`（session-secret/tls-key）、
  `ssh.go`（host key）。
- `main.go` 在 `db.Init` 后调用 `db.EnsureEncryptedAtRest()`。
- 离线 tools：经 `db.Init` 的工具自动加载同一密钥（env/文件）并透明解密；
  直接 `bolt.Open` 的工具看到的是密文，属预期。无 key 打开已加密库会失败并明确报错。

### 3.7 测试

- 密钥解析（hex/base64/长度错误）、缺失/错误密钥启动失败、元数据校验。
- 明文模式行为不变（落盘仍明文）。
- 加密模式：白名单字段落盘无明文，读回明文一致；嵌套结构（发布条目、订阅节点池）生效；
  非敏感字段保持明文；原始字节秘密（peer token、session secret、tls-key、ssh host key）往返一致。
- 旧明文库 → 带 key 启动：可读、迁移后文件内无明文残留、二次启动无操作。
- AAD 绑定：密文跨记录搬运解密失败。
- 幂等：重复加密不二次包装。
- 全量 `go test ./db`。

## 4. 风险与运维

- 密钥丢失 → 已加密字段不可恢复：备份密钥与数据库分开保管，密钥按节点独立生成或统一管理。
- 密钥与库同包泄露 → 加密失效：部署纪律要求密钥不进备份/升级包/仓库。
- 密钥文件放在 dataDir 之外即可（不得与 DB 同目录/同备份/同镜像打包）；不依赖路径隐藏或应用内权限检查。
- 启用后回滚旧版本 → 凭据字段不可用：启用前确认版本满足要求，启用后禁止回退到旧二进制。
- 压缩期间需要约 2 倍 DB 的临时磁盘空间；失败自动重试，不影响服务启动（已重加密生效）。

## 5. 讨论结论与决策记录（2027-01-01，后续不再重复评估）

### 5.1 威胁模型边界（已定论）
- 应用层字段加密只防 **DB 文件/备份/磁盘镜像离线泄露**；不防运行期节点被完全控制
  （拿到节点全部文件、身份私钥、可联网），因为节点运行期必然要解密持有明文。
- 拿到密钥即可解密数据库，这是本方案公认边界；应用不做密钥文件/目录权限位检查，
  只要求自身可读，权限/ACL 由部署侧负责。
- 节点“全部信息”泄露时（含密钥文件或节点身份+网络），本地密钥文件、OS 密钥库、
  Vault/KMS 均无法阻止解密（Vault/KMS 同样可被以节点身份调用）；除非放弃本地解密、
  改用 HSM/TEE/远程加密等更重基础设施，收益有限，不在本期范围。

### 5.2 密钥载体选型（已定论）
- **当前主方案：每节点独立 32 字节密钥文件**，放 dataDir 之外：
  - Unix/macOS 默认：用户配置目录 `phaethon/db.key`（Linux `~/.config`，macOS
    `~/Library/Application Support`）；Windows 默认：`%ProgramData%\phaethon\db.key`；
  - 支持 `PHAETHON_DB_KEY` / `PHAETHON_DB_KEY_FILE` 显式覆盖；
  - 密钥不得进 dataDir、备份、升级包、仓库；需离线保管恢复密钥。
- **OS 密钥库/Vault/KMS 仅作为可选增强，不替代主方案**：
  - Windows DPAPI（Machine scope）适合后台进程（非交互、抗二进制替换），可作为后续增强；
  - macOS Keychain 对后台自启 + 未签名自升级二进制存在解锁/ACL 弹窗限制，不作为默认；
  - Linux 无通用 headless 密钥库（Secret Service 依赖桌面会话；systemd LoadCredential
    不适用于 OpenRC/nohup；TPM2 非普遍可用且绑定启动状态）；
  - Vault/KMS 需要额外高可用基础设施与 bootstrap 凭据，且不能防节点全部信息泄露；
    其价值主要是集中轮换/吊销/审计、避免密钥落盘、云 KMS 防拷盘异机解密，未来有环境时
    可作为 `key provider` 扩展接入，存储格式（KID + 版本前缀）已预留。
- **不通过 gossip / roster 分发数据库密钥（已否决）**：
  - 全网节点都会持有明文，转发节点内存/日志/调试接口均可能带出；roster 本身是可拷贝文件；
  - 节点启动先要开加密 DB，与“启动后加入 mesh 再拿 key”存在顺序死锁；
  - 单节点失陷即泄露全网 key，轮换无法按节点吊销；
  - “需要调试源码才能拿到”属于混淆，不是安全边界。
  - 若未来要免手工配置，正确方向是每节点独立密钥用节点身份公钥包裹（明文只进内存，
    可单节点吊销）或接入 Vault/KMS，而不是明文广播。

### 5.3 启用与回退约束（已定论）
- 启用加密后禁止回退到不支持密文的旧二进制；混跑期同步/发布仍传明文，旧节点可写回明文，
  新节点可读，无需分两阶段发版。
- 首次携带密钥启动自动重写存量明文并压缩清除旧页残留；压缩失败告警并下次重试，不阻断启动。

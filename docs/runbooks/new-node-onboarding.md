# 新节点接入：身份、roster、policy 与 required 策略

> 适用：v0.8.7-51 及以后（v3 签名 + identity/ + CA roster + node policy）。
> 敏感材料（CA 私钥、包签名密钥）只在部署机之间经 SSH 传递，**禁止入 git**。

## 0. 前置检查

- 节点平台：内建 SSH 执行 `uname -s`（`windows` / `windows7` / `linux` / `darwin`）。
- 全网节点版本 ≥ v0.8.7-51，且都已部署 `identity/`、持有当前 roster/policy。
- 部署机持有 `scripts/.ca/`（`ca.key`、`ca.crt`、`registry.json`、`policy-src.json`）
  与 `scripts/signing.key`、`scripts/.env`。这些路径已被 `.gitignore` 忽略，权限 `0600`。

## 0.1 地址规划

- `network` 缺省 `100.0.0.0/8`，只用于 legacy 自动分配与展示；未配置 subnet 且无
  policy 条目时，自动分配固定为 `network 前缀 + 8`（即 /16）。
- 节点 subnet 由 policy 逐条规划，可以是**任意 CIDR、任意前缀长度，不要求落在
  `network` 内**；唯一硬约束是 IPv4 且至少 `/28`（需容纳 .1/.2/.3/.4/.9）。
- 节点 subnet 不重叠由规划方保证；policy 签发时仍会拒绝重复段，路由侧拒绝等于
  或比节点 subnet 更具体的广播前缀（严格超网如 `0.0.0.0/0` 允许，LPM 仍优先节点段）。
- policy 中 subnet 前缀越细，单节点 fakeIP 越少（/24 约 247 个），域名很多时不要用 /24。
- 自动分配会避开 policy 中已分配的 subnet（已有 DB 的节点仍以显式配置/策略为准）。

## 1. 签发节点身份

```bash
go run ./tools/ca-issue issue --ca-dir scripts/.ca --node <nodeID> --out dist/identity/<nodeID>
```

- 换证/轮换加 `--renew`（旧条目自动失效）。
- 产物：`node.key`、`node.crt`、`ca.crt`；同时更新 `scripts/.ca/registry.json`。
- 指纹核对：`openssl x509 -in dist/identity/<nodeID>/node.crt -outform DER | openssl dgst -sha256`。
- **同一 nodeID 只能部署在一台机器**：`identity/` 私钥不可复制到第二台。双实例会抢同一个
  subnet/VIP/EIP，LSA 版本互相覆盖，流量在两地裂脑。节点检测到 self-origin、版本高于本机、
  且能用本机证书验签的 LSA 时会打 ERROR，并在 `/api/mesh` 的
  `duplicateIdentityDetections` / `duplicateIdentityLastSeen` 暴露告警（只告警，不影响转发）。

## 2. 更新并发布 roster + policy（必须先于新节点启动）

roster 管“能不能入网”，policy 管“入网后能宣告什么”。两者都要先发到现有集群、
等 epoch 收敛，再启动新节点。

### 2.1 roster

```bash
go run ./tools/ca-issue roster --ca-dir scripts/.ca --epoch $(date +%s) --out scripts/.ca/roster.json
```

- `epoch` 必须大于全网当前值；确认 entries 含新节点。
- `nodeID.phn` 现在直接解析为目标控制台 LIP（subnet+9），不再分配 fakeIP；
  因此 `https://<node>.phn:443` 与 `https://<LIP>:443` 等价。
- 发布：`POST https://<任一在线节点>.phn:443/api/identity/roster`，body 为 roster JSON。
- 校验：`GET /api/identity/roster`，所有节点 epoch 一致、entries 数正确。
- 已有 roster 时，对端按 `nodeID + 证书指纹` 精确匹配；不在名单会被拒绝。

### 2.2 policy

在 `scripts/.ca/policy-src.json` 维护授权源（无签名，仅 entries），给新节点加条目：

```json
{
  "entries": [
    {"nodeId": "<nodeID>", "subnet": "192.0.2.0/24",
     "prefixes": ["10.0.0.0/8"], "domains": ["svc.phn"]}
  ]
}
```

- `subnet` 必填且全网唯一；`prefixes` 精确匹配；`domains` 为后缀授权。
- 同一 prefix/domain 可以同时授权给多个 nodeID（多 owner），无需全局唯一。
- 空数组表示“该类不允许宣告”，不是“不限制”。
- 显式允许任意路由：`{"nodeId":"<nodeID>","subnet":"...","allowAny":true}`
  （与 `prefixes/domains` 互斥；允许任意路由需要接收方 ≥ v54，发布前先完成全网升级）。
- `allowAny` 也不能宣告覆盖/重叠其他节点 subnet 的 mesh 内前缀（冲突守卫从
  v55 起生效）；外部前缀（`0.0.0.0/0` 等 egress 路由）不受限制。违反的 prefix
  会被丢弃并告警，subnet 重叠的 LSA 会整条拒绝。

签发与发布：

```bash
go run ./tools/ca-issue policy --ca-dir scripts/.ca \
  --in scripts/.ca/policy-src.json --epoch $(date +%s) --out scripts/.ca/policy.json
```

- 发布：`POST https://<任一在线节点>.phn:443/api/identity/policy`，body 为 policy JSON。
- 校验：`GET /api/identity/policy`，所有节点 epoch 一致；`/api/mesh` 的
  `policy.required/epoch/entries` 符合预期。
- 首次上线先保持 `policy-mode=optional`：有策略即执行；节点无条目时保留拓扑
  可见性但不放行路由。确认全网条目齐全后再切 `required`。

## 2.3 生成入网包（推荐给自助用户）

```bash
PHAETHON_BUNDLE_PASS='一次性口令' \
  go run ./tools/onboarding-bundle --node <nodeID> \
  --subscription-url https://<公网入口>/sub/<token1> \
  --subscription-url https://<公网入口>/sub/<token2>
```

- 输出：`dist/onboarding/<nodeID>-onboarding.zip.enc`（openssl AES-256-CBC/PBKDF2）；
- 包内布局：`identity/{node.key,node.crt,ca.crt,roster.json,policy.json}` +
  可选 `identity/subscription.json` + `README.txt` + `SHA256SUMS`，解压到 phaethon
  工作目录根即可；
- 默认订阅：`--subscription-url` 可重复（自动命名 `default`、`default-2`…），
  或用 `--subscriptions <file>.json` 提供完整清单（自定义 name/interval）；
  首次启动且本地无任何订阅时自动导入，本地已有订阅不覆盖；
- 订阅 URL 必须是入网前可达的 `http(s)` 公网入口；可能含 token，只存在于加密包内；
- 默认拒绝明文；仅受控通道可用 `--plain`；
- 口令单独渠道给用户，包和口令不要同一封邮件/同一个会话；
- 每个节点单独生成，禁止共用一个包；包含私钥，禁止入库/转发。

解密：

```bash
openssl enc -d -aes-256-cbc -pbkdf2 -iter 200000 \
  -in <nodeID>-onboarding.zip.enc -out <nodeID>.zip
```

## 3. 推送 identity/（含引导信任文件）

目标：节点 phaethon 工作目录（与 `data/`、`phaethon.exe` 同级）下的 `identity/`。

内建 SSH 不提供 scp/subsystem，用 base64 走 SSH 通道：

```bash
base64 -w0 node.key | ssh <node>.phn "base64 -d > <workdir>/identity/node.key"
base64 -w0 node.crt | ssh <node>.phn "base64 -d > <workdir>/identity/node.crt"
base64 -w0 ca.crt   | ssh <node>.phn "base64 -d > <workdir>/identity/ca.crt"

# 可选：roster/policy 验签专用 CA。CA 轮换期只放新 CA；缺失时回退 ca.crt。
# base64 -w0 roster-ca.crt | ssh <node>.phn "base64 -d > <workdir>/identity/roster-ca.crt"

# 首次入网（DB 为空）必需：启动期本地信任面，否则 required 下会拒绝所有对端。
base64 -w0 scripts/.ca/roster.json | ssh <node>.phn "base64 -d > <workdir>/identity/roster.json"
base64 -w0 scripts/.ca/policy.json | ssh <node>.phn "base64 -d > <workdir>/identity/policy.json"

ssh <node>.phn "chmod 600 <workdir>/identity/node.key"
```

逐文件对比本地与远端 SHA-256，必须一致。
（`scripts/deploy-identity.py` 在支持 scp 的环境可用；内建 SSH 场景用上面的 base64。）

## 4. 重启加载身份

- `POST https://<node>.phn:443/api/restart`（mTLS 运维证书），或 OS 本地 admin。
- 日志应出现 `Node identity loaded: nodeID=<nodeID>`。
- 日志应出现 roster/policy 的 epoch 加载（来自 DB 或 `identity/*.json`）。
- 新节点首次启动时，若 mesh 配置没有 `subnet`，会从 policy 条目取网段
  （日志 `subnet from policy epoch ...`）；不要手工再配一个不同的网段。
- `identity-mode=required` 时缺 `identity/` 会拒绝入网；`policy-mode=required`
  时缺 policy、节点无条目或显式 subnet 与策略不一致都会拒绝启动。

## 5. 构建、上传并激活安装包

- 构建：`scripts/build-pkg.sh <platform> <arch>`；Windows7 用 `windows7`。
- 上传：`POST /api/packages/upload`（multipart，字段 `file`）。
- 激活：控制台启用，或 `POST /api/batch/activate {version, waves}`。
- 查询：`GET /api/packages/pin`，确认 `current=requested=<version>`、`status=succeeded`。
- 平台不匹配是安全的：仅入库不本地升级（`localUpgrade=false`）。

## 6. 链路/通告认证策略

节点级（热生效）：

```http
PUT /api/config/mesh
{"p2p-identity-mode":"required","identity-mode":"required","policy-mode":"required","e2e-mode":"required"}
```

- `p2p-identity-mode`：每条 P2P 直连必须完成内层节点 mTLS，失败即断。
- `identity-mode`：拓扑 LSA/节点证书必须可验签；无有效 roster 时 fail-closed。
- `policy-mode`：`optional|required`；required 时策略缺失或节点无授权条目 → 拒绝 LSA。
- `e2e-mode`：`off|optional|required`；required 为 fail-closed 数据面，无会话即丢。
  `required↔optional` 热生效，`off↔on` 需要重启。
- 单边 required 即对整条链路生效（取两侧更严格的一方）。
- per-link 覆盖：`PATCH /api/{proxies|mappings}/<name>/options {"p2p-identity-optional":false}`。

建议顺序：先 optional 建链 → 验证连通 → 再切 required；按可 OS 控制的节点优先，
逐层扩散。

## 7. 验收

- `/api/identity/roster`、`/api/identity/policy`：epoch 全网一致。
- `/api/mesh`：`bestPaths=14`、对端 direct、`meshInbound/nicTx` 丢弃为 0；
  `policy.required/epoch/entries` 正确。
- 真实数据面：从节点访问带路由的前缀（如 OS SSH）成功；未授权 prefix/domain
  不应出现在路由表。
- 等待一个完整 gossip 周期（60s+）再复查，确认拓扑未收缩。

## 8. 回退

- 回退到旧包前，必须先把相关节点 `identity-mode`/`policy-mode` 切回 `optional`，
  否则旧包不签 v2/v3、不认识 policy，会被 required 节点拒收。
- 链路策略回退：`{"p2p-identity-mode":"optional"}` 或 per-link `p2p-identity-optional:true`。
- 本机回退不依赖 mesh：OS SSH + 本地 admin 端口（vm/qg 39999、ylaio 39998）+ 节点证书。

## 9. 敏感文件纪律

- `scripts/.ca/`（CA 私钥/证书/registry/roster/policy-src/policy/ops）、`scripts/signing.key`、
  `scripts/.env` 只存在于部署机，权限 `0600`，不入 git、不进聊天/日志。
- **CA 工作目录禁止放在仓库内**：推荐用仓库外目录（例如 `PHAETHON_CA_DIR` 指向
  `~/phaethon-ca`），只在本地/离线介质保留。仓库里不应出现任何 CA 私钥、节点私钥、
  roster/policy/registry/ops 或 p12。
- `.gitignore` 与 `scripts/sensitive-scan.py` 会拒绝以下路径（任何目录）：
  `ca.key`、`ca.crt`、`node.key`、`node.crt`、`roster.json`、`policy.json`、
  `registry.json`、`ops.json`、`*.p12`、`*.pfx`、`*.jks`、`*.pem`、`*.crt`、
  `*.key`、`*.csr`、`*.srl`、`.env` 以及 `dist/`、`archive/`、`data/`。
- CI `sensitive-scan` 必须作为分支保护的必过检查；同时在 GitHub 开启
  secret scanning + push protection，禁止直接推送 master 或强制推送。
- admin 不再内嵌 CA 证书：OS 监听使用 `identity/ca.crt`；显式 `TLSCert` 场景需要
  显式配置 `ClientCA`，否则只保留密码/会话认证。
- 本手册与 `tools/ca-issue` 可入库；秘密材料不可入库。

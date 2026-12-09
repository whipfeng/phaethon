# 新节点接入：身份、roster 与 required 策略

> 适用：v0.8.7-36 及以后（v2 签名 + identity/ + CA roster）。
> 敏感材料（CA 私钥、包签名密钥）只在部署机之间经 SSH 传递，**禁止入 git**。

## 0. 前置检查

- 节点平台：内建 SSH 执行 `uname -s`（`windows` / `windows7` / `linux` / `darwin`）。
- 全网节点版本 ≥ v0.8.7-36，且都已部署 `identity/`、持有当前 roster。
- 部署机持有 `scripts/.ca/`（`ca.key`、`ca.crt`、`registry.json`）与 `scripts/signing.key`、`scripts/.env`。
  这些路径已被 `.gitignore` 忽略，权限保持 `0600`。

## 1. 签发节点身份

```bash
go run ./tools/ca-issue issue --ca-dir scripts/.ca --node <nodeID> --out dist/identity/<nodeID>
```

- 换证/轮换加 `--renew`（旧条目自动失效）。
- 产物：`node.key`、`node.crt`、`ca.crt`；同时更新 `scripts/.ca/registry.json`。
- 指纹核对：`openssl x509 -in dist/identity/<nodeID>/node.crt -outform DER | openssl dgst -sha256`。

## 2. 推送 identity/ 到节点工作目录

目标：节点 phaethon 工作目录（与 `data/`、`phaethon.exe` 同级）下的 `identity/`。

内建 SSH 不提供 scp/subsystem，用 base64 走 SSH 通道：

```bash
base64 -w0 node.key | ssh <node>.phn "base64 -d > <workdir>/identity/node.key"
base64 -w0 node.crt | ssh <node>.phn "base64 -d > <workdir>/identity/node.crt"
base64 -w0 ca.crt   | ssh <node>.phn "base64 -d > <workdir>/identity/ca.crt"
ssh <node>.phn "chmod 600 <workdir>/identity/node.key"
```

逐文件对比本地与远端 SHA-256，必须一致。
（`scripts/deploy-identity.py` 在支持 scp 的环境可用；内建 SSH 场景用上面的 base64。）

## 3. 重启加载身份

- `POST https://<node>.phn:443/api/restart`（mTLS 运维证书），或 OS 本地 admin。
- 日志应出现 `Node identity loaded: nodeID=<nodeID>`。
- `identity-mode=required` 时缺 `identity/` 会拒绝入网。

## 4. 更新并发布 roster（必须在新节点入网前完成）

```bash
go run ./tools/ca-issue roster --ca-dir scripts/.ca --epoch $(date +%s) --out scripts/.ca/roster.json
```

- `epoch` 必须大于全网当前值；确认 entries 含新节点。
- 发布：`POST https://<任一在线节点>.phn:443/api/identity/roster`，body 为 roster JSON。
- 校验：`GET /api/identity/roster`，所有节点 epoch 一致、entries 数正确。
- 已有 roster 时，对端按 `nodeID + 证书指纹` 精确匹配；不在名单会被拒绝。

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
{"p2p-identity-mode":"required","identity-mode":"required","e2e-mode":"required"}
```

- `p2p-identity-mode`：每条 P2P 直连必须完成内层节点 mTLS，失败即断。
- `identity-mode`：拓扑 LSA/节点证书必须可验签；无有效 roster 时 fail-closed。
- `e2e-mode`：`off|optional|required`；required 为 fail-closed 数据面，无会话即丢。`required↔optional` 热生效，`off↔on` 需要重启。
- 单边 required 即对整条链路生效（取两侧更严格的一方）。
- per-link 覆盖：`PATCH /api/{proxies|mappings}/<name>/options {"p2p-identity-optional":false}`。

建议顺序：先 optional 建链 → 验证连通 → 再切 required；按可 OS 控制的节点优先，逐层扩散。

## 7. 验收

- `/api/identity/roster`：epoch 全网一致。
- `/api/mesh`：`bestPaths=14`、对端 direct、`meshInbound/nicTx` 丢弃为 0。
- 真实数据面：从节点访问带路由的前缀（如 OS SSH）成功。
- 等待一个完整 gossip 周期（60s+）再复查，确认拓扑未收缩。

## 8. 回退

- 回退到 v36 之前的旧包前，必须先把相关节点 `identity-mode` 切回 `optional`，
  否则旧包不签 v2，会被 required 节点拒收。
- 链路策略回退：`{"p2p-identity-mode":"optional"}` 或 per-link `p2p-identity-optional:true`。
- 本机回退不依赖 mesh：OS SSH + 本地 admin 端口（vm/qg 39999、ylaio 39998）+ 节点证书。

## 9. 敏感文件纪律

- `scripts/.ca/`（CA 私钥/证书/registry/roster）、`scripts/signing.key`、`scripts/.env`
  只存在于部署机，权限 `0600`，不入 git、不进聊天/日志。
- 本手册与 `tools/ca-issue` 可入库；秘密材料不可入库。

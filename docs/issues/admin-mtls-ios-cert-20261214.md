# iOS 管理控制台 mTLS 客户端证书导入归档

**创建时间**: 2026-12-14
**状态**: 已解决
**优先级**: 中

## 问题描述

把运维客户端证书导入 iPhone，用 Safari 访问 mesh 管理控制台时遇到两个阶段的问题：

1. 安装 p12 描述文件时提示“密码不正确”，但口令本身确认无误。
2. 换成可导入的 p12 后，描述文件安装成功，但访问控制台仍不生效（请求被当作未认证处理）。

## 核心流程（正确理解）

1. 运维身份是 `CN=all` 的客户端证书，由 mesh CA 签发；节点身份证书与运维证书同源。
2. admin mTLS 校验三件事：
   - 证书链能落到节点信任的 mesh CA；
   - CN 为 `all`，或等于当前节点 nodeID；
   - `CN=all` 的证书指纹必须出现在 CA 签名的 roster 中（保留 nodeID `all`）。
3. iOS 对 PKCS#12 的加密算法有兼容性要求。OpenSSL 3 默认导出的 PBES2 / AES-256-CBC / SHA-256 MAC 不被识别，iOS 会把算法不兼容误报成“密码不正确”。
4. iOS 对手动安装的根 CA 默认不信任，必须在“证书信任设置”里手动开启完全信任。

## 待确认问题清单

### 问题1：p12 导入提示密码不正确

**假设**：p12 加密算法与 iOS 不兼容，不是口令错误。

**需要验证**：

- [x] 查看 p12 的 MAC/PBE 算法。
- [x] 用 iOS 兼容算法重新导出后，同一口令可以正常导入。

**诊断方法**：

1. `openssl pkcs12 -info` 查看 MAC 与 PBE 算法。
2. 若出现 `PBES2, PBKDF2, AES-256-CBC, PRF hmacWithSHA256`，判定为 OpenSSL 3 默认算法。
3. 显式指定 `PBE-SHA1-3DES` + `sha1` 重新导出，再导入验证。

**当前状态**: ✅ 已验证

### 问题2：p12 可以导入，但 mTLS 不生效

**假设**：新签的 `CN=all` 证书没有被节点授权，而不是证书链或 CN 有问题。

**需要验证**：

- [x] 用既有已授权运维证书访问新版本节点：HTTP 200。
- [x] 用新签的 `CN=all` 证书访问同一节点：HTTP 401。
- [x] 两张证书的签发 CA、CN、EKU 均满足要求，主要差异是证书指纹。
- [x] 节点 roster 中 `nodeId=all` 的指纹等于既有证书指纹，不等于新签证书指纹。
- [x] 代码提交 `7c8394e feat(admin): 运维证书纳入 roster 授权` 明确：`CN=all` 分支要求指纹在 roster 中。

**诊断方法**：

1. 分别用既有证书和新证书对同一节点做 `curl` mTLS 实测。
2. 对比节点 roster 中 `nodeId=all` 的指纹与两张证书的 SHA-256 指纹。
3. 查看节点日志中的 admin mTLS 授权结果标签。

**当前状态**: ✅ 已验证

## 诊断日志位置（脱敏）

- 节点主日志：`data/logs/phaethon.log`（相对节点运行目录）。
- 关键日志标签：
  - `[admin] mTLS auth failed: ops cert fingerprint ... not authorized by roster`
  - `[admin] mTLS auth success: global cert, cn=all`
- 注意：未启用 roster 校验的旧版本节点会接受任何链和 CN 合法的 `CN=all` 证书。同一张新证书在旧节点可用、在新节点不可用，不能据此判断证书本身有效。

## 诊断步骤计划

1. 确认 p12 算法：`openssl pkcs12 -info` 查看 MAC/PBE 算法。
2. 确认证书链与 CN/EKU：`openssl x509 -text`。
3. 确认节点授权：对比 roster 中 `nodeId=all` 的指纹与证书 SHA-256 指纹。
4. 用 `curl --cert ... --key ...` 对新版本节点做 mTLS 实测，区分 TLS 层拒绝与应用层 401。
5. 确认 iOS 已对 mesh CA 开启“完全信任”。

## 结论与修复

### 正确做法：导出既有已授权运维身份

不要为手机新签一张 `CN=all` 证书。正确做法是把既有、已在 roster 中授权的运维证书和私钥导出为 iOS 兼容的 p12：

```bash
openssl pkcs12 -export \
  -inkey <AUTHORIZED_OPS>.key \
  -in <AUTHORIZED_OPS>.crt \
  -certfile <MESH_CA>.crt \
  -name "Phaethon" \
  -keypbe PBE-SHA1-3DES \
  -certpbe PBE-SHA1-3DES \
  -macalg sha1 \
  -iter 2048 \
  -out phaethon-ios.p12 \
  -password pass:<P12_PASSWORD>
```

注意：

- 不要使用 OpenSSL 3 默认算法导出。
- 只加 `-legacy` 仍可能把证书袋加密成 RC2-40；显式指定 `-certpbe` / `-keypbe` 更稳。
- p12 必须同时包含客户端证书、私钥和 mesh CA 根证书。
- 证书 SHA-256 指纹必须与节点 roster 中 `nodeId=all` 的条目一致。

### 验证

```bash
openssl pkcs12 -legacy -in phaethon-ios.p12 \
  -passin pass:<P12_PASSWORD> -info -noout

openssl pkcs12 -legacy -in phaethon-ios.p12 \
  -passin pass:<P12_PASSWORD> -nokeys \
  | openssl x509 -noout -fingerprint -sha256

curl -s -k \
  --cert <AUTHORIZED_OPS>.crt \
  --key <AUTHORIZED_OPS>.key \
  -o /dev/null -w '%{http_code}\n' \
  https://<node>.phn/api/proxies
```

期望：

- p12 算法显示 `pbeWithSHA1And3-KeyTripleDES-CBC` 和 `sha1`；
- 证书指纹与 roster 中 `nodeId=all` 一致；
- curl 返回 200。

### 如果确实需要“一设备一证书”

不能只签发证书，必须完成以下步骤：

1. 用 CA 工作台签发新证书；
2. 把新指纹写入 ops 名单（`nodeId=all`）；
3. 重新生成 CA 签名的 roster；
4. 将新 roster 下发到所有需要接受该证书的节点；
5. 吊销时发布一版不含该指纹的 roster。

在上述步骤完成前，新增的 `CN=all` 证书在所有启用 roster 校验的节点上都会被 401 拒绝。

### iPhone 安装

1. 通过 AirDrop 把 p12 发到 iPhone，不要走公网邮件或聊天工具。
2. 设置 → 已下载描述文件 → 安装 → 输入锁屏密码和 p12 口令。
3. 设置 → 通用 → 关于本机 → 证书信任设置 → 对 mesh CA 开启完全信任。
4. Safari 访问 `https://<node>.phn/`，在证书选择处选择运维证书。

## 更新日志

- 2026-12-14：创建并结案；确认两个根因（p12 算法兼容性、`CN=all` 的 roster 指纹授权）。

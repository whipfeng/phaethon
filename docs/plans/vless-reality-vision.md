# VLESS REALITY / XTLS Vision 客户端实现

## 背景

订阅中的 VLESS 节点多为 `security=reality` + `flow=xtls-rprx-vision`。旧实现忽略
REALITY，直接做普通 TLS 握手，服务端回落到伪装站点，客户端读到 HTTP 响应头后报
`unexpected version 72`，节点全部显示为 dead。

## 协议分层

```
应用数据
  └─ 内层 app TLS（端到端，客户端 ↔ 目标站点）
       └─ VLESS 请求头 + 裸 TCP 载荷
            └─ XTLS Vision padding（可选）
                 └─ 外层 REALITY TLS（客户端 ↔ 代理服务器）
                      └─ TCP
```

## 实现要点

### 1. VLESS 请求头

顺序固定为：`Version(1) | UUID(16) | AddonsLen(1) | Addons | Command(1) | Port(2) | AddressType(1) | Address`。

地址类型必须使用 VLESS 的编号，而不是 SOCKS5 的编号：

| 类型 | VLESS | SOCKS5 |
|---|---|---|
| IPv4 | 1 | 1 |
| Domain | 2 | 3 |
| IPv6 | 3 | 4 |

此前使用 SOCKS5 编号导致服务端把域名首字节当 IPv6 地址，连接必然失败。

### 2. REALITY 握手

在 uTLS ClientHello 上完成：

1. `BuildHandshakeState()` 后取 ClientHello；
2. 用 `X25519(serverPublicKey, clientEphemeral)` 得到共享密钥，经
   `HKDF-SHA256(shared, hello.Random[:20], "REALITY")` 派生 32 字节 AuthKey；
3. 用 AES-GCM 以 `hello.Random[20:]` 为 nonce、ClientHello 原文为 AAD，加密
   16 字节 SessionID，写回 `hello.Raw[39:]`；
4. 服务端证书到达时，若其公钥为 Ed25519 且 `HMAC-SHA512(AuthKey, pubkey)` 等于
   证书签名，则认证成功；否则视为伪装站点，握手失败。

### 3. VLESS 响应头延迟读取

响应头不能在建连时同步读取：Vision 服务端在目标数据到达前不会 flush 响应头。
客户端写入请求头后应立即返回连接，由首次 `Read` 惰性读取响应头，避免死锁。

### 4. XTLS Vision 下行解包与 splice

服务端在 padding 模式下发送：

```
UUID(16) | cmd(1) | contentLen(2) | paddingLen(2) | content | padding
```

- `cmd=0`：后续还有 block；
- `cmd=1`：本 block 后停止 padding，数据仍走外层 TLS；
- `cmd=2`：本 block 后服务端直接把内层 TLS 密文写入裸 TCP（splice），跳过外层
  TLS 加密。

客户端收到 `cmd=2` 后，把 TLS 层已缓冲但未交付的字节合并回读缓冲，然后改为从
裸 TCP 读取。上行暂不启用 splice（客户端不发送 Vision padding），保持外层 TLS
加密，服务端仍可正常解密；功能正确，仅上行少一项优化。

### 5. 订阅解析

`vless://` URI 解析补充：

- `flow` 写入 `Proxy.Flow`（旧实现误存到未使用的 `URL` 字段）；
- `security=reality` 时把 `pbk`/`sid` 写入 `RealityOpts`（`public-key`/`short-id`）。

## 验证

- 单测：地址类型编号、REALITY 参数解析、Vision padding 解包与 direct 切换。
- 本地对照：xray-core 25.10.15 起本地 VLESS+REALITY 服务端，客户端可完成内层
  TLS 握手并取得 HTTP 200。
- 现网：订阅中 6 个 REALITY 节点在 `www.qq.com:443` 与 `www.gstatic.com:80`
  均返回有效 HTTP 响应。

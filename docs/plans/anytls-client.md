# AnyTLS 客户端握手

## 协议顺序

```
TCP → TLS（普通 crypto/tls 或 uTLS 指纹）
   → SHA256(password) | paddingLen(2) | zero padding   ← 每新建外层连接都要发
   → AnyTLS session 帧（多路复用）
   → 每条 stream 首包：SOCKS5 地址（ATYP | ADDR | PORT）
```

## 关键点

1. **认证前导**：TLS 建好后，客户端必须先发 32 字节 `SHA256(password)`，再发
   2 字节大端 padding 长度和对应数量的零字节。官方客户端在
   `createOutboundConnection` 中完成该步骤；缺失时服务端会把连接当作非法会话关闭。
2. **密码取值**：官方客户端对 `URL.User.String()` 做 SHA256，而不是只取
   username。密码中含 `:` 时不能截断，否则摘要错误。
3. **padding**：长度来自 `padding.DefaultPaddingFactory` 的首个 record 尺寸；
   没有就发 0。
4. **目标地址**：stream 建立后写入 SOCKS5 风格地址（IPv4=1、Domain=3、IPv6=4，
   这是 SOCKS5 编号，与 VLESS 不同）。

## 验证

- 单测：认证前导的摘要、padding 长度与零填充。
- 集成：用 anytls-go 官方 `cmd/server` 在本地起服务，客户端经它访问
  `www.qq.com:80` 返回 HTTP 响应；`fp=chrome` 的 uTLS 路径同样通过。
- 现网 LittleLong 节点在本机网络下用 openssl 直连真实 IP + 正确 SNI 仍为
  `read 0 bytes`（TLS 阶段即被关闭），属于服务端/链路问题，与客户端实现无关。

## llw 复验（2026-12-25）

背景：llw 节点（Windows，v0.8.7-182）所在网络中的 Clash 可以正常使用该订阅，
而 phaethon 在同一台机器、同一出口上失败。

复验结果（均通过 llw admin 深检，目标同一节点/同一 IP）：

| 变体 | 结果 |
|---|---|
| 订阅导入 + 深检 | `TLS handshake fail: forcibly closed` |
| 纯 crypto/tls（无指纹） | 同上 |
| 纯 TLS + ALPN h2 | 同上 |
| uTLS chrome | 同上 |
| uTLS chrome + ALPN h2 | 同上 |
| SNI 改为服务器域名 / 空 SNI | 同上 |

订阅拉取本身在 llw 成功（38 节点，多个 UA 结果一致），说明不是订阅 token/网络问题。
TLS ClientHello 被服务端直接 RST，说明**服务端按 ClientHello 或会话策略放行**，
与“Clash 可用的差异”只剩三类可能，需要 Clash 侧证据区分：

1. Clash 实际使用的不是这份 anytls 节点（例如另一个 profile/中转）；
2. 服务端限制会话/来源，Clash 已占用唯一会话，其他客户端新建连接被拒；
3. Clash（Mihomo）的 uTLS 指纹/额外安全层（ShadowTLS/Restls/JLS/ECH）与订阅
   YAML 中本客户端可见的字段不同。

下一步：拿到 Clash 版本、实际选中节点、以及临时退出 Clash 后的复测结果。


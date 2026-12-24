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

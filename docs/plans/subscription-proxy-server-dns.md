# 订阅代理服务器域名解析（proxy-server-nameserver）

2026-12-25。定位「同一订阅在 Clash 可用、在 phaethon 连不上（AnyTLS 握手 EOF/RST）」的根因与修复。

## 症状

- 节点在 Clash 侧可用；phaethon 内同一节点规则报 `anytls: uTLS handshake fail: ... forcibly closed / i/o timeout`。
- 失败都发生在 TLS 握手阶段，看起来像 ClientHello 被拒。

## 定位过程（结论：与 ClientHello 无关）

1. 用同一份节点参数分别拨「域名」「域名解析出的 IP」「Clash 实际连接的 IP」：
   - Clash 实际对端是海外云厂商的真实地址；
   - 域名经系统/公共 DNS 解析到一个固定的国内地址（下称 `<sinkhole-ip>`）；
   - 拨 `<sinkhole-ip>` 无论用 Clash 还是 phaethon 都被 RST。
2. 逐字节比对 ClientHello：phaethon 与 Clash 的扩展集合/顺序、ALPN、长度窗口一致；不存在可解释的指纹差异。
3. 关键差异在**解析**：订阅 YAML 自带 `dns.proxy-server-nameserver`（私有 DoH）。Clash 用它解析代理服务器域名，得到真实地址；phaethon 解析订阅时忽略 `dns:` 段，代理域名走系统解析，拿到 `<sinkhole-ip>`，必然被拒。

因此此前对 uTLS 指纹的修改方向正确但并非本问题根因；真正的缺口是「代理服务器域名的解析来源」。

## 修复

- `config`：新增 `ClashDNS` 与 `ParseSubscriptionWithDNS`，保留 `ParseSubscription` 兼容；`Subscription.DNS` 随订阅持久化，重启和 DB 回退都能恢复。
- **作用域按订阅隔离**：每个订阅持有自己的解析器，只有该订阅的节点使用它；不提供 `dns` 段的订阅（及其它节点）继续走系统解析。这样 A 订阅商的私有 DoH 无法解析/劫持 B 订阅商的节点域名。
- `dialer/proxy_resolver.go`：
  - 支持 DoH（RFC 8484 GET，`?dns=base64url`）与普通 DNS（UDP:53）端点，按订阅顺序尝试；
  - DoH 端点主机名用 `default-nameserver` 引导解析，避免自依赖；
  - 结果按 TTL 缓存（60s–600s），失败短负缓存；全部失败回落系统解析，保证不劣化。
- 接入所有「本机拨代理服务器」的路径：`dialHandshakeConn`（anytls/trojan/vless）、`DialToProxyContext`（健康检查）、socks5、ssh、ss、http、hysteria2、htunnel-ws、socks5/ss/trojan 的 UDP 服务器地址。
- 订阅启动刷新失败（数据面尚未就绪）时 30s 间隔重试最多 5 次，避免 DNS 段在首个周期内缺失。

## 验证

- 灰度 vm、ylaio、qg、jf、ylaig、mb、gg、qgw，随后 win、deskzq、ms9、ms10、llw 全部 v0.8.7-191。
- vm / win 上 LittleLong 组一次性健康测试分别 36/38、37/38 通过；失败项为真实下线节点，且失败日志显示对端已是真实海外地址（说明 DoH 生效）。
- deskw、deskll 当时不在 mesh 视图中（离线），待上线后补升级。

## 备注

- 该能力等价于 Clash 的 `proxy-server-nameserver`；但我们的基础仍是 `SubProxies` 池，未改变节点选择/健康模型。
- 若订阅未提供 `dns:` 段，行为与旧版一致（系统解析）。

## 2026-12-29 DoH 健壮性修复

复查 DoH 实现时发现并修复以下问题（均由 2026-12-25 首版遗留，非后续 mesh/控制台改动引入）：

- `queryDoH` 自定义 `DialContext` 会使 Go 自动禁用 HTTP/2（除非 `ForceAttemptHTTP2=true`），而 RFC 8484 要求 DoH 使用 HTTP/2；现已开启并共享单个 `http.Client`/`http.Transport`（原来每次查询新建 Transport 且不关闭，长期泄漏连接）。
- `NewHTunnelHTTPClient` 直连路径原先直接 `DialRouteAwareContext(addr)`，绕过 `proxy.ServerResolver`；现统一走 `dialProxyHop`，订阅的 H_TUNNEL 节点也使用订阅级 DoH/DoT 解析。
- 负缓存原先写入空 IP 但 `cacheGet` 直接判 miss，实际无效；现缓存错误并返回，避免失败时每次拨号都打 DoH。
- 端点 scheme 支持补全：`udp://` 显式 UDP；新增 `tls://` DoT（RFC 7858，2 字节长度前缀，经 bootstrap 解析端点主机并校验 TLS）。
- 测试补充：DoH Transport HTTP/2 设置、负缓存、DoT 本地 TLS 服务、`udp://` scheme、htunnel 直连走订阅 resolver。

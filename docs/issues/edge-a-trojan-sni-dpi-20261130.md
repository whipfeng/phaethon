# edge-a trojan 映射 Shadowrocket 连不上：链路 DPI 精确拦截 example.com

**状态**: **已定位（非 phaethon 缺陷）** — 拦截发生在 edge-a 所在云厂商链路的 DPI，规则精确匹配 `example.com` 及其子域；服务端仅做正确性增强，不做规避。
**严重级别**: 高（该节点 trojan 映射对外不可用，客户端无日志难以自查）
**首次发现**: 2026-11-29
**关联**:
- 映射：`edge-a_TJ` trojan，`sni=www.example.com`、`skip-cert-verify=true`
- 对照：edge-b 同配置可用；同一手机、同一网络、同一 SNI
- 提交：`fix(trojan): 按 SNI 严格选择映射密码并让证书携带 SNI`（cf0fb6b）

## 现象

同一台 iPhone Shadowrocket，两份近乎一致的 trojan 映射：

| 节点 | 结果 |
|------|------|
| edge-b | 正常 |
| edge-a | 握手失败/立即断开，客户端无可用日志 |

在 edge-a 映射上去掉 SNI（或改填任意**不可解析**的域名）后立即可用；填回 `www.example.com` 又失败。

## 环境差异排查

1. 两节点的主二进制在排查时对比为同一份构建（sha256 一致），TLS 栈同源，排除“版本/加密实现不同”。
2. 服务端证书、密码、映射参数一致；`skip-cert-verify=true` 使客户端不做证书链校验。
3. 结论：差异不在 phaethon，也不在 TLS 加密套件，而在两个节点所处的承载网络。

## 关键证据

用 `cmd/sniprobe`（SOCKS5 CONNECT + 指定 SNI 的 TLS + trojan 握手）直连 edge-a 映射，固定同一时刻、同一出口：

| 客户端 ClientHello | SNI | 结果 |
|---|---|---|
| Go（sniprobe，含 ML-KEM key share，ClientHello 被拆成两个 TCP 段） | `www.example.com` | trojan 握手成功 |
| Go（sniprobe） | 任意其他域名 / 去掉 SNI | 成功 |
| Shadowrocket（单段 ClientHello） | `www.example.com` | 连接被重置/握手失败 |
| Shadowrocket（单段 ClientHello） | 去掉 SNI / 任意不可解析域名 | 成功 |

补充：错误密码在 22ms 内断开，正确密码稳定保持；服务端对任意 SNI 都不做拒绝，说明 RST 不是服务端产生。

## 根因

1. edge-a 链路上的 DPI 存在一条**精确匹配 `example.com` 及其子域**的规则，命中即注入 RST。
2. Go 1.25 默认在 TLS ClientHello 中携带 ML-KEM 混合密钥交换，ClientHello 体积增大，被内核/协议栈拆成两个 TCP 段。DPI 不做跨段重组，解析不到 SNI，于是“侥幸放行”。
3. Shadowrocket 的 ClientHello 是单段，DPI 能直接读到 SNI，命中规则被 RST。
4. 所以“同一个 SNI，Go 探针通、Shadowrocket 不通”并不矛盾；也解释了为什么随便填一个**不能解析**的域名反而能通——DPI 只看 SNI 字面量是否命中规则，不做 DNS 校验。

## 处置建议

### 客户端/配置侧（根治）

更换映射 SNI，避开被拦截的字面量规则即可，例如：

- 换顶级域：`www.example.com` / `www.example.net`
- 换前缀：`www0.example.com`
- 任意不可解析域名（不依赖真实解析时）

服务端无法从协议层“修复”链路 DPI；任何试图在 TLS 层规避 DPI 的做法都属于对抗性改动，不在本项目范围。

### 服务端正确性修复（本次已提交，非规避手段）

排查中确认了两处真实缺陷，与 DPI 无关但会让“换 SNI”这一处置不可靠：

1. **SNI 到密码的映射不严格**：同一端口多映射时，SNI 未命中会回落到一个**随机挑选**的映射，等于用别人的密码放行。现在：SNI 规范化（大小写、末尾点）后精确匹配；未命中只回落到 `Sni == ""` 的映射；端口上仅有单个映射时以自身兜底；多映射且无默认映射时直接拒绝。
2. **证书未携带 SNI**：所有映射共用一张无 SAN 的证书，客户端只要开启主机名校验就会失败（只能靠 `skip-cert-verify`）。现在每个映射用自身 SNI 生成证书，写入 CN/SAN。

两处改动不改变协议行为，不影响已有客户端；回归用例见 `server/trojan_sni_test.go`。

## 遗留

- DPI 规则随时可能变化，换 SNI 只是当下有效；后续若再出现“同配置一台通一台不通”，优先用 `cmd/sniprobe` 做 SNI 矩阵对照。
- Shadowrocket 无日志，排查时应先用 Go 探针区分“服务端问题”和“链路问题”，再动配置。

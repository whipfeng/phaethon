# 入网包默认订阅（首次启动自动导入）

> 版本: 0.1.0
> 日期: 2026-12-12
> 状态: ACTIVE
> 负责人: Phaethon Dev

## 1. 目标

签发 identity 的 onboarding bundle 里带一份默认订阅，节点第一次启动即自动导入：

- 用户无需再手动填写订阅 URL；
- 订阅里的代理节点（含 `p2p` 标记）可用于建立 P2P 链路并入网；
- 支持**多个**默认订阅，各自独立刷新、缓存与分组。

## 2. 文件与格式

bundle 内新增 `identity/subscription.json`，与 `roster.json`/`policy.json` 并列：

```json
[
  {"name":"default","url":"https://example.com/sub","interval":3600},
  {"name":"backup","url":"https://example.net/sub2","interval":3600}
]
```

- 复用现有 `config.Subscription`（name/url/interval/overrides），不新增格式；
- 解析仍走现有 `FetchSubscription`（Clash YAML / base64 / URI list）；
- **不写进 `policy.json`**：policy 是 CA 签名授权，订阅是本地配置，职责与签名边界分离。

## 3. 生成（onboarding-bundle）

- `--subscription-url URL` 可重复；按 `default`、`default-2`... 命名；
- `--subscriptions FILE` 可提供完整清单（自定义 name/interval）；
- 两种可组合；统一经 `config.ParseBootstrapSubscriptions` 校验（name 唯一、
  `http(s)://`、默认 interval 3600），再写入 bundle、`SHA256SUMS` 与 README。
- 订阅 URL 可能含 token，属敏感信息：仅存在于加密 bundle，不入 git/日志。

## 4. 首启导入

`main` 在 DB 初始化后、加载订阅缓存前调用
`db.ImportBootstrapSubscriptions(identity.Dir(workDir))`：

- 本地已有任何订阅 → 直接跳过（本地状态优先，绝不覆盖）；
- 文件不存在 → 跳过；
- 文件非法（JSON/名称重复/非 http(s)）→ 整份拒绝并告警，不导入半份；
- 合法 → 逐条 `PutSubscription`，随后现有启动刷新从公网 URL 拉取节点并缓存，
  分组与自动 P2P 按原逻辑工作。

失败不阻断节点启动（订阅不是身份/入网的硬前置；错误会明确告警）。

## 5. 验证

- 单测：多订阅解析/规范化、非法拒绝；DB 首启导入、已有订阅不覆盖、非法不落库。
- 工具：生成含多个订阅的明文包，解压检查 `identity/subscription.json`、
  `SHA256SUMS` 与 README。
- 现网升级不影响已有订阅（DB 非空时导入为 no-op）。

## 6. 非目标

- 不改变订阅刷新、分组、健康检查逻辑；
- 不把订阅放进 policy/roster；
- 不做离线节点快照（默认订阅 URL 必须是入网前可达的公网入口）。

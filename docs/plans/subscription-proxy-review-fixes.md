# 订阅 / 代理 / 代理组 标准性整改清单

来源：2026-12-25 整体审视（订阅、代理、代理组）。按优先级执行，完成一项勾一项。

## P0 正确性与可观测性

- [ ] 订阅刷新状态化：记录并展示 `lastFetchAt` / `lastError` / `stale`。
      网络拉取失败时不再对 UI 返回 `status=ok`，明确提示“正在使用旧节点池”。
- [ ] 健康状态全局化：健康数据按代理标识（节点指纹）保存一份，组只负责选择，
      消除同一节点被多个组重复探测、样本不一致的问题。
- [ ] Clash YAML 未知字段处理：至少建立忽略清单 + 导入告警，避免静默错配
      （ws-opts.headers、grpc/xhttp、packet-encoding、plugin、ports、ech 等）。

## P1 协议与传输覆盖

- [ ] 新增 `vmess` 客户端（订阅中出现频率最高）。
- [ ] VLESS/Trojan 传输补齐：grpc、xhttp（按优先级），统一 transport 构建。
- [ ] AnyTLS 开启空闲会话复用（去掉 `disableReuse=true`），按需回收。
- [ ] load-balance 支持权重/延迟因素（可选策略），保持默认轮询兼容。

## P2 架构与体验

- [ ] `Proxy` 模型拆分：显式 `security` / `transport` / 协议子配置，
      统一 TLS/uTLS 构建器，消除 `Cipher`/`Password` 跨协议复用。
- [ ] 订阅层：ETag/If-Modified-Since、br/zstd 解压、失败重试与退避。
- [ ] 订阅用量/到期展示（Subscription-Userinfo）。
- [ ] 组编辑乐观锁/版本控制，避免多页面全量覆盖。
- [ ] 订阅 URL/token、代理密码可选加密存储。
- [ ] 冷启动 `best` 组标记“待探测”，避免把未测节点当默认最优。

## 已完成（本轮）

- [x] 新增 `fallback` 组类型（优先级故障切换）。
- [x] 健康判定改为单次失败即不健康、单次成功即恢复；EWMA 延迟/抖动/成功率。
- [x] `health-check-tolerance` 接入 best 选路（滞回）。
- [x] 嵌套组健康按内层成员汇总，未探测不再假 alive。
- [x] 探测改为经代理 GET，2xx/3xx 判定。
- [x] 组员表移动端统一卡片化；节点表窄屏横向滚动。

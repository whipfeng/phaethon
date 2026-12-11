# 2026-12-11 评审遗留问题修复批次

> 版本: 0.1.0
> 日期: 2026-12-12
> 状态: ACTIVE
> 负责人: Phaethon Dev

## 变更记录

| 版本 | 日期 | 变更内容 | 作者 |
|------|------|----------|------|
| 0.1.0 | 2026-12-12 | 初始版本：5 项评审遗留问题的根因与修复方案 | Phaethon Dev |

来源：`AGENT_REPORT-code-review-20261211.md`。逐项修复，不改变现有协议版本与数据面语义。

## 1. 重复身份检测的懒加载缺口（phaethon）

- 根因：`ownLSAVer` 只在 `bumpOwnLSAVersionLocked` 中懒加载；进程重启后、首次签发
  自身 LSA 前 `currentOwnLSAVersion()` 返回 0，`checkForeignSelfLSA` 直接跳过。
- 修复：抽取出 `ensureOwnLSAVersionLoadedLocked`，`currentOwnLSAVersion()` 也调用它
  （只读加载、不自增）。首次运行无持久化 floor 时保持 0，但此时本进程从未签发过
  LSA，任何可验签的 self-origin LSA 仍可判定为外部实例。
- 单测：DB 写入 floor 后，新的 MeshManager 首次读取即返回该值且不 bump。

## 2. 策略 subnet 校验（phaethon）

- 根因：`NormalizePolicy` 只做 ParseCIDR + 字符串去重；IPv6、`/0` 等过宽前缀、
  包含型重叠都能通过，可能在下游触发 LSA 拒收或 fake-IP 池异常。
- 修复：
  - subnet 必须 IPv4；前缀长度限定 `/8..\/28`（`/28` 保证 `.1/.2/.3/.4/.9` 偏移；
    `/8` 上界避免 fake-IP 池按地址数预分配造成 OOM）；
  - prefix 必须 IPv4；
  - 所有条目两两做 CIDR 重叠检查（相等/包含/被包含都拒绝）。
- 兼容：只影响非法策略的加载；现网策略均为合法 IPv4 段。加载失败是 fail-closed。

## 3. E2E 分片预算（phaethon）

- 根因：分片路径把 `e2eInnerBudget`（已扣除 20B 基础头 + 16B tag）直接当明文 chunk，
  每片还要加 12B 分片头，导致每条分片比非分片预算多 12B。
- 修复：`fragmentChunkSize(maxPayload) = maxPayload - e2e.FragmentHeaderLen`（下限 1）；
  `e2e` 包导出 `FragmentHeaderLen`。
- 单测：对 1280/1500/未声明三档断言“分片密封后 = 非分片预算 + 36B”，
  1280 档再加 leg 开销正好等于 1280。

## 4. E2E 回退 IPIP 时缺少内层分片（gvisor-fork）

- 根因：fork 以“E2E hook 是否存在”预判分片归属；hook 安装后即跳过内层分片，
  但 optional 模式无会话时 hook 会返回 `sealed=false` 回退明文 IPIP，整包塞进一个外层。
- 修复（契约变更）：先调用 hook，按 `sealed / drop / fallback` 三态分流：
  - sealed → 使用 E2E 分片；
  - drop → 丢弃；
  - fallback 或 hook 不存在 → 走原有“按 route MTU 分片内层 + 明文 IPIP”路径。
- 影响：required 模式行为不变（无 fallback）；optional 模式的大包恢复内层分片。
- 单测：hook 返回 fallback 时，大包必须切分为多个明文 IPIP 外层。

## 5. 错误路径 PacketBuffer 引用泄漏（gvisor-fork）

- 根因：转发/发起循环在中途失败时只释放当前 outer，后续 outer 从未 DecRef。
- 修复：抽出 `forwardOuters`，失败时释放剩余 outer；所有 outer 在转发后释放。
- 不变量：forwardPacketWithRoute 只读入参（内部 DeepCopy），调用方持有并释放引用。

## 验证

- phaethon：`go test ./...`；新增 mesh/identity 单测通过。
- gvisor-fork：`go test ./pkg/tcpip/network/ipv4/...`；新增 fallback 分片回归测试通过。
- 部署验证（如需）按灰度 → 可控 → 剩余；本批次不改变 wire 协议，无需版本 bump。

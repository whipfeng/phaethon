# Watchdog 自替换升级设计

> 状态：已实现、全节点验证并完成加固（2026-11-13；全机群 v0.8.0-684，含历史清理与磁盘/回退保护）
> 关联：`64fe6d6`（停用版本化 worker / 稳定路径）、`upgrade_apply.go`、`pkg/upgrade`
> 验证记录：`docs/issues/mesh-transfer-throughput-20261109.md` §139

## 1. 目标

升级不再依赖“新文件名 worker”，而是**始终替换稳定路径上的同一个可执行文件**并重启：

- Windows 防火墙 / AV / EDR 的程序规则按完整路径匹配，路径不变规则才继续生效；
- 计划任务、服务注册、开机自启都指向同一路径；
- 升级能力仍由管理员显式触发，不做“扫到新包就自动跳版”。

## 2. 触发方式（显式 activate + 请求文件）

> 2026-12-02 起单目录布局：`data/packages-pending` 退役（见
> `batch-package-operations.md` §7）。上传/拉取/同步统一落 `data/packages`，
> `Published=false` 表示"在位未生效"；activate 是元数据转换（置 Published），
> 不再搬移文件。**授权门 = upgrade-request + 验签**——目录里躺着的包自己
> 永远不会触发升级。worker 启动时把遗留 pending 目录原子搬入 packages 目录。

```
上传 pkg → data/packages/                    （Published=false，在位未生效）
     │
     │ 管理员在控制台点“启用”（可逐节点/逐批）
     ▼
data/packages/<id>.pkg 置 Published=true     （元数据转换，无文件搬移）
data/state/upgrade-request  {version,...}    （仅平台/架构匹配本机时写入）
     │
     │ watchdog 每 2s 轮询
     ▼
自替换流程
```

不采用定期扫描 `data/packages` 自动升级：误传包会导致全网自动跳版，且无法分批。

## 3. 自替换流程（watchdog 执行）

```
upgrade-request {vX}
 ├─ 在 data/packages 找到该版本：验签 + platform/arch 匹配
 ├─ 解压到 <exe>.new（暂存，不改变运行中的进程）
 ├─ 写 upgrade-in-progress marker
 ├─ 停 worker（SIGTERM → 10s → SIGKILL）
 ├─ <exe> → <exe>.old
 ├─ <exe>.new → <exe>          ★ 原路径
 └─ 启动 <exe> 作为 worker
      ├─ 20s 内 ready 且上报 version == 请求版本
      │    → status=succeeded，记录 worker-version，清 request/marker
      └─ ready 超时 / 提前退出 / 版本不符
           → <exe> → <exe>.failed
           → <exe>.old → <exe>
           → 启动回旧版
           → status=failed-rolled-back，清 request（不循环重试）
```

要点：

- **验签与暂存都在停 worker 之前完成**，包缺失或损坏不会中断服务。
- 包只从 `data/packages` 读取且必须验签；目录里在位的包（无论 Published
  与否）自己永远不会触发升级，生效只由 upgrade-request 驱动。过渡期
  `findPkgForVersion` 仍兜底扫描遗留 `data/packages-pending`（worker 启动
  迁移失败时的保险），全网运行单目录版本一个完整周期后移除。
- 备份保留 `.old` 与 `.old2` 两版；回滚使用 `.old`，坏二进制保留为 `.failed` 便于取证。
- 请求文件已生效（运行版本 == 请求版本）时幂等标记成功，避免 watchdog 重启后重复替换。

## 4. 断电 / 进程被杀的安全网

升级前写 `data/state/upgrade-in-progress {old,new,version}`，watchdog 启动时先修复：

| 启动时状态 | 处理 |
| --- | --- |
| `<exe>` 存在 | 认为交换已完成；清理残留 `.new`；若 marker 存在则继续等 ready 校验 |
| `<exe>` 缺失、`.old` 存在 | 恢复 `.old` → `<exe>`，清 request/marker，status=failed-rolled-back |
| `<exe>` 缺失、无 `.old`、`.new` 存在 | 安装 `.new` → `<exe>`，继续 ready 校验 |

残余风险：Windows 计划任务直接执行 `<exe>`，若断电恰好发生在两个 rename 之间（微秒级窗口），
开机时启动器找不到文件，watchdog 无从运行。部署侧可在启动脚本（VM 的 vbs 启动器）加入
“缺 `<exe>` 时先恢复 `.old`” 的同款修复；代码内已覆盖 watchdog 能启动的所有场景。

## 5. supervisor 与 worker 版本

- worker（数据面）：activate 后数秒内变成新版本，路径不变。
- supervisor（watchdog）：内存里仍是旧版本，磁盘文件已是新版本；下次服务/系统重启时自然变成新版本。
- supervisor 只负责拉起与监控，不承载数据面，因此延迟更新可接受，也避免自我 exec 的重启风暴。

## 6. 状态与可观测性

`GET /api/packages/pin`（沿用旧路径）返回：

```json
{
  "current": "v0.8.0-664-gxxxx",
  "requested": "v0.8.0-665-gyyyy",
  "status": "idle|applying|succeeded|failed-rolled-back",
  "lastError": "",
  "updatedAt": "..."
}
```

- `DELETE /api/packages/pin` 取消尚未开始的请求；`applying` 阶段返回 409。
- 控制台 Package 页横幅展示：等待应用 / 应用中 / 成功 / 失败已回滚（含原因）。
- 旧 `data/state/worker-pin` 不再被读取，启动/启用/删除包时自动清理。

## 7. 安全约束

- 只应用**签名通过**且 platform/arch 匹配的包；未验签的包不会换二进制。
- 不新增网络监听、不引入提权；watchdog 只需部署目录写权限。
- Windows 允许重命名运行中的 exe；稳定路径 `phaethon.exe` 建议加入杀软白名单一次。
- 跨平台包在控制台“启用”时只做分发，不写入本机升级请求（`localUpgrade=false`）。

## 8. 验证计划

1. 单测：请求/状态读写、swap 顺序、回滚、启动修复、签名包查找、已运行幂等、缺包不伤服务。
2. VM（Windows）：手动发一版 → 上传下一版 pkg → 控制台启用 → 观察 watchdog 日志、进程路径仍为
   `phaethon.exe`、版本变为目标版本、防火墙规则仍生效。
3. QG（Linux）：同上，验证路径不变、OpenRC 服务仍可管理。
4. 故障注入：坏包 / ready 失败 → 自动回滚；升级中杀 watchdog → 启动修复。
5. 两项通过后再扩散到 jf/gg/mb/qgw/desk-b/ms。

## 9. Windows 外部 updater 替换（2026-12-28）

### 问题

Windows 上 watchdog 自己就是从稳定路径 `phaethon.exe` 运行的，`ReplaceFileW` 无法
替换正在被映射的镜像，重试 5s 后必然降级为「先 `phaethon.exe → .old`，再
`.new → phaethon.exe`」。这两步之间稳定路径不存在：此时若 watchdog 被终止（关闭
终端、被杀软卡住、断电），目录里只剩 `phaethon.exe.new` 而没有 `phaethon.exe`。
同时 `repairInterruptedUpgrade` 只在 watchdog 启动时运行，没有 exe 就没有进程可
启动，无法自愈。

2026-12-28 现场实锤补充：`ReplaceFileW` 失败本身也不是无副作用的——win 两次失败
都出现“先把 `phaethon.exe` 移成 `.old`、随后放置 `.new` 失败”，稳定路径直接缺失；
旧代码把这种失败误判为 `stableUnchanged=true`，回滚后仍无法拉起 worker。

### 方案：外部 updater 进程

Windows（`externalUpgradeSwap=true`）的升级流程：

1. 旧 watchdog 仍负责停 worker、安装资产、写 marker；
2. 它把**自己**复制成同目录固定名 `phaethon-updater.exe`（先写 `.tmp` 再
   rename 覆盖，停 worker 之前完成；失败即中止升级、不打断服务），以
   `PHAETHON_UPGRADER=1` 启动（`DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP`，
   不继承 worker/handoff/updater 环境变量），随后立即退出；
3. updater 从自己的镜像运行，**不映射 `phaethon.exe`**。它先等待旧 watchdog 与
   旧 worker 的 PID 退出、实例锁释放；替换时先把当前 exe 复制为备份，再用
   `MoveFileEx(REPLACE_EXISTING)` 把 `.new` 直接覆盖到稳定路径（原子目录项替换：
   成功即新版，失败旧 exe 原样保留），**不执行 rename-away 两步操作**，因此稳定
   路径永不缺失；原子替换失败只做安全回滚，不退回两步 rename；
4. 替换成功后复用 watchdog handoff 协议启动新 watchdog：新 worker ready 且版本
   等于目标版本 → 写成功状态、清请求/marker；失败 → 恢复备份、清请求、重启旧
   watchdog 并记录 `failed-rolled-back`；
5. 进程任意时刻被杀：稳定路径只会是旧版或新版；残留的 upgrade-request/marker 由
   下一个 watchdog 启动时幂等完成或回滚；固定名 `phaethon-updater.exe` 及其
   `.tmp`（以及历史 `*-updater-<pid>.exe`）在启动 30s 后及下次替换前清理。
   固定名便于把 helper 一次性加入防火墙/AV 白名单；升级串行执行，无需按 PID 区分。

### 纵深防御

- `repairInterruptedUpgrade` 启动时仍按 marker/.old/.old2/.new 修复缺失 exe；
- watchdog 运行期 monitor tick 发现稳定路径缺失时也会调用该修复，不再只能等重启；
- handoff / worker 环境统一剔除 updater 变量，避免新 watchdog 误入 updater 模式。

首版修复发布时，正在运行的旧 watchdog 仍执行旧替换逻辑，因此**这次升级**
不能关闭终端/不要杀进程；升级到带 updater 的版本之后的所有 Windows 升级均走原子路径。

### 2026-12-29 win 现场补充

win 节点在 updater 独立运行、旧 phaethon 进程均已退出的窗口内，原子替换
`phaethon.exe.new -> phaethon.exe` 仍持续返回 `Access denied`（旧 exe 保持完整，
updater 安全回滚并重新拉起旧 watchdog，节点未掉线）。vm/qgw 同包升级正常。
已排除旧 `ReplaceFileW` 半破坏路径；持有者/过滤驱动原因待 win 上线后继续定位，
详见 `docs/issues/win-upgrade-access-denied-20261229.md`。当前代码保持 updater +
原子替换（零窗口），不退回两步 rename。


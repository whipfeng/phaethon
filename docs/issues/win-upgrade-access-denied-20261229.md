# win 升级原子替换 Access denied（已定位，2026-12-29）

状态：根因已确认（360 安全卫士文件保护拦截），v238 已恢复运行
关联：`docs/plans/watchdog_self_replace_upgrade.md` §9、`upgrade_swap_windows.go`、`upgrade_updater.go`

## 根因（2026-12-29 实锤）

360 安全卫士的「修改 系统运行的重要文件」防护（自动阻止）拦截了所有对
`<deploy-dir>\phaethon.exe` 的重命名操作。360 日志逐条对应每次失败：

- 00:10、01:13、06:46-06:56、07:06、21:22 的失败时间点，360 均记录
  `[自动阻止] 修改 系统运行的重要文件 / 动作：重命名`，进程为
  `<deploy-dir>\phaethon-updater.exe`（或 `phaethon-updater-<pid>.exe`、
  `powershell.exe`、`phaethon.exe.old`），目标路径均为
  `<deploy-dir>\phaethon.exe`。
- 该拦截发生在 360 内核过滤驱动层，用户态看到的就是
  `MoveFileEx(REPLACE_EXISTING)` / `Rename-Item` 返回 `Access denied`。
- 即使把部署目录加入 360「信任目录」，该「重要文件」防护模块仍继续拦截
  （21:22 的 v238 升级尝试仍被自动阻止）；而在资源管理器里手工重命名可成功。
- 360 同期还拦截/清除了诊断工具（`handle64.exe` 驱动、测试 sleeper 程序）以及
  `powershell.exe` 拉起 `phaethon.exe` / `explorer.exe` 等操作。

## 结论与处置

- 不是 phaethon 升级代码的权限/文件锁问题；v238 的原子替换失败时旧 exe 保持不变
  并安全回滚，行为正确（v223 两步 rename 在 360 拦截下会留下稳定路径缺失窗口，
  该问题已由 v238 原子替换消除）。
- win 已通过手工把 `.new` 重命名为 `phaethon.exe` 恢复到 v238 并上线。
- 后续要让 win 自动升级成功，需在 360 中放行/关闭该防护：将
  `phaethon-updater.exe`（或整个部署目录）加入 360 木马防火墙/文件保护白名单，
  或关闭「系统运行的重要文件」防护，或卸载 360。

## 现象

win 在 watchdog/worker 都已退出、updater 进程独立运行时，原子替换
`phaethon.exe.new -> phaethon.exe`（`MoveFileEx(REPLACE_EXISTING)`）持续返回
`Access denied`，20 次重试（约 5 秒）全部失败；旧 `phaethon.exe` 保持完整，
updater 安全回滚并重新拉起旧 watchdog，节点在线未掉线。

代表性日志（脱敏）：

```
updater start: pid=<updater> target=<new> old=<old> exe=<deploy-dir>\phaethon.exe
updater: swap failed: replace stable binary: rename <deploy-dir>\phaethon.exe.new <deploy-dir>\phaethon.exe: Access is denied.
updater: stable executable untouched; keeping it
handoff: new watchdog ready pid=<pid> version=<old>
updater: rollback finished ...
```

## 已排除 / 已确认

- 替换逻辑为“复制备份 + `MoveFileEx(REPLACE_EXISTING)`”，没有 rename-away；
  失败时稳定路径未缺失，回滚正常，因此不是旧版 `ReplaceFileW` 半破坏问题。
- 进程探测（独立脚本在升级窗口每 100ms 采样 `Get-Process phaethon`）显示：
  替换失败窗口内**没有任何 phaethon 进程**，之后才由回滚拉起新 watchdog+worker。
- 同一台 win 上，对**非运行中的 `phaethon.exe` 副本**用同样 API 替换成功；
  对运行中的普通 exe 做直接覆盖失败（`Access denied`）、两步 rename 成功。
- 已确认为 360 安全卫士的「修改 系统运行的重要文件」防护拦截（见上节）；
  360 的拦截日志与每次失败时间点逐条吻合。
- 曾尝试把部署目录加入 360「信任目录」，但 21:22 的升级尝试仍被自动阻止，
  说明需要放行到具体防护模块/程序（或关闭该防护），仅信任目录不够。
- vm、qgw（同为 Windows 包）同样流程升级成功，未出现 Access denied。

## 后续建议

1. win 侧在 360 中把 `phaethon-updater.exe`（或部署目录）加入木马防火墙/文件保护
   白名单，或关闭「系统运行的重要文件」防护，或卸载 360；否则自动升级仍会被拦。
2. 保持 updater 原子替换（零窗口）与失败安全回滚，不退回两步 rename。
3. 如其它 Windows 节点也装同类安全软件，升级前先确认放行策略。

## 当前代码策略

- 保留独立 updater（固定名 `phaethon-updater.exe`）执行原子替换；
- 原子替换失败只做安全回滚，不再 fallback 到两步 rename（避免重新引入缺失窗口）；
- 启动/运行期缺失 exe 的恢复逻辑保留，仅作历史残留兜底。

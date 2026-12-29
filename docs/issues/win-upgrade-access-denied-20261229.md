# win 升级原子替换 Access denied（待查，2026-12-29）

状态：待定位（win 当前离线，等上线后继续）
关联：`docs/plans/watchdog_self_replace_upgrade.md` §9、`upgrade_swap_windows.go`、`upgrade_updater.go`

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
- 曾怀疑 360 安全卫士（win 上 `fltmc` 有 `360AntiSteal`/`360Box64`/`360FsFlt`，
  且 `ZhuDongFangYu.exe` 在运行），但：
  - 360 目录在失败时间窗没有对应拦截日志；
  - 对副本的原子替换在 360 运行时成功；
  - 因此暂不能归因于 360，需要进一步取证。
- vm、qgw（同为 Windows 包）同样流程升级成功，未出现 Access denied。

## 待查方向（win 上线后）

1. 在升级替换窗口用 Restart Manager / 句柄枚举（`RmGetList` 或 Sysinternals handle）
   列出持有 `phaethon.exe` 的进程；确认是残留进程对象句柄、父进程句柄、还是过滤驱动。
2. 对比 360 停止/加入目录信任前后的原子替换结果；确认是否为其文件保护/过滤驱动。
3. 检查旧 watchdog 的父进程/进程对象是否仍被外部持有（例如由终端启动时父进程持有句柄）；
   如成立，考虑 watchdog 启动时自脱离/reexec，使旧进程退出后镜像引用立即释放。
4. 确认后决定：保持 updater 原子替换（零窗口）并消除锁持有者；不退回两步 rename。

## 当前代码策略

- 保留独立 updater（固定名 `phaethon-updater.exe`）执行原子替换；
- 原子替换失败只做安全回滚，不再 fallback 到两步 rename（避免重新引入缺失窗口）；
- 启动/运行期缺失 exe 的恢复逻辑保留，仅作历史残留兜底。

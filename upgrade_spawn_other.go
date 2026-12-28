//go:build !windows

package main

import "syscall"

// externalUpgradeSwap is false on POSIX: os.Rename replaces the directory entry
// atomically, so the stable path is never absent.
const externalUpgradeSwap = false

func detachedProcSys() *syscall.SysProcAttr { return nil }

//go:build windows

package main

import (
	"syscall"

	"golang.org/x/sys/windows"
)

// externalUpgradeSwap is true where the running watchdog itself maps the
// stable executable (Windows), so replacing it in-process cannot be atomic and
// must be delegated to a detached updater process.
const externalUpgradeSwap = true

// detachedProcSys starts a child detached from the parent's console so closing
// the terminal (CTRL_CLOSE_EVENT) cannot kill an in-flight upgrade handoff.
func detachedProcSys() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS,
		HideWindow:    true,
	}
}

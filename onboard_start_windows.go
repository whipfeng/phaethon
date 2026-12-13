//go:build windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows"
)

// startDetachedService 以独立进程拉起主服务，使 onboard/bootstrap 退出后
// 服务继续运行。stdout/stderr 落到 data/logs/phaethon.out，不继承父控制台。
func startDetachedService(exe, workdir string) error {
	logDir := filepath.Join(workdir, "data", "logs")
	if err := os.MkdirAll(logDir, 0755); err != nil {
		return err
	}
	lf, err := os.OpenFile(filepath.Join(logDir, "phaethon.out"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return err
	}
	defer lf.Close()

	cmd := exec.Command(exe)
	cmd.Dir = workdir
	cmd.Stdin = nil
	cmd.Stdout = lf
	cmd.Stderr = lf
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW,
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

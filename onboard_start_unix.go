//go:build !windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

// startDetachedService 以独立会话拉起主服务（setsid + 不继承终端），使
// onboard/bootstrap 退出后服务继续运行。输出落到 data/logs/phaethon.out。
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
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

//go:build windows

package db

import (
	"os"
	"path/filepath"
)

// defaultDBKeyPath 是 Windows 下数据库字段加密密钥的默认路径（位于 dataDir 之外）。
// 权限由目录 ACL 控制（仅管理员/SYSTEM 可读）。
func defaultDBKeyPath() string {
	if pd := os.Getenv("ProgramData"); pd != "" {
		return filepath.Join(pd, "phaethon", "db.key")
	}
	return `C:\ProgramData\phaethon\db.key`
}

// checkDBKeyFilePerms 在 Windows 上由 ACL 控制，不做 Unix mode 检查。
func checkDBKeyFilePerms(fi os.FileInfo, path string) error {
	return nil
}

//go:build windows

package db

import (
	"os"
	"path/filepath"
)

// defaultDBKeyPath 是 Windows 下数据库字段加密密钥的默认路径（位于 dataDir 之外）。
// 目录/文件权限由部署侧 ACL 负责，应用只要求可读。
func defaultDBKeyPath() string {
	if pd := os.Getenv("ProgramData"); pd != "" {
		return filepath.Join(pd, "phaethon", "db.key")
	}
	return `C:\ProgramData\phaethon\db.key`
}

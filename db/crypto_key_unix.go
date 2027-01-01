//go:build !windows

package db

import (
	"os"
	"path/filepath"
)

// defaultDBKeyPath 是 Unix/macOS 下数据库字段加密密钥的默认路径：
// 用户配置目录（Linux ~/.config、macOS ~/Library/Application Support）下的
// phaethon/db.key，位于 dataDir 之外。
func defaultDBKeyPath() string {
	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		return ""
	}
	return filepath.Join(dir, "phaethon", "db.key")
}

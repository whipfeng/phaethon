//go:build !windows

package db

import (
	"fmt"
	"os"
)

// defaultDBKeyPath 是 Unix 下数据库字段加密密钥的默认路径（位于 dataDir 之外）。
func defaultDBKeyPath() string {
	return "/etc/phaethon/db.key"
}

// checkDBKeyFilePerms 拒绝 group/other 可读写的密钥文件。
func checkDBKeyFilePerms(fi os.FileInfo, path string) error {
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("数据库密钥文件 %s 权限过宽 (%04o)，请设为 0600 或 0400", path, fi.Mode().Perm())
	}
	return nil
}

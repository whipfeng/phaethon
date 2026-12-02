package admin

import (
	"os"
	"path/filepath"
	"testing"

	"phaethon/db"
)

// 单目录布局语义测试（batch-package-operations.md §7）：
// 1) 遗留 pending 目录启动迁移进 packages 且幂等；
// 2) 激活是元数据转换（Published=true + retention），不搬移文件。

func TestMigrateLegacyPendingDir(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	legacyID := "aa4e0b1c6d2f4890abcdef0123456789"
	activeID := "bb4e0b1c6d2f4890abcdef0123456789"
	if err := os.MkdirAll(legacyPendingDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(packagesDir, 0755); err != nil {
		t.Fatal(err)
	}
	legacyPkg := filepath.Join(legacyPendingDir, legacyID+".pkg")
	legacyJSON := filepath.Join(legacyPendingDir, legacyID+".json")
	activePkg := filepath.Join(packagesDir, activeID+".pkg")
	for _, p := range []string{legacyPkg, legacyJSON, activePkg} {
		if err := os.WriteFile(p, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	migrateLegacyPendingDir()

	// 遗留文件已搬入 packages，遗留目录已删除
	for _, p := range []string{legacyPkg, legacyJSON} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("legacy file still present: %s", p)
		}
	}
	if _, err := os.Stat(filepath.Join(packagesDir, legacyID+".pkg")); err != nil {
		t.Fatalf("migrated pkg missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(packagesDir, legacyID+".json")); err != nil {
		t.Fatalf("migrated json missing: %v", err)
	}
	if _, err := os.Stat(legacyPendingDir); !os.IsNotExist(err) {
		t.Fatalf("legacy dir still present")
	}
	if _, err := os.Stat(activePkg); err != nil {
		t.Fatalf("pre-existing pkg disturbed: %v", err)
	}

	// 幂等：目录已不存在时再次调用是 no-op
	migrateLegacyPendingDir()
}

func TestActivatePackageMetaPublishesWithoutMove(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := db.Init(filepath.Join(dir, "pkg-activate-test.db")); err != nil {
		t.Fatal(err)
	}

	id := "cc4e0b1c6d2f4890abcdef0123456789"
	if err := os.MkdirAll(packagesDir, 0755); err != nil {
		t.Fatal(err)
	}
	pkgPath := filepath.Join(packagesDir, id+".pkg")
	if err := os.WriteFile(pkgPath, []byte("pkg-bytes"), 0644); err != nil {
		t.Fatal(err)
	}
	meta := &db.PackageMeta{
		ID:        id,
		Version:   "v9.9.9",
		Platform:  "linux",
		Arch:      "amd64",
		Published: false,
	}
	if err := db.PutPackage(meta); err != nil {
		t.Fatal(err)
	}

	s := &AdminServer{}
	if err := s.activatePackageMeta(meta); err != nil {
		t.Fatalf("activatePackageMeta: %v", err)
	}

	if !meta.Published {
		t.Fatal("meta.Published should be true after activation")
	}
	stored, err := db.GetPackage(id)
	if err != nil {
		t.Fatal(err)
	}
	if !stored.Published {
		t.Fatal("persisted meta.Published should be true")
	}
	// 单目录布局：激活不搬移文件
	if _, err := os.Stat(pkgPath); err != nil {
		t.Fatalf("package file must stay in place: %v", err)
	}
}

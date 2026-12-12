package db

import (
	"os"
	"path/filepath"
	"testing"

	"phaethon/config"
)

func writeBootstrapSubscriptions(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, config.BootstrapSubscriptionsFilename), []byte(body), 0600); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func TestImportBootstrapSubscriptionsFirstStart(t *testing.T) {
	if err := Init(filepath.Join(t.TempDir(), "bootstrap-sub.db")); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = Close() })

	idDir := t.TempDir()
	writeBootstrapSubscriptions(t, idDir, `[
		{"name":"default","url":"https://example.com/sub"},
		{"name":"backup","url":"https://example.net/sub2","interval":120}
	]`)

	if err := ImportBootstrapSubscriptions(idDir); err != nil {
		t.Fatalf("import: %v", err)
	}
	subs, err := ListSubscriptions()
	if err != nil || len(subs) != 2 {
		t.Fatalf("subs=%d err=%v, want 2", len(subs), err)
	}

	// 二次导入是 no-op（DB 已有订阅）。
	if err := ImportBootstrapSubscriptions(idDir); err != nil {
		t.Fatalf("second import: %v", err)
	}
	if subs, _ = ListSubscriptions(); len(subs) != 2 {
		t.Fatalf("second import duplicated: %d", len(subs))
	}
}

func TestImportBootstrapSubscriptionsRespectsLocalState(t *testing.T) {
	if err := Init(filepath.Join(t.TempDir(), "bootstrap-sub-existing.db")); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = Close() })

	if err := PutSubscription(&config.Subscription{Name: "local", URL: "https://example.com/local"}); err != nil {
		t.Fatalf("put local: %v", err)
	}
	idDir := t.TempDir()
	writeBootstrapSubscriptions(t, idDir, `[{"name":"default","url":"https://example.com/sub"}]`)

	if err := ImportBootstrapSubscriptions(idDir); err != nil {
		t.Fatalf("import: %v", err)
	}
	subs, _ := ListSubscriptions()
	if len(subs) != 1 || subs[0].Name != "local" {
		t.Fatalf("local state must win: %+v", subs)
	}
}

func TestImportBootstrapSubscriptionsRejectsInvalid(t *testing.T) {
	if err := Init(filepath.Join(t.TempDir(), "bootstrap-sub-invalid.db")); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = Close() })

	idDir := t.TempDir()
	writeBootstrapSubscriptions(t, idDir, `[{"name":"bad","url":"ftp://example.com/sub"}]`)
	if err := ImportBootstrapSubscriptions(idDir); err == nil {
		t.Fatal("invalid subscription file must be rejected")
	}
	if subs, _ := ListSubscriptions(); len(subs) != 0 {
		t.Fatalf("invalid file must not import anything: %+v", subs)
	}
}

package main

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"phaethon/db"
	"phaethon/mesh"
	"phaethon/tun"
	"phaethon/util"
)

// DB/log filenames follow the running binary's base name (util.AppFileBase),
// so renamed deployments get matching on-disk names without a cutover.
func TestAppFileBaseFollowsBinaryName(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Skipf("cannot determine executable path: %v", err)
	}
	want := strings.TrimSuffix(filepath.Base(exe), ".exe")
	if got := util.AppFileBase(); got != want {
		t.Fatalf("AppFileBase() = %q, want %q (base of %q)", got, want, exe)
	}
	if util.AppFileBase() == "" {
		t.Fatal("AppFileBase() returned empty string")
	}
}

func TestEnsureTUNStackRecoversStoppedStack(t *testing.T) {
	if err := db.Init(t.TempDir() + "/tun-recovery-test.db"); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	engine := tun.NewManager()
	engine.SetNetstack(mesh.NewNetstack())
	_, subnet, err := net.ParseCIDR("100.64.0.0/24")
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.ConfigureMeshAddresses(subnet); err != nil {
		t.Fatalf("configure addresses: %v", err)
	}
	t.Cleanup(func() { _ = engine.StopStack() })

	if engine.IsEnabled() {
		t.Fatal("new netstack must start stopped")
	}
	if err := ensureTUNStack(engine); err != nil {
		t.Fatalf("initial stack start: %v", err)
	}
	if !engine.IsEnabled() {
		t.Fatal("stack not running after initial recovery")
	}
	if err := engine.StopStack(); err != nil {
		t.Fatalf("stop stack: %v", err)
	}
	if engine.IsEnabled() {
		t.Fatal("stack still running after stop")
	}
	if err := ensureTUNStack(engine); err != nil {
		t.Fatalf("restart stopped stack: %v", err)
	}
	if !engine.IsEnabled() {
		t.Fatal("stack not running after restart")
	}
	if err := ensureTUNStack(engine); err != nil {
		t.Fatalf("running stack recovery must be a no-op: %v", err)
	}
}

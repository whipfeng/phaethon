package main

import (
	"os"
	"path/filepath"
	"phaethon/util"
	"strings"
	"testing"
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

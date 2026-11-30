package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// appFileBase derives DB/log filenames from the running binary, so a renamed
// deployment (e.g. sensitive environments) keeps consistent on-disk names.
func TestAppFileBaseFollowsBinaryName(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Skipf("cannot determine executable path: %v", err)
	}
	want := strings.TrimSuffix(filepath.Base(exe), ".exe")
	if got := appFileBase(); got != want {
		t.Fatalf("appFileBase() = %q, want %q (base of %q)", got, want, exe)
	}
	if appFileBase() == "" {
		t.Fatal("appFileBase() returned empty string")
	}
}

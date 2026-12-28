//go:build windows

package main

import (
	"path/filepath"
	"testing"
)

func TestInstallBinaryRecoversStagedWhenStableMissing(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "phaethon.exe")
	writeFile(t, exe+".new", "next")
	writeFile(t, exe+".old", "previous")

	if err := installBinary(exe, exe+".new", exe+".old"); err != nil {
		t.Fatalf("installBinary: %v", err)
	}
	if got := readFile(t, exe); got != "next" {
		t.Fatalf("stable path = %q, want next", got)
	}
}

func TestInstallBinaryRestoresBackupWhenStagedMissingAndStableMissing(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "phaethon.exe")
	writeFile(t, exe+".old", "previous")

	err := installBinary(exe, exe+".new", exe+".old")
	if err == nil {
		t.Fatal("installBinary succeeded without a staged binary")
	}
	ie, ok := err.(*installError)
	if !ok || !ie.stableUnchanged {
		t.Fatalf("error = %#v, want installError with stableUnchanged=true after restoring backup", err)
	}
	if got := readFile(t, exe); got != "previous" {
		t.Fatalf("stable path = %q, want previous", got)
	}
}

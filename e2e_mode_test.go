package main

import (
	"os"
	"testing"
)

func TestLegacyE2EMode(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("PHAETHON_E2E", "")
	t.Setenv("PHAETHON_E2E_REQUIRED", "")
	if got := legacyE2EMode(); got != "" {
		t.Fatalf("no legacy switch: got %q want empty", got)
	}

	t.Setenv("PHAETHON_E2E", "required")
	if got := legacyE2EMode(); got != "required" {
		t.Fatalf("env required: got %q", got)
	}

	t.Setenv("PHAETHON_E2E", "1")
	t.Setenv("PHAETHON_E2E_REQUIRED", "1")
	if got := legacyE2EMode(); got != "required" {
		t.Fatalf("env 1 + required bit: got %q", got)
	}

	t.Setenv("PHAETHON_E2E_REQUIRED", "0")
	if got := legacyE2EMode(); got != "optional" {
		t.Fatalf("env 1: got %q", got)
	}

	t.Setenv("PHAETHON_E2E", "0")
	if got := legacyE2EMode(); got != "off" {
		t.Fatalf("env 0: got %q", got)
	}

	t.Setenv("PHAETHON_E2E", "")
	if err := os.WriteFile("e2e.required", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := legacyE2EMode(); got != "required" {
		t.Fatalf("marker required: got %q", got)
	}
	_ = os.Remove("e2e.required")
	if err := os.WriteFile("e2e.enable", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := legacyE2EMode(); got != "optional" {
		t.Fatalf("marker enable: got %q", got)
	}
}

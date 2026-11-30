package main

import (
	"os"
	"path/filepath"
	"testing"
)

// resolveArtifactPath must prefer the neutral name, fall back to the legacy
// name in place (rollback compatibility with pre-rename binaries), and return
// the neutral name for fresh creation.
func TestResolveArtifactPath(t *testing.T) {
	dir := t.TempDir()

	// Fresh: neither exists -> neutral name for creation.
	if got := resolveArtifactPath(dir, appDBFile, legacyDBFile); got != filepath.Join(dir, appDBFile) {
		t.Fatalf("fresh: got %q", got)
	}

	// Legacy only -> use legacy in place (no rename; rollback-safe).
	if err := os.WriteFile(filepath.Join(dir, legacyDBFile), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := resolveArtifactPath(dir, appDBFile, legacyDBFile); got != filepath.Join(dir, legacyDBFile) {
		t.Fatalf("legacy: got %q", got)
	}

	// Both exist -> neutral name wins (renamed deployment with leftover).
	if err := os.WriteFile(filepath.Join(dir, appDBFile), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := resolveArtifactPath(dir, appDBFile, legacyDBFile); got != filepath.Join(dir, appDBFile) {
		t.Fatalf("both: got %q", got)
	}
}

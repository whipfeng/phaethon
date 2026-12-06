package db

import (
	"bufio"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

// TestInteractiveInitAsksOneQuestionAtATime guarantees the wizard consumes
// exactly one answer per numbered question and persists what was entered.
// The old failure mode was silent: prompts were emitted into a line-oriented
// pipe, never displayed, and every ReadString error was ignored.
func TestInteractiveInitAsksOneQuestionAtATime(t *testing.T) {
	if err := Init(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer Close()

	// answer 1: default bind, 2: default port, 3: no auth, 4: node id, 5: skip subscription.
	in := strings.NewReader("\n\n\nint-test-node\n\n")
	out := new(strings.Builder)

	if err := interactiveInit(bufio.NewReader(in), out, false); err != nil {
		t.Fatalf("interactiveInit failed: %v\noutput:\n%s", err, out.String())
	}

	admin, err := GetAdminConfig()
	if err != nil {
		t.Fatalf("GetAdminConfig failed: %v", err)
	}
	if admin == nil {
		t.Fatal("admin config not stored")
	}
	if admin.Addr != "127.0.0.1:39999" {
		t.Fatalf("admin addr = %q, want 127.0.0.1:39999", admin.Addr)
	}
	if admin.AuthEnabled {
		t.Fatal("auth must stay disabled when the answer is empty")
	}

	mesh, err := GetMeshConfig()
	if err != nil {
		t.Fatalf("GetMeshConfig failed: %v", err)
	}
	if mesh == nil || mesh.NodeID != "int-test-node" {
		t.Fatalf("mesh node id = %v, want int-test-node", mesh)
	}

	sub, err := GetSubscription("default")
	if err != nil && !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetSubscription failed: %v", err)
	}
	if sub != nil {
		t.Fatalf("subscription stored despite blank answer: %+v", sub)
	}

	printed := out.String()
	for _, want := range []string{"[1/5]", "[2/5]", "[3/5]", "[4/5]", "[5/5]"} {
		if !strings.Contains(printed, want) {
			t.Fatalf("output missing %s:\n%s", want, printed)
		}
	}
}

// TestInteractiveInitStoresSubscription covers the optional 5th step: a valid
// http(s) URL becomes the default subscription, and the wizard still completes.
func TestInteractiveInitStoresSubscription(t *testing.T) {
	if err := Init(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer Close()

	in := strings.NewReader("\n\n\nint-sub-node\nhttps://example.com/sub\n")
	out := new(strings.Builder)
	if err := interactiveInit(bufio.NewReader(in), out, false); err != nil {
		t.Fatalf("interactiveInit failed: %v\noutput:\n%s", err, out.String())
	}

	sub, err := GetSubscription("default")
	if err != nil {
		t.Fatalf("GetSubscription failed: %v", err)
	}
	if sub == nil || sub.URL != "https://example.com/sub" {
		t.Fatalf("subscription = %+v, want default with URL", sub)
	}
}

// TestInteractiveInitInvalidSubscriptionSkipsUpsert covers the rejection branch:
// a non-http(s) URL is skipped with a hint, nothing is stored, and the wizard
// still completes.
func TestInteractiveInitInvalidSubscriptionSkipsUpsert(t *testing.T) {
	if err := Init(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	defer Close()

	in := strings.NewReader("\n\n\nint-bad-sub\nftp://example.com/sub\n")
	out := new(strings.Builder)
	if err := interactiveInit(bufio.NewReader(in), out, false); err != nil {
		t.Fatalf("interactiveInit failed: %v\noutput:\n%s", err, out.String())
	}

	sub, err := GetSubscription("default")
	if err != nil && !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetSubscription failed: %v", err)
	}
	if sub != nil {
		t.Fatalf("subscription stored for invalid URL: %+v", sub)
	}
	if !strings.Contains(out.String(), "已跳过") {
		t.Fatalf("output missing skip hint:\n%s", out.String())
	}
	mesh, err := GetMeshConfig()
	if err != nil || mesh == nil || mesh.NodeID != "int-bad-sub" {
		t.Fatalf("init did not complete: mesh=%+v err=%v", mesh, err)
	}
}

// TestInteractiveInitAbortsOnEOF ensures a closed stdin aborts the wizard
// instead of silently accepting defaults.
func TestInteractiveInitAbortsOnEOF(t *testing.T) {
	if err := interactiveInit(bufio.NewReader(strings.NewReader("")), io.Discard, false); err == nil {
		t.Fatal("expected error on immediate EOF")
	} else if !strings.Contains(err.Error(), "输入流已结束") {
		t.Fatalf("unexpected error: %v", err)
	}

	// Answer the first question, then EOF: must still abort before writing.
	if err := interactiveInit(bufio.NewReader(strings.NewReader("1\n")), io.Discard, false); err == nil {
		t.Fatal("expected error on EOF after the first answer")
	} else if !strings.Contains(err.Error(), "输入流已结束") {
		t.Fatalf("unexpected error: %v", err)
	}
}

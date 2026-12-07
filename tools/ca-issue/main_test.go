package main

import (
	"crypto/x509"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"phaethon/identity"
)

func setupCA(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := cmdInit(dir); err != nil {
		t.Fatalf("init: %v", err)
	}
	return dir
}

func TestIssueProducesLoadableIdentity(t *testing.T) {
	caDir := setupCA(t)
	out := filepath.Join(t.TempDir(), "identity")
	if err := cmdIssue(caDir, "vm", out, false); err != nil {
		t.Fatalf("issue: %v", err)
	}
	certPEM, err := os.ReadFile(filepath.Join(out, "node.crt"))
	if err != nil {
		t.Fatalf("read node.crt: %v", err)
	}
	keyPEM, err := os.ReadFile(filepath.Join(out, "node.key"))
	if err != nil {
		t.Fatalf("read node.key: %v", err)
	}
	caPEM, err := os.ReadFile(filepath.Join(out, "ca.crt"))
	if err != nil {
		t.Fatalf("read ca.crt: %v", err)
	}
	// 用节点的 identity 加载器验收：链验 + CN 提取必须通过。
	id, err := identity.Parse(certPEM, keyPEM, caPEM)
	if err != nil {
		t.Fatalf("identity.Parse: %v", err)
	}
	if id.NodeID != "vm" {
		t.Fatalf("NodeID = %q, want vm", id.NodeID)
	}
	foundServer, foundClient := false, false
	for _, e := range id.Leaf.ExtKeyUsage {
		switch e {
		case x509.ExtKeyUsageServerAuth:
			foundServer = true
		case x509.ExtKeyUsageClientAuth:
			foundClient = true
		}
	}
	if !foundServer || !foundClient {
		t.Fatal("节点证书必须双用（serverAuth+clientAuth）")
	}
}

func TestIssueDuplicateRejected(t *testing.T) {
	caDir := setupCA(t)
	out := t.TempDir()
	if err := cmdIssue(caDir, "qg", out, false); err != nil {
		t.Fatalf("issue 1: %v", err)
	}
	if err := cmdIssue(caDir, "qg", out, false); err == nil {
		t.Fatal("duplicate issue without renew must fail")
	}
	if err := cmdIssue(caDir, "qg", out, true); err != nil {
		t.Fatalf("renew issue: %v", err)
	}
	reg, err := loadRegistry(caDir)
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	active := 0
	for _, e := range reg.Nodes {
		if e.NodeID == "qg" && e.Active {
			active++
		}
	}
	if active != 1 {
		t.Fatalf("active entries for qg = %d, want 1（换证即吊销旧条目）", active)
	}
}

func TestNamespaceValidation(t *testing.T) {
	for _, bad := range []string{"", "all", "bad node!", "-lead", "a{b", strings.Repeat("n", 65)} {
		if err := validateNodeID(bad); err == nil {
			t.Fatalf("validateNodeID(%q) = nil, want error", bad)
		}
	}
	for _, ok := range []string{"mb", "qgw", "ylaio", "desk.zq_2"} {
		if err := validateNodeID(ok); err != nil {
			t.Fatalf("validateNodeID(%q) = %v, want nil", ok, err)
		}
	}
}

func TestRevokeAllowsReissue(t *testing.T) {
	caDir := setupCA(t)
	out := t.TempDir()
	if err := cmdIssue(caDir, "gg", out, false); err != nil {
		t.Fatalf("issue: %v", err)
	}
	if err := cmdRevoke(caDir, "gg"); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	// 已无可吊销条目 → 报错。
	if err := cmdRevoke(caDir, "gg"); err == nil {
		t.Fatal("revoke without active cert must fail")
	}
	// 吊销后允许重新签发（身份恢复 = 新密钥重签）。
	if err := cmdIssue(caDir, "gg", out, false); err != nil {
		t.Fatalf("reissue after revoke: %v", err)
	}
	reg, err := loadRegistry(caDir)
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	active := 0
	for _, e := range reg.Nodes {
		if e.NodeID == "gg" && e.Active {
			active++
		}
	}
	if active != 1 {
		t.Fatalf("active entries for gg = %d, want 1", active)
	}
}

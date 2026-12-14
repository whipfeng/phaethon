package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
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
	if err := cmdIssue(caDir, "vm", out, false, nil, "", ""); err != nil {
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
	if err := cmdIssue(caDir, "qg", out, false, nil, "", ""); err != nil {
		t.Fatalf("issue 1: %v", err)
	}
	if err := cmdIssue(caDir, "qg", out, false, nil, "", ""); err == nil {
		t.Fatal("duplicate issue without renew must fail")
	}
	if err := cmdIssue(caDir, "qg", out, true, nil, "", ""); err != nil {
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
		t.Fatalf("active entries for qg = %d, want 1", active)
	}
	retiring := 0
	for _, e := range reg.Nodes {
		if e.NodeID == "qg" && e.Retiring {
			retiring++
		}
	}
	if retiring != 1 {
		t.Fatalf("retiring entries for qg = %d, want 1（换证旧指纹保留到 retire）", retiring)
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

// TestRosterCmdProducesVerifiableRoster：ca-issue roster 产物经 identity
// 包验签通过（跨包一致性——签发在部署机，验证在节点）。
func TestRosterCmdProducesVerifiableRoster(t *testing.T) {
	caDir := setupCA(t)
	out := t.TempDir()
	if err := cmdIssue(caDir, "vm", out, false, nil, "", ""); err != nil {
		t.Fatalf("issue: %v", err)
	}
	rosterFile := filepath.Join(t.TempDir(), "roster.json")
	if err := cmdRoster(caDir, 42, rosterFile, ""); err != nil {
		t.Fatalf("roster: %v", err)
	}
	data, err := os.ReadFile(rosterFile)
	if err != nil {
		t.Fatalf("read roster: %v", err)
	}
	var roster identity.RosterLSA
	if err := json.Unmarshal(data, &roster); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if roster.Epoch != 42 || len(roster.Entries) != 1 || roster.Entries[0].NodeID != "vm" {
		t.Fatalf("roster content = %+v", roster)
	}
	// 用 CA 证书验签（identity.CACertFromPEM 即节点侧解析路径）。
	caPEM, err := os.ReadFile(filepath.Join(caDir, caCertFile))
	if err != nil {
		t.Fatalf("read ca.crt: %v", err)
	}
	caCert, err := identity.CACertFromPEM(caPEM)
	if err != nil {
		t.Fatalf("parse ca: %v", err)
	}
	if err := identity.VerifyRoster(&roster, caCert); err != nil {
		t.Fatalf("verify roster: %v", err)
	}

	// 空清单拒绝签发。
	if err := cmdRoster(filepath.Join(t.TempDir(), "empty"), 1, "", ""); err == nil {
		t.Fatal("empty registry roster must fail")
	}
}

func hasDNSName(cert *x509.Certificate, want string) bool {
	for _, n := range cert.DNSNames {
		if n == want {
			return true
		}
	}
	return false
}

func TestSplitSANs(t *testing.T) {
	dns, ips := splitSANs([]string{"api.example.com", "100.64.0.9", " ylaio.phn ", ""})
	if len(dns) != 2 || dns[0] != "api.example.com" || dns[1] != "ylaio.phn" {
		t.Fatalf("dns SANs = %v", dns)
	}
	if len(ips) != 1 || ips[0].String() != "100.64.0.9" {
		t.Fatalf("ip SANs = %v", ips)
	}
}

// TestRenewWithSANKeepsRetiringUntilRetire：换证带 SAN 时，旧指纹在
// retire 前必须继续出现在 roster 里（多指纹灰度），retire 后收窄为单指纹。
func TestRenewWithSANKeepsRetiringUntilRetire(t *testing.T) {
	caDir := setupCA(t)
	if err := cmdIssue(caDir, "ylaio", filepath.Join(t.TempDir(), "id1"), false, nil, "", ""); err != nil {
		t.Fatalf("issue old: %v", err)
	}
	out2 := filepath.Join(t.TempDir(), "id2")
	if err := cmdIssue(caDir, "ylaio", out2, true, []string{"api.example.com", "100.64.0.9"}, "", ""); err != nil {
		t.Fatalf("issue new: %v", err)
	}

	certPEM, _ := os.ReadFile(filepath.Join(out2, "node.crt"))
	keyPEM, _ := os.ReadFile(filepath.Join(out2, "node.key"))
	caPEM, _ := os.ReadFile(filepath.Join(out2, "ca.crt"))
	id, err := identity.Parse(certPEM, keyPEM, caPEM)
	if err != nil {
		t.Fatalf("parse renewed identity: %v", err)
	}
	for _, want := range []string{"ylaio.phn", "ylaio", "api.example.com"} {
		if !hasDNSName(id.Leaf, want) {
			t.Fatalf("DNS SANs = %v，缺少 %s", id.Leaf.DNSNames, want)
		}
	}
	if len(id.Leaf.IPAddresses) != 1 || id.Leaf.IPAddresses[0].String() != "100.64.0.9" {
		t.Fatalf("IP SANs = %v", id.Leaf.IPAddresses)
	}

	rosterFile := filepath.Join(t.TempDir(), "roster.json")
	if err := cmdRoster(caDir, 100, rosterFile, ""); err != nil {
		t.Fatalf("roster before retire: %v", err)
	}
	data, _ := os.ReadFile(rosterFile)
	var roster identity.RosterLSA
	if err := json.Unmarshal(data, &roster); err != nil {
		t.Fatalf("unmarshal roster: %v", err)
	}
	if len(roster.Entries) != 2 {
		t.Fatalf("rotation roster entries = %d, want 2（旧+新）", len(roster.Entries))
	}

	if err := cmdRetire(caDir, "ylaio"); err != nil {
		t.Fatalf("retire: %v", err)
	}
	if err := cmdRoster(caDir, 101, rosterFile, ""); err != nil {
		t.Fatalf("roster after retire: %v", err)
	}
	data, _ = os.ReadFile(rosterFile)
	var narrowed identity.RosterLSA
	if err := json.Unmarshal(data, &narrowed); err != nil {
		t.Fatalf("unmarshal narrowed roster: %v", err)
	}
	if len(narrowed.Entries) != 1 {
		t.Fatalf("narrowed roster entries = %d, want 1", len(narrowed.Entries))
	}
}

// TestOpsEntryInRoster: an ops certificate registered via ops gets merged into
// the roster under nodeID "all" with its DER fingerprint.
func TestOpsEntryInRoster(t *testing.T) {
	caDir := setupCA(t)
	out := t.TempDir()
	if err := cmdIssue(caDir, "clientop", out, false, nil, "", ""); err != nil {
		t.Fatalf("issue ops cert: %v", err)
	}
	certPath := filepath.Join(out, "node.crt")
	if err := cmdOps(caDir, "all", certPath); err != nil {
		t.Fatalf("ops: %v", err)
	}
	rosterFile := filepath.Join(t.TempDir(), "roster.json")
	if err := cmdRoster(caDir, 55, rosterFile, ""); err != nil {
		t.Fatalf("roster: %v", err)
	}
	data, err := os.ReadFile(rosterFile)
	if err != nil {
		t.Fatalf("read roster: %v", err)
	}
	var roster identity.RosterLSA
	if err := json.Unmarshal(data, &roster); err != nil {
		t.Fatalf("unmarshal roster: %v", err)
	}

	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatalf("read ops cert: %v", err)
	}
	block, _ := pem.Decode(certPEM)
	if block == nil {
		t.Fatal("decode ops cert")
	}
	want := fmt.Sprintf("%x", sha256.Sum256(block.Bytes))

	found := false
	for _, e := range roster.Entries {
		if e.NodeID != "all" {
			continue
		}
		found = true
		if e.Fingerprint != want {
			t.Fatalf("ops fingerprint = %s, want %s", e.Fingerprint, want)
		}
	}
	if !found {
		t.Fatal("ops entry missing from roster")
	}
}

func TestRevokeAllowsReissue(t *testing.T) {
	caDir := setupCA(t)
	out := t.TempDir()
	if err := cmdIssue(caDir, "gg", out, false, nil, "", ""); err != nil {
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
	if err := cmdIssue(caDir, "gg", out, false, nil, "", ""); err != nil {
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

// TestReuseKeyRenewKeepsPublicKeyAndSANs：同公钥重签不更换私钥，新旧证书
// 公钥相同，新证书带标准控制台 SAN；旧指纹作为 retiring 保留在 roster。
func TestReuseKeyRenewKeepsPublicKeyAndSANs(t *testing.T) {
	caDir := setupCA(t)
	out := filepath.Join(t.TempDir(), "identity")
	if err := cmdIssue(caDir, "mb", out, false, nil, "", ""); err != nil {
		t.Fatalf("issue old: %v", err)
	}
	oldCertPEM, _ := os.ReadFile(filepath.Join(out, "node.crt"))
	oldKeyPEM, _ := os.ReadFile(filepath.Join(out, "node.key"))
	caPEM, _ := os.ReadFile(filepath.Join(out, "ca.crt"))
	oldID, err := identity.Parse(oldCertPEM, oldKeyPEM, caPEM)
	if err != nil {
		t.Fatalf("parse old identity: %v", err)
	}
	if !hasDNSName(oldID.Leaf, "mb.phn") || !hasDNSName(oldID.Leaf, "mb") {
		t.Fatalf("默认 SAN 缺少控制台 DNS 名: %v", oldID.Leaf.DNSNames)
	}

	if err := cmdIssue(caDir, "mb", out, true, []string{"mb.example.com"}, "", filepath.Join(out, "node.key")); err != nil {
		t.Fatalf("renew with reused key: %v", err)
	}
	newCertPEM, _ := os.ReadFile(filepath.Join(out, "node.crt"))
	newKeyPEM, _ := os.ReadFile(filepath.Join(out, "node.key"))
	if !bytes.Equal(oldKeyPEM, newKeyPEM) {
		t.Fatal("同公钥重签不应改写 node.key")
	}
	newID, err := identity.Parse(newCertPEM, newKeyPEM, caPEM)
	if err != nil {
		t.Fatalf("parse renewed identity: %v", err)
	}
	oldPub, okOld := oldID.Leaf.PublicKey.(*ecdsa.PublicKey)
	newPub, okNew := newID.Leaf.PublicKey.(*ecdsa.PublicKey)
	if !okOld || !okNew || !oldPub.Equal(newPub) {
		t.Fatal("重签后公钥发生变化")
	}
	for _, want := range []string{"mb.phn", "mb", "mb.example.com"} {
		if !hasDNSName(newID.Leaf, want) {
			t.Fatalf("重签 SAN 缺少 %s: %v", want, newID.Leaf.DNSNames)
		}
	}
	reg, err := loadRegistry(caDir)
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	retiring := 0
	for _, e := range reg.Nodes {
		if e.NodeID == "mb" && e.Retiring {
			retiring++
		}
	}
	if retiring != 1 {
		t.Fatalf("retiring entries for mb = %d, want 1", retiring)
	}
}

// TestReuseKeyRejectsOtherNode：复用私钥必须与目标 nodeID 的既有证书一致，
// 防止把 vm 的私钥误签成 qg。
func TestReuseKeyRejectsOtherNode(t *testing.T) {
	caDir := setupCA(t)
	out := filepath.Join(t.TempDir(), "identity")
	if err := cmdIssue(caDir, "vm", out, false, nil, "", ""); err != nil {
		t.Fatalf("issue vm: %v", err)
	}
	if err := cmdIssue(caDir, "qg", out, true, nil, "", filepath.Join(out, "node.key")); err == nil {
		t.Fatal("复用他节点私钥必须被拒绝")
	}
}

// TestDefaultSANsDerivesLIPFromPolicy：标准 SAN 从策略 subnet 推导 LIP（subnet+9）。
func TestDefaultSANsDerivesLIPFromPolicy(t *testing.T) {
	caDir := setupCA(t)
	policy := identity.PolicyLSA{
		Epoch:   1,
		Entries: []identity.PolicyEntry{{NodeID: "qg", Subnet: "100.0.0.0/16"}},
	}
	data, err := json.MarshalIndent(policy, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(caDir, policyFile), data, 0644); err != nil {
		t.Fatal(err)
	}
	sans := defaultSANs(caDir, "qg")
	joined := strings.Join(sans, ",")
	for _, want := range []string{"qg.phn", "qg", "100.0.0.9"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("defaultSANs = %v，缺少 %s", sans, want)
		}
	}
}

// TestIntermediateRoles：leaf 由 node-issuing 中间签发（node.crt 带中间链），
// roster 由 message-signing 中间签发；角色互用必须被拒绝。
func TestIntermediateRoles(t *testing.T) {
	caDir := setupCA(t)
	if err := cmdIntermediateCreate(caDir, roleNodeIssuing); err != nil {
		t.Fatalf("create node-issuing: %v", err)
	}
	if err := cmdIntermediateCreate(caDir, roleMessageSigning); err != nil {
		t.Fatalf("create message-signing: %v", err)
	}
	if err := cmdIntermediateCreate(caDir, roleMessageSigning); err == nil {
		t.Fatal("duplicate intermediate create must fail")
	}

	out := filepath.Join(t.TempDir(), "identity")
	if err := cmdIssue(caDir, "vm", out, false, nil, roleNodeIssuing, ""); err != nil {
		t.Fatalf("issue via node-issuing: %v", err)
	}
	certPEM, _ := os.ReadFile(filepath.Join(out, "node.crt"))
	keyPEM, _ := os.ReadFile(filepath.Join(out, "node.key"))
	caPEM, _ := os.ReadFile(filepath.Join(out, "ca.crt"))
	id, err := identity.Parse(certPEM, keyPEM, caPEM)
	if err != nil {
		t.Fatalf("parse intermediate-signed identity: %v", err)
	}
	if id.NodeID != "vm" {
		t.Fatalf("NodeID=%q want vm", id.NodeID)
	}

	rosterFile := filepath.Join(t.TempDir(), "roster.json")
	if err := cmdRoster(caDir, 7, rosterFile, roleMessageSigning); err != nil {
		t.Fatalf("roster via message-signing: %v", err)
	}
	data, _ := os.ReadFile(rosterFile)
	var roster identity.RosterLSA
	if err := json.Unmarshal(data, &roster); err != nil {
		t.Fatal(err)
	}
	msgPEM, err := os.ReadFile(filepath.Join(caDir, roleMessageSigning, roleMessageSigning+".crt"))
	if err != nil {
		t.Fatal(err)
	}
	msgCert, err := identity.CACertFromPEM(msgPEM)
	if err != nil {
		t.Fatal(err)
	}
	if err := identity.VerifyRoster(&roster, msgCert); err != nil {
		t.Fatalf("verify message-signed roster: %v", err)
	}
	issuingPEM, _ := os.ReadFile(filepath.Join(caDir, roleNodeIssuing, roleNodeIssuing+".crt"))
	issuingCert, _ := identity.CACertFromPEM(issuingPEM)
	if err := identity.VerifyRoster(&roster, issuingCert); err == nil {
		t.Fatal("node-issuing CA verified roster")
	}

	if err := cmdIssue(caDir, "qg", filepath.Join(t.TempDir(), "id"), false, nil, roleMessageSigning, ""); err == nil {
		t.Fatal("message-signing CA issued a leaf")
	}
	if err := cmdRoster(caDir, 8, filepath.Join(t.TempDir(), "roster.json"), roleNodeIssuing); err == nil {
		t.Fatal("node-issuing CA signed a roster")
	}
}

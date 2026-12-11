package mesh

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"phaethon/db"
	"phaethon/identity"
)

func writePolicyFile(t *testing.T, dir string, p PolicyLSA) {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "policy.json"), raw, 0644); err != nil {
		t.Fatal(err)
	}
}

// TestResolveOwnSubnetFromPolicy：config 为空时由 policy 条目决定 subnet。
func TestResolveOwnSubnetFromPolicy(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	id := newTestIdentity(t, "self", caKey, caDER, caPool)
	dir := t.TempDir()
	id.Dir = dir
	identity.SetCurrent(id)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	writePolicyFile(t, dir, signedPolicy(t, caKey, 7, []PolicyEntry{
		{NodeID: "self", Subnet: "203.0.113.0/24"},
	}))
	res, err := ResolveOwnSubnet("self", "", "optional")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.Subnet != "203.0.113.0/24" || res.Source != "policy" || res.PolicyEpoch != 7 {
		t.Fatalf("resolution = %+v", res)
	}
	if !res.UsedSubnets["203.0.113.0/24"] {
		t.Fatalf("UsedSubnets missing policy subnet: %v", res.UsedSubnets)
	}
}

// TestResolveOwnSubnetExplicitConfig：显式配置必须与 policy 一致。
func TestResolveOwnSubnetExplicitConfig(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	id := newTestIdentity(t, "self", caKey, caDER, caPool)
	dir := t.TempDir()
	id.Dir = dir
	identity.SetCurrent(id)
	t.Cleanup(func() { identity.SetCurrent(nil) })
	writePolicyFile(t, dir, signedPolicy(t, caKey, 7, []PolicyEntry{
		{NodeID: "self", Subnet: "203.0.113.0/24"},
	}))

	// 同网段（主机位不同）→ 保持配置值。
	res, err := ResolveOwnSubnet("self", "203.0.113.9/24", "required")
	if err != nil || res.Subnet != "203.0.113.9/24" {
		t.Fatalf("matching config: res=%+v err=%v", res, err)
	}

	// 不一致：required 拒绝启动；optional 仅告警并保留配置。
	if _, err := ResolveOwnSubnet("self", "198.51.100.0/24", "required"); err == nil {
		t.Fatal("required mismatch must fail")
	}
	res, err = ResolveOwnSubnet("self", "198.51.100.0/24", "optional")
	if err != nil || res.Subnet != "198.51.100.0/24" {
		t.Fatalf("optional mismatch: res=%+v err=%v", res, err)
	}
}

// TestResolveOwnSubnetMissingPolicyOrEntry：required 缺策略/缺条目拒绝启动。
func TestResolveOwnSubnetMissingPolicyOrEntry(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	id := newTestIdentity(t, "self", caKey, caDER, caPool)
	dir := t.TempDir()
	id.Dir = dir
	identity.SetCurrent(id)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	// 无 policy 文件。
	if _, err := ResolveOwnSubnet("self", "", "required"); err == nil {
		t.Fatal("required without policy must fail")
	}
	if res, err := ResolveOwnSubnet("self", "", "optional"); err != nil || res.Subnet != "" {
		t.Fatalf("optional without policy: res=%+v err=%v", res, err)
	}

	// 有 policy 但无本节点条目。
	writePolicyFile(t, dir, signedPolicy(t, caKey, 8, []PolicyEntry{
		{NodeID: "other", Subnet: "198.51.100.0/24"},
	}))
	if _, err := ResolveOwnSubnet("self", "", "required"); err == nil {
		t.Fatal("required without own entry must fail")
	}
	if res, err := ResolveOwnSubnet("self", "", "optional"); err != nil || res.Subnet != "" {
		t.Fatalf("optional without own entry: res=%+v err=%v", res, err)
	}
}

// TestResolveOwnSubnetDBWinsByEpoch：DB 与文件取 epoch 更高者。
func TestResolveOwnSubnetDBWinsByEpoch(t *testing.T) {
	rosterTestDB(t)
	caKey, caDER, _, caPool := testCA(t)
	id := newTestIdentity(t, "self", caKey, caDER, caPool)
	dir := t.TempDir()
	id.Dir = dir
	identity.SetCurrent(id)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	dbPolicy := signedPolicy(t, caKey, 9, []PolicyEntry{{NodeID: "self", Subnet: "203.0.113.0/24"}})
	raw, _ := json.Marshal(dbPolicy)
	if err := db.PutMeshPolicy(raw); err != nil {
		t.Fatalf("put db policy: %v", err)
	}
	writePolicyFile(t, dir, signedPolicy(t, caKey, 8, []PolicyEntry{
		{NodeID: "self", Subnet: "198.51.100.0/24"},
	}))
	res, err := ResolveOwnSubnet("self", "", "optional")
	if err != nil || res.Subnet != "203.0.113.0/24" || res.PolicyEpoch != 9 {
		t.Fatalf("db policy should win: res=%+v err=%v", res, err)
	}
}

// TestResolveOwnSubnetNoIdentity：无身份时 required 拒绝，optional 放行。
func TestResolveOwnSubnetNoIdentity(t *testing.T) {
	identity.SetCurrent(nil)
	t.Cleanup(func() { identity.SetCurrent(nil) })
	if _, err := ResolveOwnSubnet("self", "", "required"); err == nil {
		t.Fatal("required without identity must fail")
	}
	if res, err := ResolveOwnSubnet("self", "203.0.113.0/24", "optional"); err != nil || res.Subnet != "203.0.113.0/24" {
		t.Fatalf("optional without identity: res=%+v err=%v", res, err)
	}
}

package identity

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestLoadTrustFiles：引导文件读取/验签/规范化；篡改与缺失分别报错。
func TestLoadTrustFiles(t *testing.T) {
	caKey, caCert := rosterTestCA(t)
	dir := t.TempDir()

	roster := RosterLSA{Epoch: 9, Entries: []RosterEntry{{NodeID: "self", Fingerprint: "aa"}}}
	if err := SignRoster(caKey, &roster); err != nil {
		t.Fatalf("sign roster: %v", err)
	}
	rb, _ := json.Marshal(roster)
	if err := os.WriteFile(filepath.Join(dir, "roster.json"), rb, 0644); err != nil {
		t.Fatal(err)
	}
	gotR, err := LoadRosterFile(dir, caCert)
	if err != nil || gotR.Epoch != 9 {
		t.Fatalf("LoadRosterFile = (%+v, %v)", gotR, err)
	}

	policy := PolicyLSA{Epoch: 9, Signer: "mesh-ca", Entries: []PolicyEntry{{
		NodeID: "self", Subnet: "192.0.2.1/24", Prefixes: []string{"203.0.113.1/24"},
	}}}
	if err := SignPolicy(caKey, &policy); err != nil {
		t.Fatalf("sign policy: %v", err)
	}
	pb, _ := json.Marshal(policy)
	if err := os.WriteFile(filepath.Join(dir, "policy.json"), pb, 0644); err != nil {
		t.Fatal(err)
	}
	gotP, err := LoadPolicyFile(dir, caCert)
	if err != nil {
		t.Fatalf("LoadPolicyFile: %v", err)
	}
	if gotP.Entries[0].Subnet != "192.0.2.0/24" || gotP.Entries[0].Prefixes[0] != "203.0.113.0/24" {
		t.Fatalf("policy not normalized: %+v", gotP.Entries[0])
	}

	// 篡改 epoch（签名未覆盖新值）→ 拒绝。
	tampered := policy
	tampered.Epoch++
	tb, _ := json.Marshal(tampered)
	if err := os.WriteFile(filepath.Join(dir, "policy.json"), tb, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPolicyFile(dir, caCert); err == nil {
		t.Fatal("tampered policy.json must be rejected")
	}

	// 文件缺失 → IsNotExist。
	if err := os.Remove(filepath.Join(dir, "roster.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRosterFile(dir, caCert); !os.IsNotExist(err) {
		t.Fatalf("missing roster.json err = %v, want IsNotExist", err)
	}
}

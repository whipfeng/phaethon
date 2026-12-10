package mesh

import (
	"crypto"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"phaethon/identity"
)

func signedPolicy(t *testing.T, caKey crypto.PrivateKey, epoch uint64, entries []PolicyEntry) PolicyLSA {
	t.Helper()
	p := PolicyLSA{Epoch: epoch, Signer: "mesh-ca", Entries: entries, IssuedAt: "2026-12-10T00:00:00Z"}
	if err := identity.SignPolicy(caKey, &p); err != nil {
		t.Fatalf("sign policy: %v", err)
	}
	return p
}

func installPolicy(t *testing.T, topo *Topology, p PolicyLSA) {
	t.Helper()
	topo.mu.Lock()
	topo.lsaTable[lsaKey{typ: LSATypePolicy, origin: PolicyOrigin}] = &NodeLSA{
		Type: LSATypePolicy, Origin: PolicyOrigin, Version: p.Epoch, Policy: &p,
	}
	topo.mu.Unlock()
}

// TestHandlePoliciesVerifiedAbsorb：CA 签名有效才入 LSDB，伪造/重放丢弃。
func TestHandlePoliciesVerifiedAbsorb(t *testing.T) {
	rosterTestDB(t)
	caKey, caDER, _, caPool := testCA(t)
	id := newTestIdentity(t, "self", caKey, caDER, caPool)
	identity.SetCurrent(id)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	m := newConsoleTestManager(t, "self", "192.0.2.0/24")
	good := signedPolicy(t, caKey, 1, []PolicyEntry{{NodeID: "nodeX", Subnet: "198.51.100.0/24"}})
	m.handlePolicies(&fakePeerSender{}, []PolicyLSA{good})
	cur := m.topology.GetPolicy()
	if cur == nil || cur.Version != 1 || len(cur.Policy.Entries) != 1 {
		t.Fatalf("policy not absorbed: %+v", cur)
	}

	forged := good
	forged.Epoch = 2
	forged.Entries = append(forged.Entries, PolicyEntry{NodeID: "attacker", Subnet: "203.0.113.0/24"})
	m.handlePolicies(&fakePeerSender{}, []PolicyLSA{forged})
	if cur = m.topology.GetPolicy(); cur.Version != 1 {
		t.Fatalf("forged policy accepted at epoch %d", cur.Version)
	}

	replayed := good
	replayed.Epoch = 2
	m.handlePolicies(&fakePeerSender{}, []PolicyLSA{replayed})
	if cur = m.topology.GetPolicy(); cur.Version != 1 {
		t.Fatalf("replayed policy accepted at epoch %d", cur.Version)
	}
}

// TestPublishPolicy：admin 注入路径——验签、epoch 单调、无身份拒绝。
func TestPublishPolicy(t *testing.T) {
	rosterTestDB(t)
	caKey, caDER, _, caPool := testCA(t)
	id := newTestIdentity(t, "self", caKey, caDER, caPool)
	identity.SetCurrent(id)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	m := newConsoleTestManager(t, "self", "192.0.2.0/24")
	unsigned := PolicyLSA{Epoch: 1, Entries: []PolicyEntry{{NodeID: "nodeX", Subnet: "198.51.100.0/24"}}}
	if err := m.PublishPolicy(&unsigned); err == nil {
		t.Fatal("unsigned policy must be rejected")
	}
	good := signedPolicy(t, caKey, 1, []PolicyEntry{{NodeID: "nodeX", Subnet: "198.51.100.0/24"}})
	if err := m.PublishPolicy(&good); err != nil {
		t.Fatalf("publish epoch 1: %v", err)
	}
	if cur := m.CurrentPolicy(); cur == nil || cur.Epoch != 1 {
		t.Fatalf("current policy = %+v", cur)
	}
	same := signedPolicy(t, caKey, 1, []PolicyEntry{{NodeID: "nodeX", Subnet: "203.0.113.0/24"}})
	if err := m.PublishPolicy(&same); err == nil {
		t.Fatal("same-epoch policy must be rejected")
	}
	next := signedPolicy(t, caKey, 2, []PolicyEntry{
		{NodeID: "nodeX", Subnet: "198.51.100.0/24"},
		{NodeID: "nodeY", Subnet: "203.0.113.0/24"},
	})
	if err := m.PublishPolicy(&next); err != nil {
		t.Fatalf("publish epoch 2: %v", err)
	}
	if cur := m.CurrentPolicy(); cur.Epoch != 2 || len(cur.Entries) != 2 {
		t.Fatalf("current policy = %+v", cur)
	}

	identity.SetCurrent(nil)
	m2 := newConsoleTestManager(t, "self", "192.0.2.0/24")
	if err := m2.PublishPolicy(&next); err == nil {
		t.Fatal("publish without identity must be rejected")
	}
}

// TestPolicySubnetMismatchRejectsLSA：策略在场时 subnet 必须精确匹配。
func TestPolicySubnetMismatchRejectsLSA(t *testing.T) {
	topo := NewTopology("self")
	installPolicy(t, topo, PolicyLSA{Epoch: 1, Entries: []PolicyEntry{
		{NodeID: "nodeX", Subnet: "203.0.113.0/24"},
	}})
	sender := &fakePeerSender{}
	topo.RegisterPeer(sender)

	bad := GossipClaimedSubnet{Subnet: "198.51.100.0/24", NodeID: "nodeX", Version: 1, Hop: 0}
	if accepted, _ := topo.UpdateGossip(sender, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{bad}}); accepted {
		t.Fatal("subnet mismatch must be rejected")
	}
	if topo.GetLSA("nodeX") != nil {
		t.Fatal("rejected LSA must not enter LSDB")
	}

	good := GossipClaimedSubnet{Subnet: "203.0.113.9/24", NodeID: "nodeX", Version: 1, Hop: 0}
	if accepted, _ := topo.UpdateGossip(sender, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{good}}); !accepted {
		t.Fatal("matching subnet must be accepted")
	}
}

// TestPolicyRequiredRejectsUnlistedNode：required 下无授权条目的节点被拒；
// optional 下保留拓扑可见性（路由由 recomputeRoutes 过滤）。
func TestPolicyRequiredRejectsUnlistedNode(t *testing.T) {
	topo := NewTopology("self")
	installPolicy(t, topo, PolicyLSA{Epoch: 1, Entries: []PolicyEntry{
		{NodeID: "nodeY", Subnet: "198.51.100.0/24"},
	}})
	sender := &fakePeerSender{}
	topo.RegisterPeer(sender)
	claim := GossipClaimedSubnet{Subnet: "203.0.113.0/24", NodeID: "nodeX", Version: 1, Hop: 0}

	topo.SetPolicyRequired(true)
	if accepted, _ := topo.UpdateGossip(sender, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{claim}}); accepted {
		t.Fatal("required policy must reject unlisted node")
	}

	topo.SetPolicyRequired(false)
	if accepted, _ := topo.UpdateGossip(sender, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{claim}}); !accepted {
		t.Fatal("optional policy should keep unlisted node visible")
	}
	if entry, has := topo.PolicyFor("nodeX"); !has || entry != nil {
		t.Fatalf("PolicyFor(unlisted) = (%+v, %v), want (nil, true)", entry, has)
	}

	// 切回 required：已入库的无条目 LSA 必须被清出（并设 floor 防重放）。
	topo.SetPolicyRequired(true)
	if !topo.ReconcileLSAsWithPolicy() {
		t.Fatal("required switch must evict unlisted LSAs")
	}
	if topo.GetLSA("nodeX") != nil {
		t.Fatal("unlisted LSA must be evicted after required switch")
	}
}

// TestPolicyMissingRequiredRejectsLSA：required 且策略缺失 → fail closed。
func TestPolicyMissingRequiredRejectsLSA(t *testing.T) {
	topo := NewTopology("self")
	topo.SetPolicyRequired(true)
	sender := &fakePeerSender{}
	topo.RegisterPeer(sender)
	claim := GossipClaimedSubnet{Subnet: "203.0.113.0/24", NodeID: "nodeX", Version: 1, Hop: 0}
	if accepted, _ := topo.UpdateGossip(sender, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{claim}}); accepted {
		t.Fatal("required without policy must reject LSA")
	}
}

// TestTopologyLoadsBootstrapTrustFiles：新节点首启（DB 为空）时从
// identity/roster.json + policy.json 形成本地信任面，required 模式才有
// 可用的 fail-closed 基线。
func TestTopologyLoadsBootstrapTrustFiles(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	id := newTestIdentity(t, "self", caKey, caDER, caPool)
	dir := t.TempDir()
	roster := signedRoster(t, caKey, 999999, []RosterEntry{{NodeID: "self", Fingerprint: "aa"}})
	policy := signedPolicy(t, caKey, 999999, []PolicyEntry{{NodeID: "self", Subnet: "192.0.2.0/24"}})
	rb, err := json.Marshal(roster)
	if err != nil {
		t.Fatal(err)
	}
	pb, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "roster.json"), rb, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "policy.json"), pb, 0644); err != nil {
		t.Fatal(err)
	}
	id.Dir = dir
	identity.SetCurrent(id)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	topo := NewTopology("self")
	if got := topo.GetRoster(); got == nil || got.Version != 999999 {
		t.Fatalf("bootstrap roster not loaded: %+v", got)
	}
	if got := topo.GetPolicy(); got == nil || got.Version != 999999 {
		t.Fatalf("bootstrap policy not loaded: %+v", got)
	}
	if entry, has := topo.PolicyFor("self"); !has || entry == nil || !entry.AllowsSubnet("192.0.2.0/24") {
		t.Fatalf("bootstrap policy entry = (%+v, %v)", entry, has)
	}
}

// TestPolicyMultiOwner：同一 prefix 可以授权给多个节点；PolicyFor 返回深拷贝。
func TestPolicyMultiOwner(t *testing.T) {
	topo := NewTopology("self")
	installPolicy(t, topo, PolicyLSA{Epoch: 7, Entries: []PolicyEntry{
		{NodeID: "a", Subnet: "192.0.2.0/24", Prefixes: []string{"203.0.113.0/24"}},
		{NodeID: "b", Subnet: "198.51.100.0/24", Prefixes: []string{"203.0.113.0/24"}},
	}})
	for _, node := range []string{"a", "b"} {
		entry, has := topo.PolicyFor(node)
		if !has || entry == nil || !entry.AllowsPrefix("203.0.113.0/24") {
			t.Fatalf("multi-owner entry for %s missing: (%+v, %v)", node, entry, has)
		}
	}
	entry, _ := topo.PolicyFor("a")
	entry.Prefixes[0] = "0.0.0.0/0"
	again, _ := topo.PolicyFor("a")
	if again.Prefixes[0] != "203.0.113.0/24" {
		t.Fatal("PolicyFor must return a deep copy")
	}
}

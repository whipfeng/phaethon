package identity

import (
	"bytes"
	"crypto/x509"
	"strings"
	"testing"
)

func policyWith(entries ...PolicyEntry) *PolicyLSA {
	return &PolicyLSA{Epoch: 42, Signer: "mesh-ca", Entries: entries}
}

// TestPolicyCanonicalOrderIndependent：条目顺序、prefix/domain 顺序与 CIDR
// 主机位都不影响规范字节（签名只对规范化内容负责）。
func TestPolicyCanonicalOrderIndependent(t *testing.T) {
	a := policyWith(
		PolicyEntry{NodeID: "qg", Subnet: "192.0.2.5/24", Prefixes: []string{"203.0.113.1/29", "203.0.113.0/24"}, Domains: []string{"B.PHN.", "a.phn"}},
		PolicyEntry{NodeID: "mb", Subnet: "198.51.100.0/24"},
	)
	b := policyWith(
		PolicyEntry{NodeID: "mb", Subnet: "198.51.100.0/24"},
		PolicyEntry{NodeID: "qg", Subnet: "192.0.2.0/24", Prefixes: []string{"203.0.113.0/24", "203.0.113.0/29"}, Domains: []string{"a.phn", "b.phn"}},
	)
	if string(CanonicalPolicyBytes(a)) != string(CanonicalPolicyBytes(b)) {
		t.Fatalf("canonical bytes differ:\n%q\n%q", CanonicalPolicyBytes(a), CanonicalPolicyBytes(b))
	}
	// epoch 与 signer 必须进入签名内容。
	c := policyWith(*b.Entries[0].Clone(), *b.Entries[1].Clone())
	c.Epoch = 43
	if string(CanonicalPolicyBytes(a)) == string(CanonicalPolicyBytes(c)) {
		t.Fatal("epoch must affect canonical bytes")
	}
	d := policyWith(*b.Entries[0].Clone(), *b.Entries[1].Clone())
	d.Signer = "other-authz"
	if string(CanonicalPolicyBytes(a)) == string(CanonicalPolicyBytes(d)) {
		t.Fatal("signer must affect canonical bytes")
	}
}

// TestPolicySignVerifyRejectsTamper：签名往返 + 篡改拒绝。
func TestPolicySignVerifyRejectsTamper(t *testing.T) {
	caKey, caCert := rosterTestCA(t)
	p := policyWith(
		PolicyEntry{NodeID: "qg", Subnet: "192.0.2.0/24", Prefixes: []string{"203.0.113.0/24"}, Domains: []string{"svc.phn"}},
		PolicyEntry{NodeID: "mb", Subnet: "198.51.100.0/24"},
	)
	if err := SignPolicy(caKey, p); err != nil {
		t.Fatalf("sign: %v", err)
	}
	if err := VerifyPolicy(p, caCert); err != nil {
		t.Fatalf("verify: %v", err)
	}

	// 条目顺序打乱仍通过。
	p.Entries[0], p.Entries[1] = p.Entries[1], p.Entries[0]
	if err := VerifyPolicy(p, caCert); err != nil {
		t.Fatalf("verify after reorder: %v", err)
	}

	add := *p
	add.Entries = append(append([]PolicyEntry(nil), p.Entries...),
		PolicyEntry{NodeID: "attacker", Subnet: "203.0.113.0/24"})
	if err := VerifyPolicy(&add, caCert); err == nil {
		t.Fatal("tampered entries must fail")
	}

	epoch := *p
	epoch.Epoch++
	if err := VerifyPolicy(&epoch, caCert); err == nil {
		t.Fatal("tampered epoch must fail")
	}

	_, otherCert := rosterTestCA(t)
	if err := VerifyPolicy(p, otherCert); err == nil {
		t.Fatal("wrong CA must fail")
	}

	unsigned := *p
	unsigned.CAsig = nil
	if err := VerifyPolicy(&unsigned, caCert); err == nil {
		t.Fatal("missing signature must fail")
	}
}

// TestNormalizePolicy：结构校验——重复 nodeID、重复 subnet、非法 CIDR、
// 通配域名都拒绝；多 owner 共用同一 prefix 合法。
// TestVerifyPolicyMultipleCAs：策略验签同样支持 ca.crt 里的多张 CA。
func TestVerifyPolicyMultipleCAs(t *testing.T) {
	_, der1 := genCA(t)
	key2, der2 := genCA(t)
	ca1, err := x509.ParseCertificate(der1)
	if err != nil {
		t.Fatalf("parse ca1: %v", err)
	}
	ca2, err := x509.ParseCertificate(der2)
	if err != nil {
		t.Fatalf("parse ca2: %v", err)
	}
	p := policyWith(PolicyEntry{NodeID: "nodeX", Subnet: "100.4.0.0/16"})
	if err := SignPolicy(key2, p); err != nil {
		t.Fatalf("sign: %v", err)
	}
	if err := VerifyPolicy(p, ca1, ca2); err != nil {
		t.Fatalf("multi-CA verify: %v", err)
	}
	if err := VerifyPolicy(p, ca1); err == nil {
		t.Fatal("old CA alone must reject a new-CA-signed policy")
	}
}

func TestNormalizePolicy(t *testing.T) {
	ok := policyWith(
		PolicyEntry{NodeID: "a", Subnet: "192.0.2.1/24", Prefixes: []string{"203.0.113.1/24", "203.0.113.0/24"}, Domains: []string{"A.PHN."}},
		PolicyEntry{NodeID: "b", Subnet: "198.51.100.0/24", Prefixes: []string{"203.0.113.0/24"}},
	)
	if err := NormalizePolicy(ok); err != nil {
		t.Fatalf("multi-owner same prefix must be allowed: %v", err)
	}
	if ok.Entries[0].Subnet != "192.0.2.0/24" {
		t.Fatalf("subnet not canonicalized: %q", ok.Entries[0].Subnet)
	}
	if got := ok.Entries[0].Domains; len(got) != 1 || got[0] != "a.phn" {
		t.Fatalf("domain not canonicalized: %v", got)
	}

	cases := map[string]*PolicyLSA{
		"duplicate node": policyWith(
			PolicyEntry{NodeID: "a", Subnet: "192.0.2.0/24"},
			PolicyEntry{NodeID: "a", Subnet: "198.51.100.0/24"},
		),
		"duplicate subnet": policyWith(
			PolicyEntry{NodeID: "a", Subnet: "192.0.2.0/24"},
			PolicyEntry{NodeID: "b", Subnet: "192.0.2.0/24"},
		),
		"missing subnet": policyWith(PolicyEntry{NodeID: "a"}),
		"bad cidr":       policyWith(PolicyEntry{NodeID: "a", Subnet: "192.0.2.0/24", Prefixes: []string{"nope"}}),
		"wildcard":       policyWith(PolicyEntry{NodeID: "a", Subnet: "192.0.2.0/24", Domains: []string{"*.phn"}}),
		"ipv6 subnet":    policyWith(PolicyEntry{NodeID: "a", Subnet: "2001:db8::/32"}),
		"too broad subnet": policyWith(
			PolicyEntry{NodeID: "a", Subnet: "0.0.0.0/0"},
		),
		"too small subnet": policyWith(
			PolicyEntry{NodeID: "a", Subnet: "192.0.2.0/29"},
		),
		"overlapping subnets": policyWith(
			PolicyEntry{NodeID: "a", Subnet: "192.0.2.0/24"},
			PolicyEntry{NodeID: "b", Subnet: "192.0.2.0/25"},
		),
		"ipv6 prefix": policyWith(
			PolicyEntry{NodeID: "a", Subnet: "192.0.2.0/24", Prefixes: []string{"2001:db8::/32"}},
		),
		"empty":      {Epoch: 1},
		"zero epoch": policyWith(PolicyEntry{NodeID: "a", Subnet: "192.0.2.0/24"}),
	}
	cases["zero epoch"].Epoch = 0
	for name, p := range cases {
		if err := NormalizePolicy(p); err == nil {
			t.Fatalf("%s: expected error", name)
		}
	}
}

// TestPolicyAllows：subnet 精确、prefix 精确（不做覆盖推断）、domain 后缀
// 边界、空集合表示不允许。
func TestPolicyAllows(t *testing.T) {
	e := &PolicyEntry{
		NodeID:   "qg",
		Subnet:   "192.0.2.0/24",
		Prefixes: []string{"203.0.113.0/24"},
		Domains:  []string{"svc.phn"},
	}
	if !e.AllowsSubnet("192.0.2.9/24") {
		t.Fatal("same subnet with host bits must match")
	}
	if e.AllowsSubnet("198.51.100.0/24") {
		t.Fatal("different subnet must not match")
	}
	if !e.AllowsPrefix("203.0.113.9/24") {
		t.Fatal("canonical prefix must match")
	}
	if e.AllowsPrefix("203.0.113.0/25") {
		t.Fatal("covering prefix must not be inferred")
	}
	if !e.AllowsDomain("api.svc.phn") || !e.AllowsDomain("svc.phn") {
		t.Fatal("authorized suffix and subdomain must pass")
	}
	if e.AllowsDomain("svc.phn.evil") || e.AllowsDomain("other.phn") {
		t.Fatal("suffix boundary must be enforced")
	}
	if e.AllowsDomain("*.svc.phn") {
		t.Fatal("wildcard declaration must be rejected")
	}

	empty := &PolicyEntry{NodeID: "x", Subnet: "198.51.100.0/24"}
	if empty.AllowsPrefix("203.0.113.0/24") || empty.AllowsDomain("a.phn") {
		t.Fatal("empty grants must deny")
	}
	if (*PolicyEntry)(nil).AllowsSubnet("192.0.2.0/24") {
		t.Fatal("nil entry must deny")
	}
}

// TestPolicyAllowAny：显式允许任意 prefix/domain，subnet 仍精确；签名往返。
func TestPolicyAllowAny(t *testing.T) {
	caKey, caCert := rosterTestCA(t)
	p := policyWith(PolicyEntry{NodeID: "qg", Subnet: "192.0.2.0/24", AllowAny: true})
	if err := NormalizePolicy(p); err != nil {
		t.Fatalf("normalize allowAny: %v", err)
	}
	e := p.Entries[0]
	if !e.AllowsPrefix("203.0.113.0/24") || !e.AllowsPrefix("0.0.0.0/0") {
		t.Fatal("allowAny must permit any prefix")
	}
	if !e.AllowsDomain("anything.example") || !e.AllowsDomain("a.b.c") {
		t.Fatal("allowAny must permit any domain")
	}
	if !e.AllowsSubnet("192.0.2.9/24") || e.AllowsSubnet("198.51.100.0/24") {
		t.Fatal("allowAny must not bypass subnet ownership")
	}
	if err := SignPolicy(caKey, p); err != nil {
		t.Fatalf("sign: %v", err)
	}
	if err := VerifyPolicy(p, caCert); err != nil {
		t.Fatalf("verify: %v", err)
	}

	// allowAny 必须改变 canonical 字节，否则无法与显式空 grants 区分。
	plain := policyWith(PolicyEntry{NodeID: "qg", Subnet: "192.0.2.0/24"})
	if bytes.Equal(CanonicalPolicyBytes(p), CanonicalPolicyBytes(plain)) {
		t.Fatal("allowAny must affect canonical bytes")
	}
	if !bytes.Contains(CanonicalPolicyBytes(p), []byte("\x1fany\n")) {
		t.Fatalf("allowAny marker missing: %q", CanonicalPolicyBytes(p))
	}

	// 与显式 grants 混用 → 拒绝。
	bad := policyWith(PolicyEntry{NodeID: "qg", Subnet: "192.0.2.0/24", AllowAny: true, Prefixes: []string{"203.0.113.0/24"}})
	if err := NormalizePolicy(bad); err == nil {
		t.Fatal("allowAny + explicit grants must be rejected")
	}
}

// TestCanonicalPolicyLegacyFormatUnchanged：不含 allowAny 的策略规范字节
// 必须与旧版本完全一致，保证 v53 及更早节点仍能验证旧 policy。
func TestCanonicalPolicyLegacyFormatUnchanged(t *testing.T) {
	p := &PolicyLSA{Epoch: 1, Entries: []PolicyEntry{{NodeID: "a", Subnet: "192.0.2.0/24"}}}
	want := []byte{0, 0, 0, 0, 0, 0, 0, 1, '\n'}
	want = append(want, []byte("a\x1f192.0.2.0/24\x1f\x1f\n")...)
	if got := CanonicalPolicyBytes(p); !bytes.Equal(got, want) {
		t.Fatalf("legacy canonical changed:\n got %q\nwant %q", got, want)
	}
}

// TestPolicyEntryForCaseInsensitive：nodeID 查找与 roster 同口径。
func TestPolicyEntryForCaseInsensitive(t *testing.T) {
	p := policyWith(PolicyEntry{NodeID: "QG", Subnet: "192.0.2.0/24"})
	if got := p.EntryFor("qg"); got == nil || got.NodeID != "QG" {
		t.Fatalf("entry lookup failed: %+v", got)
	}
	if got := p.EntryFor("missing"); got != nil {
		t.Fatalf("unexpected entry: %+v", got)
	}
	if !strings.Contains(string(CanonicalPolicyBytes(p)), "QG") {
		t.Fatal("canonical bytes must retain node id")
	}
}

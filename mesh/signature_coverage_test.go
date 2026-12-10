package mesh

import "testing"

func TestSignatureCoverage(t *testing.T) {
	topo := NewTopology("self")
	topo.mu.Lock()
	topo.lsaTable[lsaKey{typ: LSATypeTopology, origin: "a"}] = &NodeLSA{Type: LSATypeTopology, Origin: "a", V3Verified: true}
	topo.lsaTable[lsaKey{typ: LSATypeTopology, origin: "b"}] = &NodeLSA{Type: LSATypeTopology, Origin: "b", V2Verified: true}
	topo.lsaTable[lsaKey{typ: LSATypeTopology, origin: "c"}] = &NodeLSA{Type: LSATypeTopology, Origin: "c"}
	topo.lsaTable[lsaKey{typ: LSATypeTopology, origin: "d"}] = &NodeLSA{Type: LSATypeTopology, Origin: "d", Unverified: true}
	topo.mu.Unlock()

	cov := topo.SignatureCoverage()
	check := func(k string, want int) {
		if got, _ := cov[k].(int); got != want {
			t.Fatalf("%s = %v, want %d (coverage=%v)", k, cov[k], want, cov)
		}
	}
	check("v3", 1)
	check("v2Only", 1)
	check("v1Only", 1)
	check("unverified", 1)
	check("total", 4)
	check("v3Percent", 25)
}

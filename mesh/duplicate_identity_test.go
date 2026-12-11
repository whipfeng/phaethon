package mesh

import (
	"net"
	"path/filepath"
	"strconv"
	"testing"

	"phaethon/db"
	"phaethon/identity"
)

// TestCurrentOwnLSAVersionLoadsPersistedFloor：重启后首次签发自身 LSA 之前，
// 重复身份检测也必须拿到持久化 floor，而不是因为 ownLSAVer==0 被跳过。
func TestCurrentOwnLSAVersionLoadsPersistedFloor(t *testing.T) {
	if err := db.Init(filepath.Join(t.TempDir(), "ownver.db")); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	const floor = uint64(123456789)
	if err := db.PutRawKeyValue(ownLSAVersionBucket, "self", []byte(strconv.FormatUint(floor, 10))); err != nil {
		t.Fatalf("seed floor: %v", err)
	}

	m := &MeshManager{nodeID: "self"}
	if got := m.currentOwnLSAVersion(); got != floor {
		t.Fatalf("currentOwnLSAVersion = %d, want persisted floor %d", got, floor)
	}
	if got := m.currentOwnLSAVersion(); got != floor {
		t.Fatalf("second read bumped version: %d, want %d", got, floor)
	}
	if !m.ownLSALoaded {
		t.Fatal("lazy load must mark ownLSALoaded")
	}
}

// TestForeignSelfLSADetection：self-origin 的 LSA 只有在“版本高于本机签发过的
// 任何版本”且“能用本机证书验签”时才算重复身份证据；旧回声 / 他人私钥伪签不告警。
func TestForeignSelfLSADetection(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	idSelf := newTestIdentity(t, "self", caKey, caDER, caPool)
	idOther := newTestIdentity(t, "other", caKey, caDER, caPool)
	identity.SetCurrent(idSelf)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	m := NewMeshManager("self", net.ParseIP("192.0.2.1"), nil,
		mustCIDR(t, "192.0.2.0/28"), "192.0.2.0/28", nil, nil,
		mustCIDR(t, "192.0.2.0/24"), 28)
	own := m.bumpOwnLSAVersion()

	// 另一个持有同一私钥的实例签发更高版本 → 命中。
	foreign := GossipClaimedSubnet{
		NodeID: "self", Version: own + 1000, Subnet: "192.0.2.16/28", Hop: 1,
	}
	if err := SignTopologyLSAV3(idSelf.Certificate.PrivateKey, &foreign); err != nil {
		t.Fatalf("sign foreign: %v", err)
	}
	m.checkForeignSelfLSA([]GossipClaimedSubnet{foreign})
	if got := m.dupIdentityDetections.Load(); got != 1 {
		t.Fatalf("detections=%d, want 1", got)
	}

	// 旧版本回声（≤ 本机当前版本）→ 不命中。
	echo := GossipClaimedSubnet{
		NodeID: "self", Version: own, Subnet: "192.0.2.0/28", Hop: 1,
	}
	if err := SignTopologyLSAV3(idSelf.Certificate.PrivateKey, &echo); err != nil {
		t.Fatalf("sign echo: %v", err)
	}
	m.checkForeignSelfLSA([]GossipClaimedSubnet{echo})

	// 更高版本但由别的私钥签名（伪造）→ 验签失败，不命中。
	rogue := GossipClaimedSubnet{
		NodeID: "self", Version: own + 2000, Subnet: "192.0.2.16/28", Hop: 1,
	}
	if err := SignTopologyLSAV3(idOther.Certificate.PrivateKey, &rogue); err != nil {
		t.Fatalf("sign rogue: %v", err)
	}
	m.checkForeignSelfLSA([]GossipClaimedSubnet{rogue})

	if got := m.dupIdentityDetections.Load(); got != 1 {
		t.Fatalf("false positive: detections=%d, want 1", got)
	}
	if m.dupIdentityLastNano.Load() == 0 {
		t.Fatal("lastSeen must be recorded")
	}
}

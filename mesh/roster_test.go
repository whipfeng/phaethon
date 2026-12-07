package mesh

import (
	"crypto"
	"path/filepath"
	"testing"

	"phaethon/db"
	"phaethon/identity"
)

// rosterTestDB 初始化测试用 bbolt（BumpRuntimeVersion 需要）。
func rosterTestDB(t *testing.T) {
	t.Helper()
	if err := db.Init(filepath.Join(t.TempDir(), "roster-test.db")); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
}

// signedRoster 生成一份由指定 CA 签发的名单。
func signedRoster(t *testing.T, caKey crypto.PrivateKey, epoch uint64, entries []RosterEntry) RosterLSA {
	t.Helper()
	r := RosterLSA{Epoch: epoch, Entries: entries, IssuedAt: "2026-12-07T00:00:00Z"}
	if err := identity.SignRoster(caKey, &r); err != nil {
		t.Fatalf("sign roster: %v", err)
	}
	return r
}

// TestHandleRostersVerifiedAbsorb：CA 签名有效才入 LSDB，伪造名单丢弃（设计 §8）。
func TestHandleRostersVerifiedAbsorb(t *testing.T) {
	rosterTestDB(t)
	caKey, caDER, _, caPool := testCA(t)
	id := newTestIdentity(t, "self", caKey, caDER, caPool)
	identity.SetCurrent(id)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	m := newConsoleTestManager(t, "self", "100.0.0.0/16")
	good := signedRoster(t, caKey, 1, []RosterEntry{{NodeID: "nodeX", Fingerprint: "aa"}})
	m.handleRosters(&fakePeerSender{}, []RosterLSA{good})

	cur := m.topology.GetRoster()
	if cur == nil || cur.Version != 1 || len(cur.Roster.Entries) != 1 {
		t.Fatalf("roster not absorbed: %+v", cur)
	}

	// 伪造：签名有效但内容被改（追加条目）→ 必须拒绝。
	forged := good
	forged.Epoch = 2
	forged.Entries = append(forged.Entries, RosterEntry{NodeID: "attacker", Fingerprint: "ff"})
	m.handleRosters(&fakePeerSender{}, []RosterLSA{forged})
	if cur = m.topology.GetRoster(); cur.Version != 1 {
		t.Fatalf("forged roster accepted at epoch %d", cur.Version)
	}

	// 同签名不同 epoch（签名未覆盖新 epoch）→ 拒绝。
	replayed := good
	replayed.Epoch = 2
	m.handleRosters(&fakePeerSender{}, []RosterLSA{replayed})
	if cur = m.topology.GetRoster(); cur.Version != 1 {
		t.Fatalf("re-signed replay accepted at epoch %d", cur.Version)
	}
}

// TestHandleRostersUnverifiedWithoutIdentity：身份未部署（optional 混跑）时
// 无法验签 → 接受但告警（untrusted），不阻断混跑（设计 §10）。
func TestHandleRostersUnverifiedWithoutIdentity(t *testing.T) {
	rosterTestDB(t)
	caKey, _, _, _ := testCA(t)
	identity.SetCurrent(nil)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	m := newConsoleTestManager(t, "self", "100.0.0.0/16")
	roster := signedRoster(t, caKey, 3, []RosterEntry{{NodeID: "nodeX", Fingerprint: "bb"}})
	m.handleRosters(&fakePeerSender{}, []RosterLSA{roster})

	if cur := m.topology.GetRoster(); cur == nil || cur.Version != 3 {
		t.Fatalf("optional mode should accept unverified roster, got %+v", cur)
	}
}

// TestPublishRoster：admin 注入路径——必须已部署身份、验签、epoch 单调、
// 注入后立即洪泛（TriggerGossip 非阻塞投递）。
func TestPublishRoster(t *testing.T) {
	rosterTestDB(t)
	caKey, caDER, _, caPool := testCA(t)
	id := newTestIdentity(t, "self", caKey, caDER, caPool)
	identity.SetCurrent(id)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	m := newConsoleTestManager(t, "self", "100.0.0.0/16")

	// 无签名 → 拒绝。
	unsigned := RosterLSA{Epoch: 1, Entries: []RosterEntry{{NodeID: "nodeX", Fingerprint: "cc"}}}
	if err := m.PublishRoster(&unsigned); err == nil {
		t.Fatal("unsigned roster must be rejected")
	}

	good := signedRoster(t, caKey, 1, []RosterEntry{{NodeID: "nodeX", Fingerprint: "cc"}})
	if err := m.PublishRoster(&good); err != nil {
		t.Fatalf("publish epoch 1: %v", err)
	}
	if cur := m.CurrentRoster(); cur == nil || cur.Epoch != 1 {
		t.Fatalf("current roster = %+v", cur)
	}

	// 旧 epoch / 同 epoch → 拒绝（防重放）。
	stale := signedRoster(t, caKey, 1, []RosterEntry{{NodeID: "nodeX", Fingerprint: "dd"}})
	if err := m.PublishRoster(&stale); err == nil {
		t.Fatal("same-epoch roster must be rejected")
	}

	// 新 epoch → 接受。
	next := signedRoster(t, caKey, 2, []RosterEntry{{NodeID: "nodeX", Fingerprint: "cc"}, {NodeID: "nodeY", Fingerprint: "dd"}})
	if err := m.PublishRoster(&next); err != nil {
		t.Fatalf("publish epoch 2: %v", err)
	}
	if cur := m.CurrentRoster(); cur.Epoch != 2 || len(cur.Entries) != 2 {
		t.Fatalf("current roster = %+v", cur)
	}

	// 本节点无身份 → 拒绝注入（验签无从谈起）。
	identity.SetCurrent(nil)
	m2 := newConsoleTestManager(t, "self", "100.0.0.0/16")
	if err := m2.PublishRoster(&next); err == nil {
		t.Fatal("publish without identity must be rejected")
	}
}

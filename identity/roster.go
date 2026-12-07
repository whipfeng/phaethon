// 节点证书名单（cert roster）：离线 CA 签发的 nodeID→指纹白名单快照。
// 设计：docs/plans/mesh-node-identity-pki-design.md §8。
// 结构与签名在这里定义，mesh（LSA 载荷）、tools/ca-issue（签发）、
// admin（注入 API）三处共用，避免多副本漂移。
package identity

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"sort"
)

// RosterEntry 名单条目：nodeID → 证书指纹（SHA-256 hex）。
type RosterEntry struct {
	NodeID      string `json:"nodeId"`
	Fingerprint string `json:"fingerprint"`
}

// RosterLSA 是 gossip type=LSATypeRoster 的负载：CA 签名的名单快照。
// epoch 单调递增（防重放旧名单）；签名覆盖 epoch+entries（issuedAt 不进签名）。
type RosterLSA struct {
	Epoch    uint64        `json:"epoch"`
	Entries  []RosterEntry `json:"entries"`
	IssuedAt string        `json:"issuedAt,omitempty"`
	CAsig    []byte        `json:"caSig,omitempty"` // ECDSA-SHA256 (ASN.1 DER) over CanonicalRosterBytes
}

// CanonicalRosterBytes 名单的规范字节：epoch(8B BE) + 排序后的
// "nodeId\x1Ffingerprint\n" 行。条目在传输中顺序可变，签名只对排序后的
// 内容负责，接收方无需关心原始顺序。
func CanonicalRosterBytes(r *RosterLSA) []byte {
	entries := make([]RosterEntry, len(r.Entries))
	copy(entries, r.Entries)
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].NodeID != entries[j].NodeID {
			return entries[i].NodeID < entries[j].NodeID
		}
		return entries[i].Fingerprint < entries[j].Fingerprint
	})
	var epoch [8]byte
	binary.BigEndian.PutUint64(epoch[:], r.Epoch)
	out := make([]byte, 0, 8+len(entries)*48)
	out = append(out, epoch[:]...)
	for _, e := range entries {
		out = append(out, e.NodeID...)
		out = append(out, 0x1f)
		out = append(out, e.Fingerprint...)
		out = append(out, '\n')
	}
	return out
}

var (
	ErrRosterSig = errors.New("identity: roster signature invalid")
	ErrRosterCA  = errors.New("identity: roster CA key unsupported")
)

// SignRoster 用 mesh CA 私钥（ECDSA P-256）对名单签名。
func SignRoster(caKey crypto.PrivateKey, r *RosterLSA) error {
	key, ok := caKey.(*ecdsa.PrivateKey)
	if !ok {
		return fmt.Errorf("%w: CA key %T 非 ECDSA", ErrRosterCA, caKey)
	}
	digest := sha256.Sum256(CanonicalRosterBytes(r))
	sig, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	if err != nil {
		return fmt.Errorf("sign roster: %w", err)
	}
	r.CAsig = sig
	return nil
}

// VerifyRoster 校验名单签名：CA 证书（identity ca.crt 信任锚）公钥下的
// ECDSA-SHA256。
func VerifyRoster(r *RosterLSA, caCert *x509.Certificate) error {
	if r == nil || len(r.CAsig) == 0 {
		return fmt.Errorf("%w: missing signature", ErrRosterSig)
	}
	pub, ok := caCert.PublicKey.(*ecdsa.PublicKey)
	if !ok {
		return fmt.Errorf("%w: CA cert key %T 非 ECDSA", ErrRosterCA, caCert.PublicKey)
	}
	digest := sha256.Sum256(CanonicalRosterBytes(r))
	if !ecdsa.VerifyASN1(pub, digest[:], r.CAsig) {
		return fmt.Errorf("%w: ECDSA verify failed", ErrRosterSig)
	}
	return nil
}

// CACertFromPEM 取 PEM 中首个证书（ca.crt 信任锚）。
func CACertFromPEM(pemBytes []byte) (*x509.Certificate, error) {
	rest := pemBytes
	for {
		block, r := pem.Decode(rest)
		if block == nil {
			return nil, errors.New("identity: no certificate in CA PEM")
		}
		if block.Type == "CERTIFICATE" {
			return x509.ParseCertificate(block.Bytes)
		}
		rest = r
	}
}

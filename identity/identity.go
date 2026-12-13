// Package identity 加载节点身份文件（工作目录 identity/ 下三个 PEM：
// node.key / node.crt / ca.crt），并把证书 CN 作为节点 nodeID 的唯一来源。
//
// 设计：docs/plans/mesh-node-identity-pki-design.md §3/§5。
// 包与发布包解耦：identity/ 由部署机签发推送（zip 解压自带目录），二进制保持通用。
package identity

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync/atomic"
)

var (
	// ErrNotDeployed identity/ 缺失或三文件不齐：optional 模式继续旧流程，
	// required 模式（S9）据此拒绝入网。
	ErrNotDeployed = errors.New("identity: not deployed")
	// ErrInvalid 身份文件存在但无效（坏证书/链不匹配/私钥不符等）。
	ErrInvalid = errors.New("identity: invalid")
)

// nodeIDPattern 节点命名约束：字母或数字开头，含字母数字 . _ -，1-64 字节。
var nodeIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Identity 一次加载的节点身份：证书链、私钥、信任锚，以及由 CN 得到的 nodeID。
type Identity struct {
	NodeID       string
	CertPEM      []byte
	KeyPEM       []byte
	CACertPEM    []byte
	MessageCAPEM []byte // roster/policy 验签专用 CA（identity/roster-ca.crt，可选）
	// Dir 是加载时的 identity/ 目录；用于同目录下的 roster.json/policy.json
	// 引导文件（首启且 DB 为空时 fail-closed 入网所需）。Parse 构造时为空。
	Dir string

	// Certificate 可直接用作 admin TLS 服务端证书（serverAuth）与
	// 节点间 mTLS 客户端证书（clientAuth）。
	Certificate    tls.Certificate
	CACertPool     *x509.CertPool
	CACertificate  *x509.Certificate
	CACertificates []*x509.Certificate
	MessageCAs     []*x509.Certificate
	Leaf           *x509.Certificate
}

// MessageTrustCAs returns the CA set used to verify roster/policy signatures.
// It comes from roster-ca.crt when deployed; otherwise it falls back to the
// certificate-chain CA set (legacy behavior).
func (i *Identity) MessageTrustCAs() []*x509.Certificate {
	if i == nil {
		return nil
	}
	if len(i.MessageCAs) > 0 {
		return i.MessageCAs
	}
	return i.CACertificates
}

// RootCAs returns the system roots merged with the mesh CA. Carrier TLS uses
// this so both public-CA proxies and mesh-issued certificates verify. Safe to
// call on a nil identity (falls back to the system pool).
func (i *Identity) RootCAs() *x509.CertPool {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if i != nil {
		for _, ca := range i.CACertificates {
			pool.AddCert(ca)
		}
		if len(i.CACertificates) == 0 && i.CACertificate != nil {
			pool.AddCert(i.CACertificate)
		}
	}
	return pool
}

var current atomic.Pointer[Identity]

// SetCurrent 记录进程级身份（main 启动时加载一次）。
func SetCurrent(i *Identity) { current.Store(i) }

// Current 返回当前身份；未部署时为 nil。
func Current() *Identity { return current.Load() }

// Dir 返回工作目录下的身份目录路径。
func Dir(workDir string) string { return filepath.Join(workDir, "identity") }

// Load 从 dir 读取三文件并校验。任何文件缺失返回 ErrNotDeployed；
// 存在但无效返回 ErrInvalid 包装的具体原因。
func Load(dir string) (*Identity, error) {
	certPEM, err := os.ReadFile(filepath.Join(dir, "node.crt"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotDeployed
		}
		return nil, fmt.Errorf("%w: read node.crt: %v", ErrInvalid, err)
	}
	keyPEM, err := os.ReadFile(filepath.Join(dir, "node.key"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotDeployed
		}
		return nil, fmt.Errorf("%w: read node.key: %v", ErrInvalid, err)
	}
	caPEM, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotDeployed
		}
		return nil, fmt.Errorf("%w: read ca.crt: %v", ErrInvalid, err)
	}
	id, err := Parse(certPEM, keyPEM, caPEM)
	if err != nil {
		return nil, err
	}
	id.Dir = dir
	// 可选的 roster/policy 专用 CA：存在时消息验签只用它，证书链仍用 ca.crt。
	if raw, err := os.ReadFile(filepath.Join(dir, "roster-ca.crt")); err == nil {
		certs, perr := CACertsFromPEM(raw)
		if perr != nil {
			return nil, fmt.Errorf("%w: roster-ca.crt: %v", ErrInvalid, perr)
		}
		id.MessageCAPEM = raw
		id.MessageCAs = certs
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("%w: read roster-ca.crt: %v", ErrInvalid, err)
	}
	return id, nil
}

// Parse 校验三段 PEM 并组装 Identity（ca-issue/测试/导入校验共用）。
func Parse(certPEM, keyPEM, caPEM []byte) (*Identity, error) {
	caCerts, err := CACertsFromPEM(caPEM)
	if err != nil {
		return nil, fmt.Errorf("%w: ca.crt: %v", ErrInvalid, err)
	}
	caPool := x509.NewCertPool()
	for _, ca := range caCerts {
		caPool.AddCert(ca)
	}

	leaf, chain, err := parseCertChain(certPEM)
	if err != nil {
		return nil, err
	}

	// node.crt 允许携带中间 CA（leaf + intermediates）：用 ca.crt 作锚，
	// 中间证书参与链构建。根直签的旧证书 chain[1:] 为空，行为不变。
	interPool := x509.NewCertPool()
	for _, der := range chain[1:] {
		ic, ierr := x509.ParseCertificate(der)
		if ierr != nil {
			return nil, fmt.Errorf("%w: parse node.crt intermediate: %v", ErrInvalid, ierr)
		}
		interPool.AddCert(ic)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: caPool, Intermediates: interPool}); err != nil {
		return nil, fmt.Errorf("%w: certificate not signed by ca.crt: %v", ErrInvalid, err)
	}

	nodeID := leaf.Subject.CommonName
	if !nodeIDPattern.MatchString(nodeID) {
		return nil, fmt.Errorf("%w: certificate CN %q is not a valid nodeID", ErrInvalid, nodeID)
	}

	key, err := parsePrivateKey(keyPEM)
	if err != nil {
		return nil, fmt.Errorf("%w: node.key: %v", ErrInvalid, err)
	}
	if !publicKeyEqual(leaf.PublicKey, key) {
		return nil, fmt.Errorf("%w: node.key does not match node.crt public key", ErrInvalid)
	}

	return &Identity{
		NodeID:    nodeID,
		CertPEM:   certPEM,
		KeyPEM:    keyPEM,
		CACertPEM: caPEM,
		Certificate: tls.Certificate{
			Certificate: chain,
			PrivateKey:  key,
			Leaf:        leaf,
		},
		CACertPool:     caPool,
		CACertificate:  caCerts[0],
		CACertificates: caCerts,
		MessageCAPEM:   caPEM,
		MessageCAs:     caCerts,
		Leaf:           leaf,
	}, nil
}

// parseCertChain 取 node.crt 首个证书为叶子，其余证书作为握手链一并下发。
func parseCertChain(certPEM []byte) (*x509.Certificate, [][]byte, error) {
	leafDER, rest := decodePEM(certPEM, "CERTIFICATE")
	if leafDER == nil {
		return nil, nil, fmt.Errorf("%w: node.crt contains no certificate", ErrInvalid)
	}
	leaf, err := x509.ParseCertificate(leafDER)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: parse node.crt: %v", ErrInvalid, err)
	}
	chain := [][]byte{leaf.Raw}
	for {
		der, r := decodePEM(rest, "CERTIFICATE")
		if der == nil {
			break
		}
		chain = append(chain, der)
		rest = r
	}
	return leaf, chain, nil
}

func decodePEM(pemBytes []byte, wantType string) ([]byte, []byte) {
	rest := pemBytes
	for {
		b, r := pem.Decode(rest)
		if b == nil {
			return nil, nil
		}
		if b.Type == wantType {
			return b.Bytes, r
		}
		rest = r
	}
}

// parsePrivateKey 支持 PKCS#8（含 EC/Ed25519）、PKCS#1、SEC1 编码。
func parsePrivateKey(keyPEM []byte) (crypto.PrivateKey, error) {
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return nil, errors.New("no PEM data")
	}
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	if k, err := x509.ParseECPrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	return nil, errors.New("unsupported private key format")
}

// publicKeyEqual 比较 leaf 公钥与私钥的公开部分。
func publicKeyEqual(pub, priv crypto.PrivateKey) bool {
	switch k := priv.(type) {
	case *rsa.PrivateKey:
		p, ok := pub.(*rsa.PublicKey)
		return ok && p.Equal(k.Public())
	case *ecdsa.PrivateKey:
		p, ok := pub.(*ecdsa.PublicKey)
		return ok && p.Equal(k.Public())
	case ed25519.PrivateKey:
		p, ok := pub.(ed25519.PublicKey)
		return ok && p.Equal(k.Public())
	}
	return false
}

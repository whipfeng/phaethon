// ca-issue 离线 CA 工作台：在部署机上生成/使用 mesh CA，为节点签发身份证书，
// 维护节点注册清单（一 nodeID 一张有效证书）。
//
// 设计：docs/plans/mesh-node-identity-pki-design.md §2/§4/§12 S2。
// CA 私钥永不入网；身份文件（node.key/node.crt/ca.crt）与发布包解耦，
// 由 S8 的部署脚本推送到节点工作目录 identity/。
//
// 用法：
//
//	ca-issue init   [--ca-dir DIR]                      # 首次生成 CA（已存在则报错）
//	ca-issue issue  [--ca-dir DIR] --node ID [--out DIR] [--renew] [--key FILE] [--san NAME|IP ...]
//	ca-issue revoke [--ca-dir DIR] --node ID            # 登记层面吊销（名单下发在 S5）
//	ca-issue list   [--ca-dir DIR]
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"

	"flag"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"phaethon/identity"
	"regexp"
	"strings"
	"time"
)

const (
	caKeyFile  = "ca.key"
	caCertFile = "ca.crt"
	regFile    = "registry.json"
	// opsFile 保存运维证书（如全局 CN=all）的授权指纹，roster 生成时自动并入。
	// 与节点身份分开维护，避免把运维证书混进节点注册表。
	opsFile = "ops.json"
	// nodeIDTTL 证书有效期；轮换走 issue --renew（旧证书登记层面失效）。
	nodeIDTTL = 365 * 24 * time.Hour

	// policyFile 是已签名的策略快照；签发时据此推导节点 LIP（subnet+9）作为 SAN。
	policyFile = "policy.json"

	// 中间 CA 角色：node-issuing 只签 leaf，message-signing 只签 roster/policy。
	// 两把私钥分离，任一失陷都不能越权。
	roleNodeIssuing    = "node-issuing"
	roleMessageSigning = "message-signing"
	intermediateTTL    = 5 * 365 * 24 * time.Hour
)

// rosterEpochFlag 名单 epoch 缺省值：Unix 秒（部署机时钟单调，足够防回退）。
func defaultRosterEpoch() uint64 { return uint64(time.Now().Unix()) }

// nodeIDPattern 与 identity 包同一命名空间：字母/数字开头，含字母数字 . _ -。
var nodeIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// registryEntry 登记清单条目。一 nodeID 同时只允许一个 active 条目。
type registryEntry struct {
	NodeID      string `json:"nodeId"`
	Serial      string `json:"serial"`
	Fingerprint string `json:"fingerprint"` // 证书 SHA-256 指纹（hex）
	IssuedAt    string `json:"issuedAt"`
	NotAfter    string `json:"notAfter"`
	Active      bool   `json:"active"`
	// Retiring 表示换证灰度期的旧证书：不再签发新证，但仍留在 roster 里
	// 与新指纹并存，直到显式 retire 收窄。与 revoke 的区别是仍被授权。
	Retiring bool     `json:"retiring,omitempty"`
	SANs     []string `json:"sans,omitempty"`
}

type registry struct {
	Nodes []registryEntry `json:"nodes"`
}

// opsRegistry 是运维证书授权表：nodeID 固定为 "all"（或调用方指定），
// fingerprint 为证书 DER 的 SHA-256。roster 生成时并入，admin mTLS 据此
// 授权/吊销运维证书。
type opsRegistry struct {
	Entries []identity.RosterEntry `json:"entries"`
}

// stringList 是 flag.Var 的重复参数容器。
type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error {
	*s = append(*s, strings.TrimSpace(v))
	return nil
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	caDir := fs.String("ca-dir", filepath.Join("scripts", ".ca"), "CA 工作目录（ca.key/ca.crt/registry.json）")
	node := fs.String("node", "", "节点 nodeID")
	out := fs.String("out", "", "identity 三文件输出目录（issue 用，缺省 dist/identity/<nodeID>）")
	renew := fs.Bool("renew", false, "允许为已有 active 证书的 nodeID 重签（旧指纹标记 retiring，收窄前仍参与 roster）")
	keyPath := fs.String("key", "", "复用已有节点私钥做同公钥重签（不更换 key；缺省生成新 key）")
	var sans stringList
	fs.Var(&sans, "san", "额外证书 SAN（可重复；IP 自动识别为 IP SAN，其余为 DNS SAN；标准控制台 SAN 自动补齐）")
	epoch := fs.Uint64("epoch", defaultRosterEpoch(), "名单/策略 epoch（必须大于全网当前值）")
	in := fs.String("in", filepath.Join("scripts", ".ca", "policy-src.json"), "策略源文件（policy 用：entries 列表，无签名）")
	certPath := fs.String("cert", "", "运维证书路径（ops 用）")
	role := fs.String("role", "", "中间 CA 角色（intermediate 用：node-issuing|message-signing）")
	issuer := fs.String("issuer", "", "leaf 签发者（issue 用：缺省根 CA，推荐 node-issuing）")
	signer := fs.String("signer", "", "roster/policy 签名者（缺省根 CA，推荐 message-signing）")
	flagArgs := os.Args[2:]
	if cmd == "intermediate" && len(flagArgs) > 0 && flagArgs[0] == "create" {
		flagArgs = flagArgs[1:]
	}
	if err := fs.Parse(flagArgs); err != nil {
		usage()
		os.Exit(2)
	}

	var err error
	switch cmd {
	case "init":
		err = cmdInit(*caDir)
	case "issue":
		if *node == "" {
			fatal("issue 需要 --node <nodeID>")
		}
		outDir := *out
		if outDir == "" {
			outDir = filepath.Join("dist", "identity", *node)
		}
		err = cmdIssue(*caDir, *node, outDir, *renew, sans, *issuer, *keyPath)
	case "intermediate":
		if *role == "" {
			fatal("intermediate 需要 --role node-issuing|message-signing")
		}
		err = cmdIntermediateCreate(*caDir, *role)
	case "retire":
		if *node == "" {
			fatal("retire 需要 --node <nodeID>")
		}
		err = cmdRetire(*caDir, *node)
	case "ops":
		if *certPath == "" {
			fatal("ops 需要 --cert <证书路径>")
		}
		nodeID := *node
		if nodeID == "" {
			nodeID = "all"
		}
		err = cmdOps(*caDir, nodeID, *certPath)
	case "revoke":
		if *node == "" {
			fatal("revoke 需要 --node <nodeID>")
		}
		err = cmdRevoke(*caDir, *node)
	case "list":
		err = cmdList(*caDir)
	case "roster":
		err = cmdRoster(*caDir, *epoch, *out, *signer)
	case "policy":
		err = cmdPolicy(*caDir, *in, *out, *epoch, *signer)
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fatal("%v", err)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "用法: ca-issue <init|issue|intermediate|retire|revoke|list|roster|policy|ops> [--ca-dir DIR] [--node ID] [--out DIR|FILE] [--in FILE] [--cert FILE] [--role ROLE] [--issuer ROLE] [--signer ROLE] [--renew] [--key FILE] [--san NAME|IP ...] [--epoch N]")
}

func fatal(format string, args ...interface{}) {
	fmt.Fprintf(os.Stderr, "ca-issue: "+format+"\n", args...)
	os.Exit(1)
}

// validateNodeID 命名空间校验：形态约束 + 保留名（all 归运维万能证书）。
func validateNodeID(nodeID string) error {
	if !nodeIDPattern.MatchString(nodeID) {
		return fmt.Errorf("nodeID %q 不符合命名规范（字母/数字开头，[A-Za-z0-9._-]，1-64 字节）", nodeID)
	}
	if nodeID == "all" {
		return fmt.Errorf("nodeID %q 为运维证书保留名，不可用作节点身份", nodeID)
	}
	return nil
}

func cmdInit(caDir string) error {
	keyPath := filepath.Join(caDir, caKeyFile)
	certPath := filepath.Join(caDir, caCertFile)
	if _, err := os.Stat(keyPath); err == nil {
		return fmt.Errorf("CA 已存在（%s），拒绝覆盖", keyPath)
	}
	if err := os.MkdirAll(caDir, 0700); err != nil {
		return err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fmt.Errorf("generate ca key: %w", err)
	}
	tpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "phaethon-mesh-ca", Organization: []string{"phaethon"}},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(10 * 365 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		return fmt.Errorf("create ca cert: %w", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	if err := writePEM(keyPath, "PRIVATE KEY", keyDER, 0600); err != nil {
		return err
	}
	if err := writePEM(certPath, "CERTIFICATE", der, 0644); err != nil {
		return err
	}
	if err := saveRegistry(caDir, &registry{}); err != nil {
		return err
	}
	fmt.Printf("CA 已生成: %s / %s\n请像保管 pkg 签名密钥一样保管 ca.key，切勿入网或入库。\n", keyPath, certPath)
	return nil
}

// cmdIntermediateCreate 由离线根签发一张 pathlen:0 的中间 CA。
// node-issuing 只签 leaf（serverAuth/clientAuth）；message-signing 只签
// roster/policy（codeSigning EKU）。两把私钥分离，避免单点越权。
func cmdIntermediateCreate(caDir, role string) error {
	if role != roleNodeIssuing && role != roleMessageSigning {
		return fmt.Errorf("未知角色 %q（可选 node-issuing|message-signing）", role)
	}
	rootKey, rootCert, err := loadCA(caDir)
	if err != nil {
		return err
	}
	dir := filepath.Join(caDir, role)
	keyPath := filepath.Join(dir, role+".key")
	if _, err := os.Stat(keyPath); err == nil {
		return fmt.Errorf("中间 CA %s 已存在（%s），拒绝覆盖", role, keyPath)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fmt.Errorf("generate %s key: %w", role, err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 80))
	if err != nil {
		return fmt.Errorf("generate serial: %w", err)
	}
	notAfter := time.Now().Add(intermediateTTL)
	if rootCert.NotAfter.Before(notAfter) {
		notAfter = rootCert.NotAfter.Add(-time.Minute)
	}
	eku := []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}
	if role == roleMessageSigning {
		eku = []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning}
	}
	tpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "phaethon-" + role, Organization: []string{"phaethon"}},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              notAfter,
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           eku,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, rootCert, &key.PublicKey, rootKey)
	if err != nil {
		return fmt.Errorf("create %s cert: %w", role, err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	if err := writePEM(keyPath, "PRIVATE KEY", keyDER, 0600); err != nil {
		return err
	}
	if err := writePEM(filepath.Join(dir, role+".crt"), "CERTIFICATE", der, 0644); err != nil {
		return err
	}
	fmt.Printf("中间 CA 已生成: %s（CN=phaethon-%s，pathlen:0，至 %s）\n", dir, role, notAfter.Format("2006-01-02"))
	fmt.Printf("发布节点时把 %s.crt 作为 identity/roster-ca.crt（message-signing 角色）。\n", role)
	return nil
}

// loadSigner 选择签名私钥：signer 为空沿用根 CA，否则必须是期望的角色。
func loadSigner(caDir, signer, want string) (*ecdsa.PrivateKey, *x509.Certificate, error) {
	if signer == "" {
		return loadCA(caDir)
	}
	return loadRole(caDir, signer, want)
}

// loadRole 读取中间 CA 的私钥与证书，并校验角色。
func loadRole(caDir, role, want string) (*ecdsa.PrivateKey, *x509.Certificate, error) {
	if role != want {
		return nil, nil, fmt.Errorf("角色 %q 不能用于该操作（需要 %s）", role, want)
	}
	dir := filepath.Join(caDir, role)
	keyPEM, err := os.ReadFile(filepath.Join(dir, role+".key"))
	if err != nil {
		return nil, nil, fmt.Errorf("读取 %s: %w（先执行 ca-issue intermediate --role %s）", role, err, role)
	}
	certPEM, err := os.ReadFile(filepath.Join(dir, role+".crt"))
	if err != nil {
		return nil, nil, fmt.Errorf("读取 %s 证书: %w", role, err)
	}
	keyBlock, _ := pem.Decode(keyPEM)
	if keyBlock == nil {
		return nil, nil, fmt.Errorf("%s.key 无 PEM 内容", role)
	}
	keyAny, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("parse %s.key: %w", role, err)
	}
	key, ok := keyAny.(*ecdsa.PrivateKey)
	if !ok {
		return nil, nil, fmt.Errorf("%s.key 类型 %T 非 ECDSA", role, keyAny)
	}
	certBlock, _ := pem.Decode(certPEM)
	if certBlock == nil {
		return nil, nil, fmt.Errorf("%s.crt 无 PEM 内容", role)
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return nil, nil, err
	}
	if !cert.IsCA {
		return nil, nil, fmt.Errorf("%s.crt 不是 CA 证书", role)
	}
	if !publicKeyMatches(key, cert) {
		return nil, nil, fmt.Errorf("%s.key 与 %s.crt 不匹配", role, role)
	}
	return key, cert, nil
}

func publicKeyMatches(key *ecdsa.PrivateKey, cert *x509.Certificate) bool {
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	return ok && pub.Equal(&key.PublicKey)
}

func cmdIssue(caDir, nodeID, outDir string, renew bool, sans []string, issuer, keyPath string) error {
	if err := validateNodeID(nodeID); err != nil {
		return err
	}
	// 签发者：缺省根 CA（兼容旧流程）；指定 intermediate 时用对应角色私钥，
	// 并把中间证书一并写入 node.crt（leaf + intermediates）。
	var signKey *ecdsa.PrivateKey
	var signCert *x509.Certificate
	if issuer != "" {
		var err error
		signKey, signCert, err = loadRole(caDir, issuer, roleNodeIssuing)
		if err != nil {
			return err
		}
	} else {
		var err error
		signKey, signCert, err = loadCA(caDir)
		if err != nil {
			return err
		}
	}
	reg, err := loadRegistry(caDir)
	if err != nil {
		return err
	}
	// 一 nodeID 一张有效证书；已有 active 条目必须显式 --renew。
	for i := range reg.Nodes {
		if reg.Nodes[i].NodeID == nodeID && reg.Nodes[i].Active {
			if !renew {
				return fmt.Errorf("nodeID %q 已有有效证书（serial %s），换证请加 --renew", nodeID, reg.Nodes[i].Serial)
			}
			reg.Nodes[i].Active = false
			reg.Nodes[i].Retiring = true // 灰度期旧指纹继续在 roster 中，retire 后收窄
		}
	}

	var key *ecdsa.PrivateKey
	if keyPath != "" {
		key, err = loadReusableKey(keyPath, outDir, nodeID)
		if err != nil {
			return err
		}
	} else {
		key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return fmt.Errorf("generate node key: %w", err)
		}
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 80))
	if err != nil {
		return fmt.Errorf("generate serial: %w", err)
	}
	sans = mergeSANs(defaultSANs(caDir, nodeID), sans)
	dnsNames, ipAddrs := splitSANs(sans)
	tpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: nodeID, Organization: []string{"phaethon"}},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(nodeIDTTL),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     dnsNames,
		IPAddresses:  ipAddrs,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, signCert, &key.PublicKey, signKey)
	if err != nil {
		return fmt.Errorf("issue cert: %w", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(outDir, 0700); err != nil {
		return err
	}
	if err := writePEM(filepath.Join(outDir, "node.key"), "PRIVATE KEY", keyDER, 0600); err != nil {
		return err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if issuer != "" {
		certPEM = append(certPEM, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: signCert.Raw})...)
	}
	if err := os.WriteFile(filepath.Join(outDir, "node.crt"), certPEM, 0644); err != nil {
		return err
	}
	caPEM, err := os.ReadFile(filepath.Join(caDir, caCertFile))
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(outDir, "ca.crt"), caPEM, 0644); err != nil {
		return err
	}

	fp := fmt.Sprintf("%x", sha256.Sum256(der))
	reg.Nodes = append(reg.Nodes, registryEntry{
		NodeID:      nodeID,
		Serial:      serial.String(),
		Fingerprint: fp,
		IssuedAt:    time.Now().UTC().Format(time.RFC3339),
		NotAfter:    tpl.NotAfter.UTC().Format(time.RFC3339),
		Active:      true,
		SANs:        append([]string(nil), sans...),
	})
	if err := saveRegistry(caDir, reg); err != nil {
		return err
	}
	fmt.Printf("已签发 %s → %s（serial %s，有效期至 %s）\n", nodeID, outDir, serial.String(), tpl.NotAfter.Format("2006-01-02"))
	return nil
}

func cmdRevoke(caDir, nodeID string) error {
	reg, err := loadRegistry(caDir)
	if err != nil {
		return err
	}
	found := false
	for i := range reg.Nodes {
		if reg.Nodes[i].NodeID == nodeID && (reg.Nodes[i].Active || reg.Nodes[i].Retiring) {
			reg.Nodes[i].Active = false
			reg.Nodes[i].Retiring = false
			found = true
		}
	}
	if !found {
		return fmt.Errorf("nodeID %q 无有效证书可吊销", nodeID)
	}
	if err := saveRegistry(caDir, reg); err != nil {
		return err
	}
	fmt.Printf("已吊销 %s（登记层面；全网名单下发在同步底座切片）\n", nodeID)
	return nil
}

// cmdRetire 收窄换证灰度：移除该 nodeID 的 retiring 旧指纹，下次 roster
// 只保留 active 新证。与 revoke 不同，retiring 条目在收窄前始终被授权。
func cmdRetire(caDir, nodeID string) error {
	if err := validateNodeID(nodeID); err != nil {
		return err
	}
	reg, err := loadRegistry(caDir)
	if err != nil {
		return err
	}
	found := false
	for i := range reg.Nodes {
		if reg.Nodes[i].NodeID == nodeID && reg.Nodes[i].Retiring {
			reg.Nodes[i].Retiring = false
			found = true
		}
	}
	if !found {
		return fmt.Errorf("nodeID %q 无 retiring 证书可收窄", nodeID)
	}
	if err := saveRegistry(caDir, reg); err != nil {
		return err
	}
	fmt.Printf("已收窄 %s 的历史指纹（下次 roster 不再包含）\n", nodeID)
	return nil
}

// cmdOps 登记一张运维证书（默认 nodeID="all"）到 ops.json；roster 生成时
// 自动并入，admin mTLS 的 CN=all 分支据此授权，吊销只需从 ops.json 移除。
func cmdOps(caDir, nodeID, certPath string) error {
	raw, err := os.ReadFile(certPath)
	if err != nil {
		return fmt.Errorf("读取运维证书: %w", err)
	}
	rest := raw
	var der []byte
	for {
		block, r := pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type == "CERTIFICATE" {
			der = block.Bytes
			break
		}
		rest = r
	}
	if der == nil {
		return fmt.Errorf("证书文件无 CERTIFICATE PEM: %s", certPath)
	}
	if _, err := x509.ParseCertificate(der); err != nil {
		return fmt.Errorf("解析运维证书: %w", err)
	}
	fp := fmt.Sprintf("%x", sha256.Sum256(der))
	ops, err := loadOps(caDir)
	if err != nil {
		return err
	}
	replaced := false
	for i := range ops.Entries {
		if ops.Entries[i].NodeID == nodeID {
			ops.Entries[i].Fingerprint = fp
			replaced = true
		}
	}
	if !replaced {
		ops.Entries = append(ops.Entries, identity.RosterEntry{NodeID: nodeID, Fingerprint: fp})
	}
	if err := saveOps(caDir, ops); err != nil {
		return err
	}
	fmt.Printf("已登记运维证书 %s → %s（node=%s fp=%s）\n", certPath, opsFile, nodeID, fp)
	return nil
}

func loadOps(caDir string) (*opsRegistry, error) {
	path := filepath.Join(caDir, opsFile)
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return &opsRegistry{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取 %s: %w", opsFile, err)
	}
	var ops opsRegistry
	if err := json.Unmarshal(raw, &ops); err != nil {
		return nil, fmt.Errorf("解析 %s: %w", opsFile, err)
	}
	return &ops, nil
}

func saveOps(caDir string, ops *opsRegistry) error {
	data, err := json.MarshalIndent(ops, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(caDir, opsFile), append(data, '\n'), 0600)
}

// splitSANs 把 --san 参数拆成 DNS SAN 与 IP SAN。
func splitSANs(sans []string) ([]string, []net.IP) {
	var dns []string
	var ips []net.IP
	for _, raw := range sans {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if ip := net.ParseIP(s); ip != nil {
			ips = append(ips, ip)
			continue
		}
		dns = append(dns, s)
	}
	return dns, ips
}

// loadReusableKey 读取同公钥重签用的节点私钥，并用输出目录已有的 node.crt
// 校验 CN 与公钥，防止把别的节点私钥签成当前 nodeID。
func loadReusableKey(keyPath, outDir, nodeID string) (*ecdsa.PrivateKey, error) {
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("读取复用私钥 %s: %w", keyPath, err)
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, fmt.Errorf("%s 无 PEM 内容", keyPath)
	}
	var key *ecdsa.PrivateKey
	if block.Type == "EC PRIVATE KEY" {
		key, err = x509.ParseECPrivateKey(block.Bytes)
	} else {
		var any interface{}
		any, err = x509.ParsePKCS8PrivateKey(block.Bytes)
		if err == nil {
			var ok bool
			key, ok = any.(*ecdsa.PrivateKey)
			if !ok {
				return nil, fmt.Errorf("%s 类型 %T 非 ECDSA", keyPath, any)
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", keyPath, err)
	}

	certPath := filepath.Join(outDir, "node.crt")
	certPEM, readErr := os.ReadFile(certPath)
	if os.IsNotExist(readErr) {
		return key, nil
	}
	if readErr != nil {
		return nil, fmt.Errorf("读取 %s: %w", certPath, readErr)
	}
	certBlock, _ := pem.Decode(certPEM)
	if certBlock == nil {
		return nil, fmt.Errorf("%s 无 CERTIFICATE PEM", certPath)
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", certPath, err)
	}
	if cert.Subject.CommonName != nodeID {
		return nil, fmt.Errorf("复用私钥对应证书 CN=%q，与 --node %q 不一致", cert.Subject.CommonName, nodeID)
	}
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(&key.PublicKey) {
		return nil, fmt.Errorf("私钥 %s 与 %s 不匹配", keyPath, certPath)
	}
	return key, nil
}

// defaultSANs 返回节点证书的标准 SAN：控制台域名、短名，以及由策略 subnet
// 推导的 LIP（subnet+9）。控制台 URL 走 https://<node>.phn，DNS 名必须覆盖；
// 直接按 IP 访问时依赖 IP SAN。policy.json 缺失或未收录该节点时只返回 DNS 名。
func defaultSANs(caDir, nodeID string) []string {
	sans := []string{nodeID + ".phn", nodeID}
	raw, err := os.ReadFile(filepath.Join(caDir, policyFile))
	if err != nil {
		return sans
	}
	var policy identity.PolicyLSA
	if err := json.Unmarshal(raw, &policy); err != nil {
		return sans
	}
	for _, e := range policy.Entries {
		if e.NodeID == nodeID {
			if ip := consoleAddrForSubnet(e.Subnet); ip != "" {
				sans = append(sans, ip)
			}
			break
		}
	}
	return sans
}

// consoleAddrForSubnet 与 mesh.ConsoleAddrForSubnet 同口径：第四字节置 9。
func consoleAddrForSubnet(subnet string) string {
	_, network, err := net.ParseCIDR(subnet)
	if err != nil || network.IP.To4() == nil {
		return ""
	}
	ip := make(net.IP, net.IPv4len)
	copy(ip, network.IP.To4())
	ip[3] = 9
	if !network.Contains(ip) {
		return ""
	}
	return ip.String()
}

// mergeSANs 合并标准 SAN 与调用方追加项，保持首次出现顺序并去重。
func mergeSANs(defaults, extra []string) []string {
	seen := make(map[string]bool, len(defaults)+len(extra))
	out := make([]string, 0, len(defaults)+len(extra))
	for _, s := range append(append([]string(nil), defaults...), extra...) {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// cmdRoster 从登记清单的 active/retiring 条目生成 CA 签名的名单（identity.RosterLSA），
// 输出 JSON（--out 指定文件；缺省打印 stdout）。注入全网走节点 admin API。
func cmdRoster(caDir string, epoch uint64, outPath, signer string) error {
	if epoch == 0 {
		return fmt.Errorf("名单 epoch 必须为正")
	}
	signKey, _, err := loadSigner(caDir, signer, roleMessageSigning)
	if err != nil {
		return err
	}
	reg, err := loadRegistry(caDir)
	if err != nil {
		return err
	}
	var entries []identity.RosterEntry
	for _, e := range reg.Nodes {
		if e.Active || e.Retiring {
			entries = append(entries, identity.RosterEntry{NodeID: e.NodeID, Fingerprint: e.Fingerprint})
		}
	}
	ops, err := loadOps(caDir)
	if err != nil {
		return err
	}
	for _, e := range ops.Entries {
		if e.NodeID == "" || e.Fingerprint == "" {
			continue
		}
		entries = append(entries, e)
	}
	if len(entries) == 0 {
		return fmt.Errorf("登记清单无 active/retiring 节点，拒绝签发空名单")
	}
	roster := identity.RosterLSA{
		Epoch:    epoch,
		Entries:  entries,
		IssuedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if err := identity.SignRoster(signKey, &roster); err != nil {
		return err
	}
	data, err := json.MarshalIndent(roster, "", "  ")
	if err != nil {
		return err
	}
	if outPath == "" {
		fmt.Println(string(data))
		return nil
	}
	return os.WriteFile(outPath, append(data, '\n'), 0644)
}

// cmdPolicy 读取 operator 维护的授权源（PolicyLSA 的 entries，无签名），
// 规范化后由 CA 签名并输出。源文件不入网；产物经 admin API 全网下发。
func cmdPolicy(caDir, inPath, outPath string, epoch uint64, signer string) error {
	if epoch == 0 {
		return fmt.Errorf("策略 epoch 必须为正")
	}
	signKey, _, err := loadSigner(caDir, signer, roleMessageSigning)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(inPath)
	if err != nil {
		return fmt.Errorf("读取策略源 %s: %w（示例：{\"entries\":[{\"nodeId\":\"qg\",\"subnet\":\"100.0.0.0/16\",\"prefixes\":[\"10.0.0.0/8\"],\"domains\":[\"svc.phn\"]}]}）", inPath, err)
	}
	var policy identity.PolicyLSA
	if err := json.Unmarshal(data, &policy); err != nil {
		return fmt.Errorf("解析策略源: %w", err)
	}
	policy.Epoch = epoch
	policy.IssuedAt = time.Now().UTC().Format(time.RFC3339)
	if policy.Signer == "" {
		policy.Signer = "mesh-ca"
	}
	if err := identity.NormalizePolicy(&policy); err != nil {
		return err
	}
	if err := identity.SignPolicy(signKey, &policy); err != nil {
		return err
	}
	out, err := json.MarshalIndent(policy, "", "  ")
	if err != nil {
		return err
	}
	if outPath == "" {
		fmt.Println(string(out))
		return nil
	}
	if err := os.WriteFile(outPath, append(out, '\n'), 0644); err != nil {
		return err
	}
	fmt.Printf("已签发策略 epoch=%d entries=%d → %s\n", policy.Epoch, len(policy.Entries), outPath)
	return nil
}

func cmdList(caDir string) error {
	reg, err := loadRegistry(caDir)
	if err != nil {
		return err
	}
	for _, e := range reg.Nodes {
		status := "active"
		if !e.Active {
			status = "revoked"
			if e.Retiring {
				status = "retiring"
			}
		}
		fmt.Printf("%-16s %-8s serial=%s notAfter=%s sans=%v\n", e.NodeID, status, e.Serial, e.NotAfter, e.SANs)
	}
	return nil
}

func loadCA(caDir string) (*ecdsa.PrivateKey, *x509.Certificate, error) {
	keyPEM, err := os.ReadFile(filepath.Join(caDir, caKeyFile))
	if err != nil {
		return nil, nil, fmt.Errorf("读取 CA: %w（先执行 ca-issue init）", err)
	}
	certPEM, err := os.ReadFile(filepath.Join(caDir, caCertFile))
	if err != nil {
		return nil, nil, fmt.Errorf("读取 CA 证书: %w", err)
	}
	keyBlock, _ := pem.Decode(keyPEM)
	if keyBlock == nil {
		return nil, nil, errors.New("ca.key 无 PEM 内容")
	}
	keyAny, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("parse ca.key: %w", err)
	}
	key, ok := keyAny.(*ecdsa.PrivateKey)
	if !ok {
		return nil, nil, fmt.Errorf("ca.key 类型 %T 非 ECDSA", keyAny)
	}
	certBlock, _ := pem.Decode(certPEM)
	if certBlock == nil {
		return nil, nil, errors.New("ca.crt 无 PEM 内容")
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return nil, nil, err
	}
	return key, cert, nil
}

func loadRegistry(caDir string) (*registry, error) {
	data, err := os.ReadFile(filepath.Join(caDir, regFile))
	if os.IsNotExist(err) {
		return &registry{}, nil
	}
	if err != nil {
		return nil, err
	}
	reg := &registry{}
	if err := json.Unmarshal(data, reg); err != nil {
		return nil, fmt.Errorf("解析 %s: %w", regFile, err)
	}
	return reg, nil
}

func saveRegistry(caDir string, reg *registry) error {
	data, err := json.MarshalIndent(reg, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(caDir, regFile+".tmp")
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(caDir, regFile))
}

func writePEM(path, blockType string, der []byte, mode os.FileMode) error {
	return os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der}), mode)
}

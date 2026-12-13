// 节点授权策略（node policy）：CA/授权方签发的 nodeID → 可宣告集合。
// 设计：docs/plans/mesh-node-identity-pki-design.md §8.1。
//
// 三平面分工：证书=身份，roster=成员资格，policy=授权。
// policy 只回答“允许宣告什么”；节点仍在自己的 LSA 里声明“此刻实际宣告什么”，
// 接收方按 LSA ⊆ policy 做子集校验。多 owner 是逐节点授权的结果：同一
// prefix/domain 可以出现在多个 nodeID 的 entries 里，不做全局唯一性检查；
// 只有节点自己的 mesh subnet 必须 1:1 精确匹配。
package identity

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
)

// PolicyEntry 一个节点的授权集合。
//   - Subnet 是该节点唯一拥有的 mesh 子网（精确匹配，不可与他人重叠）；
//   - Prefixes 是允许它 origin 宣告的 IP 前缀（精确匹配，可多 owner）；
//   - Domains 是允许它 serve 的域名后缀（声明值等于或属于该后缀，可多 owner）。
//
// Prefixes/Domains 为空表示“不允许宣告任何该类条目”，不是“不限制”。
type PolicyEntry struct {
	NodeID string `json:"nodeId"`
	Subnet string `json:"subnet,omitempty"`
	// AllowAny 显式放开该节点宣告任意 prefix/domain（subnet 仍精确匹配）。
	// 与显式 Prefixes/Domains 互斥；使用它需要接收方支持本字段（v54+）。
	AllowAny bool     `json:"allowAny,omitempty"`
	Prefixes []string `json:"prefixes,omitempty"`
	Domains  []string `json:"domains,omitempty"`
}

// PolicyLSA 是 gossip type=LSATypePolicy 的负载：CA/授权方签名的策略快照。
// epoch 单调递增（防重放旧策略）；签名覆盖 epoch+signer+entries，
// issuedAt 不进签名（与 roster 同口径）。
type PolicyLSA struct {
	Epoch    uint64        `json:"epoch"`
	Entries  []PolicyEntry `json:"entries"`
	IssuedAt string        `json:"issuedAt,omitempty"`
	Signer   string        `json:"signer,omitempty"` // 授权方标识；当前为 mesh-ca
	CAsig    []byte        `json:"caSig,omitempty"`
}

var (
	ErrPolicySig     = errors.New("identity: policy signature invalid")
	ErrPolicyCA      = errors.New("identity: policy CA key unsupported")
	ErrPolicyInvalid = errors.New("identity: policy invalid")
)

// CanonicalCIDR 归一化 CIDR 为网络地址形式（10.0.0.1/24 → 10.0.0.0/24）；
// 非法输入原样返回，保证签发/验证两端对同一输入产生同一字节。
func CanonicalCIDR(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		return s
	}
	return n.String()
}

// CanonicalDomain 归一化域名：小写、去尾点。通配符不在此处理（校验期拒绝）。
func CanonicalDomain(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimSuffix(s, ".")
	return s
}

func canonicalSet(in []string, norm func(string) string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, v := range in {
		v = norm(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// CanonicalPolicyBytes 策略的规范字节：epoch(8B BE) + signer + '\n' + 排序后的
// 条目行。条目字段以 0x1F 分隔，prefix/domain 各自排序去重，因此传输顺序
// 不影响签名。
func CanonicalPolicyBytes(p *PolicyLSA) []byte {
	if p == nil {
		return nil
	}
	entries := make([]PolicyEntry, len(p.Entries))
	copy(entries, p.Entries)
	for i := range entries {
		entries[i].NodeID = strings.TrimSpace(entries[i].NodeID)
		entries[i].Subnet = CanonicalCIDR(entries[i].Subnet)
		entries[i].Prefixes = canonicalSet(entries[i].Prefixes, CanonicalCIDR)
		entries[i].Domains = canonicalSet(entries[i].Domains, CanonicalDomain)
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].NodeID < entries[j].NodeID
	})
	var epoch [8]byte
	binary.BigEndian.PutUint64(epoch[:], p.Epoch)
	out := make([]byte, 0, 8+len(p.Signer)+1+len(entries)*64)
	out = append(out, epoch[:]...)
	out = append(out, strings.TrimSpace(p.Signer)...)
	out = append(out, '\n')
	for _, e := range entries {
		out = append(out, e.NodeID...)
		out = append(out, 0x1f)
		out = append(out, e.Subnet...)
		out = append(out, 0x1f)
		out = append(out, strings.Join(e.Prefixes, ",")...)
		out = append(out, 0x1f)
		out = append(out, strings.Join(e.Domains, ",")...)
		// 仅 AllowAny=true 追加标记：不含该字段的旧策略 canonical 字节不变，
		// 保证 v53 及更早节点仍能验证旧 policy。
		if e.AllowAny {
			out = append(out, 0x1f, 'a', 'n', 'y')
		}
		out = append(out, '\n')
	}
	return out
}

// NormalizePolicy 原地规范化条目（排序/去重/CIDR 网络化），并做结构校验。
func NormalizePolicy(p *PolicyLSA) error {
	if p == nil {
		return fmt.Errorf("%w: nil policy", ErrPolicyInvalid)
	}
	if p.Epoch == 0 {
		return fmt.Errorf("%w: epoch 必须为正", ErrPolicyInvalid)
	}
	if len(p.Entries) == 0 {
		return fmt.Errorf("%w: 空策略", ErrPolicyInvalid)
	}
	p.Signer = strings.TrimSpace(p.Signer)
	seenNode := make(map[string]string, len(p.Entries))
	seenSubnet := make(map[string]string, len(p.Entries))
	type subnetNet struct {
		node string
		n    *net.IPNet
	}
	subnets := make([]subnetNet, 0, len(p.Entries))
	for i := range p.Entries {
		e := &p.Entries[i]
		e.NodeID = strings.TrimSpace(e.NodeID)
		if e.NodeID == "" {
			return fmt.Errorf("%w: 条目缺少 nodeId", ErrPolicyInvalid)
		}
		if prev, ok := seenNode[e.NodeID]; ok {
			return fmt.Errorf("%w: nodeId %s 重复（与 %s）", ErrPolicyInvalid, e.NodeID, prev)
		}
		seenNode[e.NodeID] = e.NodeID
		if e.AllowAny && (len(e.Prefixes) > 0 || len(e.Domains) > 0) {
			return fmt.Errorf("%w: node %s allowAny 与显式 prefixes/domains 不能混用", ErrPolicyInvalid, e.NodeID)
		}
		if e.Subnet == "" {
			return fmt.Errorf("%w: node %s 缺少 subnet", ErrPolicyInvalid, e.NodeID)
		}
		_, n, err := net.ParseCIDR(e.Subnet)
		if err != nil {
			return fmt.Errorf("%w: node %s subnet %q 非法", ErrPolicyInvalid, e.NodeID, e.Subnet)
		}
		if n.IP.To4() == nil {
			return fmt.Errorf("%w: node %s subnet %q 必须是 IPv4", ErrPolicyInvalid, e.NodeID, e.Subnet)
		}
		ones, bits := n.Mask.Size()
		// /28 上限保证 .1/.2/.3/.4/.9 固定偏移可容纳；/8 下限避免过宽网段
		// 让 fake-IP 池按地址数预分配时耗尽内存。
		if bits != 32 || ones < 8 || ones > 28 {
			return fmt.Errorf("%w: node %s subnet %q 前缀长度必须在 /8../28", ErrPolicyInvalid, e.NodeID, e.Subnet)
		}
		e.Subnet = n.String()
		if prev, ok := seenSubnet[e.Subnet]; ok {
			return fmt.Errorf("%w: subnet %s 同时属于 %s 与 %s（mesh 子网必须唯一）",
				ErrPolicyInvalid, e.Subnet, prev, e.NodeID)
		}
		seenSubnet[e.Subnet] = e.NodeID
		subnets = append(subnets, subnetNet{node: e.NodeID, n: n})
		for j, pfx := range e.Prefixes {
			_, pn, err := net.ParseCIDR(strings.TrimSpace(pfx))
			if err != nil {
				return fmt.Errorf("%w: node %s prefix %q 非法", ErrPolicyInvalid, e.NodeID, pfx)
			}
			if pn.IP.To4() == nil {
				return fmt.Errorf("%w: node %s prefix %q 必须是 IPv4", ErrPolicyInvalid, e.NodeID, pfx)
			}
			e.Prefixes[j] = pn.String()
		}
		e.Prefixes = canonicalSet(e.Prefixes, CanonicalCIDR)
		for j, d := range e.Domains {
			d = CanonicalDomain(d)
			if d == "" || strings.Contains(d, "*") {
				return fmt.Errorf("%w: node %s domain %q 非法（只接受无通配后缀）", ErrPolicyInvalid, e.NodeID, d)
			}
			e.Domains[j] = d
		}
		e.Domains = canonicalSet(e.Domains, CanonicalDomain)
	}
	// 节点 subnet 不允许任何形式的重叠（相等 / 包含 / 被包含）。仅去重字符串
	// 会放过 100.64.0.0/16 与 100.64.1.0/24 这类语义冲突。
	for i := 0; i < len(subnets); i++ {
		for j := i + 1; j < len(subnets); j++ {
			a, b := subnets[i], subnets[j]
			if a.n.Contains(b.n.IP) || b.n.Contains(a.n.IP) {
				return fmt.Errorf("%w: subnet %s（%s）与 %s（%s）重叠",
					ErrPolicyInvalid, a.n, a.node, b.n, b.node)
			}
		}
	}
	sort.Slice(p.Entries, func(i, j int) bool { return p.Entries[i].NodeID < p.Entries[j].NodeID })
	return nil
}

// SignPolicy 用 mesh CA 私钥（ECDSA P-256）对策略签名。
func SignPolicy(caKey crypto.PrivateKey, p *PolicyLSA) error {
	key, ok := caKey.(*ecdsa.PrivateKey)
	if !ok {
		return fmt.Errorf("%w: CA key %T 非 ECDSA", ErrPolicyCA, caKey)
	}
	digest := sha256.Sum256(CanonicalPolicyBytes(p))
	sig, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	if err != nil {
		return fmt.Errorf("sign policy: %w", err)
	}
	p.CAsig = sig
	return nil
}

// VerifyPolicy 校验策略签名：只要 ca.crt 里任一 CA 证书的公钥能验证通过
// 即接受（与 roster 的多 CA 轮换语义一致）。
func VerifyPolicy(p *PolicyLSA, caCerts ...*x509.Certificate) error {
	if p == nil || len(p.CAsig) == 0 {
		return fmt.Errorf("%w: missing signature", ErrPolicySig)
	}
	if len(caCerts) == 0 {
		return fmt.Errorf("%w: missing CA cert", ErrPolicyCA)
	}
	digest := sha256.Sum256(CanonicalPolicyBytes(p))
	ecdsaCAs := 0
	for _, caCert := range caCerts {
		if caCert == nil {
			continue
		}
		pub, ok := caCert.PublicKey.(*ecdsa.PublicKey)
		if !ok {
			continue
		}
		ecdsaCAs++
		if ecdsa.VerifyASN1(pub, digest[:], p.CAsig) {
			return nil
		}
	}
	if ecdsaCAs == 0 {
		return fmt.Errorf("%w: no ECDSA CA cert", ErrPolicyCA)
	}
	return fmt.Errorf("%w: ECDSA verify failed against %d CA(s)", ErrPolicySig, ecdsaCAs)
}

// EntryFor 返回 nodeID 的授权条目（大小写不敏感，与 roster 一致）；不存在返回 nil。
func (p *PolicyLSA) EntryFor(nodeID string) *PolicyEntry {
	if p == nil || nodeID == "" {
		return nil
	}
	for i := range p.Entries {
		if strings.EqualFold(p.Entries[i].NodeID, nodeID) {
			return &p.Entries[i]
		}
	}
	return nil
}

// AllowsSubnet 精确匹配节点自己的 mesh 子网；条目未声明 Subnet 时不约束。
func (e *PolicyEntry) AllowsSubnet(subnet string) bool {
	if e == nil {
		return false
	}
	if e.Subnet == "" {
		return true
	}
	return CanonicalCIDR(subnet) == e.Subnet
}

// AllowsPrefix 精确匹配允许 origin 宣告的前缀（不做覆盖前缀推断）。
func (e *PolicyEntry) AllowsPrefix(prefix string) bool {
	if e == nil {
		return false
	}
	if e.AllowAny {
		return true
	}
	c := CanonicalCIDR(prefix)
	for _, p := range e.Prefixes {
		if p == c {
			return true
		}
	}
	return false
}

// AllowsDomain 后缀匹配：声明值等于授权后缀，或是其子域。
// 例如授权 svc.phn 时 api.svc.phn 通过，svc.phn.evil 不通过。
func (e *PolicyEntry) AllowsDomain(domain string) bool {
	if e == nil {
		return false
	}
	if e.AllowAny {
		return true
	}
	d := CanonicalDomain(domain)
	if d == "" || strings.Contains(d, "*") {
		return false
	}
	for _, a := range e.Domains {
		if d == a || strings.HasSuffix(d, "."+a) {
			return true
		}
	}
	return false
}

// Clone 返回条目的深拷贝，供锁外过滤使用。
func (e *PolicyEntry) Clone() *PolicyEntry {
	if e == nil {
		return nil
	}
	out := *e
	out.Prefixes = append([]string(nil), e.Prefixes...)
	out.Domains = append([]string(nil), e.Domains...)
	return &out
}

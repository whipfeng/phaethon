// 控制台静态地址与跨节点控制面传输（设计 docs/plans/node-task-orchestration-design.md §5；
// 身份加固 docs/plans/mesh-node-identity-pki-design.md §6/§9）。
//
// 地址计划（mesh.go fakeIP 池注释实锤）：subnet 内 .0=网络、.1=VIP、.2=hostIP、
// .3=GIP、.4=EIP、.5-.8=保留、.9=控制台、.10+=fakeIP 池（skip=9 不变）。
// nodeID→subnet 是本地 topology 纯计算（gossip 维护），节点间控制面彻底无 DNS。
// 用户/运维访问 nodeID.phn 时，DNS 也直接返回该 LIP（subnet+9），不再分配
// fakeIP：控制台统一走 LIP，避免 fakeIP 路径上的大包问题。
package mesh

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"phaethon/identity"
	"phaethon/util"
)

// ConsoleAddrOffset 控制台地址在节点 subnet 内的偏移（第四字节）。
const ConsoleAddrOffset = 9

// consolePort 控制台固定拨号端口：handleConn 对本地地址 443 直送 adminHandler
// （builtinConsolePort 分支），与 OS 监听端口无关。
const consolePort = 443

// ConsoleAddrForSubnet 由 subnet 计算控制台地址（仅返回 IP，端口由调用方拼接）。
func ConsoleAddrForSubnet(subnet *net.IPNet) string {
	if subnet == nil {
		return ""
	}
	ip4 := subnet.IP.To4()
	if ip4 == nil {
		return ""
	}
	out := make(net.IP, len(ip4))
	copy(out, ip4)
	out[len(out)-1] = ConsoleAddrOffset
	return out.String()
}

// ConsoleAddrForNode 目标节点的控制台地址 host:port。nodeID 可为本节点。
func (m *MeshManager) ConsoleAddrForNode(nodeID string) (string, error) {
	subnet := m.subnetForNode(nodeID)
	if subnet == nil {
		return "", fmt.Errorf("node %s subnet unknown (gossip 未同步?)", nodeID)
	}
	return net.JoinHostPort(ConsoleAddrForSubnet(subnet), fmt.Sprintf("%d", consolePort)), nil
}

// resolveConsoleDomain 把 nodeID.phn 解析为目标的静态控制台地址 LIP
// （subnet+9）。控制面/运维访问统一走 LIP，不分配 fakeIP、不做 DNS 转发。
func (m *MeshManager) resolveConsoleDomain(domain string) net.IP {
	d := strings.TrimSuffix(domain, ".")
	suffix := "." + MeshDomainSuffix
	if len(d) <= len(suffix) || !strings.EqualFold(d[len(d)-len(suffix):], suffix) {
		return nil
	}
	nodeID := d[:len(d)-len(suffix)]
	subnet := m.subnetForNodeFold(nodeID)
	if subnet == nil {
		return nil
	}
	return net.ParseIP(ConsoleAddrForSubnet(subnet))
}

// subnetForNodeFold 是 subnetForNode 的大小写不敏感版本：DNS 域名大小写
// 不敏感，但 nodeID 在路由表里保留原始大小写。
func (m *MeshManager) subnetForNodeFold(nodeID string) *net.IPNet {
	if subnet := m.subnetForNode(nodeID); subnet != nil {
		return subnet
	}
	if strings.EqualFold(nodeID, m.GetNodeID()) {
		return m.subnet
	}
	rt := m.getRouteTable()
	if rt == nil {
		return nil
	}
	for id, info := range rt.nodeMap {
		if info != nil && strings.EqualFold(id, nodeID) {
			return info.subnet
		}
	}
	return nil
}

// subnetForNode 查目标节点 subnet：自身走本地配置，远端走路由表快照。
func (m *MeshManager) subnetForNode(nodeID string) *net.IPNet {
	if nodeID == m.GetNodeID() {
		return m.subnet // 节点自身 subnet（GetNetwork 是 mesh 大网）
	}
	rt := m.getRouteTable()
	if rt == nil {
		return nil
	}
	if info, ok := rt.nodeMap[nodeID]; ok && info != nil {
		return info.subnet
	}
	return nil
}

// verifyPeerCertForNode 控制面对端校验：mesh CA 链 + CN == 期望 nodeID。
// 对端按 IP 拨号（无 DNS），证书名是 nodeID 而非 IP，系统校验必然失败；
// 链与 CN 由本函数接管（设计 §6 互信四步中的 1/2/3，第 4 步由 TLS 握手自带）。
func verifyPeerCertForNode(rawCerts [][]byte, expectedNodeID string, roots *x509.CertPool) error {
	if len(rawCerts) == 0 {
		return errors.New("对端未出示证书（未部署 identity/？）")
	}
	certs := make([]*x509.Certificate, 0, len(rawCerts))
	for _, der := range rawCerts {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			return fmt.Errorf("解析对端证书: %w", err)
		}
		certs = append(certs, c)
	}
	leaf := certs[0]
	intermediates := x509.NewCertPool()
	for _, c := range certs[1:] {
		intermediates.AddCert(c)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates}); err != nil {
		return fmt.Errorf("对端证书不在 mesh CA 链上: %w", err)
	}
	if leaf.Subject.CommonName != expectedNodeID {
		return fmt.Errorf("对端证书 CN %q 与目标节点 %q 不符（疑似冒充）", leaf.Subject.CommonName, expectedNodeID)
	}
	return nil
}

// consoleTLSConfigForNode 构建控制面拨号的 TLS 配置。
// id 已部署：mTLS 双向 + 链验 + CN 核对；未部署（optional 混跑）：TLS-only 但
// 跳过校验并告警（untrusted，S7 协商后收敛）。明文路径不存在（D6）。
func consoleTLSConfigForNode(nodeID string, id *identity.Identity) *tls.Config {
	if id == nil {
		util.LogModuleWarn("mesh", "console to %s: identity/ 未部署，TLS 跳过校验（optional 混跑期）", nodeID)
		return &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: true, // optional 期明示的 untrusted 通道；required 模式（S9）将拒绝
		}
	}
	roots := id.CACertPool
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{id.Certificate},
		// 对端地址是 IP、证书名是 nodeID：链与 CN 由 VerifyPeerCertificate 接管。
		InsecureSkipVerify: true,
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			return verifyPeerCertForNode(rawCerts, nodeID, roots)
		},
	}
}

// consoleTransport 控制面 HTTP 传输：仅 TLS，无明文回退（D6）。
type consoleTransport struct {
	dialFn func(network, addr string) (net.Conn, error) // 缺省 ns.NetDial；测试注入点
	tlsCfg *tls.Config
}

func (t *consoleTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	dialFn := t.dialFn
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialFn(network, addr)
		},
		TLSClientConfig:   t.tlsCfg.Clone(),
		DisableKeepAlives: true,
	}
	return tr.RoundTrip(req)
}

// ConsoleHTTPClientForNode 构建到目标节点控制台的 HTTP 客户端（TLS-only + 身份校验）。
// 目标地址由 nodeID→subnet 本地计算（无 DNS）；目标未同步/身份异常在此显式报错。
func (m *MeshManager) ConsoleHTTPClientForNode(nodeID string, timeout time.Duration) (*http.Client, error) {
	if m.netstack == nil {
		return nil, fmt.Errorf("netstack not bound")
	}
	// 预检：gossip 未同步/未知节点在此显式失败，不进入拨号。
	if _, err := m.ConsoleAddrForNode(nodeID); err != nil {
		return nil, err
	}
	t := &consoleTransport{
		dialFn: m.netstack.NetDial,
		tlsCfg: consoleTLSConfigForNode(nodeID, identity.Current()),
	}
	return &http.Client{Timeout: timeout, Transport: t}, nil
}

// DialConsole 建立到目标节点控制台的原始 netstack 连接（非 HTTP 场景备用）。
func (m *MeshManager) DialConsole(nodeID string, timeout time.Duration) (net.Conn, error) {
	addr, err := m.ConsoleAddrForNode(nodeID)
	if err != nil {
		return nil, err
	}
	if m.netstack == nil {
		return nil, fmt.Errorf("netstack not bound")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	type res struct {
		conn net.Conn
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		c, e := m.netstack.NetDial("tcp", addr)
		ch <- res{c, e}
	}()
	select {
	case r := <-ch:
		return r.conn, r.err
	case <-ctx.Done():
		return nil, fmt.Errorf("dial console %s timeout: %w", addr, ctx.Err())
	}
}

// 控制台静态地址与跨节点控制面传输（设计 docs/plans/node-task-orchestration-design.md §5）。
//
// 地址计划（mesh.go fakeIP 池注释实锤）：subnet 内 .0=网络、.1=VIP、.2=hostIP、
// .3=GIP、.4=EIP、.5-.8=保留、.9=控制台、.10+=fakeIP 池（skip=9 不变）。
// nodeID→subnet 是本地 topology 纯计算（gossip 维护），节点间控制面彻底无 DNS。
package mesh

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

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

// consoleTransport 控制面 HTTP 传输：TLS 优先（自签跳过校验），对端无证书时
// 明文重试一次并缓存方案，避免混合舰队（如 mb 无证书、qg 有证书）反复双拨。
type consoleTransport struct {
	ns          *Netstack
	schemeCache sync.Map // host("ip:port") → string("https"|"http")
}

func (t *consoleTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// 缓存 body 以支持 TLS→明文重放。
	var body []byte
	if req.Body != nil {
		b, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
		body = b
	}
	rebuild := func() {
		if body != nil {
			req.Body = io.NopCloser(bytes.NewReader(body))
		} else {
			req.Body = nil
		}
	}

	host := req.URL.Host
	scheme := "https"
	if v, ok := t.schemeCache.Load(host); ok {
		scheme = v.(string)
	}
	rebuild()
	resp, err := t.roundTripScheme(req, host, scheme)
	if err == nil {
		if _, cached := t.schemeCache.Load(host); !cached {
			t.schemeCache.Store(host, scheme)
		}
		return resp, nil
	}
	// TLS 尝试失败且未缓存方案：对端可能无证书（明文控制台）→ 明文重试一次。
	if scheme == "https" {
		rebuild()
		if resp2, err2 := t.roundTripScheme(req, host, "http"); err2 == nil {
			t.schemeCache.Store(host, "http")
			util.LogModuleDebug("mesh", "console: %s plaintext fallback ok", host)
			return resp2, nil
		}
	}
	return nil, err
}

// roundTripScheme 以指定 scheme 走 netstack socket 发一次请求。
func (t *consoleTransport) roundTripScheme(req *http.Request, host, scheme string) (*http.Response, error) {
	r2 := req.Clone(req.Context())
	r2.URL.Scheme = scheme
	r2.URL.Host = host
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return t.ns.NetDial(network, addr)
		},
		TLSClientConfig: insecureTLSConfig(),
	}
	return transport.RoundTrip(r2)
}

func insecureTLSConfig() *tls.Config {
	return &tls.Config{InsecureSkipVerify: true} // 控制面自签证书，语义同既有 meshHTTPClient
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

// ConsoleHTTPClient 构建经 gVisor netstack socket 直达目标控制台的 HTTP 客户端。
// 目标地址由 nodeID→subnet 本地计算（无 DNS）；TLS 自签跳过校验，对端无证书自动降级明文。
func (m *MeshManager) ConsoleHTTPClient(timeout time.Duration) (*http.Client, error) {
	if m.netstack == nil {
		return nil, fmt.Errorf("netstack not bound")
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: &consoleTransport{ns: m.netstack},
	}, nil
}

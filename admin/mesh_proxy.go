package admin

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"

	"phaethon/util"
)

// meshProxyPrefix 跨节点控制台反代入口：/mesh-proxy/<node>/...
// 目标页面资源全部使用相对路径，剥离该前缀后即可原样复用同一套页面。
const meshProxyPrefix = "/mesh-proxy/"

// meshProxyMarkerHeader 反代转发时写给目标节点的标记，内层据此知道自己被反代。
// 浏览器不会携带该头，只有本节点的反代链路会加。
const meshProxyMarkerHeader = "X-Phaethon-Mesh-Proxy"

func validMeshProxyNode(node string) bool {
	if node == "" || node == "." || node == ".." {
		return false
	}
	for _, r := range node {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}

// meshProxySiblingPrefix 由当前页面在反代前缀下的深度算出平级跳转所需的相对前缀。
// 页面本身只有 0/1 层，统一是 ../../mesh-proxy/；更深的页面按深度递推。
func meshProxySiblingPrefix(tail string) string {
	depth := 0
	for _, seg := range strings.Split(tail, "/") {
		if seg != "" {
			depth++
		}
	}
	ups := 2
	if depth > 1 {
		ups = depth + 1
	}
	return strings.Repeat("../", ups) + strings.TrimPrefix(meshProxyPrefix, "/")
}

// handleMeshProxy 经本节点 mesh netstack 反代到目标节点控制台。
// 不做免登录：目标节点自行决定是否跳登录页；本节点的登录凭据不会带给目标。
func (s *AdminServer) handleMeshProxy(w http.ResponseWriter, r *http.Request) {
	// 只有浏览器/本节点入口会以空标记访问；带标记说明是反代链路再次进入反代，
	// 属于递归嵌套，直接拒绝。
	if r.Header.Get(meshProxyMarkerHeader) != "" {
		httpError(w, "nested mesh proxy is not allowed", http.StatusBadRequest)
		return
	}

	rest := strings.TrimPrefix(r.URL.Path, meshProxyPrefix)
	node, tail, hasSlash := strings.Cut(rest, "/")
	if !validMeshProxyNode(node) {
		httpError(w, "invalid node id", http.StatusBadRequest)
		return
	}

	// 本节点无需绕 mesh，直接回落到本地路径。
	if s.selfNodeID != "" && node == s.selfNodeID {
		target := "/" + tail
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusFound)
		return
	}

	// 补齐目录尾斜杠，保证页面里的 ./static、./api 相对路径落在前缀内。
	if !hasSlash {
		target := meshProxyPrefix + node + "/"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusFound)
		return
	}

	svcHost, transport, err := s.meshProxyTarget(node)
	if err != nil {
		httpError(w, err.Error(), http.StatusServiceUnavailable)
		return
	}

	siblingPrefix := meshProxySiblingPrefix(tail)
	path := "/" + tail

	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "https"
			pr.Out.URL.Host = svcHost
			pr.Out.URL.Path = path
			pr.Out.URL.RawPath = ""
			pr.Out.Host = svcHost

			// 不把本节点的登录凭据带给目标节点。
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("X-Admin-Token")
			// 让目标返回未压缩的 HTML，供注入嵌入标记。
			pr.Out.Header.Del("Accept-Encoding")
			pr.Out.Header.Set(meshProxyMarkerHeader, node)
			rewriteProxyRequestCookie(pr.Out.Header, node)
		},
		Transport:     transport,
		FlushInterval: -1, // SSE / 流式响应立即透传
		ModifyResponse: func(resp *http.Response) error {
			rewriteProxyLocation(resp.Header, node, svcHost)
			rewriteProxyResponseCookie(resp.Header, node)
			injectProxyMarker(resp, node, siblingPrefix)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			util.LogModuleWarn("admin", "mesh proxy to %s failed: %v", node, err)
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusBadGateway)
			fmt.Fprintf(w, "mesh 反代到节点 %s 失败: %v\n", node, err)
		},
	}
	proxy.ServeHTTP(w, r)
}

// meshProxyTarget 选择目标地址与传输：优先 consoleMesh 的 gVisor netstack socket
// （nodeID→subnet 本地计算、无 DNS），否则回落到 meshHTTPClient 的 .phn 拨号。
func (s *AdminServer) meshProxyTarget(node string) (string, http.RoundTripper, error) {
	if s.consoleMesh != nil {
		addr, err := s.consoleMesh.ConsoleAddrForNode(node)
		if err != nil {
			return "", nil, fmt.Errorf("节点 %s 不可达: %w", node, err)
		}
		client, err := s.consoleMesh.ConsoleHTTPClientForNode(node, 0)
		if err != nil {
			return "", nil, fmt.Errorf("控制台传输不可用: %w", err)
		}
		return addr, client.Transport, nil
	}
	if s.meshHTTPClient != nil {
		port := s.adminPort
		if port == 0 {
			port = 39999
		}
		return fmt.Sprintf("%s.phn:%d", node, port), s.meshHTTPClient.Transport, nil
	}
	return "", nil, fmt.Errorf("mesh 未启用，无法反代到节点 %s", node)
}

// injectProxyMarker 在目标 HTML 的 head 里注入嵌入标记，供前端判断“我正在被反代”，
// 并给出平级跳转的相对前缀。上游可能是 gzip 编码，注入前解压、注入后按原编码回压，
// 以免压缩页面丢失标记（反代后的站内跳转会退回绝对地址）。
func injectProxyMarker(resp *http.Response, node, siblingPrefix string) {
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if !strings.Contains(ct, "text/html") {
		return
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return
	}
	_ = resp.Body.Close()
	restore := func() { resp.Body = io.NopCloser(bytes.NewReader(body)) }
	resp.Body = io.NopCloser(bytes.NewReader(body))

	enc := strings.ToLower(resp.Header.Get("Content-Encoding"))
	switch enc {
	case "":
	case "gzip":
		zr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return
		}
		plain, err := io.ReadAll(zr)
		_ = zr.Close()
		if err != nil {
			return
		}
		body = plain
	default:
		return
	}

	marker := fmt.Sprintf(`<script>window.__PH_MESH_PROXY={node:%q,siblingPrefix:%q};</script>`,
		node, siblingPrefix)
	lower := bytes.ToLower(body)
	if idx := bytes.Index(lower, []byte("</head>")); idx >= 0 {
		body = append(body[:idx], append([]byte(marker), body[idx:]...)...)
	} else if idx := bytes.Index(lower, []byte("</body>")); idx >= 0 {
		body = append(body[:idx], append([]byte(marker), body[idx:]...)...)
	} else {
		body = append([]byte(marker), body...)
	}

	if enc == "gzip" {
		z, err := gzipBytes(body)
		if err != nil {
			restore()
			return
		}
		body = z
		resp.Header.Set("Content-Encoding", "gzip")
	}

	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
}

// rewriteProxyLocation 把目标节点的站内跳转改写到前缀下。
func rewriteProxyLocation(h http.Header, node, svcHost string) {
	loc := h.Get("Location")
	if loc == "" {
		return
	}
	prefix := meshProxyPrefix + node
	switch {
	case strings.HasPrefix(loc, prefix+"/") || loc == prefix:
		return
	case strings.HasPrefix(loc, "/"):
		h.Set("Location", prefix+loc)
	case strings.HasPrefix(loc, "https://"+svcHost):
		h.Set("Location", prefix+strings.TrimPrefix(loc, "https://"+svcHost))
	case strings.HasPrefix(loc, "http://"+svcHost):
		h.Set("Location", prefix+strings.TrimPrefix(loc, "http://"+svcHost))
	}
}

// rewriteProxyResponseCookie 把目标节点的会话 Cookie 收窄到反代前缀并改名，
// 避免与本节点自己的 admin_session 互相覆盖。
func rewriteProxyResponseCookie(h http.Header, node string) {
	cookies := h.Values("Set-Cookie")
	if len(cookies) == 0 {
		return
	}
	h.Del("Set-Cookie")
	proxyPath := meshProxyPrefix + node + "/"
	for _, c := range cookies {
		if strings.HasPrefix(c, sessionCookieName+"=") {
			c = sessionCookieName + "_mesh_" + node + c[len(sessionCookieName):]
		}
		h.Add("Set-Cookie", rewriteCookiePath(c, proxyPath))
	}
}

// rewriteCookiePath 将 Set-Cookie 的 Path 改成反代前缀（缺省补上）。
func rewriteCookiePath(cookie, path string) string {
	parts := strings.Split(cookie, ";")
	found := false
	for i, p := range parts {
		t := strings.TrimSpace(p)
		if len(t) >= 5 && strings.EqualFold(t[:5], "path=") {
			parts[i] = " Path=" + path
			found = true
			break
		}
	}
	if !found {
		parts = append(parts, " Path="+path)
	}
	return strings.Join(parts, ";")
}

// rewriteProxyRequestCookie 只把反代作用域的会话 Cookie 还给目标节点，
// 其余 Cookie（含本节点 admin_session）一律剥离，避免凭据串节点。
func rewriteProxyRequestCookie(h http.Header, node string) {
	lines := h.Values("Cookie")
	if len(lines) == 0 {
		return
	}
	renamedPrefix := sessionCookieName + "_mesh_" + node + "="
	var kept []string
	for _, line := range lines {
		for _, part := range strings.Split(line, ";") {
			p := strings.TrimSpace(part)
			if strings.HasPrefix(p, renamedPrefix) {
				kept = append(kept, sessionCookieName+"="+strings.TrimPrefix(p, renamedPrefix))
			}
		}
	}
	h.Del("Cookie")
	if len(kept) > 0 {
		h.Set("Cookie", strings.Join(kept, "; "))
	}
}

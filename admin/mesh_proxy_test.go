package admin

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"phaethon/db"
)

// stubRoundTripper 让反代在测试里不真的走 mesh，直接返回构造的应答。
type stubRoundTripper func(*http.Request) (*http.Response, error)

func (f stubRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMeshProxyRejectsNested(t *testing.T) {
	s := &AdminServer{}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, meshProxyPrefix+"nodeA/", nil)
	req.Header.Set(meshProxyMarkerHeader, "nodeB")
	s.handleMeshProxy(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("nested proxy: status %d, want 400", rec.Code)
	}
}

func TestMeshProxyRejectsInvalidNode(t *testing.T) {
	s := &AdminServer{}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, meshProxyPrefix+"../etc/passwd", nil)
	s.handleMeshProxy(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid node: status %d, want 400", rec.Code)
	}
}

func TestMeshProxySelfRedirectsToLocal(t *testing.T) {
	s := &AdminServer{selfNodeID: "self"}
	rec := httptest.NewRecorder()
	s.handleMeshProxy(rec, httptest.NewRequest(http.MethodGet, meshProxyPrefix+"self/mesh?x=1", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("self proxy: status %d, want 302", rec.Code)
	}
	if got := rec.Header().Get("Location"); got != "/mesh?x=1" {
		t.Fatalf("self proxy location = %q, want /mesh?x=1", got)
	}
}

func TestMeshProxyForwardsAndRewrites(t *testing.T) {
	var seenReq *http.Request
	stub := stubRoundTripper(func(r *http.Request) (*http.Response, error) {
		seenReq = r
		body := "<html><head></head><body>ok</body></html>"
		h := http.Header{}
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Set-Cookie", sessionCookieName+"=abc; Path=/")
		h.Set("Location", "/login")
		return &http.Response{
			StatusCode:    http.StatusOK,
			Header:        h,
			Body:          io.NopCloser(strings.NewReader(body)),
			ContentLength: int64(len(body)),
			Request:       r,
		}, nil
	})
	s := &AdminServer{
		selfNodeID:     "self",
		adminPort:      39999,
		meshHTTPClient: &http.Client{Transport: stub},
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, meshProxyPrefix+"nodeA/mesh", nil)
	req.Header.Set("Authorization", "Bearer local-secret")
	req.Header.Set("Cookie", sessionCookieName+"=local")
	s.handleMeshProxy(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("proxy status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if seenReq == nil {
		t.Fatal("target was not called")
	}
	if got := seenReq.Header.Get(meshProxyMarkerHeader); got != "nodeA" {
		t.Fatalf("marker header = %q, want nodeA", got)
	}
	if got := seenReq.Header.Get("Authorization"); got != "" {
		t.Fatalf("Authorization leaked to target: %q", got)
	}
	if got := seenReq.Header.Get("Cookie"); got != "" {
		t.Fatalf("local session cookie leaked to target: %q", got)
	}
	if seenReq.URL.Path != "/mesh" {
		t.Fatalf("target path = %q, want /mesh", seenReq.URL.Path)
	}

	out := rec.Body.String()
	if !strings.Contains(out, "window.__PH_MESH_PROXY={node:\"nodeA\"") {
		t.Fatalf("missing proxy marker in page: %s", out)
	}
	if !strings.Contains(out, `siblingPrefix:"../../mesh-proxy/"`) {
		t.Fatalf("unexpected sibling prefix: %s", out)
	}

	var sawRenamed, sawScoped bool
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName+"_mesh_nodeA" {
			sawRenamed = true
			if c.Path == meshProxyPrefix+"nodeA/" {
				sawScoped = true
			}
		}
		if c.Name == sessionCookieName {
			t.Fatalf("local session cookie name not renamed: %v", c)
		}
	}
	if !sawRenamed || !sawScoped {
		t.Fatalf("session cookie not renamed/scoped: %v", rec.Result().Cookies())
	}
}

func TestMeshProxyInjectsMarkerIntoGzipPage(t *testing.T) {
	plain := "<html><head></head><body>ok</body></html>"
	var z bytes.Buffer
	zw := gzip.NewWriter(&z)
	if _, err := zw.Write([]byte(plain)); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	compressed := z.Bytes()

	stub := stubRoundTripper(func(r *http.Request) (*http.Response, error) {
		h := http.Header{}
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Content-Encoding", "gzip")
		return &http.Response{
			StatusCode:    http.StatusOK,
			Header:        h,
			Body:          io.NopCloser(bytes.NewReader(compressed)),
			ContentLength: int64(len(compressed)),
			Request:       r,
		}, nil
	})
	s := &AdminServer{
		selfNodeID:     "self",
		adminPort:      39999,
		meshHTTPClient: &http.Client{Transport: stub},
	}

	rec := httptest.NewRecorder()
	s.handleMeshProxy(rec, httptest.NewRequest(http.MethodGet, meshProxyPrefix+"nodeA/mesh", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("proxy status = %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("content-encoding = %q, want gzip", got)
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	if !strings.Contains(string(out), `window.__PH_MESH_PROXY={node:"nodeA"`) {
		t.Fatalf("missing proxy marker in gzip page: %s", out)
	}
}

func TestRenderInjectsBuiltinDirectMarker(t *testing.T) {
	if err := db.Init(filepath.Join(t.TempDir(), "mesh-proxy-test.db")); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	s := NewAdminServer(nil)

	renderRec := httptest.NewRecorder()
	dashData := map[string]interface{}{"Title": "Dashboard", "Stats": map[string]interface{}{}, "UptimeSeconds": int64(0)}
	builtinDirectHandler{next: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.render(w, r, "dashboard.html", dashData)
	})}.ServeHTTP(renderRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(renderRec.Body.String(), "window.__PH_BUILTIN_DIRECT=true") {
		t.Fatal("builtin direct page missing __PH_BUILTIN_DIRECT marker")
	}

	osRec := httptest.NewRecorder()
	s.render(osRec, httptest.NewRequest(http.MethodGet, "/", nil), "dashboard.html", dashData)
	if strings.Contains(osRec.Body.String(), "window.__PH_BUILTIN_DIRECT") {
		t.Fatal("OS-listener page must not carry builtin direct marker")
	}
}

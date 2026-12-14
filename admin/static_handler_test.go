package admin

import (
	"compress/gzip"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"testing"
)

func mustSubStatic(t *testing.T) fs.FS {
	t.Helper()
	sub, err := fs.Sub(static, "static")
	if err != nil {
		t.Fatalf("sub static: %v", err)
	}
	return sub
}

func TestStaticHandlerVersionedCacheAndETag(t *testing.T) {
	h := getStaticHandler(mustSubStatic(t))

	req := httptest.NewRequest(http.MethodGet, "/app.js?v=v1.2.3", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "private, max-age=31536000, immutable" {
		t.Fatalf("cache-control = %q", got)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}

	req2 := httptest.NewRequest(http.MethodGet, "/app.js?v=v1.2.3", nil)
	req2.Header.Set("If-None-Match", etag)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusNotModified {
		t.Fatalf("conditional status = %d, want 304", rec2.Code)
	}
	if rec2.Body.Len() != 0 {
		t.Fatalf("304 body = %d bytes", rec2.Body.Len())
	}
}

func TestStaticHandlerUnversionedRevalidates(t *testing.T) {
	h := getStaticHandler(mustSubStatic(t))
	req := httptest.NewRequest(http.MethodGet, "/style.css", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("cache-control = %q", got)
	}
}

func TestStaticHandlerGzip(t *testing.T) {
	h := getStaticHandler(mustSubStatic(t))
	req := httptest.NewRequest(http.MethodGet, "/app.js?v=v1", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("content-encoding = %q", got)
	}
	if got := rec.Header().Get("Vary"); got != "Accept-Encoding" {
		t.Fatalf("vary = %q", got)
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	plain, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	orig, err := fs.ReadFile(mustSubStatic(t), "app.js")
	if err != nil {
		t.Fatalf("read origin: %v", err)
	}
	if len(plain) != len(orig) {
		t.Fatalf("gunzip size = %d, want %d", len(plain), len(orig))
	}
}

func TestStaticHandlerNotFound(t *testing.T) {
	h := getStaticHandler(mustSubStatic(t))
	req := httptest.NewRequest(http.MethodGet, "/../admin.go", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

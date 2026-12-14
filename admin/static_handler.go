package admin

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"
)

// staticHandler serves embedded console assets with strong validators and
// gzip. Templates reference assets as "./static/app.js?v=<version>", so a
// versioned URL can be cached for a year; ETag keeps unversioned URLs honest
// with cheap 304 revalidation instead of re-sending the payload every refresh.
type staticHandler struct {
	files map[string]*staticAsset
}

type staticAsset struct {
	content     []byte
	etag        string
	gzipContent []byte
	gzipETag    string
}

var (
	staticOnce    sync.Once
	staticAssets  *staticHandler
	staticGzipMin = 1024
)

func getStaticHandler(fsys fs.FS) http.Handler {
	staticOnce.Do(func() {
		staticAssets = newStaticHandler(fsys)
	})
	return staticAssets
}

func newStaticHandler(fsys fs.FS) *staticHandler {
	h := &staticHandler{files: make(map[string]*staticAsset)}
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return h
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		data, err := fs.ReadFile(fsys, e.Name())
		if err != nil {
			continue
		}
		a := &staticAsset{content: data, etag: contentETag(data)}
		if len(data) >= staticGzipMin && compressible(e.Name()) {
			if z, err := gzipBytes(data); err == nil {
				a.gzipContent = z
				a.gzipETag = contentETag(z)
			}
		}
		h.files[e.Name()] = a
	}
	return h
}

func contentETag(b []byte) string {
	sum := sha256.Sum256(b)
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

func compressible(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".css", ".js", ".json", ".map", ".svg", ".html", ".txt":
		return true
	}
	return false
}

func gzipBytes(b []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(b); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		enc := strings.TrimSpace(strings.SplitN(part, ";", 2)[0])
		if strings.EqualFold(enc, "gzip") {
			return true
		}
	}
	return false
}

func (h *staticHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	asset, ok := h.files[name]
	if !ok {
		http.NotFound(w, r)
		return
	}

	if r.URL.Query().Has("v") {
		w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	w.Header().Set("Vary", "Accept-Encoding")

	body := bytes.NewReader(asset.content)
	etag := asset.etag
	if asset.gzipContent != nil && acceptsGzip(r) {
		w.Header().Set("Content-Encoding", "gzip")
		body = bytes.NewReader(asset.gzipContent)
		etag = asset.gzipETag
	}
	w.Header().Set("ETag", etag)
	http.ServeContent(w, r, name, time.Time{}, body)
}

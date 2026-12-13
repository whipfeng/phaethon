package admin

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"phaethon/config"
	"phaethon/db"
	"phaethon/util"
)

const (
	onboardingTokenPrefix = "pho_"
	onboardingRoot        = "data/onboarding"
	onboardingMaxBundle   = 16 << 20  // 16 MiB：identity 包很小
	onboardingMaxBinary   = 512 << 20 // 512 MiB：单平台二进制上限
	onboardingDefaultTTL  = time.Hour
	onboardingMaxTTL      = 7 * 24 * time.Hour
)

var onboardingNodePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func onboardingBundlesDir() string  { return filepath.Join(onboardingRoot, "bundles") }
func onboardingBinariesDir() string { return filepath.Join(onboardingRoot, "binaries") }

// parseOnboardingToken 解析 pho_<holderNodeID>~<secret>。holder 段只作路由提示。
func parseOnboardingToken(raw string) (holder, secret string, ok bool) {
	if !strings.HasPrefix(raw, onboardingTokenPrefix) {
		return "", "", false
	}
	holder, secret, ok = strings.Cut(strings.TrimPrefix(raw, onboardingTokenPrefix), "~")
	if !ok || !onboardingNodePattern.MatchString(holder) || len(secret) < 16 {
		return "", "", false
	}
	return holder, secret, true
}

func newOnboardingSecret() (secret, prefix string, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	secret = base64.RawURLEncoding.EncodeToString(buf)
	prefix = secret
	if len(prefix) > 12 {
		prefix = prefix[:12]
	}
	return secret, prefix, nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// saveOnboardingFile 原子落盘并返回 sha256 与大小；超过 max 视为非法。
func saveOnboardingFile(dir, name string, src io.Reader, max int64) (string, int64, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", 0, err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return "", 0, err
	}
	defer func() {
		tmp.Close()
		os.Remove(tmp.Name())
	}()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(src, max+1))
	if err != nil {
		return "", 0, err
	}
	if n > max {
		return "", 0, fmt.Errorf("file exceeds %d bytes", max)
	}
	if err := tmp.Chmod(0600); err != nil {
		return "", 0, err
	}
	if err := tmp.Close(); err != nil {
		return "", 0, err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if err := os.Rename(tmp.Name(), filepath.Join(dir, sum)); err != nil {
		return "", 0, err
	}
	return sum, n, nil
}

// apiOnboardingBundles handles POST /api/onboarding/bundles (multipart: node_id, file).
func (s *AdminServer) apiOnboardingBundles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, onboardingMaxBundle+1<<20)
	if err := r.ParseMultipartForm(onboardingMaxBundle); err != nil {
		httpError(w, "parse fail: "+err.Error(), http.StatusBadRequest)
		return
	}
	nodeID := strings.TrimSpace(r.FormValue("node_id"))
	if !onboardingNodePattern.MatchString(nodeID) {
		httpError(w, "invalid node_id", http.StatusBadRequest)
		return
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		httpError(w, "file required", http.StatusBadRequest)
		return
	}
	defer file.Close()
	sum, size, err := saveOnboardingFile(onboardingBundlesDir(), "bundle", file, onboardingMaxBundle)
	if err != nil {
		httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
		return
	}
	util.LogModuleInfo("admin", "onboarding bundle uploaded: node=%s sha=%s size=%d", nodeID, sum, size)
	jsonResponse(w, map[string]interface{}{"node_id": nodeID, "sha256": sum, "size": size})
}

// apiOnboardingBinaries handles POST /api/onboarding/binaries
// (multipart: os, arch, version, file).
func (s *AdminServer) apiOnboardingBinaries(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, onboardingMaxBinary+1<<20)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		httpError(w, "parse fail: "+err.Error(), http.StatusBadRequest)
		return
	}
	file, hdr, err := r.FormFile("file")
	if err != nil {
		httpError(w, "file required", http.StatusBadRequest)
		return
	}
	defer file.Close()
	sum, size, err := saveOnboardingFile(onboardingBinariesDir(), "bin", file, onboardingMaxBinary)
	if err != nil {
		httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
		return
	}
	name := filepath.Base(hdr.Filename)
	if name == "." || name == string(filepath.Separator) || name == "" {
		name = "phaethon"
	}
	util.LogModuleInfo("admin", "onboarding binary uploaded: name=%s sha=%s size=%d", name, sum, size)
	jsonResponse(w, map[string]interface{}{
		"name": name, "os": r.FormValue("os"), "arch": r.FormValue("arch"),
		"version": r.FormValue("version"), "sha256": sum, "size": size,
	})
}

type onboardingTokenRequest struct {
	Name          string `json:"name"`
	NodeID        string `json:"node_id"`
	BundleSHA256  string `json:"bundle_sha256"`
	CASHA256      string `json:"ca_sha256"`
	BinarySHA256  string `json:"binary_sha256"`
	BinaryName    string `json:"binary_name"`
	BinaryOS      string `json:"binary_os"`
	BinaryArch    string `json:"binary_arch"`
	BinaryVersion string `json:"binary_version"`
	TTLSeconds    int    `json:"ttl_seconds"`
	Enabled       *bool  `json:"enabled"`
	BaseURL       string `json:"base_url"` // 对外可达入口，缺省从请求 Host 推导
}

func (q *onboardingTokenRequest) enabled() bool {
	if q == nil || q.Enabled == nil {
		return true
	}
	return *q.Enabled
}

// apiOnboardingTokens handles GET/POST /api/onboarding-tokens.
func (s *AdminServer) apiOnboardingTokens(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		tokens, err := db.ListOnboardingTokens()
		if err != nil {
			httpError(w, "load fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		jsonResponse(w, tokens)

	case http.MethodPost:
		var req onboardingTokenRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "parse fail: "+err.Error(), http.StatusBadRequest)
			return
		}
		req.Name = strings.TrimSpace(req.Name)
		if req.Name == "" || len(req.Name) > 64 {
			httpError(w, "invalid name", http.StatusBadRequest)
			return
		}
		if !onboardingNodePattern.MatchString(req.NodeID) {
			httpError(w, "invalid node_id", http.StatusBadRequest)
			return
		}
		if existing, _ := findOnboardingTokenByName(req.Name); existing != nil {
			httpError(w, "name already exists", http.StatusConflict)
			return
		}
		bundlePath := filepath.Join(onboardingBundlesDir(), req.BundleSHA256)
		if !validSHA256Hex(req.BundleSHA256) {
			httpError(w, "invalid bundle_sha256", http.StatusBadRequest)
			return
		}
		info, err := os.Stat(bundlePath)
		if err != nil {
			httpError(w, "bundle not found; upload it first", http.StatusBadRequest)
			return
		}
		if req.BinarySHA256 != "" {
			if !validSHA256Hex(req.BinarySHA256) {
				httpError(w, "invalid binary_sha256", http.StatusBadRequest)
				return
			}
			if _, err := os.Stat(filepath.Join(onboardingBinariesDir(), req.BinarySHA256)); err != nil {
				httpError(w, "binary not found; upload it first", http.StatusBadRequest)
				return
			}
			if req.BinaryName == "" {
				httpError(w, "binary_name required with binary_sha256", http.StatusBadRequest)
				return
			}
		}
		if req.CASHA256 != "" && !validSHA256Hex(req.CASHA256) {
			httpError(w, "invalid ca_sha256", http.StatusBadRequest)
			return
		}
		ttl := time.Duration(req.TTLSeconds) * time.Second
		if ttl <= 0 {
			ttl = onboardingDefaultTTL
		}
		if ttl > onboardingMaxTTL {
			httpError(w, "ttl too long", http.StatusBadRequest)
			return
		}
		expires := time.Now().Add(ttl)
		secret, prefix, err := newOnboardingSecret()
		if err != nil {
			httpError(w, "generate token fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if s.selfNodeID == "" {
			httpError(w, "node id unavailable", http.StatusInternalServerError)
			return
		}
		t := &config.OnboardingToken{
			ID:            db.HashAPIKey(secret),
			Name:          req.Name,
			Prefix:        prefix,
			Holder:        s.selfNodeID,
			NodeID:        req.NodeID,
			Enabled:       req.enabled(),
			CreatedAt:     time.Now(),
			ExpiresAt:     &expires,
			BundleSHA256:  req.BundleSHA256,
			BundleSize:    info.Size(),
			CASHA256:      req.CASHA256,
			BinaryName:    req.BinaryName,
			BinaryOS:      req.BinaryOS,
			BinaryArch:    req.BinaryArch,
			BinaryVersion: req.BinaryVersion,
			BinarySHA256:  req.BinarySHA256,
		}
		if req.BinarySHA256 != "" {
			if bin, err := os.Stat(filepath.Join(onboardingBinariesDir(), req.BinarySHA256)); err == nil {
				t.BinarySize = bin.Size()
			}
		}
		if err := db.PutOnboardingToken(t); err != nil {
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		raw := onboardingTokenPrefix + t.Holder + "~" + secret
		base := strings.TrimRight(strings.TrimSpace(req.BaseURL), "/")
		if base == "" {
			base = requestBaseURL(r)
		}
		util.LogModuleInfo("admin", "onboarding token created: name=%s node=%s prefix=%s", t.Name, t.NodeID, t.Prefix)
		jsonResponse(w, map[string]interface{}{
			"token":         raw,
			"record":        t,
			"install_url":   base + "/sub/" + raw,
			"server_sha256": s.serverCertSHA256(),
			"server_spki":   s.serverSPKISHA256(),
		})

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// apiOnboardingTokenItem handles /api/onboarding-tokens/{name}[/action].
func (s *AdminServer) apiOnboardingTokenItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/onboarding-tokens/")
	parts := strings.SplitN(rest, "/", 2)
	name := strings.TrimSpace(parts[0])
	action := ""
	if len(parts) == 2 {
		action = parts[1]
	}
	if name == "" {
		httpError(w, "invalid name", http.StatusBadRequest)
		return
	}
	t, err := findOnboardingTokenByName(name)
	if err != nil || t == nil {
		httpError(w, "not found", http.StatusNotFound)
		return
	}

	switch {
	case action == "revoke":
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		t.Enabled = false
		if err := db.PutOnboardingToken(t); err != nil {
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		util.LogModuleInfo("admin", "onboarding token revoked: name=%s node=%s", t.Name, t.NodeID)
		jsonResponse(w, t)

	case action == "rotate":
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		secret, prefix, err := newOnboardingSecret()
		if err != nil {
			httpError(w, "generate token fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		oldID := t.ID
		t.ID = db.HashAPIKey(secret)
		t.Prefix = prefix
		t.LastUsedAt = nil
		if err := db.PutOnboardingToken(t); err != nil {
			httpError(w, "rotate fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if oldID != "" && oldID != t.ID {
			if derr := db.DeleteOnboardingToken(oldID); derr != nil {
				util.LogModuleWarn("admin", "onboarding token rotate: drop old %s failed: %v", t.Name, derr)
			}
		}
		raw := onboardingTokenPrefix + t.Holder + "~" + secret
		jsonResponse(w, map[string]interface{}{"token": raw, "record": t})

	case action != "":
		httpError(w, "not found", http.StatusNotFound)

	case r.Method == http.MethodGet:
		jsonResponse(w, t)

	case r.Method == http.MethodDelete:
		if err := db.DeleteOnboardingToken(t.ID); err != nil {
			httpError(w, "delete fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		util.LogModuleInfo("admin", "onboarding token deleted: name=%s node=%s", t.Name, t.NodeID)
		jsonResponse(w, map[string]interface{}{"ok": true})

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func findOnboardingTokenByName(name string) (*config.OnboardingToken, error) {
	tokens, err := db.ListOnboardingTokens()
	if err != nil {
		return nil, err
	}
	for _, t := range tokens {
		if t.Name == name {
			return t, nil
		}
	}
	return nil, nil
}

func validSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func requestBaseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// serverLeaf 返回当前 admin TLS 叶证书；无 TLS 时返回 nil。
func (s *AdminServer) serverLeaf() *x509.Certificate {
	if s.tlsConfig == nil || len(s.tlsConfig.Certificates) == 0 || len(s.tlsConfig.Certificates[0].Certificate) == 0 {
		return nil
	}
	leaf, err := x509.ParseCertificate(s.tlsConfig.Certificates[0].Certificate[0])
	if err != nil {
		return nil
	}
	return leaf
}

func (s *AdminServer) serverCertSHA256() string {
	leaf := s.serverLeaf()
	if leaf == nil {
		return ""
	}
	return sha256Hex(leaf.Raw)
}

// serverSPKISHA256 返回 SPKI 的 SHA-256（base64），供 curl --pinnedpubkey 使用。
func (s *AdminServer) serverSPKISHA256() string {
	leaf := s.serverLeaf()
	if leaf == nil {
		return ""
	}
	der, err := x509.MarshalPKIXPublicKey(leaf.PublicKey)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(der)
	return base64.StdEncoding.EncodeToString(sum[:])
}

type onboardingManifest struct {
	NodeID string `json:"node_id"`
	Bundle struct {
		Name   string `json:"name"`
		SHA256 string `json:"sha256"`
		Size   int64  `json:"size"`
	} `json:"bundle"`
	CASHA256     string                    `json:"ca_sha256,omitempty"`
	Binary       *onboardingManifestBinary `json:"binary,omitempty"`
	ExpiresAt    *time.Time                `json:"expires_at,omitempty"`
	GeneratedAt  time.Time                 `json:"generated_at"`
	Server       string                    `json:"server,omitempty"`
	ServerSHA256 string                    `json:"server_sha256,omitempty"`
}

type onboardingManifestBinary struct {
	Name    string `json:"name"`
	OS      string `json:"os,omitempty"`
	Arch    string `json:"arch,omitempty"`
	Version string `json:"version,omitempty"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
}

// handleOnboardingSub 服务 /sub/<pho_token>/<file>。未认证、统一 404。
func (s *AdminServer) handleOnboardingSub(w http.ResponseWriter, r *http.Request, rawPath string) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	rest := strings.TrimPrefix(rawPath, "/sub/")
	token, file, ok := strings.Cut(rest, "/")
	if !ok || file == "" || strings.Contains(file, "/") {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	holder, secret, ok := parseOnboardingToken(token)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	// 非 holder 节点按 holder 路由提示经 mesh 反代；holder 自己本地服务。
	// 引导脚本必须由当前入口生成：客户端 TLS pin 的是入口证书，不是 holder 的。
	if s.selfNodeID != "" && holder != s.selfNodeID {
		if file == "bootstrap.ps1" || file == "bootstrap.sh" {
			t, err := s.fetchOnboardingManifest(holder, token)
			if err != nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if file == "bootstrap.ps1" {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				fmt.Fprint(w, s.onboardingBootstrapPowerShell(requestBaseURL(r), token, t))
			} else {
				w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
				fmt.Fprint(w, s.onboardingBootstrapShell(requestBaseURL(r), token, t))
			}
			return
		}
		s.proxyOnboarding(w, r, holder, token, file)
		return
	}

	t, err := db.FindOnboardingTokenBySecret(secret)
	if err != nil || t == nil || !t.IsUsable(time.Now()) || t.Holder != holder {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	switch {
	case file == "manifest.json":
		base := requestBaseURL(r)
		m := onboardingManifest{
			NodeID:       t.NodeID,
			CASHA256:     t.CASHA256,
			ExpiresAt:    t.ExpiresAt,
			GeneratedAt:  time.Now().UTC(),
			Server:       base,
			ServerSHA256: s.serverCertSHA256(),
		}
		m.Bundle.Name = "bundle.enc"
		m.Bundle.SHA256 = t.BundleSHA256
		m.Bundle.Size = t.BundleSize
		if t.BinarySHA256 != "" {
			m.Binary = &onboardingManifestBinary{
				Name: t.BinaryName, OS: t.BinaryOS, Arch: t.BinaryArch,
				Version: t.BinaryVersion, SHA256: t.BinarySHA256, Size: t.BinarySize,
			}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(m)

	case file == "bootstrap.ps1":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(w, s.onboardingBootstrapPowerShell(requestBaseURL(r), token, t))

	case file == "bootstrap.sh":
		w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
		fmt.Fprint(w, s.onboardingBootstrapShell(requestBaseURL(r), token, t))

	case file == "bundle.enc":
		s.serveOnboardingArtifact(w, filepath.Join(onboardingBundlesDir(), t.BundleSHA256), "bundle.enc")

	case t.BinarySHA256 != "" && file == t.BinaryName:
		s.serveOnboardingArtifact(w, filepath.Join(onboardingBinariesDir(), t.BinarySHA256), t.BinaryName)

	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}

	if t.LastUsedAt == nil || time.Since(*t.LastUsedAt) > time.Minute {
		if terr := db.TouchOnboardingToken(t.ID, time.Now()); terr != nil {
			util.LogModuleWarn("admin", "touch onboarding token %s failed: %v", t.Prefix, terr)
		}
	}
}

func (s *AdminServer) serveOnboardingArtifact(w http.ResponseWriter, path, name string) {
	f, err := os.Open(path)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	http.ServeContent(w, &http.Request{}, name, info.ModTime(), f)
}

// proxyOnboarding 经 mesh mTLS 控制台把请求转到 holder；失败统一 404。
// fetchOnboardingManifest 经 mesh 向 holder 取 manifest，仅用于入口生成引导
// 脚本时确定 node_id 与二进制名；token 有效性仍由 holder 判定（404 即失败）。
func (s *AdminServer) fetchOnboardingManifest(holder, token string) (*config.OnboardingToken, error) {
	svcHost, transport, err := s.meshProxyTarget(holder)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Transport: transport, Timeout: 15 * time.Second}
	resp, err := client.Get("https://" + svcHost + "/sub/" + url.PathEscape(token) + "/manifest.json")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("manifest HTTP %d", resp.StatusCode)
	}
	var m onboardingManifest
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&m); err != nil {
		return nil, err
	}
	if m.NodeID == "" {
		return nil, fmt.Errorf("manifest node_id 为空")
	}
	t := &config.OnboardingToken{NodeID: m.NodeID, Holder: holder}
	if m.Binary != nil {
		t.BinaryName = m.Binary.Name
	}
	return t, nil
}

func (s *AdminServer) proxyOnboarding(w http.ResponseWriter, r *http.Request, holder, token, file string) {
	svcHost, transport, err := s.meshProxyTarget(holder)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	path := "/sub/" + token + "/" + file
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "https"
			pr.Out.URL.Host = svcHost
			pr.Out.URL.Path = path
			pr.Out.URL.RawPath = ""
			pr.Out.Host = svcHost
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("X-Admin-Token")
		},
		Transport: transport,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			util.LogModuleWarn("admin", "onboarding proxy to %s failed: %v", holder, err)
			w.WriteHeader(http.StatusNotFound)
		},
	}
	proxy.ServeHTTP(w, r)
}

func (s *AdminServer) onboardingBootstrapPowerShell(server, token string, t *config.OnboardingToken) string {
	pin := s.serverCertSHA256()
	binName := t.BinaryName
	if binName == "" {
		binName = "phaethon.exe"
	}
	var b strings.Builder
	fmt.Fprintf(&b, `$ErrorActionPreference='Stop'
$server=%q
$token=%q
$pin=%q
$bin=%q
$workdir=Join-Path $env:LOCALAPPDATA 'phaethon'
New-Item -ItemType Directory -Force -Path $workdir | Out-Null
[Net.ServicePointManager]::SecurityProtocol=[Net.SecurityProtocolType]::Tls12
[Net.ServicePointManager]::ServerCertificateValidationCallback={
  param($s,$cert,$chain,$errors)
  $h=(New-Object System.Security.Cryptography.SHA256Managed).ComputeHash($cert.GetRawCertData())
  (($h | ForEach-Object { $_.ToString('x2') }) -join '') -eq $pin
}
$exe=Join-Path $workdir 'phaethon.exe'
Invoke-WebRequest -UseBasicParsing "$server/sub/$token/$bin" -OutFile $exe
& $exe onboard --server $server --token $token --server-fingerprint $pin --workdir $workdir
`, server, token, pin, binName)
	return b.String()
}

func (s *AdminServer) onboardingBootstrapShell(server, token string, t *config.OnboardingToken) string {
	spki := s.serverSPKISHA256()
	binName := t.BinaryName
	if binName == "" {
		binName = "phaethon"
	}
	var b strings.Builder
	fmt.Fprintf(&b, `#!/bin/sh
set -eu
server=%q
token=%q
spki=%q
bin=%q
workdir="${HOME}/phaethon"
mkdir -p "$workdir"
if command -v curl >/dev/null 2>&1; then
  curl -fsSL --pinnedpubkey "sha256//$spki" "$server/sub/$token/$bin" -o "$workdir/phaethon"
else
  echo "curl with --pinnedpubkey is required" >&2
  exit 1
fi
chmod +x "$workdir/phaethon"
"$workdir/phaethon" onboard --server "$server" --token "$token" --server-fingerprint %q --workdir "$workdir"
`, server, token, spki, binName, s.serverCertSHA256())
	return b.String()
}

package admin

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"phaethon/config"
	"phaethon/db"
	"phaethon/identity"
	"phaethon/p2p"
	"phaethon/pkg/signing"
	"phaethon/util"
)

const (
	onboardingTokenPrefix = "pho_"
	onboardingRoot        = "data/onboarding"
	onboardingMaxBundle   = 16 << 20 // 16 MiB：identity 包很小
	onboardingDefaultTTL  = time.Hour
	onboardingMaxTTL      = 7 * 24 * time.Hour
)

var onboardingNodePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func onboardingBundlesDir() string { return filepath.Join(onboardingRoot, "bundles") }

// holderOnboardingCA 返回本节点信任锚（ca.crt PEM 与其 DER SHA-256）。
// 入网 token 用它绑定：客户端在系统根不可用时按该指纹锚定 TLS 链，
// 并在解包后校验 identity/ca.crt 与它一致。
func holderOnboardingCA() (pemBytes []byte, shaHex string, ok bool) {
	id := identity.Current()
	if id == nil || len(id.CACertPEM) == 0 || len(id.CACertificates) != 1 {
		return nil, "", false
	}
	sum := sha256.Sum256(id.CACertificates[0].Raw)
	return id.CACertPEM, hex.EncodeToString(sum[:]), true
}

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

type onboardingTokenRequest struct {
	Name          string `json:"name"`
	NodeID        string `json:"node_id"`
	BundleSHA256  string `json:"bundle_sha256"`
	CASHA256      string `json:"ca_sha256"`
	BinaryOS      string `json:"binary_os"`
	BinaryArch    string `json:"binary_arch"`
	BinaryVersion string `json:"binary_version"` // 空 = 最新已发布版本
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
		if !validSHA256Hex(req.BundleSHA256) {
			httpError(w, "invalid bundle_sha256", http.StatusBadRequest)
			return
		}
		bundlePath := filepath.Join(onboardingBundlesDir(), req.BundleSHA256)
		bundleInfo, err := os.Stat(bundlePath)
		if err != nil {
			httpError(w, "bundle not found; upload it first", http.StatusBadRequest)
			return
		}
		if req.BinaryOS == "" || req.BinaryArch == "" {
			httpError(w, "binary_os and binary_arch are required", http.StatusBadRequest)
			return
		}
		pkg, pkgPath, err := s.resolveOnboardingPackage(req.BinaryOS, req.BinaryArch, req.BinaryVersion)
		if err != nil {
			httpError(w, err.Error(), http.StatusBadRequest)
			return
		}
		// 创建时就把版本与二进制哈希钉死：安装命令在 out-of-band 渠道下发，
		// 命令里的哈希是客户端唯一信任锚，之后入口换什么都不能改。
		pkgInfo, err := signing.VerifyPkgMetaInfoWithKeys(pkgPath, signing.PublicKeys)
		if err != nil {
			httpError(w, "安装包验签失败: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if req.BinaryVersion == "" {
			req.BinaryVersion = pkg.Version
		}
		// 入口与 identity 必须共用同一信任锚：客户端在系统根不可用
		// （私网 CA / 无 SAN 节点证书）时按该指纹锚定 TLS 链。
		_, holderCA, caOK := holderOnboardingCA()
		if !caOK {
			httpError(w, "本节点未部署身份，无法签发入网 token", http.StatusInternalServerError)
			return
		}
		if req.CASHA256 == "" {
			req.CASHA256 = holderCA
		} else if !strings.EqualFold(req.CASHA256, holderCA) {
			httpError(w, "ca_sha256 与本节点 CA 不一致", http.StatusBadRequest)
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
			BundleSize:    bundleInfo.Size(),
			CASHA256:      req.CASHA256,
			BinaryOS:      req.BinaryOS,
			BinaryArch:    req.BinaryArch,
			BinaryVersion: req.BinaryVersion,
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
		scriptSHA := onboardingInstallScriptSHA256(t.BinaryOS)
		util.LogModuleInfo("admin", "onboarding token created: name=%s node=%s prefix=%s version=%s", t.Name, t.NodeID, t.Prefix, t.BinaryVersion)
		jsonResponse(w, map[string]interface{}{
			"token":           raw,
			"record":          t,
			"install_command": onboardingInstallCommand(t.BinaryOS, base, raw, scriptSHA, pkgInfo.BinarySHA256, t.CASHA256),
			"script_sha256":   scriptSHA,
			"binary_sha256":   pkgInfo.BinarySHA256,
			"binary_version":  t.BinaryVersion,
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

type onboardingManifest struct {
	NodeID string `json:"node_id"`
	Bundle struct {
		Name   string `json:"name"`
		SHA256 string `json:"sha256"`
		Size   int64  `json:"size"`
	} `json:"bundle"`
	CASHA256    string                    `json:"ca_sha256,omitempty"`
	Binary      *onboardingManifestBinary `json:"binary,omitempty"`
	ExpiresAt   *time.Time                `json:"expires_at,omitempty"`
	GeneratedAt time.Time                 `json:"generated_at"`
}

type onboardingManifestBinary struct {
	Name    string `json:"name"`
	OS      string `json:"os,omitempty"`
	Arch    string `json:"arch,omitempty"`
	Version string `json:"version,omitempty"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
	// MetaBase64/SignatureBase64 是 pkg 内 meta.json 与签名的原样内容，
	// 客户端用自身可执行文件哈希重算 sha256(binary+meta) 独立验签；
	// 资产的清单与哈希也只能取自验签后的 meta，而不是本 manifest。
	MetaBase64      string `json:"meta_base64"`
	SignatureBase64 string `json:"signature_base64"`
}

// onboardingBinaryName 是分发给目标机的文件名；pkg 内的成员名固定为 "binary"。
func onboardingBinaryName(osName string) string {
	if strings.HasPrefix(strings.ToLower(osName), "windows") {
		return "phaethon.exe"
	}
	return "phaethon"
}

// pickOnboardingPackage 选出版本最高的已发布包；version 非空时只接受该版本。
func pickOnboardingPackage(pkgs []*db.PackageMeta, osName, arch, version string) *db.PackageMeta {
	var best *db.PackageMeta
	for _, p := range pkgs {
		if !p.Published || p.Platform != osName || p.Arch != arch {
			continue
		}
		if version != "" && p.Version != version {
			continue
		}
		if best == nil || p2p.CompareVersions(p.Version, best.Version) > 0 {
			best = p
		}
	}
	return best
}

// resolveOnboardingPackage 把 token 的 OS/Arch/可选版本钉子解析到磁盘上的签名包。
func (s *AdminServer) resolveOnboardingPackage(osName, arch, version string) (*db.PackageMeta, string, error) {
	p := pickOnboardingPackage(s.listPackages(), osName, arch, version)
	if p == nil {
		hint := ""
		if version != "" {
			hint = " 版本 " + version
		}
		return nil, "", fmt.Errorf("没有已发布且匹配 %s/%s%s 的安装包", osName, arch, hint)
	}
	path, ok := pkgPathFor(p.ID)
	if !ok {
		return nil, "", fmt.Errorf("安装包 %s 的文件缺失", p.ID)
	}
	return p, path, nil
}

// onboardingBinaryManifest 对解析到的 pkg 做一次流式验签，产出清单所需字段。
func (s *AdminServer) onboardingBinaryManifest(t *config.OnboardingToken) (*onboardingManifestBinary, error) {
	pkg, path, err := s.resolveOnboardingPackage(t.BinaryOS, t.BinaryArch, t.BinaryVersion)
	if err != nil {
		return nil, err
	}
	info, err := signing.VerifyPkgMetaInfoWithKeys(path, signing.PublicKeys)
	if err != nil {
		return nil, fmt.Errorf("安装包验签失败: %w", err)
	}
	b := &onboardingManifestBinary{
		Name:            onboardingBinaryName(t.BinaryOS),
		OS:              pkg.Platform,
		Arch:            pkg.Arch,
		Version:         pkg.Version,
		SHA256:          info.BinarySHA256,
		Size:            info.BinarySize,
		MetaBase64:      base64.StdEncoding.EncodeToString(info.MetaRaw),
		SignatureBase64: base64.StdEncoding.EncodeToString(info.Signature),
	}
	return b, nil
}

// serveOnboardingPkgMember 从 pkg 流式取出一个成员（binary 或资产）。
func (s *AdminServer) serveOnboardingPkgMember(w http.ResponseWriter, pkgPath, member, name string) {
	r, err := signing.OpenPkgMember(pkgPath, member)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	defer r.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	w.Header().Set("Content-Length", strconv.FormatInt(r.Size, 10))
	if _, err := io.Copy(w, r); err != nil {
		util.LogModuleWarn("admin", "onboarding stream %s failed: %v", member, err)
	}
}

// handleOnboardingSub 服务 /sub/<pho_token>/<file>。未认证、统一 404。
func (s *AdminServer) handleOnboardingSub(w http.ResponseWriter, r *http.Request, rawPath string) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	rest := strings.TrimPrefix(rawPath, "/sub/")
	token, file, ok := strings.Cut(rest, "/")
	if !ok || file == "" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	// 只允许 "assets/<单个文件名>" 这一种子路径。
	if strings.Contains(file, "/") &&
		(!strings.HasPrefix(file, "assets/") || strings.Contains(strings.TrimPrefix(file, "assets/"), "/")) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	holder, secret, ok := parseOnboardingToken(token)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	// 非 holder 节点按 holder 路由提示经 mesh 反代；holder 自己本地服务。
	// install.ps1/install.sh 是静态脚本，在 /sub/ 顶层由任入口本地提供。
	if s.selfNodeID != "" && holder != s.selfNodeID {
		s.proxyOnboarding(w, r, holder, token, file)
		return
	}

	t, err := db.FindOnboardingTokenBySecret(secret)
	if err != nil || t == nil || !t.IsUsable(time.Now()) || t.Holder != holder {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	switch {
	case file == "ca.crt":
		pemBytes, sha, ok := holderOnboardingCA()
		if !ok || !strings.EqualFold(sha, t.CASHA256) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/x-pem-file")
		_, _ = w.Write(pemBytes)

	case file == "manifest.json":
		m := onboardingManifest{
			NodeID:      t.NodeID,
			CASHA256:    t.CASHA256,
			ExpiresAt:   t.ExpiresAt,
			GeneratedAt: time.Now().UTC(),
		}
		m.Bundle.Name = "bundle.enc"
		m.Bundle.SHA256 = t.BundleSHA256
		m.Bundle.Size = t.BundleSize
		bin, err := s.onboardingBinaryManifest(t)
		if err != nil {
			util.LogModuleWarn("admin", "onboarding manifest for %s failed: %v", t.NodeID, err)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		m.Binary = bin
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(m)

	case file == "bundle.enc":
		s.serveOnboardingArtifact(w, filepath.Join(onboardingBundlesDir(), t.BundleSHA256), "bundle.enc")

	case file == onboardingBinaryName(t.BinaryOS):
		_, path, err := s.resolveOnboardingPackage(t.BinaryOS, t.BinaryArch, t.BinaryVersion)
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		s.serveOnboardingPkgMember(w, path, "binary", file)

	case strings.HasPrefix(file, "assets/"):
		name := strings.TrimPrefix(file, "assets/")
		if !signing.AllowedAsset(name) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, path, err := s.resolveOnboardingPackage(t.BinaryOS, t.BinaryArch, t.BinaryVersion)
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		s.serveOnboardingPkgMember(w, path, "assets/"+name, name)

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

// install.ps1 / install.sh 是编译进二进制的静态脚本：不含 token、入口、pin
// 等任何一次性数据，因此可以按固定路径分发，信任锚由 out-of-band 安装命令里的
// sha256 提供。改动它们会改变 SHA-256，使旧命令失效——请当作稳定协议产物对待。
//
// 入口证书常来自私网 CA 且无 SAN，脚本下载时不依赖系统信任根：TLS 只负责
// 传输，内容由带外 --exe-sha256 校验。PowerShell 5.1 在 TLS 线程上无法执行
// scriptblock 回调，必须用 Add-Type 的静态方法。
const onboardingInstallPowerShell = `param(
  [Parameter(Mandatory=$true)][string]$Server,
  [Parameter(Mandatory=$true)][string]$Token,
  [Parameter(Mandatory=$true)][string]$ExeSha256,
  [Parameter(Mandatory=$true)][string]$CaSha256,
  [string]$Workdir = (Join-Path $env:LOCALAPPDATA 'phaethon')
)
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
$Server = $Server.TrimEnd('/')
New-Item -ItemType Directory -Force -Path $Workdir | Out-Null
if (-not ('PhaethonDl' -as [type])) {
  Add-Type -TypeDefinition @'
using System;
using System.IO;
using System.Net;

public static class PhaethonDl {
  public static void Download(string url, string path) {
    ServicePointManager.SecurityProtocol = SecurityProtocolType.Tls12;
    var req = (HttpWebRequest)WebRequest.Create(url);
    req.ServerCertificateValidationCallback = delegate { return true; };
    req.Timeout = 600000;
    req.ReadWriteTimeout = 600000;
    using (var resp = req.GetResponse())
    using (var rs = resp.GetResponseStream())
    using (var fs = File.Create(path)) {
      var buf = new byte[81920];
      int n;
      while ((n = rs.Read(buf, 0, buf.Length)) > 0) fs.Write(buf, 0, n);
    }
  }
}
'@
}
$exe = Join-Path $Workdir 'phaethon.exe'
[PhaethonDl]::Download("$Server/sub/$Token/phaethon.exe", $exe)
$got = (Get-FileHash -Algorithm SHA256 -Path $exe).Hash.ToLowerInvariant()
if ($got -ne $ExeSha256.ToLowerInvariant()) {
  Remove-Item $exe -Force
  throw 'binary sha256 mismatch'
}
& $exe onboard --server $Server --token $Token --ca-sha256 $CaSha256 --workdir $Workdir
exit $LASTEXITCODE
`

const onboardingInstallShell = `#!/bin/sh
set -eu
server=''
token=''
exe_sha=''
ca_sha=''
workdir="${HOME}/phaethon"
while [ $# -gt 0 ]; do
  case "$1" in
    --server) server=$2; shift 2 ;;
    --token) token=$2; shift 2 ;;
    --exe-sha256) exe_sha=$2; shift 2 ;;
    --ca-sha256) ca_sha=$2; shift 2 ;;
    --workdir) workdir=$2; shift 2 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
done
if [ -z "$server" ] || [ -z "$token" ] || [ -z "$exe_sha" ] || [ -z "$ca_sha" ]; then
  echo "--server, --token, --exe-sha256 and --ca-sha256 are required" >&2
  exit 2
fi
hash_file() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | cut -d' ' -f1
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | cut -d' ' -f1
  elif command -v openssl >/dev/null 2>&1; then
    openssl dgst -sha256 "$1" | sed 's/^.*= //'
  else
    echo "sha256sum, shasum or openssl is required" >&2
    exit 1
  fi
}
server=${server%/}
mkdir -p "$workdir"
exe="$workdir/phaethon"
# 入口证书可能不被系统信任；内容信任来自带外 --exe-sha256。
if command -v curl >/dev/null 2>&1; then
  curl -kfsSL "$server/sub/$token/phaethon" -o "$exe"
elif command -v wget >/dev/null 2>&1; then
  wget --no-check-certificate -qO "$exe" "$server/sub/$token/phaethon"
else
  echo "curl or wget is required" >&2
  exit 1
fi
got=$(hash_file "$exe")
if [ "$got" != "$exe_sha" ]; then
  rm -f "$exe"
  echo "binary sha256 mismatch" >&2
  exit 1
fi
chmod +x "$exe"
exec "$exe" onboard --server "$server" --token "$token" --ca-sha256 "$ca_sha" --workdir "$workdir"
`

func isWindowsPlatform(osName string) bool {
	return strings.HasPrefix(strings.ToLower(osName), "windows")
}

func onboardingInstallScript(osName string) string {
	if isWindowsPlatform(osName) {
		return onboardingInstallPowerShell
	}
	return onboardingInstallShell
}

func onboardingInstallScriptSHA256(osName string) string {
	return sha256Hex([]byte(onboardingInstallScript(osName)))
}

// onboardingInstallCommand 生成带外下发的安装命令：把脚本哈希、二进制哈希
// 与 CA 指纹直接写进命令，客户端据此校验从入口拿到的一切，入口因此只是
// 不可信镜像。脚本自身也按哈希校验后再执行。
func onboardingInstallCommand(osName, base, token, scriptSHA, binarySHA, caSHA string) string {
	if isWindowsPlatform(osName) {
		return fmt.Sprintf(`$ErrorActionPreference='Stop'; $s='%s'; $t='%s'; $h='%s'; $e='%s'; $c='%s'; if (-not ('PhaethonDl' -as [type])) { Add-Type -TypeDefinition 'using System;using System.IO;using System.Net;public static class PhaethonDl{public static void Download(string url,string path){ServicePointManager.SecurityProtocol=SecurityProtocolType.Tls12;var req=(HttpWebRequest)WebRequest.Create(url);req.ServerCertificateValidationCallback=delegate{return true;};req.Timeout=600000;req.ReadWriteTimeout=600000;using(var resp=req.GetResponse())using(var rs=resp.GetResponseStream())using(var fs=File.Create(path)){var buf=new byte[81920];int n;while((n=rs.Read(buf,0,buf.Length))>0)fs.Write(buf,0,n);}}}' }; $p=Join-Path $env:TEMP ('phaethon-install-'+[Guid]::NewGuid().ToString('N')+'.ps1'); [PhaethonDl]::Download("$s/sub/install.ps1", $p); if(((Get-FileHash -Algorithm SHA256 $p).Hash.ToLowerInvariant()) -ne $h){Remove-Item $p -Force; throw 'install script hash mismatch'}; & $p -Server $s -Token $t -ExeSha256 $e -CaSha256 $c`, base, token, scriptSHA, binarySHA, caSHA)
	}
	return fmt.Sprintf(`set -eu; s='%s'; t='%s'; h='%s'; e='%s'; c='%s'; d=$(mktemp -d); dl(){ if command -v curl >/dev/null 2>&1; then curl -kfsSL "$1" -o "$2"; else wget --no-check-certificate -qO "$2" "$1"; fi; }; hf(){ if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | cut -d' ' -f1; elif command -v shasum >/dev/null 2>&1; then shasum -a 256 "$1" | cut -d' ' -f1; else openssl dgst -sha256 "$1" | sed 's/^.*= //'; fi; }; dl "$s/sub/install.sh" "$d/install.sh"; got=$(hf "$d/install.sh"); if [ "$got" != "$h" ]; then rm -rf "$d"; echo 'install script hash mismatch' >&2; exit 1; fi; sh "$d/install.sh" --server "$s" --token "$t" --exe-sha256 "$e" --ca-sha256 "$c"`, base, token, scriptSHA, binarySHA, caSHA)
}

// serveOnboardingInstallScript 返回静态安装脚本；与 token 无关。
func (s *AdminServer) serveOnboardingInstallScript(w http.ResponseWriter, name string) {
	switch name {
	case "install.ps1":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, onboardingInstallPowerShell)
	case "install.sh":
		w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
		io.WriteString(w, onboardingInstallShell)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

package main

// 一键入网客户端（设计 §4.4）：拉 manifest → 校验 → 解密 → 安全解压 →
// 校验身份/roster/policy → 原子安装 identity/ → 请求 watchdog 重启。
//
// 口令只从终端（不回显）或 stdin 读取，不接受命令行/URL 携带。

import (
	"archive/zip"
	"bufio"
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/crypto/pbkdf2"
	"golang.org/x/term"

	"phaethon/identity"
	"phaethon/pkg/signing"
)

const (
	onboardManifestMax = 1 << 20
	onboardBundleMax   = 512 << 20
	onboardZipMax      = 64 << 20
	onboardZipEntries  = 128
	onboardAssetMax    = 16 << 20
	onboardAssetsTotal = 32 << 20
	onboardCAMax       = 1 << 16
	onboardPassEnv     = "PHAETHON_ONBOARD_PASS"
	restartRequestPath = "data/state/restart-request"
)

type onboardManifest struct {
	NodeID string `json:"node_id"`
	Bundle struct {
		Name   string `json:"name"`
		SHA256 string `json:"sha256"`
		Size   int64  `json:"size"`
	} `json:"bundle"`
	CASHA256  string                 `json:"ca_sha256"`
	Binary    *onboardManifestBinary `json:"binary,omitempty"`
	ExpiresAt *time.Time             `json:"expires_at"`
}

type onboardManifestBinary struct {
	Name            string `json:"name"`
	OS              string `json:"os"`
	Arch            string `json:"arch"`
	Version         string `json:"version"`
	SHA256          string `json:"sha256"`
	Size            int64  `json:"size"`
	MetaBase64      string `json:"meta_base64"`
	SignatureBase64 string `json:"signature_base64"`
}

var sha256HexPattern = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

// runOnboard 实现 `phaethon onboard`。返回退出码。
func runOnboard(args []string) int {
	fs := flag.NewFlagSet("onboard", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	server := fs.String("server", "", "入网入口，如 https://api.example.com")
	token := fs.String("token", "", "入网 token（pho_<holder>~<secret>）")
	caSHA := fs.String("ca-sha256", "", "入口 CA 证书 DER 的 SHA-256（私网 CA/无 SAN 入口的带外信任锚）")
	workdir := fs.String("workdir", "", "phaethon 工作目录（缺省当前目录）")
	noRestart := fs.Bool("no-restart", false, "安装后不请求重启")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *server == "" || *token == "" {
		fmt.Fprintln(os.Stderr, "onboard: --server / --token 必填")
		return 2
	}
	if *workdir == "" {
		wd, err := os.Getwd()
		if err != nil {
			fmt.Fprintf(os.Stderr, "onboard: 获取工作目录失败: %v\n", err)
			return 1
		}
		*workdir = wd
	}
	if err := performOnboard(*server, *token, *caSHA, *workdir, *noRestart); err != nil {
		fmt.Fprintf(os.Stderr, "onboard 失败: %v\n", err)
		return 1
	}
	return 0
}

func performOnboard(server, token, caSHA, workdir string, noRestart bool) error {
	base, err := normalizeOnboardServer(server)
	if err != nil {
		return err
	}
	holderSeg, _, ok := strings.Cut(strings.TrimPrefix(token, "pho_"), "~")
	if !strings.HasPrefix(token, "pho_") || !ok || holderSeg == "" {
		return fmt.Errorf("token 格式非法")
	}
	client := newOnboardHTTPClient()
	if caSHA != "" {
		if !sha256HexPattern.MatchString(caSHA) {
			return fmt.Errorf("--ca-sha256 必须是 64 位十六进制")
		}
		// 先取入口信任锚，再用双锚客户端下载其余内容。
		ca, err := fetchOnboardCA(base, token, caSHA)
		if err != nil {
			return err
		}
		client = newOnboardPinnedClient(ca, base)
	}

	m, err := fetchOnboardManifest(client, base, token)
	if err != nil {
		return err
	}
	if caSHA != "" && m.CASHA256 != "" && !strings.EqualFold(m.CASHA256, caSHA) {
		return fmt.Errorf("manifest ca_sha256 与 --ca-sha256 不一致")
	}
	if m.ExpiresAt != nil && time.Now().After(*m.ExpiresAt) {
		return fmt.Errorf("入网 token 已过期（%s）", m.ExpiresAt.Format(time.RFC3339))
	}
	if !sha256HexPattern.MatchString(m.Bundle.SHA256) || m.Bundle.Size <= 0 || m.Bundle.Size > onboardBundleMax {
		return fmt.Errorf("manifest bundle 字段非法")
	}
	meta, err := verifyOnboardBinary(m.Binary)
	if err != nil {
		return err
	}
	// 资产清单只信任已验签的 meta，而不是入口给的 manifest。
	assets, err := fetchOnboardAssets(client, base, token, meta.Assets)
	if err != nil {
		return err
	}

	enc, err := fetchOnboardBundle(client, base, token, m)
	if err != nil {
		return err
	}
	pass, err := readOnboardPassphrase()
	if err != nil {
		return err
	}
	plain, err := opensslDecrypt(enc, pass)
	if err != nil {
		return err
	}
	files, err := readOnboardZip(plain)
	if err != nil {
		return err
	}
	staging, err := writeOnboardStaging(workdir, files)
	if err != nil {
		return err
	}
	defer os.RemoveAll(filepath.Dir(staging))

	if err := validateOnboardIdentity(staging, m); err != nil {
		return err
	}
	if err := installOnboardIdentity(workdir, staging); err != nil {
		return err
	}
	if err := writeOnboardAssets(workdir, assets); err != nil {
		return err
	}
	fmt.Printf("onboard: 身份已安装到 %s（node=%s）\n", filepath.Join(workdir, "identity"), m.NodeID)
	return finishOnboard(workdir, m.NodeID, noRestart)
}

// 测试可替换，避免在单测里真的探测锁/拉起进程。
var (
	probeOnboardInstanceLock = probeInstanceLock
	startOnboardService      = startDetachedService
)

// finishOnboard 收尾安装：该工作目录已有实例时交给 watchdog 消费重启请求；
// 首次安装没有实例，restart-request 无人消费，必须直接拉起服务，
// 否则一键安装只落地文件而不会真正运行。
func finishOnboard(workdir, nodeID string, noRestart bool) error {
	if noRestart {
		fmt.Println("onboard: --no-restart，未请求重启也未启动服务")
		return nil
	}
	dataDir := filepath.Join(workdir, "data")
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return fmt.Errorf("创建 data 目录失败: %w", err)
	}
	if probeOnboardInstanceLock(dataDir) {
		exe, err := os.Executable()
		if err != nil {
			return fmt.Errorf("定位可执行文件失败: %w", err)
		}
		// 清掉可能残留的旧请求，避免刚拉起的 watchdog 立即再重启一次。
		_ = os.Remove(filepath.Join(workdir, "data", "state", "restart-request"))
		if err := startOnboardService(exe, workdir); err != nil {
			return fmt.Errorf("启动服务失败: %w", err)
		}
		fmt.Println("onboard: 已启动 phaethon 服务")
		return nil
	}
	if err := requestOnboardRestart(workdir, nodeID); err != nil {
		return fmt.Errorf("写入重启请求失败: %w", err)
	}
	fmt.Println("onboard: 已请求 agent 重启以加载新身份")
	return nil
}

func normalizeOnboardServer(server string) (string, error) {
	u, err := url.Parse(server)
	if err != nil {
		return "", fmt.Errorf("server URL 非法: %w", err)
	}
	if u.Scheme != "https" || u.Host == "" {
		return "", fmt.Errorf("server 必须是 https://host[:port]")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// newOnboardHTTPClient 用系统信任根做标准 TLS（公网入口）。信任不来自入口
// 证书，而来自 out-of-band 安装命令里的脚本/二进制 sha256；入口只是不可信镜像。
// 测试可替换它来信任 httptest 自签证书。
var newOnboardHTTPClient = func() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		},
	}
}

// newOnboardBootstrapClient 只用于取 ca.crt 本身：TLS 不参与信任判断，
// 内容由带外 --ca-sha256 锚定。
var newOnboardBootstrapClient = func() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true},
		},
	}
}

func fetchOnboardCA(base, token, wantSHA string) (*x509.Certificate, error) {
	resp, err := newOnboardBootstrapClient().Get(base + "/sub/" + url.PathEscape(token) + "/ca.crt")
	if err != nil {
		return nil, fmt.Errorf("拉取 ca.crt 失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ca.crt HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, onboardCAMax+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > onboardCAMax {
		return nil, errors.New("ca.crt 过大")
	}
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("ca.crt 不是 PEM 证书")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("解析 ca.crt 失败: %w", err)
	}
	sum := sha256.Sum256(cert.Raw)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), wantSHA) {
		return nil, errors.New("ca.crt 指纹与 --ca-sha256 不一致")
	}
	return cert, nil
}

// onboardTLSVerifier 双信任锚：先按系统根做标准校验（公网入口）；不通过再按
// 带外钉死的 CA 验链（私网 CA / 无 SAN 的 mesh 节点证书）。入口是可互换镜像，
// 因此钉 CA 路径不做主机名匹配。
func onboardTLSVerifier(pinned *x509.Certificate, host string) func(tls.ConnectionState) error {
	return func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errors.New("入口未出示证书")
		}
		leaf := cs.PeerCertificates[0]
		inter := x509.NewCertPool()
		for _, c := range cs.PeerCertificates[1:] {
			inter.AddCert(c)
		}
		if roots, err := x509.SystemCertPool(); err == nil && roots != nil {
			if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: inter, DNSName: host}); err == nil {
				return nil
			}
		}
		pinnedRoots := x509.NewCertPool()
		pinnedRoots.AddCert(pinned)
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: pinnedRoots, Intermediates: inter}); err != nil {
			return fmt.Errorf("入口 TLS 校验失败：系统根与 --ca-sha256 锚定均不通过: %w", err)
		}
		return nil
	}
}

func newOnboardPinnedClient(pinned *x509.Certificate, base string) *http.Client {
	u, _ := url.Parse(base)
	return &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
				// 校验由 VerifyConnection 完成（双锚），必须跳过默认校验。
				InsecureSkipVerify: true,
				VerifyConnection:   onboardTLSVerifier(pinned, u.Hostname()),
			},
		},
	}
}

func fetchOnboardManifest(client *http.Client, base, token string) (*onboardManifest, error) {
	resp, err := client.Get(base + "/sub/" + url.PathEscape(token) + "/manifest.json")
	if err != nil {
		return nil, fmt.Errorf("拉取 manifest 失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("manifest HTTP %d（token 无效/过期/已吊销）", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, onboardManifestMax+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > onboardManifestMax {
		return nil, errors.New("manifest 过大")
	}
	var m onboardManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("manifest 解析失败: %w", err)
	}
	return &m, nil
}

func fetchOnboardBundle(client *http.Client, base, token string, m *onboardManifest) ([]byte, error) {
	name := m.Bundle.Name
	if name == "" {
		name = "bundle.enc"
	}
	resp, err := client.Get(base + "/sub/" + url.PathEscape(token) + "/" + url.PathEscape(name))
	if err != nil {
		return nil, fmt.Errorf("下载入网包失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("入网包 HTTP %d", resp.StatusCode)
	}
	buf, err := io.ReadAll(io.LimitReader(resp.Body, m.Bundle.Size+1))
	if err != nil {
		return nil, err
	}
	if int64(len(buf)) != m.Bundle.Size {
		return nil, fmt.Errorf("入网包大小不符：得到 %d，期望 %d", len(buf), m.Bundle.Size)
	}
	sum := sha256.Sum256(buf)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), m.Bundle.SHA256) {
		return nil, errors.New("入网包 sha256 不匹配")
	}
	return buf, nil
}

// verifyOnboardBinary 自证：本地可执行文件必须与 pkg 分发的字节完全一致，
// 且该哈希连同 meta.json 能通过内置公钥的签名校验。链路换包会在这里失败。
// 成功后返回已验签的 meta，供调用方只信任其中的资产清单/哈希。
func verifyOnboardBinary(b *onboardManifestBinary) (*signing.PackageMeta, error) {
	if b == nil {
		return nil, errors.New("manifest 缺少 binary 段")
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("定位可执行文件失败: %w", err)
	}
	self, err := os.ReadFile(exe)
	if err != nil {
		return nil, fmt.Errorf("读取可执行文件失败: %w", err)
	}
	return verifyOnboardBytes(self, b, signing.PublicKeys)
}

func verifyOnboardBytes(self []byte, b *onboardManifestBinary, keys []ed25519.PublicKey) (*signing.PackageMeta, error) {
	if b == nil {
		return nil, errors.New("manifest 缺少 binary 段")
	}
	if !sha256HexPattern.MatchString(b.SHA256) || b.Size <= 0 {
		return nil, errors.New("manifest binary 字段非法")
	}
	if int64(len(self)) != b.Size {
		return nil, fmt.Errorf("本地二进制大小 %d 与 pkg %d 不一致", len(self), b.Size)
	}
	sum := sha256.Sum256(self)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), b.SHA256) {
		return nil, errors.New("本地二进制与 pkg 不一致（请通过引导脚本安装）")
	}
	metaRaw, err := base64.StdEncoding.DecodeString(b.MetaBase64)
	if err != nil || len(metaRaw) == 0 {
		return nil, errors.New("manifest meta_base64 非法")
	}
	sig, err := base64.StdEncoding.DecodeString(b.SignatureBase64)
	if err != nil || len(sig) == 0 {
		return nil, errors.New("manifest signature_base64 非法")
	}
	h := sha256.New()
	h.Write(self)
	h.Write(metaRaw)
	digest := h.Sum(nil)
	verified := false
	for _, key := range keys {
		if ed25519.Verify(key, digest, sig) {
			verified = true
			break
		}
	}
	if !verified {
		return nil, errors.New("安装包签名校验失败")
	}
	var meta signing.PackageMeta
	if err := json.Unmarshal(metaRaw, &meta); err != nil {
		return nil, fmt.Errorf("解析 meta 失败: %w", err)
	}
	return &meta, nil
}

func safeOnboardAssetName(name string) bool {
	return name != "" && name != "." && name != ".." &&
		!strings.ContainsAny(name, `/\`) && filepath.Base(name) == name
}

// fetchOnboardAssets 按已验签 meta 中的资产清单下载并逐个校验。
func fetchOnboardAssets(client *http.Client, base, token string, assets []signing.AssetMeta) (map[string][]byte, error) {
	if len(assets) == 0 {
		return nil, nil
	}
	out := make(map[string][]byte, len(assets))
	var total int64
	for _, a := range assets {
		if !safeOnboardAssetName(a.Name) {
			return nil, fmt.Errorf("manifest asset 名称非法: %q", a.Name)
		}
		if !sha256HexPattern.MatchString(a.SHA256) || a.Size <= 0 || a.Size > onboardAssetMax {
			return nil, fmt.Errorf("manifest asset %s 字段非法", a.Name)
		}
		total += a.Size
		if total > onboardAssetsTotal {
			return nil, errors.New("manifest assets 总量超限")
		}
		u := base + "/sub/" + url.PathEscape(token) + "/assets/" + url.PathEscape(a.Name)
		resp, err := client.Get(u)
		if err != nil {
			return nil, fmt.Errorf("下载 %s 失败: %w", a.Name, err)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, fmt.Errorf("%s HTTP %d", a.Name, resp.StatusCode)
		}
		buf, rerr := io.ReadAll(io.LimitReader(resp.Body, a.Size+1))
		resp.Body.Close()
		if rerr != nil {
			return nil, fmt.Errorf("读取 %s 失败: %w", a.Name, rerr)
		}
		if int64(len(buf)) != a.Size {
			return nil, fmt.Errorf("%s 大小不符：得到 %d，期望 %d", a.Name, len(buf), a.Size)
		}
		sum := sha256.Sum256(buf)
		if !strings.EqualFold(hex.EncodeToString(sum[:]), a.SHA256) {
			return nil, fmt.Errorf("%s sha256 不匹配", a.Name)
		}
		out[a.Name] = buf
	}
	return out, nil
}

func writeOnboardAssets(workdir string, assets map[string][]byte) error {
	for name, data := range assets {
		dst := filepath.Join(workdir, name)
		tmp := dst + ".tmp"
		if err := os.WriteFile(tmp, data, 0644); err != nil {
			return fmt.Errorf("写入 %s 失败: %w", name, err)
		}
		if err := os.Rename(tmp, dst); err != nil {
			os.Remove(tmp)
			return fmt.Errorf("安装 %s 失败: %w", name, err)
		}
	}
	return nil
}

func readOnboardPassphrase() ([]byte, error) {
	if v := os.Getenv(onboardPassEnv); v != "" {
		return []byte(v), nil
	}
	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprint(os.Stderr, "入网包口令: ")
		p, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return nil, fmt.Errorf("读取口令失败: %w", err)
		}
		if len(p) == 0 {
			return nil, errors.New("口令为空")
		}
		return p, nil
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("读取 stdin 口令失败: %w", err)
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return nil, errors.New("stdin 未提供口令")
	}
	return []byte(line), nil
}

// opensslDecrypt 解码 openssl `enc -aes-256-cbc -pbkdf2 -iter 200000 -salt` 输出。
func opensslDecrypt(ciphertext, pass []byte) ([]byte, error) {
	const magic = "Salted__"
	if len(ciphertext) < len(magic)+8 || string(ciphertext[:len(magic)]) != magic {
		return nil, errors.New("入网包不是 OpenSSL 加密格式")
	}
	salt := ciphertext[len(magic) : len(magic)+8]
	body := ciphertext[len(magic)+8:]
	if len(body) == 0 || len(body)%aes.BlockSize != 0 {
		return nil, errors.New("入网包密文长度非法")
	}
	keyiv := pbkdf2.Key(pass, salt, 200000, 48, sha256.New)
	block, err := aes.NewCipher(keyiv[:32])
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(body))
	cipher.NewCBCDecrypter(block, keyiv[32:48]).CryptBlocks(out, body)
	return pkcs7Unpad(out, aes.BlockSize)
}

func pkcs7Unpad(b []byte, blockSize int) ([]byte, error) {
	if len(b) == 0 || len(b)%blockSize != 0 {
		return nil, errors.New("PKCS#7 填充非法")
	}
	pad := int(b[len(b)-1])
	if pad == 0 || pad > blockSize || pad > len(b) {
		return nil, errors.New("PKCS#7 填充非法")
	}
	for _, c := range b[len(b)-pad:] {
		if int(c) != pad {
			return nil, errors.New("PKCS#7 填充非法")
		}
	}
	return b[:len(b)-pad], nil
}

var (
	winDrivePattern = regexp.MustCompile(`^[A-Za-z]:`)
	sha256SumLine   = regexp.MustCompile(`^([0-9a-fA-F]{64})\s+\*?(.+)$`)
)

// readOnboardZip 安全解压：只允许 identity/ 下的扁平文件 + README.txt + SHA256SUMS。
func readOnboardZip(plain []byte) (map[string][]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(plain), int64(len(plain)))
	if err != nil {
		return nil, fmt.Errorf("入网包不是有效 zip: %w", err)
	}
	if len(zr.File) > onboardZipEntries {
		return nil, errors.New("入网包条目过多")
	}
	files := make(map[string][]byte)
	var total int64
	for _, f := range zr.File {
		name, err := safeOnboardEntryName(f.Name)
		if err != nil {
			return nil, err
		}
		if name == "" || f.FileInfo().IsDir() {
			continue
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("入网包包含符号链接: %s", name)
		}
		if _, dup := files[name]; dup {
			return nil, fmt.Errorf("入网包重复条目: %s", name)
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(io.LimitReader(rc, onboardZipMax+1))
		rc.Close()
		if err != nil {
			return nil, err
		}
		total += int64(len(data))
		if total > onboardZipMax {
			return nil, errors.New("入网包解压后超限")
		}
		files[name] = data
	}
	if err := verifyOnboardSums(files); err != nil {
		return nil, err
	}
	for _, required := range []string{
		"identity/node.key", "identity/node.crt", "identity/ca.crt",
		"identity/roster.json", "identity/policy.json",
	} {
		if _, ok := files[required]; !ok {
			return nil, fmt.Errorf("入网包缺少 %s", required)
		}
	}
	return files, nil
}

func safeOnboardEntryName(raw string) (string, error) {
	name := strings.ReplaceAll(raw, "\\", "/")
	if name == "" {
		return "", nil
	}
	if strings.HasPrefix(name, "/") || winDrivePattern.MatchString(name) || path.IsAbs(name) {
		return "", fmt.Errorf("入网包条目使用绝对路径: %q", raw)
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." || part == "." {
			return "", fmt.Errorf("入网包条目包含路径穿越: %q", raw)
		}
	}
	clean := path.Clean(name)
	if clean == "." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("入网包条目非法: %q", raw)
	}
	switch {
	case clean == "README.txt", clean == "SHA256SUMS":
		return clean, nil
	case strings.HasPrefix(clean, "identity/"):
		rest := strings.TrimPrefix(clean, "identity/")
		if rest == "" || strings.Contains(rest, "/") {
			return "", fmt.Errorf("入网包 identity 目录只允许扁平文件: %q", raw)
		}
		return clean, nil
	default:
		return "", fmt.Errorf("入网包包含未授权条目: %q", raw)
	}
}

func verifyOnboardSums(files map[string][]byte) error {
	raw, ok := files["SHA256SUMS"]
	if !ok {
		return errors.New("入网包缺少 SHA256SUMS")
	}
	listed := make(map[string]bool)
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		m := sha256SumLine.FindStringSubmatch(line)
		if m == nil {
			return fmt.Errorf("SHA256SUMS 行非法: %q", line)
		}
		name := m[2]
		data, ok := files[name]
		if !ok {
			return fmt.Errorf("SHA256SUMS 引用了不存在的条目: %s", name)
		}
		sum := sha256.Sum256(data)
		if !strings.EqualFold(hex.EncodeToString(sum[:]), m[1]) {
			return fmt.Errorf("SHA256SUMS 校验失败: %s", name)
		}
		listed[name] = true
	}
	for name := range files {
		if name == "SHA256SUMS" {
			continue
		}
		if !listed[name] {
			return fmt.Errorf("SHA256SUMS 未覆盖条目: %s", name)
		}
	}
	return nil
}

func writeOnboardStaging(workdir string, files map[string][]byte) (string, error) {
	root, err := os.MkdirTemp(workdir, ".onboard-staging-")
	if err != nil {
		return "", fmt.Errorf("创建临时目录失败: %w", err)
	}
	idDir := filepath.Join(root, "identity")
	if err := os.MkdirAll(idDir, 0700); err != nil {
		os.RemoveAll(root)
		return "", err
	}
	for name, data := range files {
		if !strings.HasPrefix(name, "identity/") {
			continue
		}
		rel := strings.TrimPrefix(name, "identity/")
		if err := os.WriteFile(filepath.Join(idDir, filepath.FromSlash(rel)), data, 0600); err != nil {
			os.RemoveAll(root)
			return "", err
		}
	}
	return idDir, nil
}

func validateOnboardIdentity(idDir string, m *onboardManifest) error {
	id, err := identity.Load(idDir)
	if err != nil {
		return fmt.Errorf("身份校验失败: %w", err)
	}
	if id.NodeID != m.NodeID {
		return fmt.Errorf("证书 CN=%s 与 manifest node_id=%s 不一致", id.NodeID, m.NodeID)
	}
	if len(id.CACertificates) != 1 {
		return fmt.Errorf("ca.crt 必须且只能包含根证书（当前 %d 张）", len(id.CACertificates))
	}
	sum := sha256.Sum256(id.CACertificates[0].Raw)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), m.CASHA256) {
		return fmt.Errorf("ca.crt 指纹与 manifest ca_sha256 不一致")
	}
	roster, err := identity.LoadRosterFile(idDir, id.MessageTrustCAs()...)
	if err != nil {
		return fmt.Errorf("roster 校验失败: %w", err)
	}
	if _, err := identity.LoadPolicyFile(idDir, id.MessageTrustCAs()...); err != nil {
		return fmt.Errorf("policy 校验失败: %w", err)
	}
	leafSum := sha256.Sum256(id.Leaf.Raw)
	want := hex.EncodeToString(leafSum[:])
	found := false
	for _, e := range roster.Entries {
		if strings.EqualFold(e.NodeID, m.NodeID) {
			if !strings.EqualFold(e.Fingerprint, want) {
				return fmt.Errorf("roster 中 %s 指纹与证书不一致", m.NodeID)
			}
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("roster 不包含节点 %s", m.NodeID)
	}
	return nil
}

func installOnboardIdentity(workdir, staging string) error {
	dst := filepath.Join(workdir, "identity")
	backup := ""
	if _, err := os.Stat(dst); err == nil {
		backup = fmt.Sprintf("%s.bak-%s", dst, time.Now().Format("20060102-150405"))
		if err := os.Rename(dst, backup); err != nil {
			return fmt.Errorf("备份旧 identity 失败: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(staging, dst); err != nil {
		if backup != "" {
			if rerr := os.Rename(backup, dst); rerr != nil {
				return fmt.Errorf("安装失败且恢复旧 identity 失败: %v（备份在 %s）", rerr, backup)
			}
		}
		return fmt.Errorf("安装新 identity 失败: %w", err)
	}
	if backup != "" {
		fmt.Printf("onboard: 旧 identity 已备份到 %s\n", backup)
	}
	return nil
}

func requestOnboardRestart(workdir, nodeID string) error {
	stateDir := filepath.Join(workdir, "data", "state")
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return err
	}
	payload := fmt.Sprintf("node=%s time=%s\n", nodeID, time.Now().UTC().Format(time.RFC3339))
	return os.WriteFile(filepath.Join(stateDir, "restart-request"), []byte(payload), 0600)
}

// consumeRestartRequest 由 watchdog 轮询调用：存在即删除并返回 true。
func consumeRestartRequest() bool {
	if _, err := os.Stat(restartRequestPath); err != nil {
		return false
	}
	if err := os.Remove(restartRequestPath); err != nil {
		return false
	}
	return true
}

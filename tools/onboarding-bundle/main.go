// onboarding-bundle 生成一个节点的入网包：identity/ 三件套 + roster.json +
// policy.json + README + SHA256SUMS。
//
// 默认用 openssl AES-256-CBC/PBKDF2 加密（口令从环境变量读取，不落命令行）；
// 明文包必须显式 --plain。包内 identity/ 直接放在 zip 根，用户解压到 phaethon
// 工作目录即可。
package main

import (
	"archive/zip"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"phaethon/config"
	"phaethon/identity"
)

const passEnv = "PHAETHON_BUNDLE_PASS"

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }

func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func main() {
	node := flag.String("node", "", "节点 nodeID")
	identityDir := flag.String("identity", "", "identity 三件套目录（缺省 dist/identity/<node>）")
	rosterPath := flag.String("roster", filepath.Join("scripts", ".ca", "roster.json"), "CA 签名 roster")
	policyPath := flag.String("policy", filepath.Join("scripts", ".ca", "policy.json"), "CA 签名 policy")
	out := flag.String("out", "", "输出文件（缺省 dist/onboarding/<node>-onboarding.zip.enc）")
	plain := flag.Bool("plain", false, "输出未加密 zip（仅测试/受控通道）")
	subFile := flag.String("subscriptions", "", "默认订阅清单 JSON（config.Subscription 数组，可含多个）")
	var subURLs stringList
	flag.Var(&subURLs, "subscription-url", "默认订阅 URL（可重复，按 default、default-2... 命名）")
	flag.Parse()
	if *node == "" {
		fatalf("--node 必填")
	}
	if *identityDir == "" {
		*identityDir = filepath.Join("dist", "identity", *node)
	}
	if *out == "" {
		*out = filepath.Join("dist", "onboarding", *node+"-onboarding.zip.enc")
	}

	id, err := identity.Load(*identityDir)
	if err != nil {
		fatalf("加载 identity: %v", err)
	}
	if id.NodeID != *node {
		fatalf("identity CN=%s 与 --node=%s 不一致", id.NodeID, *node)
	}
	caCerts := id.MessageTrustCAs()
	if len(caCerts) == 0 {
		fatalf("identity 无 roster/policy 验签 CA")
	}
	fp := fmt.Sprintf("%x", sha256.Sum256(id.Certificate.Certificate[0]))

	roster, err := loadRoster(*rosterPath, caCerts)
	if err != nil {
		fatalf("roster: %v", err)
	}
	// roster 允许同一 nodeID 并存多个指纹（轮换期旧证书未撤），
	// 因此按 CN 找到全部候选，优先精确匹配当前证书指纹。
	matched := false
	sawNode := false
	var candidates []string
	for _, e := range roster.Entries {
		if !strings.EqualFold(e.NodeID, *node) {
			continue
		}
		sawNode = true
		if strings.EqualFold(e.Fingerprint, fp) {
			matched = true
			continue
		}
		candidates = append(candidates, e.Fingerprint)
	}
	if !sawNode {
		fatalf("roster 不包含新节点 %s（先签发并发布新 epoch roster）", *node)
	}
	if !matched {
		fatalf("roster 中 %s 的指纹 %v 均与证书 %s 不一致", *node, candidates, fp)
	}

	policy, err := loadPolicy(*policyPath, caCerts)
	if err != nil {
		fatalf("policy: %v", err)
	}
	entry := policy.EntryFor(*node)
	if entry == nil {
		fatalf("policy 不包含新节点 %s（先签发并发布新 epoch policy）", *node)
	}

	bootstrapSubs, err := loadBootstrapSubscriptions(*subFile, subURLs)
	if err != nil {
		fatalf("subscriptions: %v", err)
	}

	tmp, err := os.MkdirTemp("", "phaethon-onboarding-*")
	if err != nil {
		fatalf("temp dir: %v", err)
	}
	defer os.RemoveAll(tmp)

	files := map[string][]byte{
		"identity/node.key":    id.KeyPEM,
		"identity/node.crt":    id.CertPEM,
		"identity/ca.crt":      id.CACertPEM,
		"identity/roster.json": mustJSON(roster),
		"identity/policy.json": mustJSON(policy),
		"README.txt":           []byte(readme(*node, entry.Subnet, bootstrapSubs)),
	}
	if len(bootstrapSubs) > 0 {
		files["identity/"+config.BootstrapSubscriptionsFilename] = mustJSON(bootstrapSubs)
	}
	if raw, rerr := os.ReadFile(filepath.Join(*identityDir, "roster-ca.crt")); rerr == nil {
		files["identity/roster-ca.crt"] = raw
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	sums := make([]string, 0, len(names))
	for _, name := range names {
		if err := os.MkdirAll(filepath.Join(tmp, filepath.Dir(name)), 0700); err != nil {
			fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(tmp, name), files[name], 0600); err != nil {
			fatalf("write %s: %v", name, err)
		}
		sum := sha256.Sum256(files[name])
		sums = append(sums, fmt.Sprintf("%s  %s", hex.EncodeToString(sum[:]), name))
	}
	if err := os.WriteFile(filepath.Join(tmp, "SHA256SUMS"), []byte(strings.Join(sums, "\n")+"\n"), 0600); err != nil {
		fatalf("write SHA256SUMS: %v", err)
	}
	names = append(names, "SHA256SUMS")

	zipPath := filepath.Join(tmp, "bundle.zip")
	if err := writeZip(zipPath, tmp, names); err != nil {
		fatalf("zip: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0755); err != nil {
		fatalf("mkdir out: %v", err)
	}

	if *plain {
		plainPath := strings.TrimSuffix(*out, ".enc")
		if err := copyFile(zipPath, plainPath); err != nil {
			fatalf("write plain bundle: %v", err)
		}
		fmt.Printf("已生成明文包（仅限受控通道）：%s\n", plainPath)
		return
	}
	if os.Getenv(passEnv) == "" {
		fatalf("未设置 %s：默认拒绝生成明文私钥包；设置口令或显式 --plain", passEnv)
	}
	encPath := *out
	if !strings.HasSuffix(encPath, ".enc") {
		encPath += ".enc"
	}
	cmd := exec.Command("openssl", "enc", "-aes-256-cbc", "-pbkdf2", "-iter", "200000", "-salt",
		"-in", zipPath, "-out", encPath, "-pass", "env:"+passEnv)
	cmd.Env = os.Environ()
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fatalf("openssl 加密失败: %v", err)
	}
	fmt.Printf("已生成加密入网包：%s\n节点：%s  subnet：%s  roster/policy epoch：%d/%d  默认订阅：%d\n",
		encPath, *node, entry.Subnet, roster.Epoch, policy.Epoch, len(bootstrapSubs))
}

func loadBootstrapSubscriptions(specPath string, urls []string) ([]*config.Subscription, error) {
	var list []*config.Subscription
	if specPath != "" {
		raw, err := os.ReadFile(specPath)
		if err != nil {
			return nil, err
		}
		subs, err := config.ParseBootstrapSubscriptions(raw)
		if err != nil {
			return nil, err
		}
		list = append(list, subs...)
	}
	for i, u := range urls {
		name := "default"
		if i > 0 {
			name = fmt.Sprintf("default-%d", i+1)
		}
		list = append(list, &config.Subscription{Name: name, URL: u})
	}
	if len(list) == 0 {
		return nil, nil
	}
	// 统一走一次校验/规范化（名称唯一、http(s) URL、默认刷新周期）。
	raw, err := json.Marshal(list)
	if err != nil {
		return nil, err
	}
	return config.ParseBootstrapSubscriptions(raw)
}

func loadRoster(path string, caCerts []*x509.Certificate) (*identity.RosterLSA, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var r identity.RosterLSA
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	if err := identity.VerifyRoster(&r, caCerts...); err != nil {
		return nil, err
	}
	return &r, nil
}

func loadPolicy(path string, caCerts []*x509.Certificate) (*identity.PolicyLSA, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var p identity.PolicyLSA
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	if err := identity.VerifyPolicy(&p, caCerts...); err != nil {
		return nil, err
	}
	if err := identity.NormalizePolicy(&p); err != nil {
		return nil, err
	}
	return &p, nil
}

func mustJSON(v any) []byte {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		fatalf("marshal: %v", err)
	}
	return append(data, '\n')
}

func writeZip(dst, root string, names []string) error {
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	for _, name := range names {
		w, err := zw.Create(name)
		if err != nil {
			zw.Close()
			return err
		}
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			zw.Close()
			return err
		}
		if _, err := w.Write(data); err != nil {
			zw.Close()
			return err
		}
	}
	return zw.Close()
}

func copyFile(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0600)
}

func readme(node, subnet string, subs []*config.Subscription) string {
	var subLines string
	if len(subs) > 0 {
		names := make([]string, 0, len(subs))
		for _, s := range subs {
			names = append(names, s.Name)
		}
		subLines = fmt.Sprintf("\n6. 本包包含 %d 个默认订阅，首次启动会自动导入：%s。\n",
			len(subs), strings.Join(names, ", "))
	}
	return fmt.Sprintf(`phaethon 节点入网包：%s

1. 解压到 phaethon 工作目录根（与 phaethon.exe / data/ 同级）。
2. 确认 identity/ 下 node.key 权限为 600（Windows 请限制 ACL）。
3. 启动/重启 phaethon；日志应出现：
   Node identity loaded: nodeID=%s
   subnet from policy ...: %s
4. 本包包含节点私钥，禁止转发、上传或提交到 git；使用后建议删除。
5. 该节点的授权 subnet 为 %s；不要手工改成其他网段。%s`, node, node, subnet, subnet, subLines)
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "onboarding-bundle: "+format+"\n", args...)
	os.Exit(1)
}

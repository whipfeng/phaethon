package config

import "time"

// OnboardingToken 是一次性入网凭证及其绑定的产物。
// 明文 token 形如 pho_<holderNodeID>~<secret>；holder 段只作路由提示，
// 安全判断依赖 secret（库中只存其 SHA-256）。
// Holder 是签发/持有产物（bundle、binary）的入口节点；NodeID 是被入网的目标节点。
type OnboardingToken struct {
	ID        string    `json:"id"` // SHA-256(secret) hex
	Name      string    `json:"name"`
	Prefix    string    `json:"prefix"`  // 明文前缀，便于识别
	Holder    string    `json:"holder"`  // 签发节点（/sub 由它本地服务或反代到它）
	NodeID    string    `json:"node_id"` // 目标节点（identity 证书 CN）
	Enabled   bool      `json:"enabled"`
	CreatedAt time.Time `json:"created_at"`

	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`

	// Bundle 是加密后的 identity 包。
	BundleName   string `json:"bundle_name"`
	BundleSHA256 string `json:"bundle_sha256"`
	BundleSize   int64  `json:"bundle_size"`
	// CASHA256 是包内根证书的 DER SHA-256，客户端据此校验信任锚。
	CASHA256 string `json:"ca_sha256,omitempty"`

	// Binary 可选：随入网分发的本平台二进制。
	BinaryName    string `json:"binary_name,omitempty"`
	BinaryOS      string `json:"binary_os,omitempty"`
	BinaryArch    string `json:"binary_arch,omitempty"`
	BinaryVersion string `json:"binary_version,omitempty"`
	BinarySHA256  string `json:"binary_sha256,omitempty"`
	BinarySize    int64  `json:"binary_size,omitempty"`
}

// Expired reports whether the token is past its expiry at now.
func (t *OnboardingToken) Expired(now time.Time) bool {
	return t != nil && t.ExpiresAt != nil && !now.Before(*t.ExpiresAt)
}

// IsUsable reports whether the token may serve a request at now.
func (t *OnboardingToken) IsUsable(now time.Time) bool {
	return t != nil && t.Enabled && !t.Expired(now)
}

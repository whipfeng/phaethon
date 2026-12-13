package identity

import (
	"crypto/x509"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// 引导信任文件：与 node.key/node.crt/ca.crt 同目录的 roster.json / policy.json。
// 首次入网且 DB 为空时，required 模式需要它们在启动期就形成本地信任面，
// 否则新节点会拒绝所有对端（fail-closed），又没有会话去 gossip 拉取。
// 文件缺失不是错误：已有 DB 的节点照常从持久化副本恢复。

// LoadRosterFile 读取并验证 dir/roster.json。
func LoadRosterFile(dir string, caCerts ...*x509.Certificate) (*RosterLSA, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "roster.json"))
	if err != nil {
		return nil, err
	}
	var r RosterLSA
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("parse roster.json: %w", err)
	}
	if r.Epoch == 0 {
		return nil, fmt.Errorf("roster.json epoch 必须为正")
	}
	if err := VerifyRoster(&r, caCerts...); err != nil {
		return nil, fmt.Errorf("verify roster.json: %w", err)
	}
	return &r, nil
}

// LoadPolicyFile 读取、验证并规范化 dir/policy.json。
func LoadPolicyFile(dir string, caCerts ...*x509.Certificate) (*PolicyLSA, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "policy.json"))
	if err != nil {
		return nil, err
	}
	var p PolicyLSA
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("parse policy.json: %w", err)
	}
	if err := VerifyPolicy(&p, caCerts...); err != nil {
		return nil, fmt.Errorf("verify policy.json: %w", err)
	}
	if err := NormalizePolicy(&p); err != nil {
		return nil, fmt.Errorf("normalize policy.json: %w", err)
	}
	return &p, nil
}

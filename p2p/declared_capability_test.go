package p2p

import "testing"

// TestDeclaredCapabilityVsSupportsCapability：老 build（capabilities 恒空）
// 必须被 DeclaredCapability 识别为"不支持"——否则新节点会丢弃老节点的
// 内嵌信令、拒绝其无签名 LSA（混跑致命，2026-12-07 发布前实锤修复）。
func TestDeclaredCapabilityVsSupportsCapability(t *testing.T) {
	p := &Peer{}

	// 未声明过任何能力（老 build）：
	if p.SupportsCapability("link-signal") != true {
		t.Fatal("SupportsCapability legacy semantic: empty = unrestricted")
	}
	if p.DeclaredCapability("link-signal") {
		t.Fatal("old build must NOT be treated as link-signal capable")
	}
	if p.DeclaredCapability("identity") {
		t.Fatal("old build must NOT be treated as identity capable")
	}

	// 显式声明（新 build 首条 gossip）：
	p.recordCapabilities([]string{"stripe", "link-signal", "identity"})
	if !p.DeclaredCapability("link-signal") {
		t.Fatal("declared link-signal must be true")
	}
	if !p.DeclaredCapability("identity") {
		t.Fatal("declared identity must be true")
	}
	if p.DeclaredCapability("nonexistent") {
		t.Fatal("undeclared capability must be false")
	}
	// SupportsCapability 旧语义不受影响。
	if !p.SupportsCapability("stripe") {
		t.Fatal("SupportsCapability must still work for legacy uses")
	}

	// 后续帧空 capabilities（老节点持续不发）→ 不覆盖已声明的集合。
	p.recordCapabilities(nil)
	if !p.DeclaredCapability("link-signal") {
		t.Fatal("empty list must not clear declared capabilities")
	}
}

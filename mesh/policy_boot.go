package mesh

import (
	"crypto/x509"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"phaethon/db"
	"phaethon/identity"
	"phaethon/util"
)

// SubnetResolution 是启动期解析出的 mesh 子网及其来源。
type SubnetResolution struct {
	Subnet      string
	Source      string // config | policy | auto
	PolicyEpoch uint64
	// UsedSubnets 是 policy 中已分配的 subnet 集合，供 optional 自动分配时避让。
	UsedSubnets map[string]bool
}

// ResolveOwnSubnet 在创建 MeshManager 之前确定本节点的 mesh 子网。
//
// 优先级：显式配置（必须与 policy 一致）> policy 条目 > 空（调用方回退
// AllocateSubnet，仅 optional/无策略时）。required 模式下策略缺失、无本节点
// 条目或显式配置与策略不一致都拒绝启动，避免节点带着错误 subnet 入网后
// 被所有邻居按策略拒收。
func ResolveOwnSubnet(nodeID, configured, policyMode string) (SubnetResolution, error) {
	res := SubnetResolution{Subnet: configured, Source: "config"}
	required := strings.EqualFold(policyMode, "required")

	id := identity.Current()
	if id == nil {
		if required {
			return res, fmt.Errorf("policy-mode=required 但 identity/ 未部署，无法验证授权策略")
		}
		return res, nil
	}
	caCerts := id.MessageTrustCAs()
	if len(caCerts) == 0 {
		if required {
			return res, fmt.Errorf("policy-mode=required 但本地无 roster/policy 验签 CA")
		}
		util.LogModuleWarn("mesh", "policy bootstrap: no message CA")
		return res, nil
	}

	policy := loadBestPolicy(id, caCerts)
	if policy == nil {
		if required {
			return res, fmt.Errorf("policy-mode=required 但无有效授权策略（DB 或 identity/policy.json）")
		}
		return res, nil
	}
	res.PolicyEpoch = policy.Epoch
	res.UsedSubnets = make(map[string]bool, len(policy.Entries))
	for _, e := range policy.Entries {
		if c := identity.CanonicalCIDR(e.Subnet); c != "" {
			res.UsedSubnets[c] = true
		}
	}

	entry := policy.EntryFor(nodeID)
	if entry == nil {
		if required {
			return res, fmt.Errorf("节点 %s 不在授权策略（epoch %d）", nodeID, policy.Epoch)
		}
		util.LogModuleWarn("mesh", "policy epoch %d 无节点 %s 条目（optional，继续用本地配置）", policy.Epoch, nodeID)
		return res, nil
	}
	if configured == "" {
		res.Subnet = entry.Subnet
		res.Source = "policy"
		return res, nil
	}
	if identity.CanonicalCIDR(configured) != identity.CanonicalCIDR(entry.Subnet) {
		msg := fmt.Sprintf("subnet 与授权策略不一致：配置 %s，policy %s（epoch %d）",
			configured, entry.Subnet, policy.Epoch)
		if required {
			return res, fmt.Errorf("%s", msg)
		}
		util.LogModuleWarn("mesh", "%s（optional，继续用配置值）", msg)
	}
	return res, nil
}

// loadBestPolicy 从 DB 持久化副本与 identity/policy.json 中取 epoch 更高的
// 有效策略（CA 验签 + 规范化）。两者都缺失/无效时返回 nil。
func loadBestPolicy(id *identity.Identity, caCerts []*x509.Certificate) *PolicyLSA {
	if id == nil || len(caCerts) == 0 {
		return nil
	}
	var best *PolicyLSA
	if db.IsInitialized() {
		if raw, err := db.GetMeshPolicy(); err == nil && len(raw) > 0 {
			var p PolicyLSA
			if json.Unmarshal(raw, &p) == nil && p.Epoch > 0 &&
				identity.VerifyPolicy(&p, caCerts...) == nil &&
				identity.NormalizePolicy(&p) == nil && len(p.Entries) > 0 {
				best = &p
			}
		}
	}
	if id.Dir != "" {
		if p, err := identity.LoadPolicyFile(id.Dir, caCerts...); err == nil {
			if best == nil || p.Epoch > best.Epoch {
				best = p
			}
		} else if !os.IsNotExist(err) {
			util.LogModuleWarn("mesh", "identity/policy.json ignored: %v", err)
		}
	}
	return best
}

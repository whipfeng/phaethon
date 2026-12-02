// 测试开关（环境变量）：只为 A/B 验证分支逻辑服务，不改变默认行为。
package mesh

import "os"

// transitGateLegacy reports PHAETHON_TRANSIT_GATE_LEGACY=1: reproduce the
// pre-db35c487 route-level path-MTU baseline in tryTransitFastPath, so the
// old bulk-collapse behavior (every full-size transit segment falling back to
// netstack) can be A/B tested against the next-hop LegMTU gate fix.
func transitGateLegacy() bool {
	v := os.Getenv("PHAETHON_TRANSIT_GATE_LEGACY")
	return v == "1" || v == "true" || v == "on"
}

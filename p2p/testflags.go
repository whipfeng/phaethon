// 测试开关（环境变量）：只为 A/B 验证分支逻辑服务，不改变默认行为。
// 默认关闭 = 生产语义与无环境变量时完全一致。
package p2p

import (
	"os"
	"strings"
)

func envOn(name string) bool {
	v := strings.TrimSpace(os.Getenv(name))
	return v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "on")
}

// meshLegEnvDisabled reports PHAETHON_MESH_LEG_OFF=1: force the active-side
// MESH leg FSM off even when the dialer supports X-L, so the BIND-only data
// path (and the old-peer compatibility branch) can be exercised against an
// otherwise unchanged peer.
func meshLegEnvDisabled() bool {
	return envOn("PHAETHON_MESH_LEG_OFF")
}

// pmtuProbeEnvOff reports PHAETHON_PMTU_PROBE_OFF=1: keep DPLPMTUD probing
// disabled regardless of the peer's advertised capability, so the declared-MTU
// fallback branch can be A/B tested on an unchanged peer.
func pmtuProbeEnvOff() bool {
	return envOn("PHAETHON_PMTU_PROBE_OFF")
}

// legPaceEnvOff reports PHAETHON_LEG_PACE_OFF=1: keep sender pacing off so the
// pre-pacing send pattern can be A/B tested on an unchanged peer.
func legPaceEnvOff() bool {
	return envOn("PHAETHON_LEG_PACE_OFF")
}

// pmtuProbeGate wraps the peer's advertised probe capability with the test
// switch. Install via SetPMTUProbeGate on every UDP leg wrap.
func pmtuProbeGate(peer *Peer) func() bool {
	if pmtuProbeEnvOff() {
		return func() bool { return false }
	}
	return peer.SupportsMTUProbe
}

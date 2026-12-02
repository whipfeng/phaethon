// 测试开关语义锁定：默认（无环境变量）= 生产行为不变；置位 = 强制进入
// 对应分支。PHAETHON_HT_WS / p2p_udp 为既有开关，此处只锁新增四个。
package p2p

import (
	"testing"
)

func TestMeshLegEnvDisabled(t *testing.T) {
	t.Setenv("PHAETHON_MESH_LEG_OFF", "")
	if meshLegEnvDisabled() {
		t.Fatal("默认应关闭（生产语义不变）")
	}
	t.Setenv("PHAETHON_MESH_LEG_OFF", "1")
	if !meshLegEnvDisabled() {
		t.Fatal("=1 应开启")
	}
	t.Setenv("PHAETHON_MESH_LEG_OFF", "0")
	if meshLegEnvDisabled() {
		t.Fatal("=0 应关闭")
	}
}

func TestPMTUProbeEnvOffAndGate(t *testing.T) {
	t.Setenv("PHAETHON_PMTU_PROBE_OFF", "")
	if pmtuProbeEnvOff() {
		t.Fatal("默认应关闭")
	}
	peer := &Peer{} // 未交换能力 → SupportsMTUProbe 本为 false
	gate := pmtuProbeGate(peer)
	if gate() {
		t.Fatal("无能力对端 gate 应 false")
	}

	t.Setenv("PHAETHON_PMTU_PROBE_OFF", "1")
	if !pmtuProbeEnvOff() {
		t.Fatal("=1 应开启")
	}
	if pmtuProbeGate(peer)() {
		t.Fatal("开关置位后 gate 恒 false")
	}
}

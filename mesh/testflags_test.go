package mesh

import "testing"

func TestTransitGateLegacy(t *testing.T) {
	t.Setenv("PHAETHON_TRANSIT_GATE_LEGACY", "")
	if transitGateLegacy() {
		t.Fatal("默认应关闭（下一跳 LegMTU 门生效）")
	}
	t.Setenv("PHAETHON_TRANSIT_GATE_LEGACY", "1")
	if !transitGateLegacy() {
		t.Fatal("=1 应开启（复现路径级基线旧行为）")
	}
	t.Setenv("PHAETHON_TRANSIT_GATE_LEGACY", "0")
	if transitGateLegacy() {
		t.Fatal("=0 应关闭")
	}
}

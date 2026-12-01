package mesh

import (
	"net"
	"testing"
)

func newConsoleTestManager(t *testing.T, nodeID, subnetStr string) *MeshManager {
	t.Helper()
	_, subnet, err := net.ParseCIDR(subnetStr)
	if err != nil {
		t.Fatalf("parse subnet %q: %v", subnetStr, err)
	}
	_, meshNet, _ := net.ParseCIDR("100.64.0.0/10")
	return NewMeshManager(nodeID, net.ParseIP("100.64.1.1"), nil, subnet, subnetStr, nil, nil, meshNet, 24)
}

func TestConsoleAddrForSubnet(t *testing.T) {
	_, subnet, _ := net.ParseCIDR("100.0.0.0/16")
	if got := ConsoleAddrForSubnet(subnet); got != "100.0.0.9" {
		t.Fatalf("qg 控制台地址应为 100.0.0.9，现 %s", got)
	}
	_, subnet2, _ := net.ParseCIDR("100.79.0.0/16")
	if got := ConsoleAddrForSubnet(subnet2); got != "100.79.0.9" {
		t.Fatalf("gg 控制台地址应为 100.79.0.9，现 %s", got)
	}
	if got := ConsoleAddrForSubnet(nil); got != "" {
		t.Fatalf("nil subnet 应返回空，现 %s", got)
	}
}

func TestConsoleAddrForNodeSelf(t *testing.T) {
	m := newConsoleTestManager(t, "qg", "100.0.0.0/16")
	addr, err := m.ConsoleAddrForNode("qg")
	if err != nil {
		t.Fatalf("self addr: %v", err)
	}
	if addr != "100.0.0.9:443" {
		t.Fatalf("self 控制台地址应为 100.0.0.9:443，现 %s", addr)
	}
}

func TestConsoleAddrForNodeUnknown(t *testing.T) {
	m := newConsoleTestManager(t, "qg", "100.0.0.0/16")
	if _, err := m.ConsoleAddrForNode("ghost"); err == nil {
		t.Fatal("未知节点应报错（gossip 未同步）")
	}
}

func TestConsoleAddrForNodeRemote(t *testing.T) {
	m := newConsoleTestManager(t, "qg", "100.0.0.0/16")
	// 注入远端节点 subnet（模拟 gossip 同步后的路由表快照）
	rt := m.getRouteTable()
	if rt == nil {
		t.Fatal("route table nil")
	}
	_, remoteSubnet, _ := net.ParseCIDR("100.79.0.0/16")
	rt.nodeMap["gg"] = &nodeInfo{subnet: remoteSubnet}
	addr, err := m.ConsoleAddrForNode("gg")
	if err != nil {
		t.Fatalf("remote addr: %v", err)
	}
	if addr != "100.79.0.9:443" {
		t.Fatalf("gg 控制台地址应为 100.79.0.9:443，现 %s", addr)
	}
}

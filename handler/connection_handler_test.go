package handler

import (
	"net"
	"testing"
)

// TestLocalMeshServiceKind：fake-IP 还原出的 domain 永远不是本地 mesh 服务；
// 只有地址形态的 VIP / 控制台 LIP / 节点 subnet 才本地服务。
func TestLocalMeshServiceKind(t *testing.T) {
	_, meshSubnet, err := net.ParseCIDR("198.51.100.0/24")
	if err != nil {
		t.Fatalf("parse subnet: %v", err)
	}
	h := NewConnectionHandler(ConnectionHandlerConfig{
		LocalMeshVIPs:    map[string]bool{"198.51.100.1": true},
		LocalConsoleAddr: "198.51.100.9",
		IsMeshIP: func(ip net.IP) bool {
			return meshSubnet.Contains(ip)
		},
	})

	cases := []struct {
		name   string
		dst    string
		domain string
		want   string
	}{
		{"fake-IP restored domain is never local", "198.51.100.158", "example.com", ""},
		{"fake-IP domain beats VIP match", "198.51.100.1", "example.com", ""},
		{"address-form node subnet", "198.51.100.158", "", "subnet"},
		{"address-form VIP", "198.51.100.1", "", "vip"},
		{"address-form console LIP", "198.51.100.9", "", "console"},
		{"non-mesh address", "203.0.113.10", "", ""},
	}
	for _, tc := range cases {
		if got := h.localMeshServiceKind(tc.dst, tc.domain); got != tc.want {
			t.Fatalf("%s: kind(%s, %q) = %q, want %q", tc.name, tc.dst, tc.domain, got, tc.want)
		}
	}
}

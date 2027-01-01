package tun

import "runtime"

// BypassGatewaySupported reports whether bypass-gateway mode is implemented on
// this platform. Only Linux sets up the required host forwarding/NAT rules
// (ip_forward, rp_filter, iptables FORWARD). Windows and macOS do not support
// it: enabling forwarding on the Windows physical interface breaks source
// constrained routing for the process's own egress sockets, and macOS has no
// host forwarding setup.
func BypassGatewaySupported() bool {
	return runtime.GOOS == "linux"
}

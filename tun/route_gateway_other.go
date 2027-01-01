//go:build !linux

package tun

// EnsureGatewayRules is a no-op outside Linux: bypass gateway is Linux-only and
// the host FORWARD tuples are managed by route_linux.go.
func (r *RouteManager) EnsureGatewayRules() {}

package tun

import (
	"runtime"
	"testing"
)

func TestBypassGatewaySupported(t *testing.T) {
	want := runtime.GOOS == "linux"
	if got := BypassGatewaySupported(); got != want {
		t.Fatalf("BypassGatewaySupported() = %v, want %v (GOOS=%s)", got, want, runtime.GOOS)
	}
}

package mesh

import (
	"testing"
	"time"
)

func TestInnerRTOBackoffCapDefault(t *testing.T) {
	t.Setenv("PHAETHON_INNER_MAX_RTO_MS", "")
	if got := innerRTOBackoffCap(); got != innerRTOBackoffCapDefault {
		t.Fatalf("innerRTOBackoffCap = %v, want default %v", got, innerRTOBackoffCapDefault)
	}
}

func TestInnerRTOBackoffCapOverride(t *testing.T) {
	t.Setenv("PHAETHON_INNER_MAX_RTO_MS", "1000")
	if got := innerRTOBackoffCap(); got != time.Second {
		t.Fatalf("innerRTOBackoffCap = %v, want 1s", got)
	}
}

func TestInnerRTOBackoffCapDisable(t *testing.T) {
	t.Setenv("PHAETHON_INNER_MAX_RTO_MS", "0")
	if got := innerRTOBackoffCap(); got != 0 {
		t.Fatalf("innerRTOBackoffCap = %v, want 0 (disabled)", got)
	}
}

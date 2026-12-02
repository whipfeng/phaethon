package dialer

import "testing"

func TestHTP2PBaseCarrierRecording(t *testing.T) {
	const name = "planes-test-proxy"
	htP2PBaseState.Delete(name)
	t.Cleanup(func() { htP2PBaseState.Delete(name) })

	if !htP2PBaseIsWS(name) {
		t.Fatal("unknown proxy must default to the WS carrier (pre-existing behaviour)")
	}
	markHTP2PBase(name, false)
	if htP2PBaseIsWS(name) {
		t.Fatal("BIND base must be recorded as non-WS")
	}
	markHTP2PBase(name, true)
	if !htP2PBaseIsWS(name) {
		t.Fatal("WS base must be recorded as WS")
	}
	markHTP2PBase("", false)
	if !htP2PBaseIsWS("") {
		t.Fatal("empty proxy name must not be recorded")
	}
}

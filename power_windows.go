//go:build windows

package main

import (
	"os"
	"strings"
	"syscall"

	"phaethon/util"
)

// A mesh node must stay reachable. Windows Modern Standby suspends desktop
// processes on idle (Kernel-Power 506/507), which froze the console and the
// data plane until wake. ES_SYSTEM_REQUIRED keeps the system out of idle
// sleep while this thread runs; explicit sleep/lid-close still applies.
const (
	esContinuous     = 0x80000000
	esSystemRequired = 0x00000001
)

var procSetThreadExecutionState = syscall.NewLazyDLL("kernel32.dll").NewProc("SetThreadExecutionState")

func keepAwake() func() {
	// Operator escape hatch: PHAETHON_KEEP_AWAKE=0 disables the power request
	// (e.g. to prove whether it interacts badly with a laptop's standby).
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("PHAETHON_KEEP_AWAKE"))); v == "0" || v == "off" || v == "false" {
		util.LogModuleWarn("system", "power: idle sleep suppression disabled by PHAETHON_KEEP_AWAKE")
		return func() {}
	}
	r, _, err := procSetThreadExecutionState.Call(uintptr(esContinuous | esSystemRequired))
	if r == 0 {
		util.LogModuleWarn("system", "power: SetThreadExecutionState failed: %v", err)
		return func() {}
	}
	util.LogModuleInfo("system", "power: idle sleep suppressed while running (manual sleep/lid still applies)")
	return func() {
		procSetThreadExecutionState.Call(uintptr(esContinuous))
	}
}

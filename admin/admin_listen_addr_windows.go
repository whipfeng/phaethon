//go:build windows

package admin

import (
	"errors"

	"golang.org/x/sys/windows"
)

// Windows reports a busy TCP port as WSAEADDRINUSE; syscall.EADDRINUSE is a
// different Errno value and does not match.
func isAddrInUse(err error) bool {
	return errors.Is(err, windows.WSAEADDRINUSE)
}

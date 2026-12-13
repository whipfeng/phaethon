//go:build windows

package main

import (
	"fmt"
	"os"
	"syscall"
	"time"
	"unsafe"

	"phaethon/util"
)

var replaceFileWProc = syscall.NewLazyDLL("kernel32.dll").NewProc("ReplaceFileW")

const (
	replaceFileIgnoreMergeErrors = 0x00000001
	// swapAttempts/swapRetryDelay ride out transient sharing violations from
	// AV/EDR scanners and the just-exited worker.
	swapAttempts   = 20
	swapRetryDelay = 250 * time.Millisecond
)

// installBinary replaces exe with newPath on Windows. ReplaceFileW performs
// the replacement and backup creation in one call, so the stable path is never
// absent. If it is unavailable/fails, fall back to the historical rename-away
// sequence (which has a tiny missing-path window; the deployment launcher is
// expected to repair that case).
//
// Both paths are retried: the observed failure mode is a transient
// ERROR_SHARING_VIOLATION right after the worker exits, which previously
// aborted every Windows upgrade. Failures report whether the stable path was
// modified so rollback does not install a stale backup.
func installBinary(exe, newPath, backupPath string) error {
	var lastCode uint32
	for attempt := 0; attempt < swapAttempts; attempt++ {
		if ok, code := replaceFileW(exe, newPath, backupPath); ok {
			return nil
		} else {
			lastCode = code
		}
		time.Sleep(swapRetryDelay)
	}
	util.LogModuleWarn("main", "watchdog: ReplaceFileW failed after %d attempts (error=%d), falling back to rename", swapAttempts, lastCode)

	for attempt := 0; attempt < swapAttempts; attempt++ {
		err := os.Rename(exe, backupPath)
		if err == nil {
			if err := os.Rename(newPath, exe); err != nil {
				// The stable path is currently absent; put the backup back.
				if restoreErr := os.Rename(backupPath, exe); restoreErr != nil {
					return &installError{err: fmt.Errorf("install staged binary: %w (restore failed: %v)", err, restoreErr), stableUnchanged: false}
				}
				return &installError{err: fmt.Errorf("install staged binary: %w", err), stableUnchanged: true}
			}
			return nil
		}
		if attempt == swapAttempts-1 {
			return &installError{err: fmt.Errorf("move current binary aside: %w", err), stableUnchanged: true}
		}
		time.Sleep(swapRetryDelay)
	}
	return &installError{err: fmt.Errorf("move current binary aside: exhausted retries (ReplaceFileW error=%d)", lastCode), stableUnchanged: true}
}

func replaceFileW(replaced, replacement, backup string) (bool, uint32) {
	rp, err := syscall.UTF16PtrFromString(replaced)
	if err != nil {
		return false, uint32(syscall.EINVAL)
	}
	np, err := syscall.UTF16PtrFromString(replacement)
	if err != nil {
		return false, uint32(syscall.EINVAL)
	}
	var bp *uint16
	if backup != "" {
		bp, err = syscall.UTF16PtrFromString(backup)
		if err != nil {
			return false, uint32(syscall.EINVAL)
		}
	}
	r, _, e := replaceFileWProc.Call(
		uintptr(unsafe.Pointer(rp)),
		uintptr(unsafe.Pointer(np)),
		uintptr(unsafe.Pointer(bp)),
		uintptr(replaceFileIgnoreMergeErrors), 0, 0,
	)
	if r != 0 {
		return true, 0
	}
	if errno, ok := e.(syscall.Errno); ok {
		return false, uint32(errno)
	}
	return false, 1
}

// syncParentDir is a no-op on Windows; ReplaceFileW handles the replacement
// atomically and directory handles are not fsync-able portably.
func syncParentDir(path string) {}

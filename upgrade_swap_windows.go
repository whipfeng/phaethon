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
// sequence.
//
// ReplaceFileW failure is not guaranteed to leave the stable path untouched
// (it may fail after moving the replaced file). Every failure path therefore
// re-checks the stable path and recovers immediately: install the staged
// binary if the stable path vanished, or restore the backup when the staged
// binary is unusable. A missing stable executable must never be returned as
// "stableUnchanged".
//
// Both paths are retried: the observed failure mode is a transient
// ERROR_SHARING_VIOLATION right after the worker exits, which previously
// aborted every Windows upgrade.
func installBinary(exe, newPath, backupPath string) error {
	if !fileExists(exe) {
		return recoverMissingStable(exe, newPath, backupPath)
	}
	var lastCode uint32
	for attempt := 0; attempt < swapAttempts; attempt++ {
		if ok, code := replaceFileW(exe, newPath, backupPath); ok {
			return nil
		} else {
			lastCode = code
		}
		if !fileExists(exe) {
			return recoverMissingStable(exe, newPath, backupPath)
		}
		time.Sleep(swapRetryDelay)
	}
	util.LogModuleWarn("main", "watchdog: ReplaceFileW failed after %d attempts (error=%d), falling back to rename", swapAttempts, lastCode)

	for attempt := 0; attempt < swapAttempts; attempt++ {
		if !fileExists(exe) {
			return recoverMissingStable(exe, newPath, backupPath)
		}
		err := os.Rename(exe, backupPath)
		if err == nil {
			if err := os.Rename(newPath, exe); err != nil {
				// The stable path is currently absent; put the backup back.
				if restoreErr := restoreStableFromBackup(exe, backupPath); restoreErr != nil {
					return &installError{err: fmt.Errorf("install staged binary: %w (restore failed: %v)", err, restoreErr), stableUnchanged: false}
				}
				return &installError{err: fmt.Errorf("install staged binary: %w", err), stableUnchanged: true}
			}
			return nil
		}
		if !fileExists(exe) {
			return recoverMissingStable(exe, newPath, backupPath)
		}
		if attempt == swapAttempts-1 {
			return &installError{err: fmt.Errorf("move current binary aside: %w", err), stableUnchanged: true}
		}
		time.Sleep(swapRetryDelay)
	}
	return &installError{err: fmt.Errorf("move current binary aside: exhausted retries (ReplaceFileW error=%d)", lastCode), stableUnchanged: true}
}

// recoverMissingStable puts a usable executable back at the stable path when it
// disappeared. The staged binary is preferred (it is the upgrade target);
// otherwise the newest backup is restored. Returning nil means the staged
// binary is now in place; a non-nil installError reports that a backup was
// restored (or that no candidate existed).
func recoverMissingStable(exe, newPath, backupPath string) error {
	if fi, err := os.Stat(newPath); err == nil && !fi.IsDir() && fi.Size() > 0 {
		if err := os.Rename(newPath, exe); err == nil {
			util.LogModuleWarn("main", "watchdog: stable executable vanished; installed staged binary")
			upgradeLog("recover: stable executable vanished; installed staged binary")
			return nil
		}
	}
	if err := restoreStableFromBackup(exe, backupPath); err == nil {
		util.LogModuleWarn("main", "watchdog: stable executable vanished; restored backup")
		upgradeLog("recover: stable executable vanished; restored backup")
		return &installError{err: fmt.Errorf("stable executable was missing; restored backup"), stableUnchanged: true}
	}
	return &installError{err: fmt.Errorf("stable executable missing and no staged/backup candidate available"), stableUnchanged: false}
}

// restoreStableFromBackup retries restoring the backed-up executable so a
// transient sharing violation cannot leave the stable path absent.
func restoreStableFromBackup(exe, backupPath string) error {
	candidates := []string{}
	if backupPath != "" {
		candidates = append(candidates, backupPath)
	}
	candidates = append(candidates, stagedPath(exe, ".old"), stagedPath(exe, ".old2"))
	for _, c := range candidates {
		if !fileExists(c) {
			continue
		}
		var lastErr error
		for attempt := 0; attempt < swapAttempts; attempt++ {
			if err := os.Rename(c, exe); err == nil {
				return nil
			} else {
				lastErr = err
			}
			time.Sleep(swapRetryDelay)
		}
		return lastErr
	}
	return fmt.Errorf("no backup candidate to restore")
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

//go:build windows

package main

import (
	"fmt"
	"io"
	"os"
	"time"

	"phaethon/util"
)

const (
	// swapAttempts/swapRetryDelay ride out transient sharing violations from
	// AV/EDR scanners and the just-exited worker.
	swapAttempts   = 20
	swapRetryDelay = 250 * time.Millisecond
)

// installBinary replaces exe with newPath on Windows.
//
// The stable path is never renamed away. The current executable is preserved
// as a copy at backupPath first, then the staged binary is renamed directly
// over the stable path via MoveFileEx(REPLACE_EXISTING). Unlike ReplaceFileW —
// whose failure can leave the replaced file moved aside and the stable path
// missing — a failed replace leaves the old executable in place, so a locked
// staged binary (AV scan, sharing violation) fails the upgrade safely and
// rollback simply restarts the existing binary.
//
// This runs from the detached updater process, where neither the old watchdog
// nor its worker maps the stable executable; if they did, the replace would
// fail safely without touching the file.
func installBinary(exe, newPath, backupPath string) error {
	if !fileExists(exe) {
		return recoverMissingStable(exe, newPath, backupPath)
	}
	if backupPath != "" && backupPath != exe {
		if err := copyBackupFile(exe, backupPath); err != nil {
			return &installError{err: fmt.Errorf("backup current binary: %w", err), stableUnchanged: true}
		}
	}
	var lastErr error
	for attempt := 0; attempt < swapAttempts; attempt++ {
		if err := os.Rename(newPath, exe); err == nil {
			return nil
		} else {
			lastErr = err
		}
		if !fileExists(exe) {
			return recoverMissingStable(exe, newPath, backupPath)
		}
		time.Sleep(swapRetryDelay)
	}
	util.LogModuleWarn("main", "watchdog: replace stable binary failed after %d attempts: %v", swapAttempts, lastErr)
	if !fileExists(exe) {
		return recoverMissingStable(exe, newPath, backupPath)
	}
	return &installError{err: fmt.Errorf("replace stable binary: %w", lastErr), stableUnchanged: true}
}

// copyBackupFile writes a durable copy of the current executable at dst so the
// old version survives an interrupted replace. The existing backup path is
// overwritten atomically via a sibling temp file when possible.
func copyBackupFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Chmod(tmp, 0755)
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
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

// syncParentDir is a no-op on Windows; the rename itself is the durable
// metadata operation and directory handles are not fsync-able portably.
func syncParentDir(path string) {}

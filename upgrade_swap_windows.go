//go:build windows

package main

import (
	"fmt"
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
// Windows allows renaming a running/mapped executable aside and creating a new
// file at the freed name, but refuses to replace the existing executable in
// place while its image is still referenced (MoveFileEx REPLACE_EXISTING and
// ReplaceFileW both return Access denied; the old process object can linger
// while a parent still holds its handle). The safe sequence is therefore:
//
//  1. rename exe -> backupPath (the old executable is preserved by the move);
//  2. rename newPath -> exe.
//
// If step 2 fails, the backup is restored so the stable path is never left
// absent. This runs from the detached updater process, after the old watchdog
// and worker have exited, so no live process depends on the stable path during
// the short window between the two renames.
func installBinary(exe, newPath, backupPath string) error {
	if !fileExists(exe) {
		return recoverMissingStable(exe, newPath, backupPath)
	}
	var moveErr error
	moved := false
	for attempt := 0; attempt < swapAttempts; attempt++ {
		if err := os.Rename(exe, backupPath); err == nil {
			moved = true
			break
		} else {
			moveErr = err
		}
		if !fileExists(exe) {
			return recoverMissingStable(exe, newPath, backupPath)
		}
		// A leftover backup at the target path (e.g. .old.last) can block the
		// rename on some systems; clear it and retry.
		if fileExists(backupPath) {
			_ = os.Remove(backupPath)
		}
		time.Sleep(swapRetryDelay)
	}
	if !moved {
		return &installError{err: fmt.Errorf("move current binary aside: %w", moveErr), stableUnchanged: true}
	}

	var putErr error
	for attempt := 0; attempt < swapAttempts; attempt++ {
		if err := os.Rename(newPath, exe); err == nil {
			return nil
		} else {
			putErr = err
		}
		time.Sleep(swapRetryDelay)
	}
	// The stable path is currently absent; put the backup back.
	if restoreErr := restoreStableFromBackup(exe, backupPath); restoreErr != nil {
		return &installError{err: fmt.Errorf("install staged binary: %w (restore failed: %v)", putErr, restoreErr), stableUnchanged: false}
	}
	return &installError{err: fmt.Errorf("install staged binary: %w", putErr), stableUnchanged: true}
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

// syncParentDir is a no-op on Windows; the renames are the durable metadata
// operations and directory handles are not fsync-able portably.
func syncParentDir(path string) {}

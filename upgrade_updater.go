package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"phaethon/pkg/upgrade"
	"phaethon/util"
)

// Dedicated swap helper for platforms where the watchdog maps the stable
// executable (Windows). The running watchdog cannot replace the image it is
// executing from atomically (ReplaceFileW fails on a mapped image), and the
// historical rename-away fallback left a window where the stable path did not
// exist. If the watchdog was killed in that window (terminal close, AV lock,
// power loss) the node was left with phaethon.exe.new and no phaethon.exe, and
// nothing could run the startup repair because the launch entry itself was
// gone.
//
// The upgrade therefore delegates the swap to a detached copy of the watchdog:
// the old watchdog stops the worker, starts this updater (a sibling copy, so
// its own image does not map the stable path) and exits. The updater waits for
// both old processes to disappear, performs an atomic ReplaceFileW (no
// rename-away window), then starts the new watchdog through the existing
// handoff protocol and only exits after the new worker is ready. If the updater
// or host dies at any point, the stable path is either the old or the new
// binary — never absent — and a leftover upgrade request is completed (or
// retried/rolled back) on the next start.

const (
	updaterEnvFlag      = "PHAETHON_UPGRADER"
	updaterEnvExe       = "PHAETHON_UPGRADE_EXE"
	updaterEnvNew       = "PHAETHON_UPGRADE_NEW"
	updaterEnvBackup    = "PHAETHON_UPGRADE_BACKUP"
	updaterEnvTarget    = "PHAETHON_UPGRADE_TARGET"
	updaterEnvOldVer    = "PHAETHON_UPGRADE_OLD_VERSION"
	updaterEnvParentPID = "PHAETHON_UPGRADE_PARENT_PID"
	updaterEnvWorkerPID = "PHAETHON_UPGRADE_WORKER_PID"

	updaterWaitParentTimeout = 30 * time.Second
	updaterWaitWorkerTimeout = 15 * time.Second
	updaterLockWait          = 10 * time.Second
)

type updaterParams struct {
	Exe        string
	New        string
	Backup     string
	Target     string
	OldVersion string
	ParentPID  int
	WorkerPID  int
}

type updaterHooks struct {
	waitGone      func(pid int, timeout time.Duration) bool
	waitLock      func(timeout time.Duration) bool
	swap          func(exe, newPath, backupPath string) error
	restore       func(exe, backupPath string) error
	startWatchdog func(exe, target string) error
}

func defaultUpdaterHooks() updaterHooks {
	return updaterHooks{
		waitGone: func(pid int, timeout time.Duration) bool {
			deadline := time.Now().Add(timeout)
			for time.Now().Before(deadline) {
				if !processExists(pid) {
					return true
				}
				time.Sleep(100 * time.Millisecond)
			}
			return !processExists(pid)
		},
		waitLock: func(timeout time.Duration) bool {
			return waitForInstanceLock(dataDir, timeout)
		},
		swap:    swapBinary,
		restore: restoreBackup,
		startWatchdog: func(exe, target string) error {
			return handoffToNewWatchdog(exe, target, nil)
		},
	}
}

func parseUpdaterParams(getenv func(string) string) (updaterParams, error) {
	p := updaterParams{
		Exe:        getenv(updaterEnvExe),
		New:        getenv(updaterEnvNew),
		Backup:     getenv(updaterEnvBackup),
		Target:     getenv(updaterEnvTarget),
		OldVersion: getenv(updaterEnvOldVer),
	}
	p.ParentPID, _ = strconv.Atoi(getenv(updaterEnvParentPID))
	p.WorkerPID, _ = strconv.Atoi(getenv(updaterEnvWorkerPID))
	if p.Exe == "" || p.New == "" || p.Target == "" {
		return p, fmt.Errorf("missing exe/new/target (exe=%q new=%q target=%q)", p.Exe, p.New, p.Target)
	}
	return p, nil
}

func isUpdaterEnv(kv string) bool {
	for _, prefix := range []string{
		updaterEnvFlag + "=",
		updaterEnvExe + "=",
		updaterEnvNew + "=",
		updaterEnvBackup + "=",
		updaterEnvTarget + "=",
		updaterEnvOldVer + "=",
		updaterEnvParentPID + "=",
		updaterEnvWorkerPID + "=",
	} {
		if strings.HasPrefix(kv, prefix) {
			return true
		}
	}
	return false
}

// buildUpdaterEnv strips worker/handoff/updater variables from the inherited
// environment and sets the updater parameters.
func buildUpdaterEnv(src []string, p updaterParams) []string {
	out := make([]string, 0, len(src)+8)
	for _, kv := range src {
		if strings.HasPrefix(kv, "PHAETHON_WORKER=") ||
			strings.HasPrefix(kv, handoffEnvToken+"=") ||
			strings.HasPrefix(kv, handoffEnvTarget+"=") ||
			isUpdaterEnv(kv) {
			continue
		}
		out = append(out, kv)
	}
	return append(out,
		updaterEnvFlag+"=1",
		updaterEnvExe+"="+p.Exe,
		updaterEnvNew+"="+p.New,
		updaterEnvBackup+"="+p.Backup,
		updaterEnvTarget+"="+p.Target,
		updaterEnvOldVer+"="+p.OldVersion,
		updaterEnvParentPID+"="+strconv.Itoa(p.ParentPID),
		updaterEnvWorkerPID+"="+strconv.Itoa(p.WorkerPID),
	)
}

// updaterPathFor returns the fixed helper binary path next to the stable
// executable (phaethon-updater.exe). A fixed name keeps security-software
// allowlists stable across upgrades; the helper is staged via a temp file and
// renamed into place before it is started.
func updaterPathFor(exe string) string {
	dir := filepath.Dir(exe)
	base := filepath.Base(exe)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	return filepath.Join(dir, stem+"-updater"+ext)
}

// cleanupUpdaterResidue removes the staged updater copy and temp file left
// behind by finished or interrupted upgrades, plus legacy per-PID updater
// copies. A still-running updater is locked on Windows, so the remove simply
// fails and is retried on a later start.
func cleanupUpdaterResidue(exe string) {
	dir := filepath.Dir(exe)
	base := filepath.Base(exe)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	fixed := stem + "-updater" + ext
	legacyPrefix := stem + "-updater-"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if name == fixed || name == fixed+".tmp" ||
			(strings.HasPrefix(name, legacyPrefix) && strings.HasSuffix(name, ext)) {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

func stageUpdaterBinary(exe string) (string, error) {
	cleanupUpdaterResidue(exe)
	dst := updaterPathFor(exe)
	tmp := dst + ".tmp"
	_ = os.Remove(tmp)
	src, err := os.Open(exe)
	if err != nil {
		return "", fmt.Errorf("open watchdog binary: %w", err)
	}
	defer src.Close()
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		return "", fmt.Errorf("create updater binary: %w", err)
	}
	if _, err := io.Copy(out, src); err != nil {
		out.Close()
		_ = os.Remove(tmp)
		return "", fmt.Errorf("copy updater binary: %w", err)
	}
	if err := out.Sync(); err != nil {
		out.Close()
		_ = os.Remove(tmp)
		return "", fmt.Errorf("sync updater binary: %w", err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("close updater binary: %w", err)
	}
	_ = os.Chmod(tmp, 0755)
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("rename updater binary: %w", err)
	}
	return dst, nil
}

// appendUpdaterArgs preserves the original service arguments so the watchdog
// started after the swap (handoffToNewWatchdog forwards os.Args[1:]) keeps
// flags such as -admin-port and -D properties.
func appendUpdaterArgs(updaterPath string, orig []string) []string {
	return append([]string{updaterPath}, orig...)
}

// spawnUpgradeUpdater starts the already-staged detached updater copy and
// returns immediately. The caller (old watchdog) must exit right after so it
// releases the stable executable mapping.
func spawnUpgradeUpdater(updaterPath, exe, newPath, backupPath, target, oldVersion string, workerPID int) error {
	p := updaterParams{
		Exe:        exe,
		New:        newPath,
		Backup:     backupPath,
		Target:     target,
		OldVersion: oldVersion,
		ParentPID:  os.Getpid(),
		WorkerPID:  workerPID,
	}
	env := buildUpdaterEnv(os.Environ(), p)
	devnull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", os.DevNull, err)
	}
	defer devnull.Close()
	proc, err := os.StartProcess(updaterPath, appendUpdaterArgs(updaterPath, os.Args[1:]), &os.ProcAttr{
		Env:   env,
		Files: []*os.File{devnull, devnull, devnull},
		Sys:   detachedProcSys(),
	})
	if err != nil {
		return fmt.Errorf("start updater: %w", err)
	}
	upgradeLog("updater spawned: pid=%d path=%s target=%s", proc.Pid, updaterPath, target)
	_ = proc.Release()
	return nil
}

func runUpgradeUpdaterMain() int {
	p, err := parseUpdaterParams(os.Getenv)
	if err != nil {
		upgradeLog("updater: bad parameters: %v", err)
		return 2
	}
	return runUpgradeUpdaterWith(p, defaultUpdaterHooks())
}

func runUpgradeUpdaterWith(p updaterParams, h updaterHooks) int {
	upgradeLog("updater start: pid=%d target=%s old=%s exe=%s", os.Getpid(), p.Target, p.OldVersion, p.Exe)

	// The old watchdog and its worker both map the stable executable until
	// they exit; wait for them so the direct replace lands on an unmapped file.
	if h.waitGone != nil && p.ParentPID > 0 {
		if !h.waitGone(p.ParentPID, updaterWaitParentTimeout) {
			upgradeLog("updater: parent watchdog %d still alive after %v; aborting without touching %s",
				p.ParentPID, updaterWaitParentTimeout, p.Exe)
			return 1
		}
	}
	if h.waitGone != nil && p.WorkerPID > 0 {
		if !h.waitGone(p.WorkerPID, updaterWaitWorkerTimeout) {
			upgradeLog("updater: old worker %d still alive after %v; continuing", p.WorkerPID, updaterWaitWorkerTimeout)
		}
	}
	if h.waitLock != nil && !h.waitLock(updaterLockWait) {
		upgradeLog("updater: instance lock still held after %v; continuing", updaterLockWait)
	}

	if !fileExists(p.New) {
		return updaterRollback(p, h, fmt.Errorf("staged binary missing: %s", p.New))
	}
	var swapErr error
	if !fileExists(p.Exe) {
		// Recovery from a legacy interrupted swap that left no stable path.
		if err := os.Rename(p.New, p.Exe); err != nil {
			swapErr = err
		} else {
			upgradeLog("updater: stable path was missing; installed staged binary")
		}
	} else {
		swapErr = h.swap(p.Exe, p.New, p.Backup)
	}
	if swapErr != nil {
		upgradeLog("updater: swap failed: %v", swapErr)
		return updaterRollback(p, h, swapErr)
	}
	upgradeLog("updater: swap complete target=%s", p.Target)

	if err := h.startWatchdog(p.Exe, p.Target); err != nil {
		upgradeLog("updater: new watchdog not ready: %v", err)
		return updaterRollback(p, h, err)
	}
	markUpgradeSucceeded(p.Target, p.Target)
	upgradeLog("updater: succeeded target=%s", p.Target)
	return 0
}

func updaterRollback(p updaterParams, h updaterHooks, reason error) int {
	restoreErr := error(nil)
	if rollbackNeedsRestore(reason) {
		restoreErr = h.restore(p.Exe, p.Backup)
		if restoreErr != nil {
			util.LogModuleError("main", "updater: restore backup failed: %v", restoreErr)
			upgradeLog("updater: restore backup failed: %v", restoreErr)
		} else {
			upgradeLog("updater: restored backup %s", p.Backup)
		}
	} else {
		upgradeLog("updater: stable executable untouched; keeping it")
	}
	_ = upgrade.ClearRequest()
	_ = upgrade.ClearMarker()

	var startErr error
	if fileExists(p.Exe) {
		switch {
		case restoreErr == nil && p.OldVersion != "":
			startErr = h.startWatchdog(p.Exe, p.OldVersion)
		case restoreErr != nil:
			// Restore failed; try to bring up whatever executable is in place
			// rather than leaving the node with no watchdog at all.
			if p.Target != "" {
				startErr = h.startWatchdog(p.Exe, p.Target)
			}
			if startErr != nil && p.OldVersion != "" && p.OldVersion != p.Target {
				startErr = h.startWatchdog(p.Exe, p.OldVersion)
			}
		}
		if startErr != nil {
			upgradeLog("updater: rollback watchdog not ready: %v", startErr)
		}
	}

	st := upgrade.Status{
		Status:    upgrade.StatusFailedRolledBack,
		Current:   p.OldVersion,
		Requested: p.Target,
		LastError: reason.Error(),
	}
	if restoreErr != nil {
		st.LastError += fmt.Sprintf(" (restore backup failed: %v)", restoreErr)
	}
	if startErr != nil {
		st.LastError += fmt.Sprintf(" (rollback watchdog: %v)", startErr)
	}
	_ = upgrade.WriteStatus(st)
	upgradeLog("updater: rollback finished target=%s error=%s", p.Target, st.LastError)
	return 1
}

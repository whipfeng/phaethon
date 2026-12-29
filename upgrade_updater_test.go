package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"phaethon/pkg/upgrade"
)

func updaterTestParams(t *testing.T, exe, target, old string) updaterParams {
	t.Helper()
	return updaterParams{
		Exe:        exe,
		New:        exe + ".new",
		Backup:     exe + ".old",
		Target:     target,
		OldVersion: old,
	}
}

func TestUpdaterSuccessSwapsAtomicallyAndHandsOff(t *testing.T) {
	t.Chdir(t.TempDir())
	exe := filepath.Join(mustGetwd(t), "phaethon")
	writeFile(t, exe, "old-binary")
	writeFile(t, exe+".new", "new-binary")
	if err := upgrade.WriteRequest(upgrade.Request{Version: "v2"}); err != nil {
		t.Fatal(err)
	}
	if err := upgrade.WriteMarker(upgrade.Marker{Old: exe + ".old", New: exe + ".new", Version: "v2"}); err != nil {
		t.Fatal(err)
	}
	p := updaterTestParams(t, exe, "v2", "v1")
	var started []string
	h := updaterHooks{
		waitGone: func(int, time.Duration) bool { return true },
		waitLock: func(time.Duration) bool { return true },
		swap:     swapBinary,
		restore:  restoreBackup,
		startWatchdog: func(path, target string) error {
			started = append(started, path+"|"+target)
			return nil
		},
	}
	if rc := runUpgradeUpdaterWith(p, h); rc != 0 {
		t.Fatalf("runUpgradeUpdaterWith = %d, want 0", rc)
	}
	if got := readFile(t, exe); got != "new-binary" {
		t.Fatalf("stable path = %q, want new-binary", got)
	}
	if len(started) != 1 || started[0] != exe+"|v2" {
		t.Fatalf("startWatchdog calls = %v, want [%s|v2]", started, exe)
	}
	if upgrade.ReadRequest() != nil {
		t.Fatal("request not cleared")
	}
	if upgrade.ReadMarker() != nil {
		t.Fatal("marker not cleared")
	}
	if st := upgrade.ReadStatus(); st.Status != upgrade.StatusSucceeded || st.Current != "v2" {
		t.Fatalf("status = %+v", st)
	}
}

func TestUpdaterHandoffFailureRollsBack(t *testing.T) {
	t.Chdir(t.TempDir())
	exe := filepath.Join(mustGetwd(t), "phaethon")
	writeFile(t, exe, "old-binary")
	writeFile(t, exe+".new", "new-binary")
	if err := upgrade.WriteRequest(upgrade.Request{Version: "v2"}); err != nil {
		t.Fatal(err)
	}
	p := updaterTestParams(t, exe, "v2", "v1")
	var started []string
	h := updaterHooks{
		waitGone: func(int, time.Duration) bool { return true },
		waitLock: func(time.Duration) bool { return true },
		swap:     swapBinary,
		restore:  restoreBackup,
		startWatchdog: func(path, target string) error {
			started = append(started, target)
			if target == "v2" {
				return errors.New("new watchdog failed")
			}
			return nil
		},
	}
	if rc := runUpgradeUpdaterWith(p, h); rc == 0 {
		t.Fatal("runUpgradeUpdaterWith succeeded, want rollback failure code")
	}
	if got := readFile(t, exe); got != "old-binary" {
		t.Fatalf("stable path = %q, want old-binary restored", got)
	}
	if len(started) != 2 || started[0] != "v2" || started[1] != "v1" {
		t.Fatalf("startWatchdog targets = %v, want [v2 v1]", started)
	}
	if upgrade.ReadRequest() != nil || upgrade.ReadMarker() != nil {
		t.Fatal("request/marker not cleared after rollback")
	}
	st := upgrade.ReadStatus()
	if st.Status != upgrade.StatusFailedRolledBack || st.Current != "v1" || st.Requested != "v2" || st.LastError == "" {
		t.Fatalf("status = %+v", st)
	}
}

func TestUpdaterSwapFailureKeepsExeAndRestartsOld(t *testing.T) {
	t.Chdir(t.TempDir())
	exe := filepath.Join(mustGetwd(t), "phaethon")
	writeFile(t, exe, "old-binary")
	writeFile(t, exe+".new", "new-binary")
	if err := upgrade.WriteRequest(upgrade.Request{Version: "v2"}); err != nil {
		t.Fatal(err)
	}
	p := updaterTestParams(t, exe, "v2", "v1")
	var started []string
	h := updaterHooks{
		waitGone: func(int, time.Duration) bool { return true },
		waitLock: func(time.Duration) bool { return true },
		swap: func(exe, newPath, backupPath string) error {
			return &installError{err: errors.New("sharing violation"), stableUnchanged: true}
		},
		restore: func(exe, backupPath string) error {
			t.Fatal("restore must not run when the stable path was untouched")
			return nil
		},
		startWatchdog: func(path, target string) error {
			started = append(started, target)
			return nil
		},
	}
	if rc := runUpgradeUpdaterWith(p, h); rc == 0 {
		t.Fatal("runUpgradeUpdaterWith succeeded, want rollback failure code")
	}
	if got := readFile(t, exe); got != "old-binary" {
		t.Fatalf("stable path = %q, want old-binary untouched", got)
	}
	if len(started) != 1 || started[0] != "v1" {
		t.Fatalf("startWatchdog targets = %v, want [v1]", started)
	}
	if st := upgrade.ReadStatus(); st.Status != upgrade.StatusFailedRolledBack {
		t.Fatalf("status = %+v", st)
	}
}

func TestUpdaterInstallsStagedWhenStablePathMissing(t *testing.T) {
	t.Chdir(t.TempDir())
	exe := filepath.Join(mustGetwd(t), "phaethon")
	writeFile(t, exe+".new", "new-binary")
	p := updaterTestParams(t, exe, "v2", "v1")
	h := updaterHooks{
		waitGone: func(int, time.Duration) bool { return true },
		waitLock: func(time.Duration) bool { return true },
		swap: func(exe, newPath, backupPath string) error {
			t.Fatal("swap must not run when the stable path is missing")
			return nil
		},
		restore: restoreBackup,
		startWatchdog: func(path, target string) error {
			if target != "v2" {
				t.Fatalf("target = %q, want v2", target)
			}
			return nil
		},
	}
	if rc := runUpgradeUpdaterWith(p, h); rc != 0 {
		t.Fatalf("runUpgradeUpdaterWith = %d, want 0", rc)
	}
	if got := readFile(t, exe); got != "new-binary" {
		t.Fatalf("stable path = %q, want new-binary", got)
	}
}

func TestUpdaterAbortsWhenParentStillAlive(t *testing.T) {
	t.Chdir(t.TempDir())
	exe := filepath.Join(mustGetwd(t), "phaethon")
	writeFile(t, exe, "old-binary")
	writeFile(t, exe+".new", "new-binary")
	p := updaterTestParams(t, exe, "v2", "v1")
	p.ParentPID = 4242
	h := updaterHooks{
		waitGone: func(int, time.Duration) bool { return false },
		waitLock: func(time.Duration) bool {
			t.Fatal("lock wait must not run after parent timeout")
			return false
		},
		swap: func(exe, newPath, backupPath string) error {
			t.Fatal("swap must not run while parent watchdog is alive")
			return nil
		},
		restore:       restoreBackup,
		startWatchdog: func(path, target string) error { return nil },
	}
	if rc := runUpgradeUpdaterWith(p, h); rc == 0 {
		t.Fatal("runUpgradeUpdaterWith succeeded, want abort code")
	}
	if got := readFile(t, exe); got != "old-binary" {
		t.Fatalf("stable path = %q, want old-binary untouched", got)
	}
}

func TestUpdaterEnvStripsWorkerAndHandoffVars(t *testing.T) {
	p := updaterParams{
		Exe: "C:/app/phaethon.exe", New: "C:/app/phaethon.exe.new",
		Backup: "C:/app/phaethon.exe.old", Target: "v2", OldVersion: "v1",
		ParentPID: 11, WorkerPID: 22,
	}
	env := buildUpdaterEnv([]string{
		"PATH=C:/Windows",
		"PHAETHON_WORKER=1",
		handoffEnvToken + "=tok",
		handoffEnvTarget + "=v2",
		updaterEnvFlag + "=1",
	}, p)
	joined := strings.Join(env, "\n")
	for _, unwanted := range []string{"PHAETHON_WORKER=", handoffEnvToken + "=", handoffEnvTarget + "="} {
		if strings.Contains(joined, unwanted) {
			t.Fatalf("inherited %s into updater env: %s", unwanted, joined)
		}
	}
	for _, want := range []string{
		updaterEnvFlag + "=1",
		updaterEnvExe + "=C:/app/phaethon.exe",
		updaterEnvTarget + "=v2",
		updaterEnvOldVer + "=v1",
		updaterEnvParentPID + "=11",
		updaterEnvWorkerPID + "=22",
		"PATH=C:/Windows",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("updater env missing %q: %s", want, joined)
		}
	}

	// A watchdog handed off by the updater must not inherit the updater flag,
	// otherwise it would run the updater once more instead of supervising.
	t.Setenv(updaterEnvFlag, "1")
	he := strings.Join(handoffEnv("newtok", "v2"), "\n")
	if strings.Contains(he, updaterEnvFlag+"=") {
		t.Fatalf("handoff env leaked updater flag: %s", he)
	}
}

func TestCleanupUpdaterResidue(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "phaethon.exe")
	for _, name := range []string{
		"phaethon-updater.exe",
		"phaethon-updater.exe.tmp",
		"phaethon-updater-111.exe",
		"phaethon-updater-222.exe",
		"phaethon.exe",
		"phaethon.exe.old",
		"other-updater-333.exe",
	} {
		writeFile(t, filepath.Join(dir, name), "x")
	}
	cleanupUpdaterResidue(exe)
	for _, gone := range []string{
		"phaethon-updater.exe",
		"phaethon-updater.exe.tmp",
		"phaethon-updater-111.exe",
		"phaethon-updater-222.exe",
	} {
		if _, err := os.Stat(filepath.Join(dir, gone)); !os.IsNotExist(err) {
			t.Fatalf("%s not removed: %v", gone, err)
		}
	}
	for _, keep := range []string{"phaethon.exe", "phaethon.exe.old", "other-updater-333.exe"} {
		if _, err := os.Stat(filepath.Join(dir, keep)); err != nil {
			t.Fatalf("%s should be kept: %v", keep, err)
		}
	}
}

func TestStageUpdaterUsesFixedNameAndReplacesExisting(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "phaethon.exe")
	writeFile(t, exe, "watchdog-binary")
	fixed := filepath.Join(dir, "phaethon-updater.exe")
	writeFile(t, fixed, "stale-updater")
	writeFile(t, fixed+".tmp", "stale-tmp")

	got, err := stageUpdaterBinary(exe)
	if err != nil {
		t.Fatalf("stageUpdaterBinary: %v", err)
	}
	if got != fixed {
		t.Fatalf("updater path = %q, want fixed %q", got, fixed)
	}
	if body := readFile(t, fixed); body != "watchdog-binary" {
		t.Fatalf("updater content = %q, want watchdog-binary", body)
	}
	if _, err := os.Stat(fixed + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("temp updater file survived: %v", err)
	}
}

func TestRepairRemovesStaleUpdaterCopy(t *testing.T) {
	t.Chdir(t.TempDir())
	exe := filepath.Join(mustGetwd(t), "phaethon.exe")
	writeFile(t, exe, "current")
	stale := filepath.Join(mustGetwd(t), "phaethon-updater-999.exe")
	writeFile(t, stale, "old-updater")

	repairInterruptedUpgrade(exe)

	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale updater copy survived startup repair: %v", err)
	}
	if got := readFile(t, exe); got != "current" {
		t.Fatalf("executable changed: %q", got)
	}
}

func TestAppendUpdaterArgs(t *testing.T) {
	orig := []string{"-admin-port", "39998", "-Dfoo=bar"}
	got := appendUpdaterArgs("phaethon-updater.exe", orig)
	want := []string{"phaethon-updater.exe", "-admin-port", "39998", "-Dfoo=bar"}
	if len(got) != len(want) {
		t.Fatalf("args = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("args[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}
}

func TestUpdaterRestoreFailureStillAttemptsStart(t *testing.T) {
	t.Chdir(t.TempDir())
	exe := filepath.Join(mustGetwd(t), "phaethon")
	writeFile(t, exe, "old-binary")
	writeFile(t, exe+".new", "new-binary")
	p := updaterTestParams(t, exe, "v2", "v1")
	var started []string
	h := updaterHooks{
		waitGone: func(int, time.Duration) bool { return true },
		waitLock: func(time.Duration) bool { return true },
		swap:     swapBinary,
		restore: func(exe, backupPath string) error {
			return errors.New("restore denied")
		},
		startWatchdog: func(path, target string) error {
			started = append(started, target)
			if target == "v2" {
				return errors.New("new watchdog failed")
			}
			return nil
		},
	}
	if rc := runUpgradeUpdaterWith(p, h); rc == 0 {
		t.Fatal("runUpgradeUpdaterWith succeeded, want rollback failure code")
	}
	foundOld := false
	for _, tgt := range started {
		if tgt == "v1" {
			foundOld = true
		}
	}
	if !foundOld {
		t.Fatalf("rollback did not attempt starting old watchdog after restore failure: calls=%v", started)
	}
	st := upgrade.ReadStatus()
	if st.Status != upgrade.StatusFailedRolledBack || st.LastError == "" {
		t.Fatalf("status = %+v", st)
	}
}

func TestUpdaterPathIsFixedName(t *testing.T) {
	got := updaterPathFor(filepath.Join("C:", "app", "phaethon.exe"))
	want := filepath.Join("C:", "app", "phaethon-updater.exe")
	if got != want {
		t.Fatalf("updaterPathFor = %q, want fixed %q", got, want)
	}
}

func TestParseUpdaterParamsRequiresCoreFields(t *testing.T) {
	get := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	if _, err := parseUpdaterParams(get(map[string]string{updaterEnvExe: "e"})); err == nil {
		t.Fatal("expected error for missing new/target")
	}
	p, err := parseUpdaterParams(get(map[string]string{
		updaterEnvExe: "e", updaterEnvNew: "n", updaterEnvTarget: "v2",
		updaterEnvParentPID: "7", updaterEnvWorkerPID: "8",
	}))
	if err != nil {
		t.Fatalf("parseUpdaterParams: %v", err)
	}
	if p.ParentPID != 7 || p.WorkerPID != 8 || p.Target != "v2" {
		t.Fatalf("params = %+v", p)
	}
}

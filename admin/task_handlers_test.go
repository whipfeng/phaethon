package admin

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"phaethon/db"
	"phaethon/task"
)

// fakeTaskDeps 可编程依赖（记录调用顺序供断言）。
type fakeTaskDeps struct {
	mu sync.Mutex

	localVersion string
	pkgMeta      *db.PackageMeta
	pkgPath      string
	pullErr      error
	pulledID     string
	verifyErr    error
	writeErr     error
	compareLower bool // 目标版本低于当前（防降级触发）

	calls []string // 事件序："pull" / "verify" / "commit" / "write" / "report:<x>"
}

func (f *fakeTaskDeps) record(ev string) {
	f.mu.Lock()
	f.calls = append(f.calls, ev)
	f.mu.Unlock()
}

func (f *fakeTaskDeps) deps() TaskDeps {
	return TaskDeps{
		PullFromPeer: func(source, version string) (string, error) {
			f.record("pull")
			if f.pullErr != nil {
				return "", f.pullErr
			}
			return f.pulledID, nil
		},
		LocalVersion: func() string { return f.localVersion },
		FindLocalPackage: func(version string) (*db.PackageMeta, string, error) {
			if f.pkgMeta == nil {
				return nil, "", errors.New("package not found")
			}
			return f.pkgMeta, f.pkgPath, nil
		},
		MarkActivated: func(meta *db.PackageMeta) error {
			f.record("publish")
			return nil
		},
		WriteUpgradeRequest: func(version, packageID string) error {
			f.record("write")
			return f.writeErr
		},
		VerifyPackage: func(pkgPath string) error {
			f.record("verify")
			return f.verifyErr
		},
	}
}

// execHandleRecorder 记录 MarkCommitted。
type execHandleRecorder struct {
	f         *fakeTaskDeps
	committed bool
}

func (h *execHandleRecorder) Report(progress string) { h.f.record("report:" + progress) }
func (h *execHandleRecorder) MarkCommitted() {
	h.committed = true
	h.f.record("commit")
}

func TestTaskPullHandler(t *testing.T) {
	f := &fakeTaskDeps{pulledID: "pkg-123"}
	h := &TaskPullHandler{deps: f.deps()}
	if err := h.Validate([]byte(`{"version":"v1","source":"mb"}`)); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if err := h.Validate([]byte(`{"version":"v1"}`)); err == nil {
		t.Fatal("缺 source 应校验失败")
	}
	res, err := h.Execute(context.Background(), []byte(`{"version":"v1","source":"mb"}`), &execHandleRecorder{f: f})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if f.pulledID != "pkg-123" {
		t.Fatalf("result: %s", res)
	}
}

func TestTaskPullHandlerRetryPath(t *testing.T) {
	f := &fakeTaskDeps{pullErr: errors.New("source down")}
	h := &TaskPullHandler{deps: f.deps()}
	if _, err := h.Execute(context.Background(), []byte(`{"version":"v1","source":"mb"}`), &execHandleRecorder{f: f}); err == nil {
		t.Fatal("拉取失败应返回错误（调度器通用重试接手）")
	}
}

func TestTaskActivateIdempotent(t *testing.T) {
	f := &fakeTaskDeps{localVersion: "v2"}
	h := &TaskActivateHandler{deps: f.deps()}
	res, err := h.Execute(context.Background(), []byte(`{"version":"v2"}`), &execHandleRecorder{f: f})
	if err != nil {
		t.Fatalf("幂等重跑应成功: %v", err)
	}
	if len(f.calls) != 1 || f.calls[0] != "report:already at v2" {
		t.Fatalf("幂等路径应只有进度上报: %v", f.calls)
	}
	_ = res
}

func TestTaskActivateFullFlow(t *testing.T) {
	old := commitWaitTimeout
	commitWaitTimeout = 200 * time.Millisecond
	t.Cleanup(func() { commitWaitTimeout = old })

	f := &fakeTaskDeps{
		pkgMeta: &db.PackageMeta{ID: "pkg-1", Version: "v2", Platform: "linux", Arch: "amd64"},
		pkgPath: "/tmp/pkg-1.pkg",
	}
	h := &TaskActivateHandler{deps: f.deps()}
	rec := &execHandleRecorder{f: f}

	// 用真实依赖时本地版本由 LocalVersion 读——为模拟翻转，包装 deps 的 LocalVersion。
	deps := h.deps
	deps.LocalVersion = func() string {
		select {
		case <-time.After(120 * time.Millisecond):
		default:
		}
		// 首次调用（提交前校验）返回 v1，之后返回 v2
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, c := range f.calls {
			if c == "write" {
				return "v2"
			}
		}
		return "v1"
	}
	h = &TaskActivateHandler{deps: deps}

	res, err := h.Execute(context.Background(), []byte(`{"version":"v2"}`), rec)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !rec.committed {
		t.Fatal("应已 MarkCommitted")
	}
	// 顺序：verify → publish → commit → write
	joined := ""
	for _, c := range f.calls {
		joined += c + ","
	}
	if idxV, idxP, idxC, idxW := indexOf(joined, "verify"), indexOf(joined, "publish"), indexOf(joined, "commit"), indexOf(joined, "write"); !(idxV < idxP && idxP < idxC && idxC < idxW) {
		t.Fatalf("顺序错误: %s", joined)
	}
	if string(res) == "" {
		t.Fatal("应有结果")
	}
}

func TestTaskActivateCommitThenTimeoutRetriesIdempotent(t *testing.T) {
	old := commitWaitTimeout
	commitWaitTimeout = 150 * time.Millisecond
	t.Cleanup(func() { commitWaitTimeout = old })

	f := &fakeTaskDeps{
		localVersion: "v1",
		pkgMeta:      &db.PackageMeta{ID: "pkg-1", Version: "v2"},
		pkgPath:      "/tmp/pkg-1.pkg",
	}
	h := &TaskActivateHandler{deps: f.deps()}
	// 第一次：提交成功但版本未翻转（模拟 watchdog 慢）→ 超窗错误 → 通用重试。
	if _, err := h.Execute(context.Background(), []byte(`{"version":"v2"}`), &execHandleRecorder{f: f}); err == nil {
		t.Fatal("确认超窗应返回错误")
	}
	// 第二次：版本已翻转 → 幂等成功。
	f.mu.Lock()
	f.localVersion = "v2"
	f.mu.Unlock()
	if _, err := h.Execute(context.Background(), []byte(`{"version":"v2"}`), &execHandleRecorder{f: f}); err != nil {
		t.Fatalf("重跑幂等应成功: %v", err)
	}
}

func TestTaskActivateAllowsExplicitRollback(t *testing.T) {
	old := commitWaitTimeout
	commitWaitTimeout = 200 * time.Millisecond
	t.Cleanup(func() { commitWaitTimeout = old })
	f := &fakeTaskDeps{
		localVersion: "v5",
		pkgMeta:      &db.PackageMeta{ID: "p", Version: "v2"},
		pkgPath:      "/tmp/p.pkg",
	}
	deps := f.deps()
	deps.WriteUpgradeRequest = func(version, packageID string) error {
		f.record("write")
		f.mu.Lock()
		f.localVersion = version
		f.mu.Unlock()
		return nil
	}
	h := &TaskActivateHandler{deps: deps}
	rec := &execHandleRecorder{f: f}
	if _, err := h.Execute(context.Background(), []byte(`{"version":"v2"}`), rec); err != nil {
		t.Fatalf("explicit rollback must be allowed: %v", err)
	}
	if !rec.committed {
		t.Fatal("rollback was not committed")
	}
}

func TestTaskActivateCancelBeforeCommit(t *testing.T) {
	f := &fakeTaskDeps{
		localVersion: "v1",
		pkgMeta:      &db.PackageMeta{ID: "p", Version: "v2"},
		pkgPath:      "/tmp/p.pkg",
	}
	h := &TaskActivateHandler{deps: f.deps()}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 已取消
	rec := &execHandleRecorder{f: f}
	if _, err := h.Execute(ctx, []byte(`{"version":"v2"}`), rec); err == nil {
		t.Fatal("取消后应返回 ctx 错误")
	}
	if rec.committed {
		t.Fatal("取消路径不应 MarkCommitted")
	}
}

func TestTaskActivateExclusive(t *testing.T) {
	h := &TaskActivateHandler{}
	if !h.Exclusive() {
		t.Fatal("activate 必须独占调度")
	}
}

// indexOf 子串定位。
func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// 确保注册表集成：注册后可按类型查到。
func TestTaskHandlersRegister(t *testing.T) {
	task.ResetRegistryForTest()
	f := &fakeTaskDeps{}
	if err := task.Register(&TaskPullHandler{deps: f.deps()}); err != nil {
		t.Fatalf("register pull: %v", err)
	}
	if err := task.Register(&TaskActivateHandler{deps: f.deps()}); err != nil {
		t.Fatalf("register activate: %v", err)
	}
	if _, ok := task.Lookup("pull"); !ok {
		t.Fatal("pull 未注册")
	}
	if _, ok := task.Lookup("activate"); !ok {
		t.Fatal("activate 未注册")
	}
}

package task_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"phaethon/db"
	"phaethon/task"
)

// fakeHandler 可编程假 handler：覆盖 T1-T14 所需的行为组合。
type fakeHandler struct {
	typ         string
	validateErr error
	execFn      func(ctx context.Context, params json.RawMessage, h task.ExecHandle) (json.RawMessage, error)
	exclusive   bool
	maxAttempts int

	runs       atomic.Int32
	cancelSeen atomic.Bool
}

func (f *fakeHandler) Type() string                     { return f.typ }
func (f *fakeHandler) Validate(p json.RawMessage) error { return f.validateErr }
func (f *fakeHandler) Exclusive() bool                  { return f.exclusive }
func (f *fakeHandler) DefaultMaxAttempts() int {
	if f.maxAttempts > 0 {
		return f.maxAttempts
	}
	return 3
}
func (f *fakeHandler) Execute(ctx context.Context, params json.RawMessage, h task.ExecHandle) (json.RawMessage, error) {
	f.runs.Add(1)
	if f.execFn != nil {
		return f.execFn(ctx, params, h)
	}
	return []byte(`{"ok":true}`), nil
}

// setup 每测试独立 db + 调度器（手动 Tick，保证确定性）。
func setup(t *testing.T, cfg task.SchedulerConfig) *task.Scheduler {
	t.Helper()
	dir := t.TempDir()
	if err := db.Init(filepath.Join(dir, "test.db")); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if cfg.Interval <= 0 {
		cfg.Interval = 10 * time.Millisecond
	}
	task.ResetRegistryForTest()
	s := task.NewScheduler(cfg)
	task.SetDefaultScheduler(s)
	s.Start() // 循环自动 tick；测试内的手动 Tick 与之并发安全（mu 串行化）
	t.Cleanup(func() { s.Stop(); task.ResetDefaultForTest() })
	return s
}

// waitForState 轮询等待任务到达目标状态。
func waitForState(t *testing.T, id, want string, timeout time.Duration) *db.NodeTask {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		tsk, err := db.GetNodeTask(id)
		if err != nil {
			t.Fatalf("get task: %v", err)
		}
		if tsk != nil && tsk.State == want {
			return tsk
		}
		time.Sleep(2 * time.Millisecond)
	}
	tsk, _ := db.GetNodeTask(id)
	state := "<nil>"
	if tsk != nil {
		state = tsk.State + " err=" + tsk.LastError
	}
	t.Fatalf("task %s 未在 %v 内到达 %s（现 %s）", id, timeout, want, state)
	return nil
}

// tickUntil 调用 Tick 直到条件成立或超时（跨节点依赖/退避场景使用）。
func tickUntil(t *testing.T, s *task.Scheduler, cond func() bool, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := s.Tick(); err != nil {
			t.Fatalf("tick: %v", err)
		}
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("条件未在 %v 内成立", timeout)
}

func mustCreate(t *testing.T, s *task.Scheduler, req task.CreateRequest) (*db.NodeTask, bool) {
	t.Helper()
	tsk, created, err := s.CreateTask(req)
	if err != nil {
		t.Fatalf("create %s: %v", req.Type, err)
	}
	return tsk, created
}

// ---- T1 创建与校验 ----

func TestT1CreateValidation(t *testing.T) {
	s := setup(t, task.SchedulerConfig{})
	task.MustRegister(&fakeHandler{typ: "ok"})

	// 未知类型拒绝
	if _, _, err := s.CreateTask(task.CreateRequest{Type: "nope"}); err == nil {
		t.Fatal("未知类型应被拒绝")
	}
	// 参数校验失败拒绝
	task.MustRegister(&fakeHandler{typ: "v", validateErr: errors.New("bad params")})
	if _, _, err := s.CreateTask(task.CreateRequest{Type: "v"}); err == nil {
		t.Fatal("参数校验失败应被拒绝")
	}
	// 依赖引用格式非法拒绝
	if _, _, err := s.CreateTask(task.CreateRequest{Type: "ok", DependsOn: []string{"/"}}); err == nil {
		t.Fatal("坏依赖格式应被拒绝")
	}
	// 正常创建 → scheduled + 幂等索引
	tsk, created := mustCreate(t, s, task.CreateRequest{Type: "ok", Params: []byte(`{"a":1}`)})
	if !created || tsk.State != task.StateScheduled {
		t.Fatalf("created=%v state=%s", created, tsk.State)
	}
	if _, err := db.GetNodeTaskByIdem(tsk.IdempotencyKey); err != nil || tsk.IdempotencyKey == "" {
		t.Fatalf("幂等键缺失: %v", err)
	}
	// 同参数重复创建 → 返回既有任务，不新建
	tsk2, created2 := mustCreate(t, s, task.CreateRequest{Type: "ok", Params: []byte(`{"a":1}`)})
	if created2 || tsk2.ID != tsk.ID {
		t.Fatalf("重复投递应去重: created=%v id=%s/%s", created2, tsk2.ID, tsk.ID)
	}
}

func TestT1DepChainCreation(t *testing.T) {
	// create-only 模型下依赖图结构性无环（只指向已存在任务）；链式创建应全部成功，
	// 缺失依赖在运行期按失败级联（T3 覆盖）。
	s := setup(t, task.SchedulerConfig{})
	task.MustRegister(&fakeHandler{typ: "ok"})
	a, _ := mustCreate(t, s, task.CreateRequest{Type: "ok"})
	b, _ := mustCreate(t, s, task.CreateRequest{Type: "ok", DependsOn: []string{a.ID}})
	if _, _, err := s.CreateTask(task.CreateRequest{Type: "ok", DependsOn: []string{b.ID}}); err != nil {
		t.Fatalf("c 创建: %v", err)
	}
	if b.State != task.StateScheduled || a.State != task.StateScheduled {
		t.Fatalf("创建后应为 scheduled: a=%s b=%s", a.State, b.State)
	}
}

// ---- T2 启动与依赖满足 ----

func TestT2ImmediateAndDepChain(t *testing.T) {
	s := setup(t, task.SchedulerConfig{})
	var aID atomic.Value
	a := &fakeHandler{typ: "a", execFn: func(ctx context.Context, p json.RawMessage, h task.ExecHandle) (json.RawMessage, error) {
		return []byte(`{"step":"a"}`), nil
	}}
	b := &fakeHandler{typ: "b", execFn: func(ctx context.Context, p json.RawMessage, h task.ExecHandle) (json.RawMessage, error) {
		id := aID.Load().(string)
		d, _ := db.GetNodeTask(id)
		if d == nil || d.State != task.StateSucceeded {
			return nil, errors.New("依赖 a 尚未成功")
		}
		return []byte(`{"step":"b"}`), nil
	}}
	task.MustRegister(a)
	task.MustRegister(b)

	ta, _ := mustCreate(t, s, task.CreateRequest{Type: "a"})
	aID.Store(ta.ID)
	tb, _ := mustCreate(t, s, task.CreateRequest{Type: "b", DependsOn: []string{ta.ID}})

	ga := waitForState(t, ta.ID, task.StateSucceeded, 2*time.Second)
	waitForState(t, tb.ID, task.StateSucceeded, 2*time.Second)
	if string(ga.Result) != `{"step":"a"}` {
		t.Fatalf("a result: %s", ga.Result)
	}
}

func TestT2NotBeforeGate(t *testing.T) {
	s := setup(t, task.SchedulerConfig{})
	task.MustRegister(&fakeHandler{typ: "ok"})
	// 门禁窗口给足 2s，避免机器负载抖动跨过边界造成偶发。
	tsk, _ := mustCreate(t, s, task.CreateRequest{Type: "ok", NotBefore: time.Now().Add(2 * time.Second)})
	_ = s.Tick()
	if got, _ := db.GetNodeTask(tsk.ID); got.State != task.StateScheduled {
		t.Fatalf("未到时应保持 scheduled，现 %s", got.State)
	}
	// 到期即启动：把 NotBefore 拨到过去（确定性，不靠睡眠）。
	got, _ := db.GetNodeTask(tsk.ID)
	got.NotBefore = time.Now().Add(-time.Second)
	if err := db.PutNodeTask(got); err != nil {
		t.Fatal(err)
	}
	waitForState(t, tsk.ID, task.StateSucceeded, 2*time.Second)
}

// ---- T3 依赖失败级联 ----

func TestT3CascadeSkip(t *testing.T) {
	s := setup(t, task.SchedulerConfig{})
	boom := &fakeHandler{typ: "boom", maxAttempts: 1, execFn: func(ctx context.Context, p json.RawMessage, h task.ExecHandle) (json.RawMessage, error) {
		return nil, errors.New("boom")
	}}
	task.MustRegister(boom)
	task.MustRegister(&fakeHandler{typ: "down"})

	ta, _ := mustCreate(t, s, task.CreateRequest{Type: "boom"})
	tb, _ := mustCreate(t, s, task.CreateRequest{Type: "down", DependsOn: []string{ta.ID}})
	tc, _ := mustCreate(t, s, task.CreateRequest{Type: "down", DependsOn: []string{tb.ID}})

	gb := waitForState(t, ta.ID, task.StateFailed, 2*time.Second)
	gb2 := waitForState(t, tb.ID, task.StateSkipped, 2*time.Second)
	gb3 := waitForState(t, tc.ID, task.StateSkipped, 2*time.Second)
	_ = gb
	if gb2.LastError == "" || gb3.LastError == "" {
		t.Fatalf("级联原因缺失: %q / %q", gb2.LastError, gb3.LastError)
	}
}

// ---- T4 等待：依赖 pending / 对端不可达 ----

func TestT4PeerUnreachableStays(t *testing.T) {
	s := setup(t, task.SchedulerConfig{
		PeerTaskState: func(nodeID, taskID string) (string, error) {
			return "", errors.New("peer unreachable") // 通信失败不级联
		},
	})
	task.MustRegister(&fakeHandler{typ: "down"})
	tsk, _ := mustCreate(t, s, task.CreateRequest{Type: "down", DependsOn: []string{"remote-node/remote-task"}})

	for i := 0; i < 3; i++ {
		_ = s.Tick()
	}
	got, _ := db.GetNodeTask(tsk.ID)
	if got.State != task.StateScheduled {
		t.Fatalf("对端不可达应原地等待 scheduled，现 %s", got.State)
	}
	// 对端恢复为 succeeded → 依赖满足 → 执行
}

func TestT4PeerRecoversThenRuns(t *testing.T) {
	var state atomic.Value
	state.Store(task.StateRunning)
	s := setup(t, task.SchedulerConfig{
		PeerTaskState: func(nodeID, taskID string) (string, error) {
			return state.Load().(string), nil
		},
	})
	task.MustRegister(&fakeHandler{typ: "down"})
	tsk, _ := mustCreate(t, s, task.CreateRequest{Type: "down", DependsOn: []string{"remote/rtask"}})

	_ = s.Tick()
	if got, _ := db.GetNodeTask(tsk.ID); got.State != task.StateScheduled {
		t.Fatalf("依赖 running 应等待，现 %s", got.State)
	}
	state.Store(task.StateSucceeded)
	waitForState(t, tsk.ID, task.StateSucceeded, 2*time.Second)
}

// ---- T5 取消 scheduled ----

func TestT5CancelScheduled(t *testing.T) {
	s := setup(t, task.SchedulerConfig{})
	task.MustRegister(&fakeHandler{typ: "ok"})
	tsk, _ := mustCreate(t, s, task.CreateRequest{Type: "ok"})
	if err := s.CancelTask(tsk.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	waitForState(t, tsk.ID, task.StateCancelled, 1*time.Second)
	if err := s.CancelTask(tsk.ID); err == nil {
		t.Fatal("终态再取消应报错")
	}
}

// ---- T6 成功 ----

func TestT6Success(t *testing.T) {
	s := setup(t, task.SchedulerConfig{})
	task.MustRegister(&fakeHandler{typ: "ok"})
	tsk, _ := mustCreate(t, s, task.CreateRequest{Type: "ok"})
	got := waitForState(t, tsk.ID, task.StateSucceeded, 2*time.Second)
	if got.FinishedAt.IsZero() {
		t.Fatal("终态应有 FinishedAt")
	}
}

// ---- T7/T8 重试与终态失败 ----

func TestT7RetryBackoffThenT8Fail(t *testing.T) {
	s := setup(t, task.SchedulerConfig{})
	h := &fakeHandler{typ: "flaky", maxAttempts: 2, execFn: func(ctx context.Context, p json.RawMessage, h task.ExecHandle) (json.RawMessage, error) {
		return nil, errors.New("always fails")
	}}
	task.MustRegister(h)
	tsk, _ := mustCreate(t, s, task.CreateRequest{Type: "flaky"})

	// 第一次执行失败 → attempts=1 < max=2 → scheduled + 退避
	tickUntil(t, s, func() bool {
		got, _ := db.GetNodeTask(tsk.ID)
		return got.State == task.StateScheduled && got.Attempts == 1 && got.NextRetryAt.After(time.Now())
	}, 2*time.Second)
	// handler 不会被退避挡住之外的原因立即重跑
	if h.runs.Load() != 1 {
		t.Fatalf("退避期内不应重跑，runs=%d", h.runs.Load())
	}
	// 人为把退避时间拨到过去 → 第二次失败 → attempts=2 == max → failed
	got, _ := db.GetNodeTask(tsk.ID)
	got.NextRetryAt = time.Now().Add(-time.Second)
	if err := db.PutNodeTask(got); err != nil {
		t.Fatal(err)
	}
	tickUntil(t, s, func() bool {
		g, _ := db.GetNodeTask(tsk.ID)
		return g.State == task.StateFailed
	}, 2*time.Second)
	if h.runs.Load() != 2 {
		t.Fatalf("总执行次数应为 2，现 %d", h.runs.Load())
	}
}

// ---- T9 取消 running（可中断边界） ----

func TestT9CancelRunning(t *testing.T) {
	s := setup(t, task.SchedulerConfig{})
	startedCh := make(chan struct{})
	h := &fakeHandler{typ: "slow", execFn: func(ctx context.Context, p json.RawMessage, h task.ExecHandle) (json.RawMessage, error) {
		close(startedCh)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	task.MustRegister(h)
	tsk, _ := mustCreate(t, s, task.CreateRequest{Type: "slow"})
	_ = s.Tick() // 启动执行

	<-startedCh // 已 running
	if err := s.CancelTask(tsk.ID); err != nil {
		t.Fatalf("cancel running: %v", err)
	}
	waitForState(t, tsk.ID, task.StateCancelled, 2*time.Second)
	if !h.cancelSeen.Load() && h.runs.Load() != 1 {
		t.Fatalf("handler 执行次数异常: %d", h.runs.Load())
	}
}

// ---- T10/T11 重启扫描 ----

func TestT10T11StartupScan(t *testing.T) {
	s := setup(t, task.SchedulerConfig{})
	task.MustRegister(&fakeHandler{typ: "ok"})

	// 模拟重启遗留：一个 running（attempts=1<3）应重新入队；一个 running（attempts=3=max）应 failed。
	r1 := &db.NodeTask{ID: task.NewTaskID(), IdempotencyKey: "k1", Type: "ok", State: task.StateRunning, Attempts: 1, MaxAttempts: 3, CreatedAt: time.Now()}
	r2 := &db.NodeTask{ID: task.NewTaskID(), IdempotencyKey: "k2", Type: "ok", State: task.StateRunning, Attempts: 3, MaxAttempts: 3, CreatedAt: time.Now()}
	if err := db.PutNodeTask(r1); err != nil {
		t.Fatal(err)
	}
	if err := db.PutNodeTask(r2); err != nil {
		t.Fatal(err)
	}

	if err := s.ScanInterrupted(); err != nil {
		t.Fatalf("scan: %v", err)
	}

	g1, _ := db.GetNodeTask(r1.ID)
	if g1.State != task.StateScheduled || g1.Attempts != 2 {
		t.Fatalf("T10: 应重新入队 attempts=2，现 %s/%d", g1.State, g1.Attempts)
	}
	// r2: attempts 3+1=4 >= 3 → failed
	g2, _ := db.GetNodeTask(r2.ID)
	if g2.State != task.StateFailed || g2.LastError != "interrupted by restart" {
		t.Fatalf("T11: 应 failed(interrupted)，现 %s/%q", g2.State, g2.LastError)
	}
	// 扫描后 r1 会被正常执行成功（幂等重跑）
	waitForState(t, r1.ID, task.StateSucceeded, 6*time.Second) // 扫描重排队有短退避
}

// ---- T12 已提交拒绝取消 ----

func TestT12CancelAfterCommitRefused(t *testing.T) {
	s := setup(t, task.SchedulerConfig{})
	committedCh := make(chan struct{})
	var once sync.Once
	h := &fakeHandler{typ: "commit", execFn: func(ctx context.Context, p json.RawMessage, h task.ExecHandle) (json.RawMessage, error) {
		h.MarkCommitted()
		once.Do(func() { close(committedCh) })
		time.Sleep(300 * time.Millisecond) // 留出取消窗口
		return []byte(`{}`), nil
	}}
	task.MustRegister(h)
	tsk, _ := mustCreate(t, s, task.CreateRequest{Type: "commit"})
	_ = s.Tick() // 启动执行

	<-committedCh // 已 MarkCommitted
	if err := s.CancelTask(tsk.ID); err == nil {
		t.Fatal("已提交任务取消应被拒绝")
	}
	waitForState(t, tsk.ID, task.StateSucceeded, 2*time.Second) // 走完当前阶段
}

// ---- T13 失败重投重新武装 ----

func TestT13ReArmOnSameKey(t *testing.T) {
	s := setup(t, task.SchedulerConfig{})
	var failMode atomic.Bool
	failMode.Store(true)
	h := &fakeHandler{typ: "rearm", maxAttempts: 1, execFn: func(ctx context.Context, p json.RawMessage, h task.ExecHandle) (json.RawMessage, error) {
		if failMode.Load() {
			return nil, errors.New("failing")
		}
		return []byte(`{}`), nil
	}}
	task.MustRegister(h)
	key := "rearm-key-1"
	tsk, _ := mustCreate(t, s, task.CreateRequest{Type: "rearm", IdempotencyKey: key})
	waitForState(t, tsk.ID, task.StateFailed, 2*time.Second)

	failMode.Store(false)
	tsk2, created := mustCreate(t, s, task.CreateRequest{Type: "rearm", IdempotencyKey: key})
	if !created || tsk2.ID != tsk.ID {
		t.Fatalf("重投应重新武装原任务: created=%v id=%s/%s", created, tsk2.ID, tsk.ID)
	}
	if tsk2.State != task.StateScheduled || tsk2.Attempts != 0 {
		t.Fatalf("重新武装后应 scheduled attempts=0，现 %s/%d", tsk2.State, tsk2.Attempts)
	}
	waitForState(t, tsk.ID, task.StateSucceeded, 2*time.Second)
}

// ---- T14 保留策略 ----

func TestT14Retention(t *testing.T) {
	s := setup(t, task.SchedulerConfig{RetentionKeep: 2, RetentionTTL: time.Hour})
	task.MustRegister(&fakeHandler{typ: "ok"})
	for i := 0; i < 4; i++ {
		tsk, _ := mustCreate(t, s, task.CreateRequest{Type: "ok", IdempotencyKey: time.Now().String() + string(rune('a'+i))})
		waitForState(t, tsk.ID, task.StateSucceeded, 2*time.Second)
	}
	tickUntil(t, s, func() bool {
		all, _ := db.ListNodeTasks(nil)
		return len(all) <= 2
	}, 2*time.Second)
}

// ---- 独占调度 ----

func TestExclusiveGating(t *testing.T) {
	s := setup(t, task.SchedulerConfig{})
	release := make(chan struct{})
	excl := &fakeHandler{typ: "excl", exclusive: true, execFn: func(ctx context.Context, p json.RawMessage, h task.ExecHandle) (json.RawMessage, error) {
		<-release
		return []byte(`{}`), nil
	}}
	task.MustRegister(excl)
	task.MustRegister(&fakeHandler{typ: "plain"})

	ta, _ := mustCreate(t, s, task.CreateRequest{Type: "excl"})
	tb, _ := mustCreate(t, s, task.CreateRequest{Type: "plain"})

	_ = s.Tick() // 启动 excl
	time.Sleep(20 * time.Millisecond)
	_ = s.Tick() // plain 应被独占门禁挡住
	if got, _ := db.GetNodeTask(tb.ID); got.State != task.StateScheduled {
		t.Fatalf("独占期内 plain 不应启动，现 %s", got.State)
	}
	close(release)
	waitForState(t, ta.ID, task.StateSucceeded, 2*time.Second)
	waitForState(t, tb.ID, task.StateSucceeded, 2*time.Second)
}

// ---- 跨节点依赖：格式与解析 ----

func TestDependencyRefParse(t *testing.T) {
	for _, c := range []struct {
		in      string
		node    string
		taskID  string
		wantErr bool
	}{
		{"abc", "", "abc", false},
		{"node1/task-1", "node1", "task-1", false},
		{"", "", "", true},
		{"/task-1", "", "", true},
		{"node1/", "", "", true},
	} {
		ref, err := task.ParseDependencyRef(c.in)
		if c.wantErr {
			if err == nil {
				t.Fatalf("%q 应报错", c.in)
			}
			continue
		}
		if err != nil || ref.Node != c.node || ref.TaskID != c.taskID {
			t.Fatalf("%q → %+v err=%v", c.in, ref, err)
		}
	}
}

package task

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"phaethon/db"
	"phaethon/util"
)

// Scheduler 节点任务调度器：单 goroutine tick 推进状态机；handler 在 goroutine 中执行。
// 权威状态在 db 任务表；本结构只做流转与并发治理。
type Scheduler struct {
	mu sync.Mutex // 串行化一切任务状态变更（tick / handler 完成 / 标记提交）

	interval      time.Duration
	peerTaskState func(nodeID, taskID string) (state string, err error) // 跨节点依赖查询；nil=不支持
	retentionTTL  time.Duration
	retentionKeep int

	stopCh   chan struct{}
	stopOnce sync.Once
	started  bool

	running map[string]*runningHandle // taskID → 运行中句柄
}

type runningHandle struct {
	cancel context.CancelFunc
}

// SchedulerConfig 调度器配置。
type SchedulerConfig struct {
	Interval      time.Duration                                         // tick 间隔，默认 10s
	PeerTaskState func(nodeID, taskID string) (state string, err error) // 跨节点依赖状态查询；nil=跨节点依赖永远等待
	RetentionTTL  time.Duration                                         // 终态任务保留时长，默认 7 天
	RetentionKeep int                                                   // 终态任务保留条数，默认 200
}

// DefaultScheduler 进程级单例（main 接线；控制台 API 经此投递）。
var (
	defaultMu       sync.RWMutex
	defaultSched    *Scheduler
	defaultSchedSet bool
)

// SetDefaultScheduler 安装进程级调度器（重复安装为编程错误）。
func SetDefaultScheduler(s *Scheduler) {
	defaultMu.Lock()
	defer defaultMu.Unlock()
	if defaultSchedSet {
		panic("task: 默认调度器重复安装")
	}
	defaultSched, defaultSchedSet = s, true
}

// Default 返回进程级调度器（未安装返回 nil）。
func Default() *Scheduler {
	defaultMu.RLock()
	defer defaultMu.RUnlock()
	return defaultSched
}

// NewScheduler 构造调度器。
func NewScheduler(cfg SchedulerConfig) *Scheduler {
	if cfg.Interval <= 0 {
		cfg.Interval = 10 * time.Second
	}
	if cfg.RetentionTTL <= 0 {
		cfg.RetentionTTL = 7 * 24 * time.Hour
	}
	if cfg.RetentionKeep <= 0 {
		cfg.RetentionKeep = 200
	}
	return &Scheduler{
		interval:      cfg.Interval,
		peerTaskState: cfg.PeerTaskState,
		retentionTTL:  cfg.RetentionTTL,
		retentionKeep: cfg.RetentionKeep,
		stopCh:        make(chan struct{}),
		running:       map[string]*runningHandle{},
	}
}

// Start 启动：先做重启扫描（T10/T11：running 任务失去执行者），再进入 tick 循环。
func (s *Scheduler) Start() {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return
	}
	s.started = true
	if err := s.scanInterruptedLocked(); err != nil {
		util.LogModuleError("task", "scheduler: 启动扫描失败: %v", err)
	}
	s.mu.Unlock()
	util.LogModuleInfo("task", "scheduler: started (interval=%s)", s.interval)
	go s.loop()
}

// ScanInterrupted 手动触发重启扫描（测试与运维工具用）。
func (s *Scheduler) ScanInterrupted() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.scanInterruptedLocked()
}

// ResetDefaultForTest 清除进程级调度器单例（仅测试用）。
func ResetDefaultForTest() {
	defaultMu.Lock()
	defaultSched, defaultSchedSet = nil, false
	defaultMu.Unlock()
}

// Stop 停止 tick 循环（不中断运行中的 handler；进程退出场景由整体退出治理）。
func (s *Scheduler) Stop() {
	s.stopOnce.Do(func() { close(s.stopCh) })
}

func (s *Scheduler) loop() {
	t := time.NewTicker(s.interval)
	defer t.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-t.C:
			if err := s.Tick(); err != nil {
				util.LogModuleError("task", "scheduler: tick 失败: %v", err)
			}
		}
	}
}

// scanInterruptedLocked 启动扫描：running 任务在进程重启后失去执行者（T10/T11）。
// 通用处理：attempts+1，未达上限 → 重新入队（handler 幂等重跑），达上限 → failed。
func (s *Scheduler) scanInterruptedLocked() error {
	tasks, err := db.ListNodeTasks(nil)
	if err != nil {
		return err
	}
	for _, t := range tasks {
		if t.State != StateRunning {
			continue
		}
		t.Attempts++
		if t.Attempts >= t.MaxAttempts {
			t.State = StateFailed
			t.LastError = "interrupted by restart"
			t.FinishedAt = time.Now()
		} else {
			t.State = StateScheduled
			t.NextRetryAt = time.Now().Add(5 * time.Second)
			t.LastError = "interrupted by restart, requeued"
		}
		if err := db.PutNodeTask(t); err != nil {
			return err
		}
		util.LogModuleInfo("task", "startup scan: task %s(%s) interrupted by restart → %s", t.ID, t.Type, t.State)
	}
	return nil
}

// Tick 单轮推进（暴露给测试；生产由 loop 调用）。
func (s *Scheduler) Tick() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tickLocked()
}

func (s *Scheduler) tickLocked() error {
	tasks, err := db.ListNodeTasks(nil)
	if err != nil {
		return err
	}
	now := time.Now()

	// 独占检查：任一运行中任务独占调度（activate 重启场景），本轮不启动新执行。
	// 动态维护：同一 tick 内刚启动的独占任务也要拦住本轮后续任务（快照会漏）。
	exclusive := false
	for _, t := range tasks {
		if t.State == StateRunning {
			if h, ok := Lookup(t.Type); ok && h.Exclusive() {
				exclusive = true
				break
			}
		}
	}

	// 待启动任务按创建时间排序，行为确定。
	var pending []*db.NodeTask
	for _, t := range tasks {
		if t.State == StateScheduled {
			pending = append(pending, t)
		}
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].CreatedAt.Before(pending[j].CreatedAt) })

	peerQueried := map[string]string{} // "node/task" → state（本轮去重缓存；err 不缓存）

	for _, t := range pending {
		// 取消标记兜底（cancel 与 tick 竞速时在调度器侧落地，T5）。
		if t.CancelFlag {
			t.State = StateCancelled
			t.FinishedAt = now
			_ = db.PutNodeTask(t)
			continue
		}
		if exclusive {
			continue
		}
		h, hOK := Lookup(t.Type)
		if !hOK {
			// 类型在运行期消失（不应发生）：直接终态，不阻塞后续任务。
			t.State = StateFailed
			t.LastError = fmt.Sprintf("类型 %q 未注册", t.Type)
			t.FinishedAt = now
			_ = db.PutNodeTask(t)
			continue
		}
		if h.Exclusive() {
			// 本任务启动后独占本轮调度：置位后再启动它，后续任务本轮不再启动。
			t.State = StateRunning
			t.Attempts++
			t.NextRetryAt = time.Time{}
			t.StartedAt = now
			if err := db.PutNodeTask(t); err != nil {
				return err
			}
			s.launchLocked(t)
			exclusive = true
			continue
		}
		if !t.NextRetryAt.IsZero() && t.NextRetryAt.After(now) {
			continue // T4：退避中
		}
		if !t.NotBefore.IsZero() && t.NotBefore.After(now) {
			continue // T4：未到时
		}
		// 依赖解析（T2/T3/T4）。
		satisfied, cascadeRef, cascadeState, err := s.evaluateDepsLocked(t, now, peerQueried)
		if err != nil {
			return err
		}
		if !satisfied {
			if cascadeRef != "" {
				t.State = StateSkipped
				t.LastError = fmt.Sprintf("依赖失败: %s (%s)", cascadeRef, cascadeState)
				t.FinishedAt = now
				_ = db.PutNodeTask(t)
				util.LogModuleInfo("task", "task %s(%s) skipped: %s", t.ID, t.Type, t.LastError)
			}
			continue // T4：原地等待
		}
		// T2：启动执行（非独占类型）。
		t.State = StateRunning
		t.Attempts++
		t.NextRetryAt = time.Time{}
		t.StartedAt = now
		if err := db.PutNodeTask(t); err != nil {
			return err
		}
		s.launchLocked(t)
	}

	return s.retainLocked(tasks, now)
}

// evaluateDepsLocked 解析依赖列表。
// 返回 (全部满足, 级联失败的依赖引用, 级联状态, err)。
func (s *Scheduler) evaluateDepsLocked(t *db.NodeTask, now time.Time, peerCache map[string]string) (bool, string, string, error) {
	for _, ref := range t.DependsOn {
		dep, err := ParseDependencyRef(ref)
		if err != nil {
			return false, ref, "invalid", nil // 格式坏 = 视为失败依赖，级联跳过
		}
		if dep.Node == "" {
			// 本节点依赖：本地任务表解析。缺失视为失败依赖（创建方配置错误）。
			d, err := db.GetNodeTask(dep.TaskID)
			if err != nil {
				return false, ref, "lookup-error", nil
			}
			if d == nil {
				return false, ref, "missing", nil
			}
			switch d.State {
			case StateSucceeded:
				continue
			case StateFailed, StateSkipped, StateCancelled:
				return false, ref, d.State, nil
			default:
				return false, "", "", nil // pending，原地等待
			}
		}
		// 跨节点依赖：经注入的查询函数（gVisor socket 控制台 API）。查询失败 = 对端
		// 不可达，按 pending 原地等待——通信失败不产生级联失败（T4）。
		key := dep.Node + "/" + dep.TaskID
		state, cached := peerCache[key]
		if !cached {
			if s.peerTaskState == nil {
				return false, "", "", nil // 未接线查询能力：永远等待
			}
			st, qerr := s.peerTaskState(dep.Node, dep.TaskID)
			if qerr != nil {
				return false, "", "", nil
			}
			state = st
			peerCache[key] = state
		}
		switch state {
		case StateSucceeded:
			continue
		case StateFailed, StateSkipped, StateCancelled:
			return false, ref, state, nil
		default:
			return false, "", "", nil
		}
	}
	return true, "", "", nil
}

// launchLocked 启动 handler goroutine（调用方已置 running 并落库）。
func (s *Scheduler) launchLocked(t *db.NodeTask) {
	h, ok := Lookup(t.Type)
	if !ok {
		t.State = StateFailed
		t.LastError = fmt.Sprintf("类型 %q 未注册（注册表在运行期被移除？）", t.Type)
		t.FinishedAt = time.Now()
		_ = db.PutNodeTask(t)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.running[t.ID] = &runningHandle{cancel: cancel}

	go func(task db.NodeTask, handler Handler, execCtx context.Context) {
		defer func() {
			if r := recover(); r != nil {
				util.LogModuleError("task", "task %s(%s) handler panic: %v", task.ID, task.Type, r)
				s.finish(task.ID, finishOutcome{err: fmt.Errorf("handler panic: %v", r)})
			}
		}()
		handle := &execHandle{taskID: task.ID, sched: s}
		result, err := handler.Execute(execCtx, task.Params, handle)
		s.finish(task.ID, finishOutcome{result: result, err: err, ctxErr: execCtx.Err()})
	}(*t, h, ctx)
}

// finishOutcome handler 返回结果。
type finishOutcome struct {
	result json.RawMessage
	err    error
	ctxErr error // ctx 取消状态（区分协作取消与普通失败）
}

// finish 收敛运行结果（T6/T7/T8/T9）。幂等：任务已非 running（被重启扫描接手）则跳过。
func (s *Scheduler) finish(taskID string, out finishOutcome) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rh, ok := s.running[taskID]; ok {
		rh.cancel()
		delete(s.running, taskID)
	}
	t, err := db.GetNodeTask(taskID)
	if err != nil || t == nil {
		return
	}
	if t.State != StateRunning {
		return // 已被其他路径收敛（重启扫描/取消），不动
	}
	now := time.Now()
	switch {
	case out.err == nil:
		// T6：成功。
		t.State = StateSucceeded
		t.Result = out.result
		t.Progress = "done"
		t.FinishedAt = now
	case errors.Is(out.ctxErr, context.Canceled) && t.CancelFlag:
		// T9：协作取消。
		t.State = StateCancelled
		t.LastError = "cancelled while running"
		t.FinishedAt = now
	default:
		// T7/T8：按重试上限收敛。
		if t.Attempts < t.MaxAttempts {
			t.State = StateScheduled
			t.NextRetryAt = now.Add(time.Duration(30*time.Second) << (t.Attempts - 1))
			t.LastError = out.err.Error()
		} else {
			t.State = StateFailed
			t.LastError = out.err.Error()
			t.FinishedAt = now
		}
	}
	_ = db.PutNodeTask(t)
}

// execHandle 运行期句柄实现。
type execHandle struct {
	taskID string
	sched  *Scheduler
}

func (h *execHandle) Report(progress string) {
	h.sched.mu.Lock()
	defer h.sched.mu.Unlock()
	t, err := db.GetNodeTask(h.taskID)
	if err != nil || t == nil || t.State != StateRunning {
		return
	}
	t.Progress = progress
	_ = db.PutNodeTask(t)
}

func (h *execHandle) MarkCommitted() {
	h.sched.mu.Lock()
	defer h.sched.mu.Unlock()
	t, err := db.GetNodeTask(h.taskID)
	if err != nil || t == nil || t.State != StateRunning {
		return
	}
	t.Committed = true
	_ = db.PutNodeTask(t)
	util.LogModuleInfo("task", "task %s committed (不再可取消)", h.taskID)
}

// ListTasks 全量任务列表（展示用）。
func (s *Scheduler) ListTasks() ([]*db.NodeTask, error) {
	return db.ListNodeTasks(nil)
}

// GetTask 按 ID 读取任务（展示用）。
func (s *Scheduler) GetTask(id string) (*db.NodeTask, error) {
	return db.GetNodeTask(id)
}

// CreateTask 创建任务（T1 + T13 幂等重投）。返回 (任务, 是否新建)。
func (s *Scheduler) CreateTask(req CreateRequest) (*db.NodeTask, bool, error) {
	h, ok := Lookup(req.Type)
	if !ok {
		return nil, false, fmt.Errorf("未知任务类型 %q（已注册: %s）", req.Type, strings.Join(Types(), ","))
	}
	if err := h.Validate(req.Params); err != nil {
		return nil, false, fmt.Errorf("参数校验失败: %w", err)
	}
	for _, ref := range req.DependsOn {
		if _, err := ParseDependencyRef(ref); err != nil {
			return nil, false, err
		}
	}
	// 幂等键：显式优先，否则 type+规范化 params 派生。
	key := req.IdempotencyKey
	if key == "" {
		key = deriveIdempotencyKey(req.Type, req.Params)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if existing, err := db.GetNodeTaskByIdem(key); err == nil && existing != nil {
		if existing.State == StateFailed || existing.State == StateSkipped {
			// T13：重新武装。
			existing.State = StateScheduled
			existing.Attempts = 0
			existing.NextRetryAt = time.Time{}
			existing.LastError = ""
			existing.FinishedAt = time.Time{}
			existing.CancelFlag = false
			if err := db.PutNodeTask(existing); err != nil {
				return nil, false, err
			}
			return existing, true, nil
		}
		return existing, false, nil // 在途/成功/已取消：无副作用返回现状
	}

	// 依赖环无需检测：create-only 模型下依赖图只指向已存在的任务（时间上朝后），
	// 新任务尚无 ID 不可能被引用——结构性无环。缺失依赖在运行期按失败级联（T3）。

	maxAttempts := req.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = h.DefaultMaxAttempts()
	}
	t := NewTask(CreateRequest{
		Type: req.Type, Params: req.Params, NotBefore: req.NotBefore,
		DependsOn: req.DependsOn, Group: req.Group, MaxAttempts: maxAttempts,
	}, key)
	if err := db.PutNodeTask(t); err != nil {
		return nil, false, err
	}
	if err := db.PutNodeTaskIdem(key, t.ID); err != nil {
		return nil, false, err
	}
	util.LogModuleInfo("task", "task %s(%s) created group=%q deps=%v", t.ID, t.Type, t.Group, t.DependsOn)
	return t, true, nil
}

// CancelTask 取消（T5 scheduled 直接取消；T9 running 置标记并断 ctx；T12 已提交拒绝）。
func (s *Scheduler) CancelTask(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, err := db.GetNodeTask(id)
	if err != nil {
		return err
	}
	if t == nil {
		return fmt.Errorf("任务不存在: %s", id)
	}
	if Terminal(t.State) {
		return fmt.Errorf("任务已是终态 %s，无法取消", t.State)
	}
	if t.State == StateRunning && t.Committed {
		return fmt.Errorf("任务已提交（不可中断点之后），无法取消")
	}
	t.CancelFlag = true
	if t.State == StateScheduled {
		t.State = StateCancelled
		t.LastError = "cancelled while scheduled"
		t.FinishedAt = time.Now()
	}
	if err := db.PutNodeTask(t); err != nil {
		return err
	}
	if rh, ok := s.running[id]; ok {
		rh.cancel() // T9：handler 在可中断边界感知并返回
	}
	util.LogModuleInfo("task", "task %s cancel requested (state=%s)", id, t.State)
	return nil
}

// deriveIdempotencyKey type+规范化 params 派生幂等键（未显式指定时防重复投递）。
func deriveIdempotencyKey(taskType string, params json.RawMessage) string {
	canonical := strings.TrimSpace(string(params))
	if json.Valid([]byte(canonical)) {
		var normalized interface{}
		if json.Unmarshal([]byte(canonical), &normalized) == nil {
			if b, err := json.Marshal(normalized); err == nil {
				canonical = string(b)
			}
		}
	}
	sum := sha256.Sum256([]byte(taskType + "|" + canonical))
	return taskType + "-" + hex.EncodeToString(sum[:8])
}

// retainLocked 保留策略（T14）：终态任务超 TTL 删除；总量超上限删最老。
func (s *Scheduler) retainLocked(all []*db.NodeTask, now time.Time) error {
	var terminal []*db.NodeTask
	for _, t := range all {
		if Terminal(t.State) && !t.FinishedAt.IsZero() {
			terminal = append(terminal, t)
		}
	}
	sort.Slice(terminal, func(i, j int) bool { return terminal[i].FinishedAt.Before(terminal[j].FinishedAt) })
	for _, t := range terminal {
		if now.Sub(t.FinishedAt) > s.retentionTTL {
			if err := db.DeleteNodeTask(t.ID); err != nil {
				return err
			}
		}
	}
	if excess := len(terminal) - s.retentionKeep; excess > 0 {
		for _, t := range terminal[:excess] {
			if err := db.DeleteNodeTask(t.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// CountByState 统计指定状态的任务数（诊断快照用）。
func (s *Scheduler) CountByState(state string) int {
	tasks, err := s.ListTasks()
	if err != nil {
		return -1
	}
	n := 0
	for _, t := range tasks {
		if t.State == state {
			n++
		}
	}
	return n
}

package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"phaethon/db"
	"phaethon/task"
)

// B 方案（任务编排承载）语义锁定测试：
// 波次 = 跨节点依赖编码；协调器只持内存 op 视图；retry = 重新建任务。

type fakeBatchRelay struct {
	mu      sync.Mutex
	nextID  int
	created map[string][]task.CreateRequest // target → 建任务请求（按序）
	ids     map[string][]string             // target → 返回的任务 ID（按序）
	failOn  map[string]error                // target → 建任务失败
	states  map[string]string               // taskID → 任务状态
	errs    map[string]string               // taskID → last_error
}

func newFakeBatchRelay() *fakeBatchRelay {
	return &fakeBatchRelay{
		created: map[string][]task.CreateRequest{},
		ids:     map[string][]string{},
		failOn:  map[string]error{},
		states:  map[string]string{},
		errs:    map[string]string{},
	}
}

func (f *fakeBatchRelay) create(target string, req task.CreateRequest) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.failOn[target]; ok {
		return "", err
	}
	f.nextID++
	id := fmt.Sprintf("task-%03d", f.nextID)
	f.created[target] = append(f.created[target], req)
	f.ids[target] = append(f.ids[target], id)
	if _, ok := f.states[id]; !ok {
		f.states[id] = task.StateRunning
	}
	return id, nil
}

func (f *fakeBatchRelay) state(node, taskID string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st, ok := f.states[taskID]
	if !ok {
		return "", "", fmt.Errorf("task %s not found", taskID)
	}
	return st, f.errs[taskID], nil
}

func batchTestServer(f *fakeBatchRelay) *AdminServer {
	return &AdminServer{batchRelayCreate: f.create, batchRelayState: f.state}
}

func batchPost(t *testing.T, h http.HandlerFunc, path string, body interface{}) *httptest.ResponseRecorder {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

func batchGet(t *testing.T, h http.HandlerFunc, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

func batchInitDB(t *testing.T) {
	t.Helper()
	if err := db.Init(filepath.Join(t.TempDir(), "batch-task-test.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
}

func TestBatchActivateWaveDependencyWiring(t *testing.T) {
	batchInitDB(t)
	f := newFakeBatchRelay()
	s := batchTestServer(f)

	rec := batchPost(t, s.apiBatchActivate, "/api/batch/activate",
		map[string]interface{}{"version": "v9", "waves": [][]string{{"a", "b"}, {"c"}}})
	if rec.Code != http.StatusOK {
		t.Fatalf("activate: status %d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)

	op := lookupBatchOp(resp.ID)
	if op == nil {
		t.Fatal("op 未登记")
	}
	idA := f.ids["a"][0]
	idB := f.ids["b"][0]

	// 波 1：无依赖，幂等键含 op ID
	for _, node := range []string{"a", "b"} {
		req := f.created[node][0]
		if len(req.DependsOn) != 0 {
			t.Fatalf("波1 %s 不应有依赖: %v", node, req.DependsOn)
		}
		if !strings.Contains(req.IdempotencyKey, resp.ID) || !strings.Contains(req.IdempotencyKey, node) {
			t.Fatalf("波1 %s 幂等键异常: %q", node, req.IdempotencyKey)
		}
	}
	// 波 2：跨节点依赖 = 波 1 全部任务的 nodeID/taskID 引用
	reqC := f.created["c"][0]
	deps := map[string]bool{}
	for _, d := range reqC.DependsOn {
		deps[d] = true
	}
	if len(deps) != 2 || !deps["a/"+idA] || !deps["b/"+idB] {
		t.Fatalf("波2 依赖错误: %v (期望 a/%s b/%s)", reqC.DependsOn, idA, idB)
	}
	// 参数携带版本
	if !strings.Contains(string(reqC.Params), "v9") {
		t.Fatalf("activate 任务参数缺版本: %s", reqC.Params)
	}
}

func TestBatchPullCreatesPerNodeTasks(t *testing.T) {
	batchInitDB(t)
	f := newFakeBatchRelay()
	s := batchTestServer(f)

	rec := batchPost(t, s.apiBatchPull, "/api/batch/pull",
		map[string]interface{}{"version": "v9", "source": "mb", "targets": []string{"a", "b"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("pull: status %d body=%s", rec.Code, rec.Body.String())
	}
	for _, node := range []string{"a", "b"} {
		if len(f.created[node]) != 1 {
			t.Fatalf("节点 %s 应恰好 1 个任务", node)
		}
		req := f.created[node][0]
		if req.Type != "pull" {
			t.Fatalf("任务类型错误: %s", req.Type)
		}
		if !strings.Contains(string(req.Params), "v9") || !strings.Contains(string(req.Params), "mb") {
			t.Fatalf("pull 参数缺 version/source: %s", req.Params)
		}
	}
	if f.created["a"][0].IdempotencyKey == f.created["b"][0].IdempotencyKey {
		t.Fatal("各节点幂等键应不同")
	}
}

func TestBatchTaskStateViewAndPhase(t *testing.T) {
	cases := []struct {
		kind, taskState, lastErr, wantState string
	}{
		{"pull", task.StateScheduled, "", "pending"},
		{"pull", task.StateRunning, "", "pulling"},
		{"pull", task.StateSucceeded, "", "pulled"},
		{"activate", task.StateScheduled, "", "pending"},
		{"activate", task.StateRunning, "", "activating"},
		{"activate", task.StateSucceeded, "", "done"},
		{"activate", task.StateFailed, "升级请求已提交\n细节", "failed"},
		{"activate", task.StateSkipped, "", "skipped"},
		{"activate", task.StateCancelled, "", "failed"},
	}
	for _, c := range cases {
		st, _ := batchTaskStateView(c.kind, c.taskState, c.lastErr)
		if st != c.wantState {
			t.Fatalf("batchTaskStateView(%s,%s)=%s want %s", c.kind, c.taskState, st, c.wantState)
		}
	}
	if _, reason := batchTaskStateView("activate", task.StateFailed, "升级请求已提交\n细节"); reason != "升级请求已提交" {
		t.Fatalf("reason 应取首行: %q", reason)
	}

	op := &batchOp{Kind: "activate", Targets: []*batchTargetState{
		{Node: "a", State: "done"}, {Node: "b", State: "failed"},
	}}
	if got := op.derivePhase(); got != "partial" {
		t.Fatalf("有失败应 partial: %s", got)
	}
	op.Targets[1].State = "pending"
	if got := op.derivePhase(); got != "activating" {
		t.Fatalf("进行中应 activating: %s", got)
	}
	op.Targets[1].State = "done"
	if got := op.derivePhase(); got != "done" {
		t.Fatalf("全收敛应 done: %s", got)
	}
}

func TestBatchRetryRecreatesFailedTargets(t *testing.T) {
	batchInitDB(t)
	f := newFakeBatchRelay()
	f.failOn["b"] = errors.New("node down")
	s := batchTestServer(f)

	rec := batchPost(t, s.apiBatchPull, "/api/batch/pull",
		map[string]interface{}{"version": "v9", "source": "mb", "targets": []string{"a", "b"}})
	var resp struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)

	// b 建任务失败 → failed；a 任务 running → pulling
	// (重试键含 -r1，b 重新建任务成功)
	f.mu.Lock()
	delete(f.failOn, "b") // 模拟故障恢复
	f.mu.Unlock()
	rec = batchPost(t, func(w http.ResponseWriter, r *http.Request) { s.apiBatchItem(w, r) },
		"/api/batch/"+resp.ID+"/retry", map[string]interface{}{"targets": []string{"b"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("retry: status %d body=%s", rec.Code, rec.Body.String())
	}
	if len(f.created["b"]) != 1 {
		t.Fatalf("b 应重建成任务: %d", len(f.created["b"]))
	}
	if !strings.Contains(f.created["b"][0].IdempotencyKey, "-r1") {
		t.Fatalf("重试幂等键应含 -r1: %q", f.created["b"][0].IdempotencyKey)
	}

	// 成功中的节点不可重试
	rec = batchPost(t, func(w http.ResponseWriter, r *http.Request) { s.apiBatchItem(w, r) },
		"/api/batch/"+resp.ID+"/retry", map[string]interface{}{"targets": []string{"a"}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("对未失败节点重试应 400: %d", rec.Code)
	}
}

func TestBatchOpGoneAfterRestart(t *testing.T) {
	batchInitDB(t)
	s := &AdminServer{}
	rec := batchGet(t, func(w http.ResponseWriter, r *http.Request) { s.apiBatchItem(w, r) },
		"/api/batch/op-nonexistent")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("未知 op 应 404: %d", rec.Code)
	}
}

func TestBatchOpRegistryCap(t *testing.T) {
	for i := 0; i < batchOpKeep+5; i++ {
		registerBatchOp(&batchOp{ID: fmt.Sprintf("op-%05d", i)})
	}
	batchOpsMu.Lock()
	n := len(batchOps)
	_, oldestGone := batchOps["op-00000"]
	batchOpsMu.Unlock()
	if n > batchOpKeep {
		t.Fatalf("op 视图应按上限裁剪: %d > %d", n, batchOpKeep)
	}
	if oldestGone {
		t.Fatal("最旧 op 应被裁剪")
	}
}

package admin

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"phaethon/db"
	"phaethon/task"
)

// newTaskAPITestEnv 独立 db + 调度器 + AdminServer（仅 API 测试用）。
func newTaskAPITestEnv(t *testing.T) (*AdminServer, *task.Scheduler, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	if err := db.Init(filepath.Join(dir, "test.db")); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	task.ResetRegistryForTest()
	if err := task.Register(&TaskPullHandler{deps: TaskDeps{
		PullFromPeer: func(source, version string) (string, error) { return "pkg-x", nil },
		LocalVersion: func() string { return "v0" },
		FindLocalPackage: func(version string) (*db.PackageMeta, string, error) {
			return nil, "", errorsNew("no package")
		},
		WriteUpgradeRequest: func(version, packageID string) error { return nil },
		VerifyPackage:       func(pkgPath string) error { return nil },
	}}); err != nil {
		t.Fatal(err)
	}
	if err := task.Register(&TaskActivateHandler{deps: TaskDeps{
		PullFromPeer: func(source, version string) (string, error) { return "pkg-x", nil },
		LocalVersion: func() string { return "v0" },
		FindLocalPackage: func(version string) (*db.PackageMeta, string, error) {
			return nil, "", errorsNew("no package")
		},
		WriteUpgradeRequest: func(version, packageID string) error { return nil },
		VerifyPackage:       func(pkgPath string) error { return nil },
	}}); err != nil {
		t.Fatal(err)
	}
	s := task.NewScheduler(task.SchedulerConfig{Interval: 10 * time.Millisecond})
	task.SetDefaultScheduler(s)
	s.Start()
	t.Cleanup(func() { s.Stop(); task.ResetDefaultForTest() })

	srv := &AdminServer{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 极简路由镜像（仅覆盖被测路径）
		switch {
		case r.URL.Path == "/api/tasks":
			srv.apiTasks(w, r)
		case r.URL.Path == "/api/tasks/network":
			srv.apiTasksNetwork(w, r)
		case r.URL.Path == "/api/tasks/batch":
			if sched := task.Default(); sched == nil {
				http.Error(w, "scheduler not started", 503)
				return
			}
			srv.apiTasksBatch(w, r, task.Default())
		case len(r.URL.Path) > len("/api/tasks/"):
			srv.apiTaskItem(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	return srv, s, ts
}

func errorsNew(s string) error { return &taskAPIError{s} }

type taskAPIError struct{ msg string }

func (e *taskAPIError) Error() string { return e.msg }

func TestTasksAPI_CreateListCancel(t *testing.T) {
	_, sched, ts := newTaskAPITestEnv(t)

	// 创建（pull 会立即执行成功）
	resp, err := http.Post(ts.URL+"/api/tasks", "application/json",
		bytes.NewBufferString(`{"type":"pull","params":{"version":"v1","source":"mb"},"group":"test-run"}`))
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("create status=%d", resp.StatusCode)
	}
	var created struct {
		ID    string `json:"id"`
		State string `json:"state"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if created.State != task.StateScheduled || created.ID == "" {
		t.Fatalf("created: %+v", created)
	}

	// 列表
	lresp, err := http.Get(ts.URL + "/api/tasks")
	if err != nil {
		t.Fatal(err)
	}
	var listEnv struct {
		Tasks   []map[string]interface{} `json:"tasks"`
		Total   int                      `json:"total"`
		HasMore bool                     `json:"has_more"`
	}
	if err := json.NewDecoder(lresp.Body).Decode(&listEnv); err != nil {
		t.Fatal(err)
	}
	lresp.Body.Close()
	if len(listEnv.Tasks) != 1 || listEnv.Tasks[0]["id"] != created.ID || listEnv.Total != 1 || listEnv.HasMore {
		t.Fatalf("list: %+v", listEnv)
	}
	if listEnv.Tasks[0]["key_prefix"] == nil || listEnv.Tasks[0]["idempotency_key"] != nil {
		t.Fatal("视图应脱敏幂等键")
	}

	// 详情
	dresp, _ := http.Get(ts.URL + "/api/tasks/" + created.ID)
	var detail map[string]interface{}
	if err := json.NewDecoder(dresp.Body).Decode(&detail); err != nil {
		t.Fatal(err)
	}
	dresp.Body.Close()
	if detail["type"] != "pull" {
		t.Fatalf("detail: %+v", detail)
	}

	// 调度器收敛 → succeeded
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got, _ := sched.GetTask(created.ID)
		if got != nil && got.State == task.StateSucceeded {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	got, _ := sched.GetTask(created.ID)
	if got == nil || got.State != task.StateSucceeded {
		t.Fatalf("pull 任务未收敛: %+v", got)
	}

	// 终态再取消 → 409
	cresp, _ := http.Post(ts.URL+"/api/tasks/"+created.ID+"/cancel", "application/json", nil)
	if cresp.StatusCode != http.StatusConflict {
		t.Fatalf("终态取消应 409，现 %d", cresp.StatusCode)
	}
	cresp.Body.Close()
}

func TestTasksAPI_BatchAndNetwork(t *testing.T) {
	srv, _, ts := newTaskAPITestEnv(t)
	srv.SetConsoleMesh(nil)

	// 依赖引用需要真实任务 ID：先单独创建 pull，再创建带依赖的 activate。
	resp, err := http.Post(ts.URL+"/api/tasks", "application/json",
		bytes.NewBufferString(`{"type":"pull","params":{"version":"v9","source":"mb"},"idempotency_key":"batch-1"}`))
	if err != nil {
		t.Fatal(err)
	}
	var first struct {
		ID string `json:"id"`
	}
	json.NewDecoder(resp.Body).Decode(&first)
	resp.Body.Close()

	resp2, err := http.Post(ts.URL+"/api/tasks/batch", "application/json",
		bytes.NewBufferString(`[{"type":"activate","params":{"version":"v9"},"idempotency_key":"batch-2","depends_on":["`+first.ID+`"],"max_attempts":1}]`))
	if err != nil {
		t.Fatal(err)
	}
	if resp2.StatusCode != http.StatusAccepted {
		b, _ := io.ReadAll(resp2.Body)
		t.Fatalf("batch status=%d body=%s", resp2.StatusCode, string(b))
	}
	resp2.Body.Close()

	// network：targets=self（nodeIDForConsole 无 mesh/console 注入回退空 → 用 mb 兜底不可达）
	// 该路径依赖 consoleMesh 注入，此处仅验证空 targets 的 400。
	nresp, _ := http.Get(ts.URL + "/api/tasks/network")
	if nresp.StatusCode != http.StatusBadRequest {
		t.Fatalf("空 targets 应 400，现 %d", nresp.StatusCode)
	}
	nresp.Body.Close()
}

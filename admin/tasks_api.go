// 控制台中转 API（切片4，设计 §6）：任务创建/批量/查询聚合/取消。
// 本节点直连调度器；远端经 gVisor socket 控制台通道转发。中转无状态。
package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"phaethon/db"
	"phaethon/task"
	"phaethon/util"
)

// apiTasks 处理 POST /api/tasks（创建/批量）与 GET /api/tasks（本节点列表）。
func (s *AdminServer) apiTasks(w http.ResponseWriter, r *http.Request) {
	sched := task.Default()
	if sched == nil {
		httpError(w, "task scheduler not started", http.StatusServiceUnavailable)
		return
	}
	switch r.Method {
	case http.MethodPost:
		s.apiTasksCreate(w, r, sched)
	case http.MethodGet:
		s.apiTasksList(w, r, sched)
	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// taskCreateRequest 创建请求：target 为空 = 本节点；非空 = 经控制台通道转发。
type taskCreateRequest struct {
	Target         string          `json:"target,omitempty"`
	Type           string          `json:"type"`
	Params         json.RawMessage `json:"params,omitempty"`
	NotBefore      jsonTime        `json:"not_before,omitempty"`
	DependsOn      []string        `json:"depends_on,omitempty"`
	Group          string          `json:"group,omitempty"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
	MaxAttempts    int             `json:"max_attempts,omitempty"`
}

// jsonTime 兼容 RFC3339 与空值的时间字段。
type jsonTime time.Time

func (jt *jsonTime) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		*jt = jsonTime(time.Time{})
		return nil
	}
	tv, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return err
	}
	*jt = jsonTime(tv)
	return nil
}

func (jt jsonTime) MarshalJSON() ([]byte, error) {
	t := time.Time(jt)
	if t.IsZero() {
		return []byte(`null`), nil
	}
	return json.Marshal(t.Format(time.RFC3339))
}

func (s *AdminServer) apiTasksCreate(w http.ResponseWriter, r *http.Request, sched *task.Scheduler) {
	var req taskCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, "decode fail: "+err.Error(), http.StatusBadRequest)
		return
	}

	// 远端目标：经控制台通道转发（中转无状态，权威在目标节点）。
	if req.Target != "" && req.Target != s.nodeIDForConsole() {
		payload := map[string]interface{}{
			"type":            req.Type,
			"params":          req.Params,
			"not_before":      timePtr(time.Time(req.NotBefore)),
			"depends_on":      req.DependsOn,
			"group":           req.Group,
			"idempotency_key": req.IdempotencyKey,
			"max_attempts":    req.MaxAttempts,
		}
		var ack map[string]interface{}
		if err := s.consolePost(req.Target, "/api/tasks", payload, &ack); err != nil {
			httpError(w, fmt.Sprintf("转发到 %s 失败: %v", req.Target, err), http.StatusBadGateway)
			return
		}
		util.LogModuleInfo("admin", "task create relayed to %s: type=%s", req.Target, req.Type)
		jsonResponse(w, map[string]interface{}{"target": req.Target, "relayed": true, "ack": ack})
		return
	}

	created, isNew, err := sched.CreateTask(task.CreateRequest{
		Type:           req.Type,
		Params:         req.Params,
		NotBefore:      time.Time(req.NotBefore),
		DependsOn:      req.DependsOn,
		Group:          req.Group,
		IdempotencyKey: req.IdempotencyKey,
		MaxAttempts:    req.MaxAttempts,
	})
	if err != nil {
		httpError(w, err.Error(), http.StatusBadRequest)
		return
	}
	status := http.StatusOK
	if isNew {
		status = http.StatusAccepted
	}
	jsonResponseStatus(w, created, status)
}

// apiTasksBatch 原子创建一组任务（同节点链式依赖场景），全部成功才落库语义由
// 调度器幂等键保证：任一失败即中止并报错（已落库的任务保留，幂等键可重投收敛）。
func (s *AdminServer) apiTasksBatch(w http.ResponseWriter, r *http.Request, sched *task.Scheduler) {
	var reqs []taskCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&reqs); err != nil {
		httpError(w, "decode fail: "+err.Error(), http.StatusBadRequest)
		return
	}
	results := make([]map[string]interface{}, 0, len(reqs))
	for i := range reqs {
		req := reqs[i]
		if req.Target != "" && req.Target != s.nodeIDForConsole() {
			httpError(w, fmt.Sprintf("batch 内 target=%s 非本节点：跨节点批量请逐个调用 /api/tasks", req.Target), http.StatusBadRequest)
			return
		}
		created, isNew, err := sched.CreateTask(task.CreateRequest{
			Type: req.Type, Params: req.Params, NotBefore: time.Time(req.NotBefore),
			DependsOn: req.DependsOn, Group: req.Group,
			IdempotencyKey: req.IdempotencyKey, MaxAttempts: req.MaxAttempts,
		})
		if err != nil {
			httpError(w, fmt.Sprintf("第 %d 个任务失败: %v", i+1, err), http.StatusBadRequest)
			return
		}
		results = append(results, map[string]interface{}{
			"id": created.ID, "state": created.State, "new": isNew,
		})
	}
	jsonResponseStatus(w, map[string]interface{}{"tasks": results}, http.StatusAccepted)
}

func (s *AdminServer) apiTasksList(w http.ResponseWriter, r *http.Request, sched *task.Scheduler) {
	q := r.URL.Query()
	page, err := taskListForDisplay(sched, q.Get("state"), q.Get("group"),
		parsePageParam(q.Get("offset"), 0), parsePageParam(q.Get("limit"), 100))
	if err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// 分页信封：大响应由分页控制，LimitReader 1MB 仅作传输兜底。
	jsonResponse(w, map[string]interface{}{
		"tasks":    page.items,
		"total":    page.total,
		"offset":   page.offset,
		"limit":    page.limit,
		"has_more": page.offset+page.limit < page.total,
	})
}

// pageParams 单页过滤+分页参数。
type pageParams struct {
	items  []map[string]interface{}
	total  int
	offset int
	limit  int
}

func parsePageParam(raw string, def int) int {
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		return def
	}
	return v
}

// taskListForDisplay 本节点任务列表（脱敏 + 服务端过滤 + 分页）。
func taskListForDisplay(sched *task.Scheduler, stateFilter, group string, offset, limit int) (pageParams, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	tasks, err := sched.ListTasks()
	if err != nil {
		return pageParams{}, err
	}
	out := make([]map[string]interface{}, 0, len(tasks))
	for _, t := range tasks {
		if stateFilter != "" && t.State != stateFilter {
			continue
		}
		if group != "" && t.Group != group {
			continue
		}
		out = append(out, taskView(t))
	}
	total := len(out)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	return pageParams{items: out[offset:end], total: total, offset: offset, limit: limit}, nil
}

// taskView 任务的对外视图（脱敏 + 展示字段）。
func taskView(t *db.NodeTask) map[string]interface{} {
	keyPrefix := t.IdempotencyKey
	if len(keyPrefix) > 12 {
		keyPrefix = keyPrefix[:12] + "…"
	}
	return map[string]interface{}{
		"id":            t.ID,
		"type":          t.Type,
		"state":         t.State,
		"group":         t.Group,
		"progress":      t.Progress,
		"result":        t.Result,
		"last_error":    t.LastError,
		"attempts":      t.Attempts,
		"max_attempts":  t.MaxAttempts,
		"committed":     t.Committed,
		"cancel_flag":   t.CancelFlag,
		"not_before":    t.NotBefore,
		"next_retry_at": t.NextRetryAt,
		"depends_on":    t.DependsOn,
		"key_prefix":    keyPrefix,
		"created_at":    t.CreatedAt,
		"started_at":    t.StartedAt,
		"finished_at":   t.FinishedAt,
	}
}

// apiTaskItem 处理 /api/tasks/{id}（GET 详情）与 /api/tasks/{id}/cancel（POST）。
func (s *AdminServer) apiTaskItem(w http.ResponseWriter, r *http.Request) {
	sched := task.Default()
	if sched == nil {
		httpError(w, "task scheduler not started", http.StatusServiceUnavailable)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/tasks/")
	parts := strings.Split(path, "/")
	if parts[0] == "" {
		httpError(w, "task id required", http.StatusBadRequest)
		return
	}
	id := parts[0]
	switch {
	case len(parts) == 1 && r.Method == http.MethodGet:
		t, err := sched.GetTask(id)
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if t == nil {
			httpError(w, "task not found", http.StatusNotFound)
			return
		}
		jsonResponse(w, taskView(t))
	case len(parts) == 2 && parts[1] == "cancel" && r.Method == http.MethodPost:
		if err := sched.CancelTask(id); err != nil {
			// T12（已提交拒绝）与终态重复取消返回 409，其余 500/404 由调度器错误区分
			httpError(w, err.Error(), http.StatusConflict)
			return
		}
		jsonResponse(w, map[string]interface{}{"id": id, "cancel": "requested"})
	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// apiTasksNetwork 聚合多节点任务视图（GET /api/tasks/network?targets=a,b&group=&state=）。
// 中转无状态：现查现聚合，原样返回；目标不可达的节点在 errors 里报告。
func (s *AdminServer) apiTasksNetwork(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	targets := strings.Split(q.Get("targets"), ",")
	if len(targets) == 0 || targets[0] == "" {
		httpError(w, "targets required", http.StatusBadRequest)
		return
	}
	group := q.Get("group")
	state := q.Get("state")
	self := s.nodeIDForConsole()

	nodes := map[string]interface{}{}
	errs := map[string]string{}
	for _, target := range targets {
		target = strings.TrimSpace(target)
		if target == "" {
			continue
		}
		if target == self {
			sched := task.Default()
			if sched == nil {
				errs[target] = "scheduler not started"
				continue
			}
			page, err := taskListForDisplay(sched, state, group, 0, 500)
			if err != nil {
				errs[target] = err.Error()
				continue
			}
			nodes[target] = page.items
			continue
		}
		list, err := s.fetchPeerTasksPaged(target, state, group)
		if err != nil {
			errs[target] = err.Error()
			continue
		}
		nodes[target] = list
	}
	jsonResponse(w, map[string]interface{}{"nodes": nodes, "errors": errs})
}

// fetchPeerTasksPaged 分页拉取远端节点任务列表，聚合为完整列表。
// 兼容两种应答：分页信封 {tasks,total,has_more}（新版）与裸数组（旧版）。
// 每页 ≤100 条（约 100KB），远小于 1MB 传输兜底。
func (s *AdminServer) fetchPeerTasksPaged(target, state, group string) ([]map[string]interface{}, error) {
	var all []map[string]interface{}
	const pageSize = 100
	for offset := 0; offset <= 10000; offset += pageSize { // 10000 硬顶防失控循环
		q := fmt.Sprintf("limit=%d&offset=%d", pageSize, offset)
		if state != "" {
			q += "&state=" + state
		}
		if group != "" {
			q += "&group=" + group
		}
		raw, err := s.consoleGetRaw(target, "/api/tasks?"+q)
		if err != nil {
			return nil, err
		}
		var envelope struct {
			Tasks   []map[string]interface{} `json:"tasks"`
			HasMore bool                     `json:"has_more"`
		}
		if err := json.Unmarshal(raw, &envelope); err == nil && envelope.Tasks != nil {
			all = append(all, envelope.Tasks...)
			if !envelope.HasMore {
				return all, nil
			}
			continue
		}
		// 旧版裸数组：单页即全部。
		var legacy []map[string]interface{}
		if err := json.Unmarshal(raw, &legacy); err != nil {
			return nil, fmt.Errorf("应答解析失败: %w", err)
		}
		return legacy, nil
	}
	return all, nil
}

// nodeIDForConsole 本节点 nodeID（consoleMesh 注入后可得；未注入回退 mesh 配置）。
func (s *AdminServer) nodeIDForConsole() string {
	if s.consoleMesh != nil {
		return s.consoleMesh.GetNodeID()
	}
	if meshCfg, err := db.GetMeshConfig(); err == nil && meshCfg != nil {
		return meshCfg.NodeID
	}
	return ""
}

// jsonResponseStatus 带 HTTP 状态码的 JSON 应答。
func jsonResponseStatus(w http.ResponseWriter, v interface{}, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

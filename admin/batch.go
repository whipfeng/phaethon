package admin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"phaethon/db"
	"phaethon/mesh"
	"phaethon/p2p"
	"phaethon/pkg/signing"
	"phaethon/task"
	"phaethon/util"
)

// 批量包操作（架构归位 2026-12-02）：协调器零持久化状态，批量拉取/激活由
// 节点任务编排系统承载（docs/plans/batch-package-operations.md §4）：
//   - 协调器经控制台通道在目标节点创建任务（幂等键防重投），建成功即返回；
//   - 激活波次 = 跨节点依赖编码：波 N 的任务 DependsOn 波 N-1 全部任务的
//     "nodeID/taskID" 引用，由各节点调度器求解依赖自行推进——上游失败级联
//     skipped（失败隔离），对端不可达原地等待；
//   - 权威状态 = 各节点任务表 + pin；协调器仅持内存 op 视图（聚合展示），
//     重启即失（控制台对 404 静默，节点侧任务不受影响）。
//
// 节点侧端点（pull/validate-activate/network 清单）保持不变。

const (
	batchCreateConcurrency = 4               // 任务创建并发
	batchRefreshInterval   = 5 * time.Second // op 视图刷新周期
	batchOpKeep            = 50              // 内存 op 视图保留上限（超出裁剪最旧）
	batchMaxFetchBytes     = 256 << 20
)

// peerTokenFor 返回调用目标节点 admin API 所需的 token。
// 语义：token 由目标节点管理员生成、手动分发给本协调器——拿到 token = 目标
// 显式授权本协调器操作它。未录入 = 未授权，直接拒绝，绝不"顺手"碰它。
func (s *AdminServer) peerTokenFor(node string) (string, error) {
	token, err := db.GetPeerToken(node)
	if err != nil {
		return "", fmt.Errorf("load token for %s: %w", node, err)
	}
	if strings.TrimSpace(token) == "" {
		return "", fmt.Errorf("未授权：协调器未持有节点 %s 的 token（请在其控制台生成 API 密钥并录入凭据管理）", node)
	}
	return strings.TrimSpace(token), nil
}

// authedRequest 构造带目标 token 的请求。
func (s *AdminServer) authedRequest(ctx context.Context, method, url string, body io.Reader) (*http.Request, string, error) {
	// url 形如 https://<domain>/api/...，域名第一段即 nodeID。
	host := strings.SplitN(strings.TrimPrefix(url, "https://"), "/", 2)[0]
	node := strings.SplitN(host, ".", 2)[0]
	token, err := s.peerTokenFor(node)
	if err != nil {
		return nil, node, err
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, node, err
	}
	req.Header.Set("X-Admin-Token", token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, node, nil
}

// ---------- 内存 op 视图（展示缓存，不落库） ----------

// batchTargetState 单个目标的展示状态。
type batchTargetState struct {
	Node      string    `json:"node"`
	TaskID    string    `json:"task_id,omitempty"`
	DependsOn []string  `json:"-"`
	State     string    `json:"state"`
	Reason    string    `json:"reason,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// batchOp 一次批量操作的聚合展示视图（纯内存）。
type batchOp struct {
	mu      sync.Mutex
	ID      string
	Kind    string // pull | activate
	Version string
	Source  string
	Phase   string
	Targets []*batchTargetState
	retry   int
	stop    chan struct{}
}

var (
	batchOpsMu sync.Mutex
	batchOps   = map[string]*batchOp{}
)

func newBatchOpID() string {
	b := make([]byte, 4)
	rand.Read(b)
	return "op-" + time.Now().UTC().Format("20060102-150405") + "-" + hex.EncodeToString(b)
}

// registerBatchOp 登记视图并裁剪容量（超出保留数关停并删除最旧）。
func registerBatchOp(op *batchOp) {
	batchOpsMu.Lock()
	defer batchOpsMu.Unlock()
	batchOps[op.ID] = op
	if len(batchOps) <= batchOpKeep {
		return
	}
	var oldest *batchOp
	for _, o := range batchOps {
		if oldest == nil || o.ID < oldest.ID {
			oldest = o
		}
	}
	if oldest != nil && oldest != op && oldest.stop != nil {
		close(oldest.stop)
	}
	delete(batchOps, oldest.ID)
}

func lookupBatchOp(id string) *batchOp {
	batchOpsMu.Lock()
	defer batchOpsMu.Unlock()
	return batchOps[id]
}

// ---------- 任务投递（测试注入点：nil 时走 consolePost/consoleGet） ----------

func (s *AdminServer) createTaskRelay(target string, req task.CreateRequest) (string, error) {
	if s.batchRelayCreate != nil {
		return s.batchRelayCreate(target, req)
	}
	payload := map[string]interface{}{
		"type": req.Type, "params": req.Params,
		"depends_on": req.DependsOn, "group": req.Group,
		"idempotency_key": req.IdempotencyKey, "max_attempts": req.MaxAttempts,
	}
	if !req.NotBefore.IsZero() {
		payload["not_before"] = req.NotBefore
	}
	var ack struct {
		ID string `json:"id"`
	}
	if err := s.consolePost(target, "/api/tasks", payload, &ack); err != nil {
		return "", err
	}
	if ack.ID == "" {
		return "", fmt.Errorf("目标 %s 建任务应答缺少 id", target)
	}
	return ack.ID, nil
}

func (s *AdminServer) taskStateRelay(node, taskID string) (state, lastErr string, err error) {
	if s.batchRelayState != nil {
		return s.batchRelayState(node, taskID)
	}
	var out struct {
		State     string `json:"state"`
		LastError string `json:"last_error"`
	}
	if err := s.consoleGet(node, "/api/tasks/"+taskID, &out); err != nil {
		return "", "", err
	}
	return out.State, out.LastError, nil
}

// batchTaskStateView 把节点任务状态映射为 op 视图状态。
func batchTaskStateView(kind, taskState, lastErr string) (state, reason string) {
	reason = strings.SplitN(lastErr, "\n", 2)[0]
	switch taskState {
	case task.StateRunning:
		if kind == "pull" {
			return "pulling", ""
		}
		return "activating", ""
	case task.StateSucceeded:
		if kind == "pull" {
			return "pulled", ""
		}
		return "done", ""
	case task.StateFailed:
		return "failed", reason
	case task.StateSkipped:
		return "skipped", "依赖失败级联跳过"
	case task.StateCancelled:
		return "failed", "任务已取消"
	default: // scheduled 及未知态：等待中
		return "pending", ""
	}
}

func batchTargetTerminal(state string) bool {
	return state == "done" || state == "pulled" || state == "failed" || state == "skipped"
}

func (op *batchOp) derivePhase() string {
	done, failed := 0, 0
	for _, t := range op.Targets {
		switch t.State {
		case "done", "pulled":
			done++
		case "failed", "skipped":
			failed++
		}
	}
	if failed > 0 {
		return "partial"
	}
	if len(op.Targets) > 0 && done == len(op.Targets) {
		return "done"
	}
	if op.Kind == "pull" {
		return "pulling"
	}
	return "activating"
}

func (op *batchOp) view() map[string]interface{} {
	op.mu.Lock()
	defer op.mu.Unlock()
	targets := make([]map[string]interface{}, 0, len(op.Targets))
	for _, t := range op.Targets {
		targets = append(targets, map[string]interface{}{
			"node": t.Node, "state": t.State, "reason": t.Reason,
			"task_id": t.TaskID, "updated_at": t.UpdatedAt,
		})
	}
	return map[string]interface{}{
		"id": op.ID, "kind": op.Kind, "version": op.Version, "source": op.Source,
		"phase": op.Phase, "targets": targets,
	}
}

// ---------- 批量协调端点 ----------

// apiBatchPull handles POST /api/batch/pull {version, source, targets[]} —
// 逐目标在其节点上创建 pull 任务（节点自主拉取），协调器零状态。
func (s *AdminServer) apiBatchPull(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Version string   `json:"version"`
		Source  string   `json:"source"`
		Targets []string `json:"targets"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpError(w, "decode fail", http.StatusBadRequest)
		return
	}
	if body.Source == "" || body.Version == "" || len(body.Targets) == 0 {
		httpError(w, "source, version and targets required", http.StatusBadRequest)
		return
	}

	op := &batchOp{
		ID: newBatchOpID(), Kind: "pull", Version: body.Version, Source: body.Source,
		Phase: "pulling",
	}
	params, _ := json.Marshal(map[string]string{"version": body.Version, "source": body.Source})
	var wg sync.WaitGroup
	sem := make(chan struct{}, batchCreateConcurrency)
	var mu sync.Mutex
	for _, node := range body.Targets {
		wg.Add(1)
		sem <- struct{}{}
		go func(node string) {
			defer wg.Done()
			defer func() { <-sem }()
			ts := &batchTargetState{Node: node, State: "pending"}
			taskID, err := s.createTaskRelay(node, task.CreateRequest{
				Type:           "pull",
				Params:         params,
				IdempotencyKey: "batchpull-" + op.ID + "-" + node,
			})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				ts.State, ts.Reason = "failed", fmt.Sprintf("建任务失败: %v", err)
			} else {
				ts.TaskID = taskID
			}
			ts.UpdatedAt = time.Now()
			op.Targets = append(op.Targets, ts)
		}(node)
	}
	wg.Wait()
	registerBatchOp(op)
	s.startBatchRefresher(op)
	util.LogModuleInfo("admin", "batch pull %s: version=%s source=%s targets=%d (任务已投递至各目标节点)",
		op.ID, body.Version, body.Source, len(op.Targets))
	jsonResponse(w, map[string]interface{}{"id": op.ID, "phase": op.Phase, "targets": len(op.Targets)})
}

// apiBatchActivate handles POST /api/batch/activate {version, waves [][]string} —
// 全波次任务一次性预创建，波次推进由跨节点依赖求解，协调器无波次循环。
func (s *AdminServer) apiBatchActivate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Version string     `json:"version"`
		Waves   [][]string `json:"waves"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpError(w, "decode fail", http.StatusBadRequest)
		return
	}
	if body.Version == "" || len(body.Waves) == 0 {
		httpError(w, "version and waves required", http.StatusBadRequest)
		return
	}
	seen := map[string]bool{}
	for wi, wave := range body.Waves {
		if len(wave) == 0 {
			httpError(w, fmt.Sprintf("wave %d empty", wi+1), http.StatusBadRequest)
			return
		}
		for _, t := range wave {
			if seen[t] {
				httpError(w, fmt.Sprintf("target %s appears in multiple waves", t), http.StatusBadRequest)
				return
			}
			seen[t] = true
		}
	}

	op := &batchOp{ID: newBatchOpID(), Kind: "activate", Version: body.Version, Phase: "activating"}
	params, _ := json.Marshal(map[string]string{"version": body.Version})
	// 逐波创建：波 N 依赖波 N-1 全部任务（含创建失败的目标——缺失依赖会被
	// 节点侧调度器按失败依赖级联 skip，语义与失败隔离一致）。
	prevRefs := []string(nil)
	for _, wave := range body.Waves {
		var waveRefs []string
		var mu sync.Mutex
		var wg sync.WaitGroup
		sem := make(chan struct{}, batchCreateConcurrency)
		for _, node := range wave {
			wg.Add(1)
			sem <- struct{}{}
			go func(node string) {
				defer wg.Done()
				defer func() { <-sem }()
				deps := append([]string(nil), prevRefs...)
				ts := &batchTargetState{Node: node, State: "pending", DependsOn: deps}
				taskID, err := s.createTaskRelay(node, task.CreateRequest{
					Type:           "activate",
					Params:         params,
					DependsOn:      deps,
					IdempotencyKey: "batchact-" + op.ID + "-" + node,
				})
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					ts.State, ts.Reason = "failed", fmt.Sprintf("建任务失败: %v", err)
				} else {
					ts.TaskID = taskID
					waveRefs = append(waveRefs, node+"/"+taskID)
				}
				ts.UpdatedAt = time.Now()
				op.Targets = append(op.Targets, ts)
			}(node)
		}
		wg.Wait()
		prevRefs = waveRefs
	}
	registerBatchOp(op)
	s.startBatchRefresher(op)
	util.LogModuleInfo("admin", "batch activate %s: version=%s waves=%d targets=%d (波次经跨节点依赖编码)",
		op.ID, body.Version, len(body.Waves), len(op.Targets))
	jsonResponse(w, map[string]interface{}{"id": op.ID, "phase": op.Phase, "targets": len(op.Targets)})
}

// startBatchRefresher op 视图刷新循环：查各目标任务状态，变化时 bump batch
// topic。终态后自停。纯内存 goroutine，进程重启即失。
func (s *AdminServer) startBatchRefresher(op *batchOp) {
	stop := make(chan struct{})
	op.stop = stop
	go func() {
		ticker := time.NewTicker(batchRefreshInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if s.refreshBatchOp(op) {
					return
				}
			}
		}
	}()
}

// refreshBatchOp 拉取未终态目标任务的状态并更新视图；返回 true 表示 op 已到
// 终态（刷新循环可退出）。
func (s *AdminServer) refreshBatchOp(op *batchOp) bool {
	type result struct {
		idx    int
		state  string
		reason string
	}
	results := make(chan result, len(op.Targets))
	var wg sync.WaitGroup
	op.mu.Lock()
	pending := make([]*batchTargetState, 0, len(op.Targets))
	for _, t := range op.Targets {
		if t.TaskID != "" && !batchTargetTerminal(t.State) {
			pending = append(pending, t)
		}
	}
	op.mu.Unlock()
	for i, t := range pending {
		wg.Add(1)
		go func(idx int, tg *batchTargetState) {
			defer wg.Done()
			ts, lastErr, err := s.taskStateRelay(tg.Node, tg.TaskID)
			if err != nil {
				// 查询失败 = 节点暂不可达：原地等待，不产生级联失败
				results <- result{idx: idx}
				return
			}
			st, rs := batchTaskStateView(op.Kind, ts, lastErr)
			results <- result{idx: idx, state: st, reason: rs}
		}(i, t)
	}
	wg.Wait()
	close(results)

	op.mu.Lock()
	changed := false
	for res := range results {
		if res.idx >= len(pending) || res.state == "" {
			continue
		}
		tg := pending[res.idx]
		if tg.State != res.state || tg.Reason != res.reason {
			tg.State, tg.Reason, tg.UpdatedAt = res.state, res.reason, time.Now()
			changed = true
		}
	}
	op.Phase = op.derivePhase()
	phase := op.Phase
	op.mu.Unlock()
	if changed {
		db.BumpRuntimeVersion("batch")
	}
	return phase == "done" || phase == "partial"
}

// apiBatchItem handles /api/batch/{id}[/retry].
func (s *AdminServer) apiBatchItem(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/batch/")
	parts := strings.Split(path, "/")
	if parts[0] == "" {
		httpError(w, "job id required", http.StatusBadRequest)
		return
	}
	id := parts[0]
	op := lookupBatchOp(id)
	if op == nil {
		// 协调器重启后视图即失：404，控制台静默（节点实际状态见全网包清单）
		httpError(w, "batch op not found (coordinator restarted or expired)", http.StatusNotFound)
		return
	}
	if len(parts) == 1 {
		if r.Method != http.MethodGet {
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.refreshBatchOp(op) // 同步刷新一次，保证展示新鲜
		jsonResponse(w, op.view())
		return
	}

	if parts[1] != "retry" {
		httpError(w, "unknown action", http.StatusBadRequest)
		return
	}
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Targets []string `json:"targets"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	op.mu.Lock()
	retryable := make([]*batchTargetState, 0, len(body.Targets))
	for _, node := range body.Targets {
		for _, t := range op.Targets {
			if t.Node == node && (t.State == "failed" || t.State == "skipped") {
				retryable = append(retryable, t)
			}
		}
	}
	if len(retryable) == 0 {
		op.mu.Unlock()
		httpError(w, "no retryable targets", http.StatusBadRequest)
		return
	}
	op.retry++
	params, _ := json.Marshal(map[string]string{"version": op.Version})
	var createErrs []string
	prevPhase := op.Phase
	for _, t := range retryable {
		req := task.CreateRequest{
			Params:         params,
			DependsOn:      append([]string(nil), t.DependsOn...),
			IdempotencyKey: fmt.Sprintf("batch-%s-%s-r%d", op.Kind, op.ID+"-"+t.Node, op.retry),
		}
		if op.Kind == "pull" {
			req.Type = "pull"
			params2, _ := json.Marshal(map[string]string{"version": op.Version, "source": op.Source})
			req.Params = params2
		} else {
			req.Type = "activate"
		}
		taskID, err := s.createTaskRelay(t.Node, req)
		if err != nil {
			t.Reason = fmt.Sprintf("重试建任务失败: %v", err)
			createErrs = append(createErrs, t.Node+": "+err.Error())
			continue
		}
		t.TaskID, t.State, t.Reason, t.UpdatedAt = taskID, "pending", "", time.Now()
	}
	op.Phase = op.derivePhase()
	retrySeq := op.retry
	op.mu.Unlock()
	util.LogModuleInfo("admin", "batch %s retry #%d: targets=%d createFailures=%d", op.ID, retrySeq, len(retryable), len(createErrs))
	// 旧刷新循环只在非终态存活：prevPhase 终态（done/partial）时它已退出，
	// 这里补起新循环；否则复用存活的循环即可，避免叠两个都无法停止。
	if prevPhase == "done" || prevPhase == "partial" {
		s.startBatchRefresher(op)
	}
	jsonResponse(w, op.view())
}

// ---------- 节点侧端点（不变） ----------

// apiPackagePull handles POST /api/packages/pull {source, id} —
// 本节点自己从源节点拉取升级包：mesh download → 验签 → 落 data/packages。
func (s *AdminServer) apiPackagePull(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.meshHTTPClient == nil {
		httpError(w, "mesh http client unavailable", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Source   string `json:"source"`
		Version  string `json:"version"`
		Platform string `json:"platform"`
		Arch     string `json:"arch"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpError(w, "decode fail", http.StatusBadRequest)
		return
	}
	// 包 ID 是各节点本地随机的，跨节点寻址统一用 (version, platform, arch)，
	// 由本端在源节点的公开清单里解析出源侧 ID。平台/架构缺省为本机——
	// 版本为中心的语义：每个目标拉取/激活它自己平台的工件。
	if body.Platform == "" && s.GetPlatform != nil {
		body.Platform = s.GetPlatform()
	}
	if body.Arch == "" && s.GetArch != nil {
		body.Arch = s.GetArch()
	}
	if body.Source == "" || body.Version == "" || body.Platform == "" || body.Arch == "" {
		httpError(w, "source and version required (platform/arch default to local)", http.StatusBadRequest)
		return
	}

	id, meta, err := s.pullPackageFromPeer(body.Source, body.Version, body.Platform, body.Arch)
	if err != nil {
		util.LogModuleWarn("admin", "pull %s/%s/%s from %s failed: %v", body.Version, body.Platform, body.Arch, body.Source, err)
		httpError(w, "pull failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	util.LogModuleInfo("admin", "pulled package %s (%s) from %s", id, meta.Version, body.Source)
	jsonResponse(w, map[string]interface{}{
		"id": id, "version": meta.Version, "platform": meta.Platform,
	})
}

// validPkgID 拒绝路径穿越与非 hex ID。
func validPkgID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

// pullPackageFromPeer 从源节点下载升级包（源侧 ID 由公开清单解析），验签后落 data/packages。
func (s *AdminServer) pullPackageFromPeer(source, version, platform, arch string) (string, *signing.PackageMeta, error) {
	pkgID, err := s.resolvePeerPackageID(source, version, platform, arch)
	if err != nil {
		return "", nil, err
	}
	url := fmt.Sprintf("https://%s/api/packages/%s/download", mesh.NodeDomain(source), pkgID)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", nil, err
	}
	if err := checkFreeSpace(0); err != nil {
		return "", nil, err
	}
	select {
	case packageUploadSem <- struct{}{}:
		defer func() { <-packageUploadSem }()
	default:
		return "", nil, fmt.Errorf("too many concurrent package transfers")
	}
	resp, err := s.meshHTTPClient.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return "", nil, fmt.Errorf("source status %d: %s", resp.StatusCode, string(body))
	}

	if err := os.MkdirAll(packagesDir, 0755); err != nil {
		return "", nil, err
	}
	tmp, err := os.CreateTemp(packagesDir, "pull-*.tmp")
	if err != nil {
		return "", nil, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	size, err := io.Copy(tmp, io.LimitReader(resp.Body, batchMaxFetchBytes))
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", nil, fmt.Errorf("write package: %w", err)
	}

	meta, err := signing.VerifyPkgMetaWithKeys(tmpName, signing.PublicKeys)
	if err != nil {
		return "", nil, fmt.Errorf("verify failed: %w", err)
	}

	// 去重键：(platform, arch, version)。
	for _, p := range s.listPackages() {
		if p.Platform == meta.Platform && p.Arch == meta.Arch && p.Version == meta.Version {
			return p.ID, meta, nil
		}
	}

	idBytes := make([]byte, 16)
	if _, err := rand.Read(idBytes); err != nil {
		return "", nil, err
	}
	id := hex.EncodeToString(idBytes)
	pkgPath := filepath.Join(packagesDir, id+".pkg")
	if err := os.Rename(tmpName, pkgPath); err != nil {
		return "", nil, err
	}

	info := &db.PackageMeta{
		ID:             id,
		Filename:       fmt.Sprintf("%s-%s.pkg", util.AppFileBase(), meta.Version),
		Size:           size,
		UploadedAt:     time.Now(),
		SignatureValid: true,
		Version:        meta.Version,
		Platform:       meta.Platform,
		Arch:           meta.Arch,
		BuildTime:      meta.BuildTime,
		GitCommit:      meta.GitCommit,
		GoVersion:      meta.GoVersion,
		BuildTag:       meta.BuildTag,
		Published:      false,
	}
	if err := db.PutPackage(info); err != nil {
		os.Remove(pkgPath)
		return "", nil, err
	}
	s.applyRetention(meta.Platform, meta.Arch, "")
	// 通知本机控制台包列表已变化（PackagePage 订阅 packages topic）
	db.BumpRuntimeVersion("packages")
	return id, meta, nil
}

// resolvePeerPackageID 在源节点的公开清单里解析 (platform, arch, version) 对应的源侧本地 ID。
// 包 ID 是各节点本地随机生成的，跨节点寻址必须经此解析。
func (s *AdminServer) resolvePeerPackageID(source, version, platform, arch string) (string, error) {
	url := fmt.Sprintf("https://%s/api/packages", mesh.NodeDomain(source))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := s.meshHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("source list status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return "", err
	}
	// 兼容对象包装（{"packages":[...]}）与数组两种形态
	var wrapped struct {
		Packages []*db.PackageMeta `json:"packages"`
	}
	var pkgs []*db.PackageMeta
	if json.Unmarshal(raw, &wrapped) == nil && wrapped.Packages != nil {
		pkgs = wrapped.Packages
	} else if json.Unmarshal(raw, &pkgs) != nil {
		return "", fmt.Errorf("decode source list failed")
	}
	for _, p := range pkgs {
		if p.Version == version && p.Platform == platform && p.Arch == arch {
			return p.ID, nil
		}
	}
	return "", fmt.Errorf("source %s does not hold %s (%s/%s)", source, version, platform, arch)
}

// apiPackageValidateActivate handles POST /api/packages/validate-activate {version, platform, arch} —
// 预检投票：本节点能否激活该包（任务路径外的独立预检入口）。
func (s *AdminServer) apiPackageValidateActivate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Version  string `json:"version"`
		Platform string `json:"platform,omitempty"`
		Arch     string `json:"arch,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpError(w, "decode fail", http.StatusBadRequest)
		return
	}
	// 平台/架构缺省为本机（版本为中心：目标激活它自己平台的同版本包）
	if body.Platform == "" && s.GetPlatform != nil {
		body.Platform = s.GetPlatform()
	}
	if body.Arch == "" && s.GetArch != nil {
		body.Arch = s.GetArch()
	}
	var meta *db.PackageMeta
	for _, p := range s.listPackages() {
		if p.Version == body.Version && p.Platform == body.Platform && p.Arch == body.Arch {
			meta = p
			break
		}
	}
	if meta == nil {
		jsonResponse(w, map[string]interface{}{"ok": false, "reason": "package missing (not pulled yet)"})
		return
	}
	// 单目录布局：包文件在 data/packages（Published 标志区分在位/已激活）
	pkgPath, ok := pkgPathFor(meta.ID)
	if !ok {
		jsonResponse(w, map[string]interface{}{"ok": false, "reason": "package missing (not pulled yet)"})
		return
	}
	if _, err := signing.VerifyPkgMetaWithKeys(pkgPath, signing.PublicKeys); err != nil {
		jsonResponse(w, map[string]interface{}{"ok": false, "reason": "package verify failed"})
		return
	}
	localPlatform, localArch, localVersion := "", "", ""
	if s.GetPlatform != nil {
		localPlatform = s.GetPlatform()
	}
	if s.GetArch != nil {
		localArch = s.GetArch()
	}
	if s.GetCurrentVersion != nil {
		localVersion = s.GetCurrentVersion()
	}
	if meta.Platform != localPlatform || meta.Arch != localArch {
		jsonResponse(w, map[string]interface{}{"ok": false,
			"reason": fmt.Sprintf("platform mismatch: package %s/%s, local %s/%s", meta.Platform, meta.Arch, localPlatform, localArch)})
		return
	}
	switch cmp := p2p.CompareVersions(meta.Version, localVersion); {
	case cmp < 0:
		jsonResponse(w, map[string]interface{}{"ok": false,
			"reason": fmt.Sprintf("package %s older than current %s", meta.Version, localVersion)})
		return
	case cmp == 0:
		jsonResponse(w, map[string]interface{}{"ok": false,
			"reason": fmt.Sprintf("already running %s", localVersion)})
		return
	}
	jsonResponse(w, map[string]interface{}{"ok": true, "reason": "ready", "version": meta.Version,
		"local_id": meta.ID})
}

// apiPackagesNetwork handles GET /api/packages/network —
// 方案 A：聚合自身与全部可达邻居的包清单（持有者矩阵的数据源）。
func (s *AdminServer) apiPackagesNetwork(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	type nodeInventory struct {
		Node      string            `json:"node"`
		Reachable bool              `json:"reachable"`
		Platform  string            `json:"platform,omitempty"`
		Arch      string            `json:"arch,omitempty"`
		Packages  []*db.PackageMeta `json:"packages,omitempty"`
		Error     string            `json:"error,omitempty"`
	}
	nodes := []nodeInventory{}

	nodes = append(nodes, nodeInventory{Node: s.selfNodeID, Reachable: true, Packages: s.listPackages()})

	if s.peerLister != nil && s.meshHTTPClient != nil {
		var wg sync.WaitGroup
		var mu sync.Mutex
		seenPeer := map[string]bool{}
		for _, peer := range s.peerLister() {
			if seenPeer[peer.NodeID] {
				continue
			}
			seenPeer[peer.NodeID] = true
			wg.Add(1)
			go func(nodeID string) {
				defer wg.Done()
				entry := nodeInventory{Node: nodeID}
				var pkgs []*db.PackageMeta
				url := fmt.Sprintf("https://%s/api/packages", mesh.NodeDomain(nodeID))
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				// 清单与 pin 都取：清单为工件列表，pin 自报运行平台/架构
				req, _, terr := s.authedRequest(ctx, http.MethodGet, url, nil)
				if terr != nil {
					entry.Error = terr.Error()
					mu.Lock()
					nodes = append(nodes, entry)
					mu.Unlock()
					return
				}
				resp, err := s.meshHTTPClient.Do(req)
				if err != nil {
					entry.Error = err.Error()
				} else {
					defer resp.Body.Close()
					if resp.StatusCode == http.StatusOK {
						// 兼容两种返回形态：v132+ 为 {"packages":[...]}，数组形态为兜底
						var wrapped struct {
							Packages []*db.PackageMeta `json:"packages"`
						}
						raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
						if rerr == nil && json.Unmarshal(raw, &wrapped) == nil && wrapped.Packages != nil {
							entry.Reachable = true
							entry.Packages = wrapped.Packages
						} else if rerr == nil && json.Unmarshal(raw, &pkgs) == nil && pkgs != nil {
							entry.Reachable = true
							entry.Packages = pkgs
						} else {
							entry.Error = "decode packages list failed"
						}
					} else {
						entry.Error = fmt.Sprintf("status %d", resp.StatusCode)
					}
					// pin 自报运行平台/架构（v165+ 提供；老节点无此字段则留空）
					purl := fmt.Sprintf("https://%s/api/packages/pin", mesh.NodeDomain(nodeID))
					pctx, pcancel := context.WithTimeout(context.Background(), 8*time.Second)
					defer pcancel()
					preq, _, perr := s.authedRequest(pctx, http.MethodGet, purl, nil)
					if perr == nil {
						presp, perr := s.meshHTTPClient.Do(preq)
						if perr == nil {
							var pr struct {
								Platform string `json:"platform"`
								Arch     string `json:"arch"`
							}
							if json.NewDecoder(io.LimitReader(presp.Body, 4096)).Decode(&pr) == nil {
								entry.Platform = pr.Platform
								entry.Arch = pr.Arch
							}
							presp.Body.Close()
						}
					}
				}
				mu.Lock()
				nodes = append(nodes, entry)
				mu.Unlock()
			}(peer.NodeID)
		}
		wg.Wait()
	}
	jsonResponse(w, map[string]interface{}{"nodes": nodes})
}

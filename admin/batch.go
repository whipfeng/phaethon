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
	"phaethon/util"
)

// 批量包操作：全网包清单（方案 A 按需查询）、批量拉取、批量激活。
// 设计与两阶段语义见 docs/plans/batch-package-operations.md：
// P1 预检投票是严格门禁（有 no 一个未开始）；P2 逐节点异步激活、失败隔离。

const (
	batchTargetConcurrency = 4                 // 目标级并发
	batchActivateTimeout   = 120 * time.Second // 单目标激活收敛上限
	batchVoteTimeout       = 15 * time.Second
	batchPullTimeout       = 300 * time.Second
	batchPinPollInterval   = 10 * time.Second
	batchMaxFetchBytes     = 256 << 20
)

// batchJobsMu 串行化 Job 的读取-变更-落库，避免并发目标更新互相覆盖。
var batchJobsMu sync.Mutex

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

// saveBatchJob 落库（持锁）并 bump batch topic。
func saveBatchJob(job *db.BatchJob) {
	batchJobsMu.Lock()
	defer batchJobsMu.Unlock()
	if err := db.PutBatchJob(job); err != nil {
		util.LogModuleError("admin", "batch job %s save failed: %v", job.ID, err)
	}
	db.BumpRuntimeVersion("batch")
}

// setBatchTarget 带锁更新目标子状态并落库，同时 bump batch topic
// （控制台经 SSE 收到版本变化后重拉 Job 进度）。
func setBatchTarget(job *db.BatchJob, node, state, reason string) {
	batchJobsMu.Lock()
	defer batchJobsMu.Unlock()
	job.SetTarget(node, state, reason)
	if err := db.PutBatchJob(job); err != nil {
		util.LogModuleError("admin", "batch job %s target %s save failed: %v", job.ID, node, err)
	}
	db.BumpRuntimeVersion("batch")
}

func loadBatchJob(id string) (*db.BatchJob, error) {
	batchJobsMu.Lock()
	defer batchJobsMu.Unlock()
	return db.GetBatchJob(id)
}

// ---------- 节点侧端点 ----------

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
	// 由本端在源节点的公开清单里解析出源侧 ID。
	if body.Source == "" || body.Version == "" || body.Platform == "" || body.Arch == "" {
		httpError(w, "source, version, platform and arch required", http.StatusBadRequest)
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
	ctx, cancel := context.WithTimeout(context.Background(), batchPullTimeout)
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

	meta, err := signing.VerifyPkgMeta(tmpName, signing.PublicKey)
	if err != nil {
		return "", nil, fmt.Errorf("verify failed: %w", err)
	}

	// 去重键与 receive 一致：(platform, arch, version)。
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
// P1 预检投票：本节点能否激活该包。
func (s *AdminServer) apiPackageValidateActivate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Version  string `json:"version"`
		Platform string `json:"platform"`
		Arch     string `json:"arch"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpError(w, "decode fail", http.StatusBadRequest)
		return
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
	pkgPath := filepath.Join(packagesDir, meta.ID+".pkg")
	if _, err := signing.VerifyPkgMeta(pkgPath, signing.PublicKey); err != nil {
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
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
				if err != nil {
					entry.Error = err.Error()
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

// ---------- 批量协调端点 ----------

// apiBatchPull handles POST /api/batch/pull {id, source, targets[]} —
// 批量拉取：逐目标通知其自己执行拉取（节点自主），异步 Job 跟踪。
func (s *AdminServer) apiBatchPull(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.meshHTTPClient == nil {
		httpError(w, "mesh http client unavailable", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Version  string   `json:"version"`
		Platform string   `json:"platform"`
		Arch     string   `json:"arch"`
		Source   string   `json:"source"`
		Targets  []string `json:"targets"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpError(w, "decode fail", http.StatusBadRequest)
		return
	}
	if body.Source == "" || body.Version == "" || body.Platform == "" || body.Arch == "" || len(body.Targets) == 0 {
		httpError(w, "source, version, platform, arch and targets required", http.StatusBadRequest)
		return
	}

	job := &db.BatchJob{
		ID:        db.NewBatchJobID(),
		Type:      db.BatchTypePull,
		PackageID: "",
		Version:   body.Version,
		Platform:  body.Platform,
		Arch:      body.Arch,
		Source:    body.Source,
		Phase:     db.BatchPhasePreparing,
		CreatedAt: time.Now(),
	}
	for _, t := range body.Targets {
		job.Targets = append(job.Targets, db.BatchTarget{Node: t, State: db.BatchTargetPending})
	}
	saveBatchJob(job)
	util.LogModuleInfo("admin", "batch pull job %s: package=%s/%s/%s source=%s targets=%d", job.ID, body.Version, body.Platform, body.Arch, body.Source, len(body.Targets))
	go s.runPullJob(job.ID)
	jsonResponse(w, map[string]interface{}{"id": job.ID, "phase": job.Phase, "targets": len(job.Targets)})
}

// runPullJob 执行批量拉取：逐目标通知其自己拉取（不重启，无需独立 P1）。
func (s *AdminServer) runPullJob(jobID string) {
	job, err := loadBatchJob(jobID)
	if err != nil || job == nil {
		util.LogModuleError("admin", "batch pull %s: load failed: %v", jobID, err)
		return
	}
	sem := make(chan struct{}, batchTargetConcurrency)
	var wg sync.WaitGroup
	for i := range job.Targets {
		node := job.Targets[i].Node
		wg.Add(1)
		sem <- struct{}{}
		go func(node string) {
			defer wg.Done()
			defer func() { <-sem }()
			setBatchTarget(job, node, db.BatchTargetPulling, "")
			if err := s.instructPull(node, job.Source, job.Version, job.Platform, job.Arch); err != nil {
				setBatchTarget(job, node, db.BatchTargetFailed, err.Error())
			} else {
				setBatchTarget(job, node, db.BatchTargetPulled, "")
			}
		}(node)
	}
	wg.Wait()
	batchJobsMu.Lock()
	job.Phase = batchFinalPhase(job)
	if err := db.PutBatchJob(job); err != nil {
		util.LogModuleError("admin", "batch job %s save failed: %v", job.ID, err)
	}
	batchJobsMu.Unlock()
	util.LogModuleInfo("admin", "batch pull job %s finished: %s", job.ID, job.Phase)
}

// instructPull 通知目标节点自己从源拉包。
func (s *AdminServer) instructPull(target, source, version, platform, arch string) error {
	url := fmt.Sprintf("https://%s/api/packages/pull", mesh.NodeDomain(target))
	payload, _ := json.Marshal(map[string]string{"source": source, "version": version, "platform": platform, "arch": arch})
	ctx, cancel := context.WithTimeout(context.Background(), batchPullTimeout)
	defer cancel()
	req, _, err := s.authedRequest(ctx, http.MethodPost, url, strings.NewReader(string(payload)))
	if err != nil {
		return err
	}
	resp, err := s.meshHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return fmt.Errorf("target status %d: %s", resp.StatusCode, string(body))
	}
	return nil
}

// apiBatchActivate handles POST /api/batch/activate {id, waves [][]string} —
// 批量激活：P1 逐目标预检投票 → 全 yes 自动 P2 按波激活；有 no 进 blocked 待裁决。
func (s *AdminServer) apiBatchActivate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Version  string     `json:"version"`
		Platform string     `json:"platform"`
		Arch     string     `json:"arch"`
		Waves    [][]string `json:"waves"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpError(w, "decode fail", http.StatusBadRequest)
		return
	}
	if body.Version == "" || body.Platform == "" || body.Arch == "" || len(body.Waves) == 0 {
		httpError(w, "version, platform, arch and waves required", http.StatusBadRequest)
		return
	}

	job := &db.BatchJob{
		ID:        db.NewBatchJobID(),
		Type:      db.BatchTypeActivate,
		PackageID: "",
		Version:   body.Version,
		Platform:  body.Platform,
		Arch:      body.Arch,
		Waves:     body.Waves,
		Phase:     db.BatchPhasePreparing,
		CreatedAt: time.Now(),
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
			job.Targets = append(job.Targets, db.BatchTarget{Node: t, State: db.BatchTargetPending})
		}
	}
	saveBatchJob(job)
	util.LogModuleInfo("admin", "batch activate job %s: package=%s/%s/%s waves=%d targets=%d", job.ID, body.Version, body.Platform, body.Arch, len(body.Waves), len(job.Targets))
	go s.runActivateJob(job.ID)
	jsonResponse(w, map[string]interface{}{"id": job.ID, "phase": job.Phase, "targets": len(job.Targets)})
}

// runActivateJob 驱动激活 Job：从 job.WaveIndex 起逐波 P1→P2。
func (s *AdminServer) runActivateJob(jobID string) {
	job, err := loadBatchJob(jobID)
	if err != nil || job == nil {
		util.LogModuleError("admin", "batch activate %s: load failed: %v", jobID, err)
		return
	}
	s.runActivateWaves(job, nil)
}

// runActivateWaves 执行波次循环。filter 非 nil 时只驱动其中的目标
// （blocked 后按子集放行 / partial 后重试），其余目标保持现状态。
func (s *AdminServer) runActivateWaves(job *db.BatchJob, filter map[string]bool) {
	selected := func(node string) bool {
		return filter == nil || filter[node]
	}
	for w := job.WaveIndex; w < len(job.Waves); w++ {
		wave := job.Waves[w]

		// P1：预检投票（严格门禁）
		var mu sync.Mutex
		votes := map[string]*db.BatchTarget{}
		sem := make(chan struct{}, batchTargetConcurrency)
		var wg sync.WaitGroup
		for _, node := range wave {
			if !selected(node) {
				continue
			}
			wg.Add(1)
			sem <- struct{}{}
			go func(node string) {
				defer wg.Done()
				defer func() { <-sem }()
				t := s.voteActivate(node, job.Version, job.Platform, job.Arch)
				if t.LocalID != "" {
					if tt := job.Target(node); tt != nil {
						tt.LocalID = t.LocalID
					}
				}
				mu.Lock()
				votes[node] = &t
				mu.Unlock()
				setBatchTarget(job, node, t.State, t.Reason)
			}(node)
		}
		wg.Wait()

		var noVotes []string
		mu.Lock()
		for _, node := range wave {
			if !selected(node) {
				continue
			}
			if v, ok := votes[node]; ok && v.State == db.BatchTargetPrepareNo {
				noVotes = append(noVotes, fmt.Sprintf("%s: %s", node, v.Reason))
			}
		}
		mu.Unlock()
		if len(noVotes) > 0 {
			// P1 门禁：有 no 票，一个未开始；Job 挂起待操作员裁决。
			batchJobsMu.Lock()
			job.Phase = db.BatchPhaseBlocked
			job.WaveIndex = w
			if err := db.PutBatchJob(job); err != nil {
				util.LogModuleError("admin", "batch job %s save failed: %v", job.ID, err)
			}
			db.BumpRuntimeVersion("batch")
			batchJobsMu.Unlock()
			util.LogModuleWarn("admin", "batch activate %s blocked at wave %d: %s",
				job.ID, w+1, strings.Join(noVotes, "; "))
			return
		}

		// P2：波内并行激活 + 逐目标收敛验证
		var failMu sync.Mutex
		var failures []string
		for _, node := range wave {
			if !selected(node) {
				continue
			}
			wg.Add(1)
			sem <- struct{}{}
			go func(node string) {
				defer wg.Done()
				defer func() { <-sem }()
				tt := job.Target(node)
				localID := ""
				if tt != nil {
					localID = tt.LocalID
				}
				if localID == "" {
					setBatchTarget(job, node, db.BatchTargetFailed, "no local package id (P1 vote missing)")
					failMu.Lock()
					failures = append(failures, fmt.Sprintf("%s: no local package id", node))
					failMu.Unlock()
					return
				}
				setBatchTarget(job, node, db.BatchTargetActivating, "")
				if err := s.instructAndVerifyActivate(node, localID, job.Version); err != nil {
					setBatchTarget(job, node, db.BatchTargetFailed, err.Error())
					failMu.Lock()
					failures = append(failures, fmt.Sprintf("%s: %s", node, err.Error()))
					failMu.Unlock()
				} else {
					setBatchTarget(job, node, db.BatchTargetDone, "")
				}
			}(node)
		}
		wg.Wait()

		// 波内有失败：暂停（失败隔离），剩余波次由操作员决定
		if len(failures) > 0 {
			batchJobsMu.Lock()
			job.Phase = db.BatchPhasePartial
			job.WaveIndex = w + 1
			if err := db.PutBatchJob(job); err != nil {
				util.LogModuleError("admin", "batch job %s save failed: %v", job.ID, err)
			}
			db.BumpRuntimeVersion("batch")
			batchJobsMu.Unlock()
			util.LogModuleWarn("admin", "batch activate %s wave %d partial: %s",
				job.ID, w+1, strings.Join(failures, "; "))
			return
		}
		batchJobsMu.Lock()
		job.WaveIndex = w + 1
		if err := db.PutBatchJob(job); err != nil {
			util.LogModuleError("admin", "batch job %s save failed: %v", job.ID, err)
		}
		batchJobsMu.Unlock()
	}
	phase := batchFinalPhase(job)
	batchJobsMu.Lock()
	job.Phase = phase
	if err := db.PutBatchJob(job); err != nil {
		util.LogModuleError("admin", "batch job %s save failed: %v", job.ID, err)
	}
	batchJobsMu.Unlock()
	util.LogModuleInfo("admin", "batch activate job %s finished: %s", job.ID, job.Phase)
}

// voteActivate 调目标节点的预检端点（P1 投票），并捕获目标本地包 ID。
func (s *AdminServer) voteActivate(target, version, platform, arch string) db.BatchTarget {
	t := db.BatchTarget{Node: target, State: db.BatchTargetPrepareNo, UpdatedAt: time.Now()}
	url := fmt.Sprintf("https://%s/api/packages/validate-activate", mesh.NodeDomain(target))
	payload, _ := json.Marshal(map[string]string{"version": version, "platform": platform, "arch": arch})
	ctx, cancel := context.WithTimeout(context.Background(), batchVoteTimeout)
	defer cancel()
	req, _, err := s.authedRequest(ctx, http.MethodPost, url, strings.NewReader(string(payload)))
	if err != nil {
		t.Reason = err.Error()
		return t
	}
	resp, err := s.meshHTTPClient.Do(req)
	if err != nil {
		t.Reason = err.Error()
		return t
	}
	defer resp.Body.Close()
	var vr struct {
		OK      bool   `json:"ok"`
		Reason  string `json:"reason"`
		Version string `json:"version"`
		LocalID string `json:"local_id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&vr); err != nil {
		t.Reason = "decode vote: " + err.Error()
		return t
	}
	if vr.OK {
		t.State = db.BatchTargetPrepareOK
		t.Reason = ""
		t.LocalID = vr.LocalID
	} else {
		t.Reason = vr.Reason
	}
	return t
}

// instructAndVerifyActivate 通知目标激活并轮询其 pin 至目标版本。
func (s *AdminServer) instructAndVerifyActivate(target, pkgID, version string) error {
	// 预查 pin：目标已在目标版本（如上轮轮询超时但实际升级成功）时直接视为
	// 完成，避免重试时 P1 投 "already running" 造成困惑的 blocked 状态。
	if cur, err := s.fetchTargetPin(target); err == nil && cur == version {
		util.LogModuleInfo("admin", "batch activate %s: already at %s, skip activation", target, version)
		return nil
	}
	url := fmt.Sprintf("https://%s/api/packages/%s/activate", mesh.NodeDomain(target), pkgID)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	req, _, err := s.authedRequest(ctx, http.MethodPost, url, nil)
	if err != nil {
		return err
	}
	resp, err := s.meshHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("activate status %d: %s", resp.StatusCode, string(body))
	}
	util.LogModuleInfo("admin", "batch activate %s: activation requested, polling pin", target)

	deadline := time.Now().Add(batchActivateTimeout)
	for {
		time.Sleep(batchPinPollInterval)
		cur, err := s.fetchTargetPin(target)
		if err == nil && cur == version {
			return nil
		}
		if time.Now().After(deadline) {
			if err != nil {
				return fmt.Errorf("pin poll failed: %v", err)
			}
			return fmt.Errorf("pin still %s after %v", cur, batchActivateTimeout)
		}
	}
}

// fetchTargetPin 读取目标节点当前版本。
func (s *AdminServer) fetchTargetPin(target string) (string, error) {
	url := fmt.Sprintf("https://%s/api/packages/pin", mesh.NodeDomain(target))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _, err := s.authedRequest(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := s.meshHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var pr struct {
		Current string `json:"current"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&pr); err != nil {
		return "", err
	}
	return pr.Current, nil
}

// apiBatchItem handles /api/batch/{id}[/commit|/abort|/retry].
func (s *AdminServer) apiBatchItem(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/batch/")
	parts := strings.Split(path, "/")
	if parts[0] == "" {
		httpError(w, "job id required", http.StatusBadRequest)
		return
	}
	id := parts[0]
	if len(parts) == 1 {
		if r.Method != http.MethodGet {
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		job, err := loadBatchJob(id)
		if err != nil || job == nil {
			httpError(w, "job not found", http.StatusNotFound)
			return
		}
		jsonResponse(w, job)
		return
	}

	job, err := loadBatchJob(id)
	if err != nil || job == nil {
		httpError(w, "job not found", http.StatusNotFound)
		return
	}
	var body struct {
		Targets []string `json:"targets"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}

	switch parts[1] {
	case "commit":
		if r.Method != http.MethodPost || job.Phase != db.BatchPhaseBlocked {
			httpError(w, "commit requires blocked phase", http.StatusConflict)
			return
		}
		filter := map[string]bool{}
		batchJobsMu.Lock()
		for _, t := range body.Targets {
			if tt := job.Target(t); tt != nil {
				if tt.State == db.BatchTargetPrepareNo {
					tt.State = db.BatchTargetPrepareOK
					tt.Reason = "operator override"
				}
				filter[t] = true
			}
		}
		job.Phase = db.BatchPhaseCommitted
		if err := db.PutBatchJob(job); err != nil {
			batchJobsMu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		batchJobsMu.Unlock()
		go s.runActivateWaves(job, filter)
		jsonResponse(w, map[string]interface{}{"id": job.ID, "phase": job.Phase})

	case "abort":
		if r.Method != http.MethodPost || job.Phase != db.BatchPhaseBlocked {
			httpError(w, "abort requires blocked phase", http.StatusConflict)
			return
		}
		batchJobsMu.Lock()
		job.Phase = db.BatchPhaseAborted
		err := db.PutBatchJob(job)
		batchJobsMu.Unlock()
		if err != nil {
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		util.LogModuleInfo("admin", "batch job %s aborted by operator", job.ID)
		jsonResponse(w, map[string]interface{}{"id": job.ID, "phase": job.Phase})

	case "retry":
		if r.Method != http.MethodPost || (job.Phase != db.BatchPhasePartial && job.Phase != db.BatchPhaseAborted) {
			httpError(w, "retry requires partial phase", http.StatusConflict)
			return
		}
		filter := map[string]bool{}
		batchJobsMu.Lock()
		for _, t := range body.Targets {
			if tt := job.Target(t); tt != nil && (tt.State == db.BatchTargetFailed || tt.State == db.BatchTargetPrepareNo) {
				tt.State = db.BatchTargetPending
				tt.Reason = ""
				filter[t] = true
			}
		}
		if len(filter) == 0 {
			batchJobsMu.Unlock()
			httpError(w, "no retryable targets", http.StatusBadRequest)
			return
		}
		if job.Type == db.BatchTypePull {
			job.Phase = db.BatchPhasePreparing
			err := db.PutBatchJob(job)
			batchJobsMu.Unlock()
			if err != nil {
				httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
				return
			}
			go s.runPullTargets(job, filter)
			jsonResponse(w, map[string]interface{}{"id": job.ID, "phase": job.Phase})
			return
		}
		job.Phase = db.BatchPhaseCommitted
		job.WaveIndex = 0 // 重试目标可能分布在不同波，重走波循环（filter 控制实际驱动）
		err := db.PutBatchJob(job)
		batchJobsMu.Unlock()
		if err != nil {
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		go s.runActivateWaves(job, filter)
		jsonResponse(w, map[string]interface{}{"id": job.ID, "phase": job.Phase})

	default:
		httpError(w, "unknown action", http.StatusBadRequest)
	}
}

// runPullTargets 重试拉取子集。
func (s *AdminServer) runPullTargets(job *db.BatchJob, filter map[string]bool) {
	sem := make(chan struct{}, batchTargetConcurrency)
	var wg sync.WaitGroup
	for i := range job.Targets {
		t := &job.Targets[i]
		if !filter[t.Node] {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(t *db.BatchTarget) {
			defer wg.Done()
			defer func() { <-sem }()
			setBatchTarget(job, t.Node, db.BatchTargetPulling, "")
			if err := s.instructPull(t.Node, job.Source, job.Version, job.Platform, job.Arch); err != nil {
				setBatchTarget(job, t.Node, db.BatchTargetFailed, err.Error())
			} else {
				setBatchTarget(job, t.Node, db.BatchTargetPulled, "")
			}
		}(t)
	}
	wg.Wait()
	batchJobsMu.Lock()
	job.Phase = batchFinalPhase(job)
	if err := db.PutBatchJob(job); err != nil {
		util.LogModuleError("admin", "batch job %s save failed: %v", job.ID, err)
	}
	batchJobsMu.Unlock()
}

// batchFinalPhase 依目标状态归纳 Job 终态。
func batchFinalPhase(job *db.BatchJob) string {
	for _, t := range job.Targets {
		if t.State == db.BatchTargetFailed || t.State == db.BatchTargetPrepareNo {
			return db.BatchPhasePartial
		}
	}
	return db.BatchPhaseDone
}

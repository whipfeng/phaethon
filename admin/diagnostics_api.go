// 诊断快照端点（2026-12-02 edge-a 事故口子）：本节点 + network 聚合。
// 设计 docs/issues/edge-c-bulk-throughput-and-log-silence-20261202.md。
package admin

import (
	"encoding/json"
	"net/http"

	"phaethon/task"
	"phaethon/util"
)

// apiDiagnostics 本节点诊断快照（转发计数器/conntrack/分片统计/日志健康）。
func (s *AdminServer) apiDiagnostics(w http.ResponseWriter, r *http.Request) {
	snap := map[string]interface{}{}

	if s.consoleMesh != nil {
		snap["mesh"] = s.consoleMesh.DiagnosticsSnapshot()
	}
	if sched := task.Default(); sched != nil {
		snap["tasks"] = map[string]interface{}{"scheduled": sched.CountByState(task.StateScheduled), "running": sched.CountByState(task.StateRunning)}
	}
	path, size, maxSize := util.LogFileHealth()
	snap["log"] = map[string]interface{}{"path": path, "size": size, "max_size": maxSize}
	jsonResponse(w, snap)
}

// apiDiagnosticsNetwork 多节点诊断聚合（经控制台通道转发，中转零状态）。
func (s *AdminServer) apiDiagnosticsNetwork(w http.ResponseWriter, r *http.Request) {
	targets := r.URL.Query().Get("targets")
	if targets == "" {
		httpError(w, "targets required", http.StatusBadRequest)
		return
	}
	self := s.nodeIDForConsole()
	nodes := map[string]interface{}{}
	errs := map[string]string{}
	for _, target := range splitTargets(targets) {
		if target == "" {
			continue
		}
		if target == self {
			snap := map[string]interface{}{}
			if s.consoleMesh != nil {
				snap["mesh"] = s.consoleMesh.DiagnosticsSnapshot()
			}
			path, size, maxSize := util.LogFileHealth()
			snap["log"] = map[string]interface{}{"path": path, "size": size, "max_size": maxSize}
			nodes[target] = snap
			continue
		}
		var snap map[string]interface{}
		if err := s.consoleGet(target, "/api/diagnostics", &snap); err != nil {
			errs[target] = err.Error()
			continue
		}
		nodes[target] = snap
	}
	jsonResponse(w, map[string]interface{}{"nodes": nodes, "errors": errs})
}

// apiLogLevels 运行时日志级别（GET 当前 / POST 调整——诊断口子，免重启）。
func (s *AdminServer) apiLogLevels(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		jsonResponse(w, map[string]interface{}{
			"global":  util.CurrentLogLevelName(),
			"modules": util.ModuleLogLevels(),
		})
	case http.MethodPost:
		var body struct {
			Global  string            `json:"global,omitempty"`
			Modules map[string]string `json:"modules,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			httpError(w, "decode fail", http.StatusBadRequest)
			return
		}
		if body.Global != "" {
			if err := util.SetGlobalLogLevelByName(body.Global); err != nil {
				httpError(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		for module, level := range body.Modules {
			if err := util.SetModuleLogLevelByName(module, level); err != nil {
				httpError(w, "module "+module+": "+err.Error(), http.StatusBadRequest)
				return
			}
		}
		util.LogModuleInfo("admin", "log levels adjusted at runtime: global=%s modules=%v", body.Global, body.Modules)
		jsonResponse(w, map[string]interface{}{
			"global":  util.CurrentLogLevelName(),
			"modules": util.ModuleLogLevels(),
		})
	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func splitTargets(s string) []string {
	out := []string{}
	cur := ""
	for _, c := range s {
		if c == ',' {
			out = append(out, cur)
			cur = ""
			continue
		}
		cur += string(c)
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

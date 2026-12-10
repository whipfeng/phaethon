// 节点身份名单注入 API（设计 docs/plans/mesh-node-identity-pki-design.md §8）：
// 部署机 ca-issue roster 产物经此进入全网 gossip。验签在本节点 identity/
// 上下文内完成——签发在离线 CA，验证在全节点。
package admin

import (
	"encoding/json"
	"io"
	"net/http"

	"phaethon/identity"
	"phaethon/util"
)

// handleIdentityPolicy GET/POST /api/identity/policy。
// GET 返回当前生效授权策略；POST 注入 CA/授权方签发策略（验签 + epoch 单调 + 立即洪泛）。
func (s *AdminServer) handleIdentityPolicy(w http.ResponseWriter, r *http.Request) {
	if s.consoleMesh == nil {
		httpError(w, "mesh 未启用，无法处理授权策略", http.StatusServiceUnavailable)
		return
	}
	switch r.Method {
	case http.MethodGet:
		cur := s.consoleMesh.CurrentPolicy()
		if cur == nil {
			jsonResponse(w, map[string]interface{}{"policy": nil})
			return
		}
		jsonResponse(w, map[string]interface{}{"policy": cur})
	case http.MethodPost:
		body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			httpError(w, "读取请求体失败", http.StatusBadRequest)
			return
		}
		var policy identity.PolicyLSA
		if err := json.Unmarshal(body, &policy); err != nil {
			httpError(w, "策略 JSON 解析失败: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := s.consoleMesh.PublishPolicy(&policy); err != nil {
			util.LogModuleWarn("admin", "policy publish rejected: %v", err)
			httpError(w, err.Error(), http.StatusBadRequest)
			return
		}
		util.LogModuleInfo("admin", "policy published: epoch=%d entries=%d", policy.Epoch, len(policy.Entries))
		jsonResponse(w, map[string]string{"status": "ok"})
	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleIdentityRoster GET/POST /api/identity/roster。
// GET 返回当前生效名单；POST 注入 CA 签发名单（验签 + epoch 单调 + 立即洪泛）。
func (s *AdminServer) handleIdentityRoster(w http.ResponseWriter, r *http.Request) {
	if s.consoleMesh == nil {
		httpError(w, "mesh 未启用，无法处理名单", http.StatusServiceUnavailable)
		return
	}
	switch r.Method {
	case http.MethodGet:
		cur := s.consoleMesh.CurrentRoster()
		if cur == nil {
			jsonResponse(w, map[string]interface{}{"roster": nil})
			return
		}
		jsonResponse(w, map[string]interface{}{"roster": cur})
	case http.MethodPost:
		body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			httpError(w, "读取请求体失败", http.StatusBadRequest)
			return
		}
		var roster identity.RosterLSA
		if err := json.Unmarshal(body, &roster); err != nil {
			httpError(w, "名单 JSON 解析失败: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := s.consoleMesh.PublishRoster(&roster); err != nil {
			util.LogModuleWarn("admin", "roster publish rejected: %v", err)
			httpError(w, err.Error(), http.StatusBadRequest)
			return
		}
		util.LogModuleInfo("admin", "roster published: epoch=%d entries=%d", roster.Epoch, len(roster.Entries))
		jsonResponse(w, map[string]string{"status": "ok"})
	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

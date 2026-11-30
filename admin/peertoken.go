package admin

import (
	"encoding/json"
	"net/http"
	"strings"

	"phaethon/db"
	"phaethon/util"
)

// 节点凭据管理：协调器持有 {nodeId → api token}。
// 语义（2026-11-30 操作员拍板）：token 由目标节点管理员在目标节点控制台生成、
// 手动分发给协调器操作员录入——拿到 token = 目标节点显式授权协调器操作它。
// mesh 连通不构成管理授权；未录入 token 的节点批量操作直接跳过并报"未授权"。

// apiPeerTokens handles GET /api/peer-tokens — 列出已录入凭据的节点（token 掩码显示）。
func (s *AdminServer) apiPeerTokens(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	tokens, err := db.ListPeerTokens()
	if err != nil {
		httpError(w, "load fail: "+err.Error(), http.StatusInternalServerError)
		return
	}
	type entry struct {
		Node   string `json:"node"`
		Token  string `json:"token"` // 掩码：仅前后 4 位
		Length int    `json:"length"`
	}
	list := make([]entry, 0, len(tokens))
	for node, tk := range tokens {
		n := len(tk)
		masked := ""
		if n > 8 {
			masked = tk[:4] + "…" + tk[n-4:]
		} else {
			masked = strings.Repeat("•", n)
		}
		list = append(list, entry{Node: node, Token: masked, Length: n})
	}
	jsonResponse(w, list)
}

// apiPeerTokenItem handles /api/peer-tokens/{node}:
// PUT {token} 录入/更新；DELETE 收回授权。
func (s *AdminServer) apiPeerTokenItem(w http.ResponseWriter, r *http.Request) {
	node := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/peer-tokens/"), "/")
	if node == "" {
		httpError(w, "node required", http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodPut:
		var body struct {
			Token string `json:"token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			httpError(w, "decode fail", http.StatusBadRequest)
			return
		}
		if len(strings.TrimSpace(body.Token)) < 16 {
			httpError(w, "token too short (目标节点控制台的 API 密钥明文)", http.StatusBadRequest)
			return
		}
		if err := db.PutPeerToken(node, strings.TrimSpace(body.Token)); err != nil {
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		util.LogModuleInfo("admin", "peer token upserted for node %s", node)
		jsonResponse(w, map[string]interface{}{"node": node, "ok": true})

	case http.MethodDelete:
		if err := db.DeletePeerToken(node); err != nil {
			httpError(w, "delete fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		util.LogModuleInfo("admin", "peer token removed for node %s (授权收回)", node)
		jsonResponse(w, map[string]interface{}{"node": node, "ok": true})

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

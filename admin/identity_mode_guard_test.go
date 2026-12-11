package admin

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"phaethon/config"
	"phaethon/db"
	"phaethon/identity"
	"phaethon/mesh"
)

// TestMeshConfigNodeIDGuard：identity/ 已部署时，mesh 配置接口拒绝修改
// nodeID（设计 D3：nodeID 唯一来源证书 CN，改名走换证流程）。
func TestMeshConfigNodeIDGuard(t *testing.T) {
	if err := db.Init(filepath.Join(t.TempDir(), "nodeid-guard-test.db")); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	id := genTestIdentity(t, "self")
	identity.SetCurrent(id)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	prev := mesh.GlobalMeshManager
	_, meshSubnet, _ := net.ParseCIDR("100.0.0.0/16")
	vip := mesh.DeriveVIPFromSubnet(meshSubnet)
	mgr := mesh.NewMeshManager("self", vip, nil, meshSubnet, "100.0.0.0/16", nil, nil, meshSubnet, 24)
	mesh.GlobalMeshManager = mgr
	t.Cleanup(func() { mesh.GlobalMeshManager = prev })

	s := NewAdminServer(nil)
	// 预置 mesh 配置（PUT 校验要求 node-id 非空；optional 混跑期回落语义）。
	if err := db.PutMeshConfig(&config.MeshConfig{NodeID: "self", Subnet: "100.0.0.0/16"}); err != nil {
		t.Fatalf("seed mesh config: %v", err)
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.apiConfigMesh(w, r)
	})

	// PUT 修改 node-id → 400。
	body, _ := json.Marshal(map[string]interface{}{
		"node-id": "someone-else",
	})
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/config/mesh", bytes.NewReader(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT node-id change: status %d body=%s, want 400", rec.Code, rec.Body.String())
	}

	// PUT 不带 node-id（只改其他字段）→ 放行。
	body, _ = json.Marshal(map[string]interface{}{
		"identity-mode": "required",
	})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/config/mesh", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT identity-mode: status %d body=%s, want 200", rec.Code, rec.Body.String())
	}

	// PUT 非法 identity-mode → 400。
	body, _ = json.Marshal(map[string]interface{}{
		"identity-mode": "bogus",
	})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/config/mesh", bytes.NewReader(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT bogus identity-mode: status %d, want 400", rec.Code)
	}

	// PUT 非法 policy-mode → 400；合法 required → 持久化。
	body, _ = json.Marshal(map[string]interface{}{
		"policy-mode": "bogus",
	})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/config/mesh", bytes.NewReader(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT bogus policy-mode: status %d, want 400", rec.Code)
	}
	body, _ = json.Marshal(map[string]interface{}{
		"policy-mode": "required",
	})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/config/mesh", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT policy-mode: status %d body=%s, want 200", rec.Code, rec.Body.String())
	}
	if persisted, err := db.GetMeshConfig(); err != nil || persisted == nil || persisted.PolicyMode != config.PolicyModeRequired {
		t.Fatalf("persisted policy-mode = %+v, err=%v", persisted, err)
	}

	// PUT subnet 不在 mesh network 内 → 400。
	body, _ = json.Marshal(map[string]interface{}{
		"subnet": "10.0.0.0/16",
	})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/config/mesh", bytes.NewReader(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT out-of-network subnet: status %d, want 400", rec.Code)
	}

	// PUT 非法 subnet-prefix-len → 400；合法值持久化。
	body, _ = json.Marshal(map[string]interface{}{
		"subnet-prefix-len": 31,
	})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/config/mesh", bytes.NewReader(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT invalid subnet-prefix-len: status %d, want 400", rec.Code)
	}
	body, _ = json.Marshal(map[string]interface{}{
		"subnet-prefix-len": 20,
	})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/config/mesh", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT subnet-prefix-len: status %d body=%s", rec.Code, rec.Body.String())
	}
	if persisted, err := db.GetMeshConfig(); err != nil || persisted == nil || persisted.SubnetPrefixLen != 20 {
		t.Fatalf("persisted subnet-prefix-len = %+v, err=%v", persisted, err)
	}

	// PUT 非法 e2e-mode → 400。
	body, _ = json.Marshal(map[string]interface{}{
		"e2e-mode": "bogus",
	})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/config/mesh", bytes.NewReader(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT bogus e2e-mode: status %d, want 400", rec.Code)
	}

	// PUT 合法 e2e-mode → 持久化；E2E 尚未启用时提示重启。
	body, _ = json.Marshal(map[string]interface{}{
		"e2e-mode": "required",
	})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/config/mesh", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT e2e-mode: status %d body=%s, want 200", rec.Code, rec.Body.String())
	}
	persisted, err := db.GetMeshConfig()
	if err != nil || persisted == nil {
		t.Fatalf("reload mesh config: %v", err)
	}
	if persisted.E2EMode != config.E2EModeRequired {
		t.Fatalf("persisted e2e-mode=%q want required", persisted.E2EMode)
	}
}

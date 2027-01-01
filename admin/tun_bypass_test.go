package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"phaethon/config"
	"phaethon/db"
	"phaethon/tun"
)

func TestTUNBypassGatewayPlatformGuard(t *testing.T) {
	if err := db.Init(filepath.Join(t.TempDir(), "tun-bypass-test.db")); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	s := &AdminServer{config: &config.AdminConfig{}}

	rec := httptest.NewRecorder()
	s.apiTUN(rec, httptest.NewRequest(http.MethodGet, "/api/tun", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/tun: status %d body %s", rec.Code, rec.Body.String())
	}
	var status map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode GET response: %v", err)
	}
	supported, _ := status["bypassGatewaySupported"].(bool)
	if supported != tun.BypassGatewaySupported() {
		t.Fatalf("bypassGatewaySupported = %v, want %v", supported, tun.BypassGatewaySupported())
	}
	if enabled, _ := status["bypassGateway"].(bool); enabled {
		t.Fatal("bypassGateway must not be reported enabled before it is configured")
	}

	rec = httptest.NewRecorder()
	s.apiTUN(rec, httptest.NewRequest(http.MethodPatch, "/api/tun", strings.NewReader(`{"bypassGateway":true}`)))
	if runtime.GOOS == "linux" {
		if rec.Code != http.StatusOK {
			t.Fatalf("PATCH bypassGateway=true on linux: status %d body %s", rec.Code, rec.Body.String())
		}
		cfg, _ := db.GetTUNConfig()
		if cfg == nil || !cfg.IsBypassGateway() {
			t.Fatal("bypassGateway=true was not persisted on linux")
		}
		return
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PATCH bypassGateway=true on %s: status %d, want 400 (body %s)", runtime.GOOS, rec.Code, rec.Body.String())
	}
	cfg, _ := db.GetTUNConfig()
	if cfg != nil && cfg.IsBypassGateway() {
		t.Fatal("unsupported platform persisted bypassGateway=true")
	}
}

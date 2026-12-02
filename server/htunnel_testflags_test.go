package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"phaethon/config"
)

func TestHTServerWSDisabled(t *testing.T) {
	t.Setenv("PHAETHON_HT_SERVER_NO_WS", "")
	if htServerWSDisabledFor(39001) {
		t.Fatal("默认应关闭（WS 正常提供）")
	}
	t.Setenv("PHAETHON_HT_SERVER_NO_WS", "1")
	if !htServerWSDisabledFor(39001) || !htServerWSDisabledFor(<HT_PORT>) {
		t.Fatal("=1 应对所有端口开启")
	}
	t.Setenv("PHAETHON_HT_SERVER_NO_WS", "39001")
	if !htServerWSDisabledFor(39001) {
		t.Fatal("端口命中应开启")
	}
	if htServerWSDisabledFor(<HT_PORT>) {
		t.Fatal("未命中端口应关闭（生产端点不受影响）")
	}
	t.Setenv("PHAETHON_HT_SERVER_NO_WS", "0")
	if htServerWSDisabledFor(39001) {
		t.Fatal("=0 应关闭")
	}
}

// TestServeHTTPRefusesWSWhenDisabled：开关置位后，WS 升级请求被拒（404），
// 客户端探测随之失败，降级链（probe → BIND → MESH leg）才可能被端到端走通。
// （开关关闭时的放行路径需要 Hijack 支撑，由集成环境覆盖；off 语义见上一个
// 测试。）
func TestServeHTTPRefusesWSWhenDisabled(t *testing.T) {
	s := &HTunnelServer{Password: "test", BaseServer: BaseServer{Mapping: &config.Mapping{Port: 39001}}}
	t.Setenv("PHAETHON_HT_SERVER_NO_WS", "1")
	req := httptest.NewRequest(http.MethodGet, "https://ht.test/ws/conn-1", nil)
	req.Header.Set("Upgrade", "websocket")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("WS 升级应被拒为 404: %d body=%s", rec.Code, rec.Body.String())
	}
}

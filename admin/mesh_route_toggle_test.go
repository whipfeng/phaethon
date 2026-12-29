package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"phaethon/config"
	"phaethon/db"
)

func putMeshToggleFixture(t *testing.T) *config.MeshConfig {
	t.Helper()
	initPublishTestDB(t)
	cfg := &config.MeshConfig{
		Advertise:      []string{"10.0.0.0/8", "198.51.100.0/24"},
		DomainSuffixes: []string{"a.example", "b.example"},
	}
	cfg.EnsureEntryIDs()
	if err := db.PutMeshConfig(cfg); err != nil {
		t.Fatalf("put mesh config: %v", err)
	}
	return cfg
}

type advertiseEntry struct {
	ID      uint64 `json:"id"`
	CIDR    string `json:"cidr"`
	Enabled *bool  `json:"enabled"`
}

func getAdvertiseEntries(t *testing.T, s *AdminServer) []advertiseEntry {
	t.Helper()
	rec := httptest.NewRecorder()
	s.apiMeshAdvertise(rec, httptest.NewRequest(http.MethodGet, "/api/mesh/advertise", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET advertise status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var out []advertiseEntry
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode advertise: %v", err)
	}
	return out
}

func TestAdvertiseDisableKeepsEntryButFiltersActive(t *testing.T) {
	putMeshToggleFixture(t)
	s := NewAdminServer(&config.AdminConfig{Enabled: true})

	entries := getAdvertiseEntries(t, s)
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
	for _, e := range entries {
		if e.Enabled == nil || !*e.Enabled {
			t.Fatalf("entry %d enabled = %v, want true", e.ID, e.Enabled)
		}
	}
	target := entries[0]

	body := `{"enabled": false}`
	req := httptest.NewRequest(http.MethodPut, "/api/mesh/advertise/"+strconv.FormatUint(target.ID, 10), strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.apiMeshAdvertiseItem(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable status = %d, body=%s", rec.Code, rec.Body.String())
	}

	// Entry must still be listed (kept, not deleted) with enabled=false.
	after := getAdvertiseEntries(t, s)
	if len(after) != 2 {
		t.Fatalf("after disable entries = %d, want 2 (entry must be kept)", len(after))
	}
	var found bool
	for _, e := range after {
		if e.ID == target.ID {
			found = true
			if e.Enabled == nil || *e.Enabled {
				t.Fatalf("entry %d enabled = %v, want false", e.ID, e.Enabled)
			}
		}
	}
	if !found {
		t.Fatalf("disabled entry %d disappeared from the list", target.ID)
	}

	// Data-plane view must exclude it.
	saved, err := db.GetMeshConfig()
	if err != nil || saved == nil {
		t.Fatalf("load mesh config: %v", err)
	}
	active := saved.ActiveAdvertise()
	if len(active) != 1 {
		t.Fatalf("ActiveAdvertise = %v, want 1 entry", active)
	}
	for _, cidr := range active {
		if cidr == target.CIDR {
			t.Fatalf("disabled CIDR %s still active", cidr)
		}
	}

	// Deleting the parked entry must not leave a stale disabled marker.
	req = httptest.NewRequest(http.MethodDelete, "/api/mesh/advertise/"+strconv.FormatUint(target.ID, 10), nil)
	rec = httptest.NewRecorder()
	s.apiMeshAdvertiseItem(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete status = %d, body=%s", rec.Code, rec.Body.String())
	}
	saved, _ = db.GetMeshConfig()
	if saved == nil {
		t.Fatal("mesh config gone after delete")
	}
	if len(saved.Advertise) != 1 {
		t.Fatalf("stored advertise = %v, want 1 entry", saved.Advertise)
	}
	for _, d := range saved.DisabledAdvertiseIDs {
		if d == target.ID {
			t.Fatalf("disabled marker %d survived delete", target.ID)
		}
	}
}

func TestDomainSuffixDisableKeepsEntry(t *testing.T) {
	cfg := putMeshToggleFixture(t)
	s := NewAdminServer(&config.AdminConfig{Enabled: true})
	id := cfg.DomainSuffixIDs[0]

	req := httptest.NewRequest(http.MethodPut, "/api/mesh/domain-suffixes/"+strconv.FormatUint(id, 10), strings.NewReader(`{"enabled":false}`))
	rec := httptest.NewRecorder()
	s.apiMeshDomainSuffixItem(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable status = %d, body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	s.apiMeshDomainSuffixes(rec, httptest.NewRequest(http.MethodGet, "/api/mesh/domain-suffixes", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d", rec.Code)
	}
	var list []struct {
		ID      uint64 `json:"id"`
		Suffix  string `json:"suffix"`
		Enabled *bool  `json:"enabled"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("entries = %d, want 2", len(list))
	}
	for _, e := range list {
		if e.ID == id && (e.Enabled == nil || *e.Enabled) {
			t.Fatalf("domain suffix %d enabled = %v, want false", e.ID, e.Enabled)
		}
	}

	saved, _ := db.GetMeshConfig()
	if got := saved.ActiveDomainSuffixes(); len(got) != 1 {
		t.Fatalf("ActiveDomainSuffixes = %v, want 1 entry", got)
	}
}

func getRouteSwitch(t *testing.T, s *AdminServer) bool {
	t.Helper()
	rec := httptest.NewRecorder()
	s.apiMeshRouteSwitch(rec, httptest.NewRequest(http.MethodGet, "/api/mesh/route-switch", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET route-switch status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Disabled bool `json:"disabled"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode route-switch: %v", err)
	}
	return out.Disabled
}

func putRouteSwitch(t *testing.T, s *AdminServer, disabled bool) {
	t.Helper()
	body := `{"disabled": false}`
	if disabled {
		body = `{"disabled": true}`
	}
	rec := httptest.NewRecorder()
	s.apiMeshRouteSwitch(rec, httptest.NewRequest(http.MethodPut, "/api/mesh/route-switch", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT route-switch status = %d, body=%s", rec.Code, rec.Body.String())
	}
}

func TestRouteSwitchDisablesAllAdvertisedLists(t *testing.T) {
	putMeshToggleFixture(t)
	s := NewAdminServer(&config.AdminConfig{Enabled: true})

	if getRouteSwitch(t, s) {
		t.Fatal("route switch must default to on")
	}
	putRouteSwitch(t, s, true)
	if !getRouteSwitch(t, s) {
		t.Fatal("route switch should report disabled after PUT")
	}

	saved, err := db.GetMeshConfig()
	if err != nil || saved == nil {
		t.Fatalf("load mesh config: %v", err)
	}
	if !saved.RoutesDisabled {
		t.Fatal("RoutesDisabled not persisted")
	}
	if len(saved.ActiveAdvertise()) != 0 || len(saved.ActiveDomainSuffixes()) != 0 {
		t.Fatalf("active lists must be empty with master off: %v / %v",
			saved.ActiveAdvertise(), saved.ActiveDomainSuffixes())
	}
	// Entries themselves must be kept.
	if len(saved.Advertise) != 2 || len(saved.DomainSuffixes) != 2 {
		t.Fatalf("entries must be kept: advertise=%v domain=%v", saved.Advertise, saved.DomainSuffixes)
	}

	putRouteSwitch(t, s, false)
	saved, _ = db.GetMeshConfig()
	if len(saved.ActiveAdvertise()) != 2 || len(saved.ActiveDomainSuffixes()) != 2 {
		t.Fatalf("active lists not restored: %v / %v", saved.ActiveAdvertise(), saved.ActiveDomainSuffixes())
	}
}

func staticRoutesFixture(t *testing.T) (*AdminServer, *config.MeshConfig) {
	t.Helper()
	initPublishTestDB(t)
	cfg := &config.MeshConfig{
		StaticRoutes: []config.MeshStaticRoute{
			{ID: 1, Prefix: "192.0.2.0/24", NodeIDs: []string{"ms9", "ms10"}},
		},
		StaticDomainSuffixes: []config.MeshStaticDomainSuffix{
			{ID: 2, Suffix: "googlevideo.com", NodeIDs: []string{"ms9"}},
		},
	}
	if err := db.PutMeshConfig(cfg); err != nil {
		t.Fatalf("put mesh config: %v", err)
	}
	return NewAdminServer(&config.AdminConfig{Enabled: true}), cfg
}

func TestStaticPrefixRouteToggleKeepsEntry(t *testing.T) {
	s, _ := staticRoutesFixture(t)

	rec := httptest.NewRecorder()
	s.apiMeshStaticRoutes(rec, httptest.NewRequest(http.MethodGet, "/api/mesh/static-routes", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d", rec.Code)
	}
	var list []struct {
		ID      uint64   `json:"id"`
		Prefix  string   `json:"prefix"`
		NodeIDs []string `json:"node-ids"`
		Enabled *bool    `json:"enabled"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(list) != 1 || list[0].Enabled == nil || !*list[0].Enabled {
		t.Fatalf("initial static route payload = %+v, want enabled=true", list)
	}

	// Disable: entry stays listed with enabled=false, config marks Disabled.
	rec = httptest.NewRecorder()
	s.apiMeshStaticRouteItem(rec, httptest.NewRequest(http.MethodPut, "/api/mesh/static-routes/1", strings.NewReader(`{"enabled":false}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("disable status = %d body=%s", rec.Code, rec.Body.String())
	}
	saved, _ := db.GetMeshConfig()
	if len(saved.StaticRoutes) != 1 || !saved.StaticRoutes[0].Disabled {
		t.Fatalf("disabled static route not persisted: %+v", saved.StaticRoutes)
	}
	if len(saved.StaticRoutes[0].NodeIDs) != 2 {
		t.Fatalf("disable wiped node-ids: %+v", saved.StaticRoutes[0])
	}

	// Re-enable.
	rec = httptest.NewRecorder()
	s.apiMeshStaticRouteItem(rec, httptest.NewRequest(http.MethodPut, "/api/mesh/static-routes/1", strings.NewReader(`{"enabled":true}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("enable status = %d body=%s", rec.Code, rec.Body.String())
	}
	saved, _ = db.GetMeshConfig()
	if saved.StaticRoutes[0].Disabled {
		t.Fatal("static route still disabled after enable")
	}

	// Full edit still works.
	rec = httptest.NewRecorder()
	s.apiMeshStaticRouteItem(rec, httptest.NewRequest(http.MethodPut, "/api/mesh/static-routes/1", strings.NewReader(`{"prefix":"198.51.100.0/24","node-ids":["ms10"]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("edit status = %d body=%s", rec.Code, rec.Body.String())
	}
	saved, _ = db.GetMeshConfig()
	if saved.StaticRoutes[0].Prefix != "198.51.100.0/24" || len(saved.StaticRoutes[0].NodeIDs) != 1 || saved.StaticRoutes[0].NodeIDs[0] != "ms10" {
		t.Fatalf("edit not applied: %+v", saved.StaticRoutes[0])
	}
}

func TestStaticDomainRouteToggleKeepsEntry(t *testing.T) {
	s, _ := staticRoutesFixture(t)

	rec := httptest.NewRecorder()
	s.apiMeshStaticDomainSuffixItem(rec, httptest.NewRequest(http.MethodPut, "/api/mesh/static-domain-suffixes/2", strings.NewReader(`{"enabled":false}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("disable status = %d body=%s", rec.Code, rec.Body.String())
	}
	saved, _ := db.GetMeshConfig()
	if len(saved.StaticDomainSuffixes) != 1 || !saved.StaticDomainSuffixes[0].Disabled {
		t.Fatalf("disabled static domain route not persisted: %+v", saved.StaticDomainSuffixes)
	}

	rec = httptest.NewRecorder()
	s.apiMeshStaticDomainSuffixes(rec, httptest.NewRequest(http.MethodGet, "/api/mesh/static-domain-suffixes", nil))
	var list []struct {
		ID      uint64 `json:"id"`
		Suffix  string `json:"suffix"`
		Enabled *bool  `json:"enabled"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(list) != 1 || list[0].Enabled == nil || *list[0].Enabled {
		t.Fatalf("GET payload = %+v, want enabled=false kept in list", list)
	}
}

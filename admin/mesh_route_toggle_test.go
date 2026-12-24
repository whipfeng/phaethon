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

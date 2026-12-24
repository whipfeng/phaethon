package config

import "testing"

func newToggleFixture(t *testing.T) *MeshConfig {
	t.Helper()
	m := &MeshConfig{
		Advertise:      []string{"10.0.0.0/8", "198.51.100.0/24"},
		DomainSuffixes: []string{"a.example", "b.example"},
	}
	m.EnsureEntryIDs()
	return m
}

func TestActiveAdvertiseSkipsDisabledEntry(t *testing.T) {
	m := newToggleFixture(t)
	disabledID := m.AdvertiseIDs[0]

	if !m.AdvertiseEntryEnabled(disabledID) {
		t.Fatal("entries must start enabled")
	}
	m.SetAdvertiseEntryEnabled(disabledID, false)
	if m.AdvertiseEntryEnabled(disabledID) {
		t.Fatal("entry should report disabled")
	}

	active := m.ActiveAdvertise()
	if len(active) != 1 || active[0] != "198.51.100.0/24" {
		t.Fatalf("ActiveAdvertise = %v, want only 198.51.100.0/24", active)
	}
	// The stored list keeps the parked entry for the console.
	if len(m.Advertise) != 2 {
		t.Fatalf("stored advertise length = %d, want 2", len(m.Advertise))
	}

	m.SetAdvertiseEntryEnabled(disabledID, true)
	if got := m.ActiveAdvertise(); len(got) != 2 {
		t.Fatalf("re-enabled ActiveAdvertise = %v, want both entries", got)
	}
}

func TestActiveDomainSuffixesSkipsDisabledEntry(t *testing.T) {
	m := newToggleFixture(t)
	id := m.DomainSuffixIDs[1]

	m.SetDomainSuffixEntryEnabled(id, false)
	if got := m.ActiveDomainSuffixes(); len(got) != 1 || got[0] != "a.example" {
		t.Fatalf("ActiveDomainSuffixes = %v, want only a.example", got)
	}
	if m.DomainSuffixEntryEnabled(id) {
		t.Fatal("domain suffix should report disabled")
	}

	// Toggling twice must not duplicate the ID in the parked list.
	m.SetDomainSuffixEntryEnabled(id, false)
	count := 0
	for _, d := range m.DisabledDomainSuffixIDs {
		if d == id {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("disabled ID duplicated %d times: %v", count, m.DisabledDomainSuffixIDs)
	}
}

func TestPruneDisabledEntryIDsDropsStaleIDs(t *testing.T) {
	m := newToggleFixture(t)
	gone := m.AdvertiseIDs[1]
	m.SetAdvertiseEntryEnabled(gone, false)

	// Simulate deletion: drop the entry from the value/ID lists only.
	m.Advertise = m.Advertise[:1]
	m.AdvertiseIDs = m.AdvertiseIDs[:1]

	if !m.PruneDisabledEntryIDs() {
		t.Fatal("PruneDisabledEntryIDs should report the stale marker")
	}
	for _, d := range m.DisabledAdvertiseIDs {
		if d == gone {
			t.Fatalf("stale disabled ID %d survived pruning", gone)
		}
	}
	if m.PruneDisabledEntryIDs() {
		t.Fatal("second prune must be a no-op")
	}
}

func TestActiveListsWithoutIDsTreatAllAsEnabled(t *testing.T) {
	// Legacy config (no IDs backfilled yet): nothing may be filtered out.
	m := &MeshConfig{
		Advertise:      []string{"10.0.0.0/8"},
		DomainSuffixes: []string{"legacy.example"},
	}
	if got := m.ActiveAdvertise(); len(got) != 1 || got[0] != "10.0.0.0/8" {
		t.Fatalf("ActiveAdvertise = %v, want the legacy entry", got)
	}
	if got := m.ActiveDomainSuffixes(); len(got) != 1 || got[0] != "legacy.example" {
		t.Fatalf("ActiveDomainSuffixes = %v, want the legacy entry", got)
	}
}

func TestRoutesDisabledMasterSwitchOverridesEntryState(t *testing.T) {
	m := newToggleFixture(t)
	// Park one entry so we can verify the per-entry state survives the master
	// switch round-trip.
	m.SetAdvertiseEntryEnabled(m.AdvertiseIDs[0], false)
	if got := m.ActiveAdvertise(); len(got) != 1 {
		t.Fatalf("ActiveAdvertise before master off = %v, want 1 entry", got)
	}

	m.RoutesDisabled = true
	if got := m.ActiveAdvertise(); len(got) != 0 {
		t.Fatalf("ActiveAdvertise with master off = %v, want empty", got)
	}
	if got := m.ActiveDomainSuffixes(); len(got) != 0 {
		t.Fatalf("ActiveDomainSuffixes with master off = %v, want empty", got)
	}

	m.RoutesDisabled = false
	if got := m.ActiveAdvertise(); len(got) != 1 {
		t.Fatalf("ActiveAdvertise after master on = %v, want the previously enabled entry", got)
	}
	if got := m.ActiveDomainSuffixes(); len(got) != 2 {
		t.Fatalf("ActiveDomainSuffixes after master on = %v, want both entries", got)
	}
	if m.AdvertiseEntryEnabled(m.AdvertiseIDs[0]) {
		t.Fatal("per-entry disabled marker must survive the master switch")
	}
}

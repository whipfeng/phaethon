package mesh

import (
	"net"
	"testing"
	"time"
)

// TestDNSCacheCaseInsensitive verifies cache keys are normalized to lowercase:
// resolvers vary in case and a case mismatch must not defeat the cache.
func TestDNSCacheCaseInsensitive(t *testing.T) {
	c := NewDNSCache()
	src := net.ParseIP("203.0.113.10")
	c.Set(src, "Loc.QG.phn", net.ParseIP("100.0.0.5"), time.Minute)

	if got := c.Get(src, "loc.qg.phn"); got == nil || !got.Equal(net.ParseIP("100.0.0.5")) {
		t.Fatalf("Get(lowercase) = %v, want 100.0.0.5", got)
	}
	if got := c.Get(src, "LOC.QG.PHN"); got == nil || !got.Equal(net.ParseIP("100.0.0.5")) {
		t.Fatalf("Get(uppercase) = %v, want 100.0.0.5", got)
	}

	c.Set(src, "loc.qg.phn", net.ParseIP("100.0.0.6"), time.Minute)
	if got := c.Get(src, "Loc.QG.phn"); got == nil || !got.Equal(net.ParseIP("100.0.0.6")) {
		t.Fatalf("overwrite across cases = %v, want 100.0.0.6", got)
	}
}

// TestDNSCacheExpiry ensures expired entries are not returned.
func TestDNSCacheExpiry(t *testing.T) {
	c := NewDNSCache()
	src := net.ParseIP("203.0.113.10")
	c.Set(src, "a.phn", net.ParseIP("100.0.0.1"), -time.Second)
	if got := c.Get(src, "a.phn"); got != nil {
		t.Fatalf("expired entry returned %v", got)
	}
}

// TestDNSCacheIsolatedBySource: owner answers are per(client, route), so the
// same domain from two clients must not share one cached Fake-IP.
func TestDNSCacheIsolatedBySource(t *testing.T) {
	c := NewDNSCache()
	a := net.ParseIP("203.0.113.10")
	b := net.ParseIP("203.0.113.11")
	c.Set(a, "googlevideo.com", net.ParseIP("100.64.9.10"), time.Minute)
	c.Set(b, "googlevideo.com", net.ParseIP("100.64.10.10"), time.Minute)

	if got := c.Get(a, "googlevideo.com"); got == nil || !got.Equal(net.ParseIP("100.64.9.10")) {
		t.Fatalf("client a got %v, want 100.64.9.10", got)
	}
	if got := c.Get(b, "googlevideo.com"); got == nil || !got.Equal(net.ParseIP("100.64.10.10")) {
		t.Fatalf("client b got %v, want 100.64.10.10", got)
	}
	if got := c.Get(net.ParseIP("203.0.113.12"), "googlevideo.com"); got != nil {
		t.Fatalf("unknown client inherited cached IP %v", got)
	}
}

// TestDNSCacheBounded: the per-src cache evicts oldest entries past its cap.
func TestDNSCacheBounded(t *testing.T) {
	c := NewDNSCache()
	c.max = 2
	a := net.ParseIP("203.0.113.10")
	c.Set(a, "one.example", net.ParseIP("100.0.0.1"), time.Minute)
	c.Set(a, "two.example", net.ParseIP("100.0.0.2"), time.Minute)
	c.Set(a, "three.example", net.ParseIP("100.0.0.3"), time.Minute)
	if got := c.Get(a, "one.example"); got != nil {
		t.Fatalf("oldest entry survived eviction: %v", got)
	}
	if got := c.Get(a, "three.example"); got == nil {
		t.Fatal("newest entry missing")
	}
}

func TestDNSCacheEvictsLeastRecentlyUsed(t *testing.T) {
	c := NewDNSCache()
	c.max = 2
	a := net.ParseIP("203.0.113.10")
	c.Set(a, "one.example", net.ParseIP("100.0.0.1"), time.Minute)
	c.Set(a, "two.example", net.ParseIP("100.0.0.2"), time.Minute)
	if got := c.Get(a, "one.example"); got == nil {
		t.Fatal("one.example missing before eviction")
	}
	c.Set(a, "three.example", net.ParseIP("100.0.0.3"), time.Minute)
	if got := c.Get(a, "two.example"); got != nil {
		t.Fatalf("least recently used entry survived eviction: %v", got)
	}
	if got := c.Get(a, "one.example"); got == nil {
		t.Fatal("recently used entry was evicted")
	}
}

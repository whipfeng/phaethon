package config

import (
	"encoding/json"
	"testing"
)

func TestParseBootstrapSubscriptions(t *testing.T) {
	raw, _ := json.Marshal([]map[string]any{
		{"name": "default", "url": "https://example.com/sub"},
		{"name": "backup", "url": "http://example.net/sub2", "interval": 120},
	})
	subs, err := ParseBootstrapSubscriptions(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(subs) != 2 {
		t.Fatalf("len=%d, want 2", len(subs))
	}
	if subs[0].Name != "default" || subs[0].URL != "https://example.com/sub" {
		t.Fatalf("entry0=%+v", subs[0])
	}
	if subs[0].Interval == nil || *subs[0].Interval != 3600 {
		t.Fatalf("default interval=%v, want 3600", subs[0].Interval)
	}
	if subs[1].Interval == nil || *subs[1].Interval != 120 {
		t.Fatalf("explicit interval=%v, want 120", subs[1].Interval)
	}

	bad := map[string]string{
		"empty":          `[]`,
		"bad json":       `{`,
		"missing name":   `[{"url":"https://example.com/sub"}]`,
		"duplicate name": `[{"name":"a","url":"https://example.com/1"},{"name":"a","url":"https://example.com/2"}]`,
		"non-http url":   `[{"name":"a","url":"ftp://example.com/sub"}]`,
		"missing host":   `[{"name":"a","url":"https:///sub"}]`,
		"relative url":   `[{"name":"a","url":"/sub"}]`,
		"null entry":     `[null]`,
	}
	for name, body := range bad {
		if _, err := ParseBootstrapSubscriptions([]byte(body)); err == nil {
			t.Fatalf("%s: expected error", name)
		}
	}
}

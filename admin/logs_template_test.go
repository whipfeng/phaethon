package admin

import (
	"os"
	"strings"
	"testing"
)

// The log panel holds live content; binding it to data-i18n lets any later
// i18n.applyTranslations() overwrite rendered logs with "Loading...".
func TestLogsPanelHasNoI18nBinding(t *testing.T) {
	b, err := os.ReadFile("templates/logs.html")
	if err != nil {
		t.Fatalf("read logs template: %v", err)
	}
	s := string(b)
	idx := strings.Index(s, `id="conn-logs"`)
	if idx < 0 {
		t.Fatal("conn-logs panel not found")
	}
	start := strings.LastIndex(s[:idx], "<pre")
	end := strings.Index(s[idx:], ">")
	if start < 0 || end < 0 {
		t.Fatal("could not isolate conn-logs tag")
	}
	tag := s[start : idx+end]
	if strings.Contains(tag, "data-i18n") {
		t.Fatalf("conn-logs must not carry data-i18n: %s", tag)
	}
}

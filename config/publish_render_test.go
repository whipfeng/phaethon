package config

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func parsePublishYAML(t *testing.T, data []byte) []map[string]interface{} {
	t.Helper()
	var out struct {
		Proxies []map[string]interface{} `yaml:"proxies"`
	}
	if err := yaml.Unmarshal(data, &out); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, data)
	}
	return out.Proxies
}

func TestRenderPublishYAMLAlwaysWritesSwitches(t *testing.T) {
	src := PublishSources{
		NodeID: "node1",
		Mappings: []*Mapping{{
			Name: "m1", Type: "socks5", Port: 1080, Username: "u", Password: "p",
		}},
	}
	tok := &PublishToken{Entries: []PublishEntry{{
		Name: "out", SourceKind: PublishSourceMapping, SourceRef: "m1",
	}}}

	data, err := RenderPublishYAML(tok, src)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	proxies := parsePublishYAML(t, data)
	if len(proxies) != 1 {
		t.Fatalf("proxies = %d, want 1\n%s", len(proxies), data)
	}
	p := proxies[0]
	if p["name"] != "out" || p["server"] != "node1.phn" || p["port"] != 1080 {
		t.Fatalf("unexpected mapping render: %+v", p)
	}
	for _, k := range []string{"p2p", "p2p-udp", "udp", "v2"} {
		v, ok := p[k]
		if !ok {
			t.Fatalf("switch %q missing (must be explicit)\n%s", k, data)
		}
		if v != false {
			t.Fatalf("switch %q = %v, want false", k, v)
		}
	}
	if _, ok := p["path-mtu"]; ok {
		t.Fatalf("path-mtu must not be published\n%s", data)
	}
	if _, ok := p["p2p-identity-optional"]; ok {
		t.Fatalf("local identity policy must not be published\n%s", data)
	}
}

func TestRenderPublishYAMLSubscriptionOverridesAndSwitches(t *testing.T) {
	mtu := 1280
	src := PublishSources{
		NodeID: "self",
		NodesBySubscription: map[string]map[string]*Proxy{
			"sub": {"node": {
				Name: "publish-name", Type: "trojan", Server: "1.1.1.1", Port: 443,
				Password: "pw", PathMTU: &mtu,
			}},
		},
	}
	tok := &PublishToken{Entries: []PublishEntry{{
		Name: "renamed", SourceKind: PublishSourceSubscription, SourceRef: "sub", NodeRef: "node",
		P2P: true, P2PUDP: true, V2: true, UDP: true,
		Server: "edge.example", Port: 8443,
	}}}

	data, err := RenderPublishYAML(tok, src)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	proxies := parsePublishYAML(t, data)
	if len(proxies) != 1 {
		t.Fatalf("proxies = %d, want 1", len(proxies))
	}
	p := proxies[0]
	if p["name"] != "renamed" || p["server"] != "edge.example" || p["port"] != 8443 || p["password"] != "pw" {
		t.Fatalf("entry overrides not applied: %+v", p)
	}
	for _, k := range []string{"p2p", "p2p-udp", "udp", "v2"} {
		if p[k] != true {
			t.Fatalf("switch %q = %v, want true", k, p[k])
		}
	}
	if _, ok := p["path-mtu"]; ok {
		t.Fatalf("path-mtu must not be published")
	}
}

func TestRenderPublishYAMLSkipsMissingAndDedupesNames(t *testing.T) {
	src := PublishSources{
		Mappings: []*Mapping{
			{Name: "m1", Type: "socks5", Port: 1080},
			{Name: "rev", Type: "socks5", Port: 1081, ReverseProxy: "x"},
			{Name: "dis", Type: "socks5", Port: 1082, Enabled: boolPtr(false)},
		},
	}
	tok := &PublishToken{Entries: []PublishEntry{
		{Name: "dup", SourceKind: PublishSourceMapping, SourceRef: "m1"},
		{Name: "dup", SourceKind: PublishSourceMapping, SourceRef: "m1"},
		{Name: "", SourceKind: PublishSourceMapping, SourceRef: "rev"},
		{Name: "", SourceKind: PublishSourceMapping, SourceRef: "dis"},
		{Name: "", SourceKind: PublishSourceMapping, SourceRef: "missing"},
	}}
	data, err := RenderPublishYAML(tok, src)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	proxies := parsePublishYAML(t, data)
	if len(proxies) != 2 {
		t.Fatalf("proxies = %d, want 2 (only m1 twice)\n%s", len(proxies), data)
	}
	if proxies[0]["name"] == proxies[1]["name"] {
		t.Fatalf("duplicate names not resolved: %v", proxies)
	}
	if !strings.Contains(string(data), "proxies:") {
		t.Fatalf("missing proxies key:\n%s", data)
	}
}

func TestRenderPublishYAMLEmptyEntries(t *testing.T) {
	data, err := RenderPublishYAML(&PublishToken{}, PublishSources{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if strings.TrimSpace(string(data)) != "proxies: []" {
		t.Fatalf("empty render = %q, want proxies: []", string(data))
	}
}

func TestRenderPublishYAMLSkipCertVerify(t *testing.T) {
	src := PublishSources{
		Mappings: []*Mapping{{Name: "m1", Type: "trojan", Port: 443}},
		NodesBySubscription: map[string]map[string]*Proxy{
			"sub": {"node": {Name: "node", Type: "trojan", Server: "1.1.1.1", Port: 443}},
		},
	}
	tok := &PublishToken{Entries: []PublishEntry{
		{Name: "m", SourceKind: PublishSourceMapping, SourceRef: "m1", SkipCertVerify: true},
		{Name: "s", SourceKind: PublishSourceSubscription, SourceRef: "sub", NodeRef: "node", SkipCertVerify: true},
		{Name: "s0", SourceKind: PublishSourceSubscription, SourceRef: "sub", NodeRef: "node"},
	}}
	data, err := RenderPublishYAML(tok, src)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	proxies := parsePublishYAML(t, data)
	if len(proxies) != 3 {
		t.Fatalf("proxies = %d, want 3\n%s", len(proxies), data)
	}
	want := map[string]bool{"m": true, "s": true, "s0": false}
	for _, p := range proxies {
		name, _ := p["name"].(string)
		got, _ := p["skip-cert-verify"].(bool)
		if got != want[name] {
			t.Fatalf("proxy %s skip-cert-verify = %v, want %v\n%s", name, got, want[name], data)
		}
	}
}

func TestRenderPublishYAMLMappingPortOverride(t *testing.T) {
	src := PublishSources{Mappings: []*Mapping{{Name: "m1", Type: "trojan", Port: 443}}}
	tok := &PublishToken{Entries: []PublishEntry{{
		SourceKind: PublishSourceMapping, SourceRef: "m1", Port: 9443, Server: "host.example",
	}}}
	data, err := RenderPublishYAML(tok, src)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	p := parsePublishYAML(t, data)[0]
	if p["port"] != 9443 || p["server"] != "host.example" {
		t.Fatalf("override precedence wrong: %+v", p)
	}
	if p["name"] != "m1" {
		t.Fatalf("name should fall back to mapping name: %+v", p)
	}
}

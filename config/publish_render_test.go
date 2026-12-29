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

func TestRenderPublishYAMLHTunnelMappingUsesURL(t *testing.T) {
	src := PublishSources{
		NodeID: "jf",
		Mappings: []*Mapping{{
			Name: "htunnel-32457", Type: "h_tunnel", Port: 32457, Password: "pw",
		}},
	}
	tok := &PublishToken{Entries: []PublishEntry{{
		Name: "jf", SourceKind: PublishSourceMapping, SourceRef: "htunnel-32457",
		P2P: true, V2: true, UDP: true,
	}}}
	data, err := RenderPublishYAML(tok, src)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	p := parsePublishYAML(t, data)[0]
	if p["url"] != "http://jf.phn:32457/ui/resdata/" {
		t.Fatalf("h_tunnel url = %v, want http://jf.phn:32457/ui/resdata/\n%s", p["url"], data)
	}
	if _, ok := p["server"]; ok {
		t.Fatalf("h_tunnel must not publish server field\n%s", data)
	}
	if _, ok := p["port"]; ok {
		t.Fatalf("h_tunnel must not publish port field\n%s", data)
	}
	if p["type"] != "h_tunnel" || p["password"] != "pw" {
		t.Fatalf("h_tunnel fields lost: %+v", p)
	}
}

func TestRenderPublishYAMLHTunnelSubscriptionNormalizesURL(t *testing.T) {
	src := PublishSources{
		NodesBySubscription: map[string]map[string]*Proxy{
			"sub": {"jf": {Name: "jf", Type: "h_tunnel", Server: "203.0.113.20", Port: 32457, Password: "pw"}},
		},
	}
	tok := &PublishToken{Entries: []PublishEntry{{
		Name: "jf", SourceKind: PublishSourceSubscription, SourceRef: "sub", NodeRef: "jf",
	}}}
	data, err := RenderPublishYAML(tok, src)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	p := parsePublishYAML(t, data)[0]
	if p["url"] != "http://203.0.113.20:32457/ui/resdata/" {
		t.Fatalf("h_tunnel url = %v, want normalized URL\n%s", p["url"], data)
	}
	if _, ok := p["server"]; ok {
		t.Fatalf("h_tunnel must not publish server field\n%s", data)
	}
}

func TestRenderPublishYAMLHTunnelOverrideRebuildsURL(t *testing.T) {
	src := PublishSources{
		NodesBySubscription: map[string]map[string]*Proxy{
			"sub": {"jf": {Name: "jf", Type: "h_tunnel", URL: "http://jf.phn:32457/ui/resdata/", Password: "pw"}},
		},
	}
	tok := &PublishToken{Entries: []PublishEntry{{
		Name: "jf", SourceKind: PublishSourceSubscription, SourceRef: "sub", NodeRef: "jf",
		Server: "203.0.113.30", Port: 18080,
	}}}
	data, err := RenderPublishYAML(tok, src)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	p := parsePublishYAML(t, data)[0]
	if p["url"] != "http://203.0.113.30:18080/ui/resdata/" {
		t.Fatalf("override url = %v, want rebuilt URL\n%s", p["url"], data)
	}
}

func TestRenderPublishYAMLEntrySniOverride(t *testing.T) {
	src := PublishSources{
		NodeID:   "vm",
		Mappings: []*Mapping{{Name: "VM_MB_TJ", Type: "trojan", Port: 39981, Password: "pw"}},
	}
	tok := &PublishToken{Entries: []PublishEntry{{
		Name: "vm", SourceKind: PublishSourceMapping, SourceRef: "VM_MB_TJ",
		Server: "203.0.113.10", Port: 39981, Sni: "sni.example.com", SkipCertVerify: true,
	}}}
	data, err := RenderPublishYAML(tok, src)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	p := parsePublishYAML(t, data)[0]
	if p["sni"] != "sni.example.com" || p["server"] != "203.0.113.10" || p["port"] != 39981 {
		t.Fatalf("entry sni/server override lost: %+v\n%s", p, data)
	}
}

func TestRenderPublishYAMLDirectProxyEntries(t *testing.T) {
	tok := &PublishToken{Entries: []PublishEntry{
		{
			Name: "vm", SourceKind: PublishSourceProxy, Type: "trojan",
			Server: "203.0.113.10", Port: 39981, Password: "pw1", Sni: "sni.example.com",
			SkipCertVerify: true, P2P: true, P2PUDP: true, UDP: true,
		},
		{
			Name: "jf", SourceKind: PublishSourceProxy, Type: "h_tunnel",
			Server: "203.0.113.30", Port: 18080, Password: "pw2", P2P: true, UDP: true,
		},
		{
			Name: "ylaio", SourceKind: PublishSourceProxy, Type: "trojan",
			Server: "203.0.113.40", Port: 20501, Password: "pw3", Sni: "sni.example.com",
			SkipCertVerify: true, P2P: true, UDP: true,
		},
	}}
	data, err := RenderPublishYAML(tok, PublishSources{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	proxies := parsePublishYAML(t, data)
	if len(proxies) != 3 {
		t.Fatalf("proxies = %d, want 3\n%s", len(proxies), data)
	}
	if proxies[0]["name"] != "vm" || proxies[0]["server"] != "203.0.113.10" || proxies[0]["port"] != 39981 ||
		proxies[0]["sni"] != "sni.example.com" || proxies[0]["skip-cert-verify"] != true ||
		proxies[0]["p2p"] != true || proxies[0]["p2p-udp"] != true || proxies[0]["v2"] != false {
		t.Fatalf("vm direct proxy wrong: %+v", proxies[0])
	}
	if proxies[1]["type"] != "h_tunnel" || proxies[1]["url"] != "http://203.0.113.30:18080/ui/resdata/" {
		t.Fatalf("jf direct h_tunnel wrong: %+v\n%s", proxies[1], data)
	}
	if _, ok := proxies[1]["server"]; ok {
		t.Fatalf("jf h_tunnel must not publish server field\n%s", data)
	}
	if proxies[2]["name"] != "ylaio" || proxies[2]["server"] != "203.0.113.40" || proxies[2]["port"] != 20501 ||
		proxies[2]["sni"] != "sni.example.com" || proxies[2]["skip-cert-verify"] != true {
		t.Fatalf("ylaio direct proxy wrong: %+v", proxies[2])
	}
}

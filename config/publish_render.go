package config

import (
	"fmt"
	"strconv"

	"gopkg.in/yaml.v3"
)

// PublishSources is the live data a published token renders from. Mappings and
// subscription pools are read on every request so edits need no republish.
type PublishSources struct {
	NodeID              string
	Mappings            []*Mapping
	NodesBySubscription map[string]map[string]*Proxy
}

// RenderPublishYAML renders one token as Clash YAML. Unknown/disabled sources
// are skipped instead of failing the whole subscription. The four link
// switches are always written explicitly, even when false.
func RenderPublishYAML(tok *PublishToken, src PublishSources) ([]byte, error) {
	if tok == nil {
		return nil, fmt.Errorf("publish token is nil")
	}
	proxies := make([]*Proxy, 0, len(tok.Entries))
	used := make(map[string]bool, len(tok.Entries))

	for _, e := range tok.Entries {
		p := renderEntry(e, src)
		if p == nil {
			continue
		}
		if p.Name == "" {
			p.Name = e.SourceRef
		}
		p.Name = uniqueNodeName(p.Name, e.SourceRef, used)

		p.Enabled = nil
		p.PathMTU = nil
		p.SourceGroup = ""
		p.Next = nil
		p.UpRateLimiter = nil
		p.DownRateLimiter = nil
		p.P2P = boolValue(e.P2P)
		p.P2PUDP = boolValue(e.P2PUDP)
		// Identity mTLS policy is consumer-local and must never be controlled by
		// a published subscription.
		p.P2PIdentityOptional = nil
		p.UDP = boolValue(e.UDP)
		p.V2 = e.V2

		proxies = append(proxies, p)
	}

	out := make([]publishProxy, 0, len(proxies))
	for _, p := range proxies {
		out = append(out, publishProxy{p: p})
	}
	return yaml.Marshal(struct {
		Proxies []publishProxy `yaml:"proxies"`
	}{Proxies: out})
}

// publishProxy forces the four link switches into the YAML even when false
// (D2). Proxy itself uses omitempty for v2, so a plain marshal would drop it.
type publishProxy struct{ p *Proxy }

func (o publishProxy) MarshalYAML() (interface{}, error) {
	var node yaml.Node
	if err := node.Encode(o.p); err != nil {
		return nil, err
	}
	if node.Kind != yaml.MappingNode {
		return &node, nil
	}
	setBool := func(key string, val bool) {
		for i := 0; i+1 < len(node.Content); i += 2 {
			if node.Content[i].Value == key {
				node.Content[i+1] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(val)}
				return
			}
		}
		node.Content = append(node.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(val)})
	}
	setBool("p2p", o.p.P2P != nil && *o.p.P2P)
	setBool("p2p-udp", o.p.P2PUDP != nil && *o.p.P2PUDP)
	setBool("udp", o.p.UDP != nil && *o.p.UDP)
	setBool("v2", o.p.V2)
	return &node, nil
}

// ResolvePublishEntry returns the concrete proxy an entry renders to under
// the given live sources (nil when the source is missing/disabled). The
// console uses it to show the same protocol fields as the proxy list.
func ResolvePublishEntry(e PublishEntry, src PublishSources) *Proxy {
	return renderEntry(e, src)
}

// PublishEntryRenderable reports whether an entry currently resolves to a
// proxy under the given sources. The console preview uses it to list skipped
// entries without duplicating the render rules.
func PublishEntryRenderable(e PublishEntry, src PublishSources) bool {
	return renderEntry(e, src) != nil
}

func renderEntry(e PublishEntry, src PublishSources) *Proxy {
	switch e.SourceKind {
	case PublishSourceMapping:
		m := findMapping(src.Mappings, e.SourceRef)
		if m == nil || !m.IsEnabled() || m.ReverseAddress != "" || m.ReverseProxy != "" {
			return nil
		}
		if m.Type == "direct" || m.Type == "DIRECT" {
			return nil
		}
		server := e.Server
		if server == "" && src.NodeID != "" {
			server = src.NodeID + ".phn"
		}
		port := e.Port
		if port == 0 {
			port = m.Port
		}
		name := e.Name
		if name == "" {
			name = m.Name
		}
		return &Proxy{
			Name:           name,
			Type:           m.Type,
			Server:         server,
			Port:           port,
			Username:       m.Username,
			Password:       m.Password,
			Sni:            m.Sni,
			SkipCertVerify: e.SkipCertVerify,
		}

	case PublishSourceSubscription:
		pool := src.NodesBySubscription[e.SourceRef]
		node := pool[e.NodeRef]
		if node == nil {
			return nil
		}
		clone := *node
		if e.Server != "" {
			clone.Server = e.Server
		}
		if e.Port != 0 {
			clone.Port = e.Port
		}
		if e.Name != "" {
			clone.Name = e.Name
		}
		// Keep the source node's value unless the entry explicitly opts in.
		if e.SkipCertVerify {
			clone.SkipCertVerify = true
		}
		return &clone
	}
	return nil
}

func findMapping(mappings []*Mapping, name string) *Mapping {
	for _, m := range mappings {
		if m != nil && m.Name == name {
			return m
		}
	}
	return nil
}

func uniqueNodeName(base, sourceRef string, used map[string]bool) string {
	name := base
	if used[name] {
		name = sourceRef + "-" + base
	}
	for i := 2; used[name]; i++ {
		name = fmt.Sprintf("%s-%d", sourceRef+"-"+base, i)
	}
	used[name] = true
	return name
}

func boolValue(v bool) *bool { return &v }

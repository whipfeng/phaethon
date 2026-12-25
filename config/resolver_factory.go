package config

// subscriptionResolverFactory builds the concrete proxy-server resolver for a
// subscription's dns section. It is injected by main (which can import dialer)
// so config and db can materialize the resolver without depending on dialer.
var subscriptionResolverFactory func(*ClashDNS) ProxyResolver

// SetSubscriptionResolverFactory installs the factory. Call once at startup,
// before any subscription is materialized.
func SetSubscriptionResolverFactory(f func(*ClashDNS) ProxyResolver) {
	subscriptionResolverFactory = f
}

// EnsureSubscriptionResolver builds the subscription-scoped resolver from its
// persisted dns section when none is attached yet. Safe to call repeatedly.
func EnsureSubscriptionResolver(s *Subscription) {
	if s == nil || s.Resolver != nil || s.DNS == nil || subscriptionResolverFactory == nil {
		return
	}
	if ns := s.DNS.ProxyServerNameservers(); len(ns) > 0 {
		s.Resolver = subscriptionResolverFactory(s.DNS)
	}
}

// AttachResolverToNodes sets the scoped resolver on every node of a pool.
func AttachResolverToNodes(nodes map[string]*Proxy, r ProxyResolver) {
	if r == nil {
		return
	}
	for _, p := range nodes {
		if p != nil {
			p.ServerResolver = r
		}
	}
}

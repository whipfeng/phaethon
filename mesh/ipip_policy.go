package mesh

import "sync"

// ipipPolicy decides whether a legacy plaintext IPIP payload is still allowed.
// In E2E required mode only the handshake control flow may use IPIP; everything
// else must arrive sealed (proto 253).
type ipipPolicy struct {
	mu    sync.RWMutex
	allow func(inner []byte) bool
}

func (p *ipipPolicy) Allow(inner []byte) bool {
	if p == nil {
		return true
	}
	p.mu.RLock()
	f := p.allow
	p.mu.RUnlock()
	if f == nil {
		return true
	}
	return f(inner)
}

func (p *ipipPolicy) Set(f func(inner []byte) bool) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.allow = f
	p.mu.Unlock()
}

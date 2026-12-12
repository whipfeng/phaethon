package server

import (
	"crypto/tls"

	"phaethon/identity"
)

// localTLSCert returns the node identity certificate (mesh CA-issued) for local
// TLS listeners. ok=false means identity/ is not deployed yet; callers fall
// back to an ephemeral self-signed certificate for bootstrap.
func localTLSCert() (tls.Certificate, bool) {
	id := identity.Current()
	if id == nil {
		return tls.Certificate{}, false
	}
	return id.Certificate, true
}

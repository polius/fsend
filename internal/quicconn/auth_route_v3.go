//go:build !v5

package quicconn

import (
	"crypto/tls"
	"io"
)

// authenticatePeer routes to the v3 CPace exchange in normal builds.
func authenticatePeer(tlsState tls.ConnectionState, control io.ReadWriter, code string, r role) ([]byte, error) {
	return authenticatePeerV3(tlsState, control, code, r)
}

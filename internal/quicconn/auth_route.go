package quicconn

import (
	"crypto/tls"
	"io"
)

// authenticatePeer routes to the v5 CPaceOQUAKE exchange.
func authenticatePeer(tlsState tls.ConnectionState, control io.ReadWriter, code string, r role) ([]byte, error) {
	return authenticatePeerV5(tlsState, control, code, r)
}

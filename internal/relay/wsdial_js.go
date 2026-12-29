//go:build js

package relay

import (
	"context"
	"net/http"

	"github.com/coder/websocket"
)

// Browser WebSockets cannot carry custom HTTP headers. Authentication for
// /v1/relay/ws travels in the subprotocol list instead.
func dialRelayWS(ctx context.Context, wsURL string, _ http.Header, subprotocols []string) (*websocket.Conn, *http.Response, error) {
	return websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: subprotocols,
	})
}

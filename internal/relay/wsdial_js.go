//go:build js

package relay

import (
	"context"
	"net/http"

	"github.com/coder/websocket"
)

func dialRelayWS(ctx context.Context, wsURL string, _ http.Header, subprotocols []string) (*websocket.Conn, *http.Response, error) {
	return websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: subprotocols,
	})
}

//go:build !js

package relay

import (
	"context"
	"net/http"

	"github.com/coder/websocket"
)

func dialRelayWS(ctx context.Context, wsURL string, header http.Header, subprotocols []string) (*websocket.Conn, *http.Response, error) {
	return websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader:   header,
		Subprotocols: subprotocols,
	})
}

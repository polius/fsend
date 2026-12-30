package session

import (
	"context"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/polius/fsend/internal/connpath"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/signaling"
	"github.com/polius/fsend/internal/webrtc"
)

// WebRTCConnectTimeout bounds the WebRTC DataChannel handshake with a browser
// or native peer. Direct ICE normally opens in well under a second; the
// timeout only covers a stalled or blocked path before falling back to relay.
const WebRTCConnectTimeout = 4 * time.Second

// WebRTCOptions builds ICE server options from the server's relay/STUN
// address.
func WebRTCOptions(relayAddr string) webrtc.Options {
	if u := webrtc.STUNURL(relayAddr); u != "" {
		return webrtc.Options{ICEServers: []string{u}}
	}
	return webrtc.Options{}
}

// WebRTCOffer creates the receiver's DataChannel offer.
func WebRTCOffer(parent context.Context, client *signaling.Client, relayAddr, sessionID, roleToken string) (net.PacketConn, error) {
	ctx, cancel := context.WithTimeout(parent, WebRTCConnectTimeout)
	defer cancel()
	ex := webrtc.NewSignalingExchange(client, sessionID, roleToken)
	pc, err := webrtc.Offer(ctx, WebRTCOptions(relayAddr), ex)
	if err != nil {
		return nil, err
	}
	return &lingerConn{PacketConn: pc}, nil
}

// WebRTCAnswer answers the sender's WebRTC offer.
func WebRTCAnswer(parent context.Context, client *signaling.Client, relayAddr, sessionID, roleToken string) (net.PacketConn, error) {
	ctx, cancel := context.WithTimeout(parent, WebRTCConnectTimeout)
	defer cancel()
	ex := webrtc.NewSignalingExchange(client, sessionID, roleToken)
	pc, err := webrtc.Answer(ctx, WebRTCOptions(relayAddr), ex)
	if err != nil {
		return nil, err
	}
	return &lingerConn{PacketConn: pc}, nil
}

// lingerConn keeps the WebRTC transport alive briefly on Close so the peer
// can finish its final QUIC close/ack before the channel disappears.
type lingerConn struct {
	net.PacketConn
	once sync.Once
	err  error
}

func (c *lingerConn) Close() error {
	c.once.Do(func() {
		time.Sleep(200 * time.Millisecond)
		c.err = c.PacketConn.Close()
	})
	return c.err
}

// DirectOptions configures WebRTCOrRelay.
type DirectOptions struct {
	// Offer selects the receiver (offer) side; the sender answers.
	Offer bool
	// ForwardingDisabled skips the relay fallback when the server disabled it.
	ForwardingDisabled bool
	Relay              RelayOptions
	// OnWebRTCError observes the direct-path failure before fallback.
	OnWebRTCError func(error)
}

// WebRTCOrRelay tries the WebRTC DataChannel first and falls back to the
// shared relay transport. It reports whether the direct path won.
func WebRTCOrRelay(ctx context.Context, client *signaling.Client, sessionID, roleToken, relayAddr string, opts DirectOptions) (net.PacketConn, connpath.Info, bool, error) {
	var pc net.PacketConn
	var err error
	if opts.Offer {
		pc, err = WebRTCOffer(ctx, client, relayAddr, sessionID, roleToken)
	} else {
		pc, err = WebRTCAnswer(ctx, client, relayAddr, sessionID, roleToken)
	}
	if err == nil {
		return pc, connpath.Info{Kind: connpath.KindDirectNAT}, true, nil
	}
	if opts.OnWebRTCError != nil {
		opts.OnWebRTCError(err)
	}
	if ctx.Err() != nil {
		return nil, connpath.Info{}, false, ctx.Err()
	}
	if opts.ForwardingDisabled {
		return nil, connpath.Info{}, false, fmt.Errorf("%w: WebRTC direct connection failed and this server has relay forwarding disabled", fserrors.ErrConnectFailed)
	}
	rc, path, rerr := AllocateAndDialRelay(ctx, client, sessionID, roleToken, opts.Relay)
	return rc, path, false, rerr
}

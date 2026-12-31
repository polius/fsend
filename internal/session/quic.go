package session

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/polius/fsend/internal/quicconn"
	"github.com/polius/fsend/internal/relay"
)

// DialQUICReceiver dials QUIC over an established ICE/relay/WebRTC
// PacketConn and runs the receiver PAKE handshake.
func DialQUICReceiver(ctx context.Context, tr *quic.Transport, secret string) (*quicconn.AcceptResult, error) {
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	// The PacketConn ignores the dial address (relay and ICE
	// PacketConns route via their fixed underlying paths). quic-go uses the
	// address as a per-peer routing tag — the shared synthetic value
	// suffices. See relay.SyntheticPeer.
	qc, err := tr.Dial(dialCtx, relay.SyntheticPeer, quicconn.ReceiverTLSConfig(), quicconn.QuicConfig())
	if err != nil {
		return nil, fmt.Errorf("QUIC dial: %w", err)
	}
	// ReceiverHandshake bounds itself by HandshakeTimeout: a stalled peer
	// or a hostile relay can't hang the receiver.
	return quicconn.ReceiverHandshakeOver(ctx, tr, qc, secret)
}

// AcceptSenderQUIC brings up a QUIC transport on an established PacketConn,
// accepts and authenticates the first inbound connection, and returns the
// listener (for retries), the first AcceptResult, and a teardown closure.
// Failed PAKEs are charged to the code's budget.
func AcceptSenderQUIC(ctx context.Context, pc net.PacketConn, secret string, budget *Budget) (*quicconn.Listener, *quicconn.AcceptResult, func(), error) {
	return AcceptSenderQUICWith(ctx, pc, secret, budget, AcceptOptions{})
}

// AcceptSenderQUICWith is AcceptSenderQUIC with per-path accept options.
func AcceptSenderQUICWith(ctx context.Context, pc net.PacketConn, secret string, budget *Budget, opts AcceptOptions) (*quicconn.Listener, *quicconn.AcceptResult, func(), error) {
	tlsCfg, err := quicconn.SenderTLSConfig()
	if err != nil {
		_ = pc.Close()
		return nil, nil, nil, err
	}
	tr := quicconn.NewTransport(pc)
	qln, err := tr.Listen(tlsCfg, quicconn.QuicConfig())
	if err != nil {
		_ = tr.Close()
		_ = pc.Close()
		return nil, nil, nil, fmt.Errorf("QUIC listen: %w", err)
	}
	ln := quicconn.NewListener(qln, secret)
	teardown := func() {
		_ = ln.Close()
		_ = tr.Close()
		_ = pc.Close()
	}
	res, err := AcceptCountingWith(ctx, ln, secret, budget, opts)
	if err != nil {
		teardown()
		return nil, nil, nil, fmt.Errorf("QUIC accept: %w", err)
	}
	return ln, res, teardown, nil
}

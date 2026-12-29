// Package webrtc exposes a WebRTC DataChannel as a net.PacketConn so the
// existing QUIC/transfer stack can run unchanged over a direct browser peer
// connection. Native builds use pion/webrtc; browser builds drive
// RTCPeerConnection through syscall/js.
package webrtc

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	"github.com/polius/fsend/internal/fserrors"
)

// Signal is one opaque step of the WebRTC handshake exchanged through the
// fsend signaling mailbox.
type Signal struct {
	Kind      string          `json:"kind"` // "offer" | "answer" | "candidate"
	SDP       string          `json:"sdp,omitempty"`
	Candidate json.RawMessage `json:"candidate,omitempty"`
}

// Options configures a peer connection.
type Options struct {
	ICEServers []string // STUN URLs, e.g. "stun:relay.example:443"
}

// Exchange transports Signaling payloads between the two peers.
type Exchange interface {
	Send(ctx context.Context, sig Signal) error
	Recv(ctx context.Context) (Signal, error)
}

// STUNURL converts the server's advertised host:port relay/STUN address into
// a browser/WebRTC STUN URL. Empty input or a malformed address yields "".
func STUNURL(relayAddr string) string {
	host, port, err := net.SplitHostPort(relayAddr)
	if err != nil || host == "" || port == "" {
		return ""
	}
	return "stun:" + net.JoinHostPort(host, port)
}

type packetAddr string

func (a packetAddr) Network() string { return "webrtc" }
func (a packetAddr) String() string  { return string(a) }

// packetConn adapts a message-oriented DataChannel to net.PacketConn with
// the same deadline semantics as internal/relay's WebSocket adapter.
type packetConn struct {
	addr            net.Addr
	sendFn          func([]byte) error
	closeUnderlying func() error
	in              chan []byte
	done            chan struct{}

	mu        sync.Mutex
	closed    bool
	err       error
	deadline  time.Time
	wake      chan struct{}
	closeOnce sync.Once
}

func newPacketConn(send func([]byte) error, closeUnderlying func() error) *packetConn {
	return &packetConn{
		addr:            packetAddr("webrtc"),
		sendFn:          send,
		closeUnderlying: closeUnderlying,
		in:              make(chan []byte, 256),
		done:            make(chan struct{}),
		wake:            make(chan struct{}),
	}
}

func (c *packetConn) push(b []byte) {
	select {
	case <-c.done:
	case c.in <- b:
	default:
		// Datagrams drop under pressure; QUIC retransmits as needed.
	}
}

func (c *packetConn) shutdown(err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	if err == nil {
		err = net.ErrClosed
	}
	c.err = err
	close(c.done)
	c.mu.Unlock()
}

func (c *packetConn) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		c.mu.Lock()
		dl, wake := c.deadline, c.wake
		c.mu.Unlock()
		var expired <-chan time.Time
		var timer *time.Timer
		if !dl.IsZero() {
			d := time.Until(dl)
			if d <= 0 {
				return 0, nil, os.ErrDeadlineExceeded
			}
			timer = time.NewTimer(d)
			expired = timer.C
		}
		select {
		case msg := <-c.in:
			if timer != nil {
				timer.Stop()
			}
			return copy(b, msg), c.addr, nil
		case <-expired:
			return 0, nil, os.ErrDeadlineExceeded
		case <-wake:
			if timer != nil {
				timer.Stop()
			}
			continue
		case <-c.done:
			if timer != nil {
				timer.Stop()
			}
			c.mu.Lock()
			err := c.err
			c.mu.Unlock()
			return 0, nil, err
		}
	}
}

func (c *packetConn) WriteTo(b []byte, _ net.Addr) (int, error) {
	select {
	case <-c.done:
		c.mu.Lock()
		err := c.err
		c.mu.Unlock()
		return 0, err
	default:
	}
	pkt := append([]byte(nil), b...)
	if err := c.sendFn(pkt); err != nil {
		err = fmt.Errorf("%w: webrtc send: %v", fserrors.ErrConnectFailed, err)
		c.shutdown(err)
		return 0, err
	}
	return len(b), nil
}

func (c *packetConn) Close() error {
	c.shutdown(net.ErrClosed)
	var err error
	c.closeOnce.Do(func() {
		if c.closeUnderlying != nil {
			err = c.closeUnderlying()
		}
	})
	return err
}

func (c *packetConn) LocalAddr() net.Addr { return c.addr }

func (c *packetConn) SetDeadline(t time.Time) error { return c.SetReadDeadline(t) }

func (c *packetConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	close(c.wake)
	c.wake = make(chan struct{})
	c.mu.Unlock()
	return nil
}

func (c *packetConn) SetWriteDeadline(time.Time) error { return nil }

var _ net.PacketConn = (*packetConn)(nil)

// errClosed is used by implementations when their underlying peer closes.
// It wraps ErrConnectFailed so the retry classifier treats an unexpected
// DataChannel close as a transient connection loss (a deliberate cancel is
// signalled on the QUIC layer and matched before this fallback).
var errClosed = fmt.Errorf("%w: webrtc connection closed", fserrors.ErrConnectFailed)

type recvResult struct {
	sig Signal
	err error
}

// startRecvPump feeds exchange pulls into a channel selectable alongside
// DataChannel open/failure events.
func startRecvPump(ctx context.Context, ex Exchange) (<-chan recvResult, context.CancelFunc) {
	pctx, cancel := context.WithCancel(ctx)
	ch := make(chan recvResult, 8)
	go func() {
		for {
			sig, err := ex.Recv(pctx)
			select {
			case ch <- recvResult{sig: sig, err: err}:
			case <-pctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return ch, cancel
}

// Package quicconn wraps quic-go to expose the two logical streams
// (control + data) that the transfer engine consumes.
//
// Critical wiring note: when the underlying socket comes from an
// ICE-established UDP connection, we hand it to quic-go via
// Transport.Conn — we do NOT let quic-go open its own socket, or the
// punched NAT mapping is wasted.
//
// This package supports both modes:
//
//   - SenderHandshake / ReceiverHandshake for the production path
//     where ICE or the relay provides the socket and the caller drives
//     a quic.Transport directly.
//   - ListenAddr / Dial for tests and the LAN MVP path where we just
//     want quic-go to manage its own UDP socket.
package quicconn

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"sync"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/transfer"
)

// quic-go logs a one-line warning to the default logger every time the
// PacketConn it gets isn't a *net.UDPConn — which is exactly the case on
// our internet path, where the conn handed in is either the relay
// wrapper or an ICE-owning wrapper. The warning is informational (it
// just means quic-go can't tune SO_RCVBUF/SO_SNDBUF through us), and on
// the relay path the underlying socket couldn't honor those settings
// usefully anyway. Silence it with the library's own env-var knob so
// nothing leaks onto user stderr — most visibly under --quiet, where the
// e2e suite asserts on an empty stream.
//
// We only set the variable when the user hasn't already set it; an
// explicit deployment override (e.g. "0") wins.
func init() {
	if os.Getenv("QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING") == "" {
		_ = os.Setenv("QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING", "1")
	}
}

// ALPN is the application-layer protocol name we negotiate over TLS-in-QUIC.
// Bumping this is a wire-protocol-major event.
const ALPN = "fsend/1"

// pqCurvePreferences enforces the post-quantum SecP384r1MLKEM1024
// hybrid (P-384 plus ML-KEM-1024) key exchange. Both peers are always
// fsend v4+ builds, so there is no classical fallback to offer and none
// an attacker could downgrade to; TestNegotiatesPostQuantum guards the
// wire result.
//
// Why 1024 and not 768: under the draft's conservative
// attacker-chosen-seed term ML-KEM-768 drops to about 75-bit quantum,
// while 1024 keeps about 104. The hybrid is still safe if either P-384
// or ML-KEM holds; the larger KEM margin is the point. The CPaceOQUAKE
// exporter claim is made over a 1024 session, so this must land before it.
var pqCurvePreferences = []tls.CurveID{tls.SecP384r1MLKEM1024}

// requiredGroup is the one group pqCurvePreferences may offer. It is
// named separately so the post-handshake check (checkGroup) and the
// preference list cannot drift: TestCurvePreferenceMatchesRequiredGroup
// pins them together. The preference list alone is not the enforcement
// point — group negotiation happens before authentication, and a
// misconfigured or future list could silently accept a weaker group.
const requiredGroup = tls.SecP384r1MLKEM1024

// HandshakeTimeout caps the time we'll spend on the TLS+QUIC handshake,
// and separately on the PAKE handshake that follows it.
const HandshakeTimeout = 10 * time.Second

// Application close codes. 0 is a plain close.
const (
	// CloseCancelled tells the peer this side was deliberately cancelled
	// (Ctrl-C), so it can report E032 at once instead of retrying.
	CloseCancelled quic.ApplicationErrorCode = 0x10
	// closeHandshakeFailed ends a connection whose PAKE handshake failed,
	// so neither side keeps a dead connection alive on keepalives.
	closeHandshakeFailed quic.ApplicationErrorCode = 0x11
	// closeBusy rejects a connection while too many handshakes are pending.
	closeBusy quic.ApplicationErrorCode = 0x12
	// closeRefused turns away a peer the listener's filter does not admit.
	closeRefused quic.ApplicationErrorCode = 0x13
)

// Conn is the connection under an AcceptResult: a QUIC connection, or the
// TCP pair of the local-network TCP route (tcp.go). Its context ends when
// the connection does, with the close as its cause.
type Conn interface {
	Context() context.Context
	CloseWithError(code quic.ApplicationErrorCode, msg string) error
}

// AcceptResult bundles the negotiated streams with the underlying
// connection so callers can manage its lifecycle.
type AcceptResult struct {
	Conn    Conn
	Streams transfer.Streams
}

// Close shuts the streams and the QUIC connection.
func (r *AcceptResult) Close() { r.closeWith(0, "") }

// Cancel closes the connection with CloseCancelled so the peer learns this
// side quit on purpose, then lingers for cancelLinger before returning.
//
// The close goes out in a single packet, and on a busy path (a receiver
// whose socket buffer is full of data) it can be lost. quic-go resends it
// when the peer's next packets arrive, for 3·PTO after the close (a few
// milliseconds on loopback, longer on slow paths), but only while this
// endpoint still exists, and a cancel is usually followed by the process
// exiting. The linger keeps the endpoint up through that window, capped
// at cancelLinger; a peer mid-transfer sends within it. Without it the
// peer learns only at its idle timeout, as a drop to retry rather than a
// cancel.
func (r *AcceptResult) Cancel() {
	r.closeWith(CloseCancelled, "cancelled")
	if r != nil && r.Conn != nil {
		time.Sleep(cancelLinger)
	}
}

// cancelLinger is how long Cancel keeps the endpoint up after the close.
const cancelLinger = 250 * time.Millisecond

func (r *AcceptResult) closeWith(code quic.ApplicationErrorCode, msg string) {
	if r == nil {
		return
	}
	r.Streams.Close()
	if r.Conn != nil {
		_ = r.Conn.CloseWithError(code, msg)
	}
}

// PeerCancelled reports whether the peer closed the connection with
// CloseCancelled, waiting up to grace for its close to arrive: a stream
// error usually surfaces a moment before the connection-level close.
func (r *AcceptResult) PeerCancelled(grace time.Duration) bool {
	if r == nil || r.Conn == nil {
		return false
	}
	t := time.NewTimer(grace)
	defer t.Stop()
	select {
	case <-r.Conn.Context().Done():
	case <-t.C:
		return false
	}
	return IsCancelClose(context.Cause(r.Conn.Context()))
}

// IsCancelClose reports whether err is the peer's CloseCancelled close.
func IsCancelClose(err error) bool {
	var appErr *quic.ApplicationError
	return errors.As(err, &appErr) && appErr.Remote && appErr.ErrorCode == CloseCancelled
}

// SenderTLSConfig builds a TLS config for the sender (QUIC server-role).
// The sender always opens the listening side; the receiver dials in.
func SenderTLSConfig() (*tls.Config, error) {
	cert, err := selfSignedCert()
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		// Preference order: striped when the receiver offers it, plain for
		// a receiver up to 1.17, and extra lanes of a striped session.
		NextProtos:       []string{ALPNStripe, ALPN, ALPNAttach},
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: pqCurvePreferences,
		ClientAuth:       tls.NoClientCert,
	}, nil
}

// ReceiverTLSConfig is the client-role TLS config — the receiver dials.
//
// InsecureSkipVerify is set because the sender's cert is self-signed:
// peer identity is established afterwards by the PAKE channel-binding
// step in authenticatePeer, which binds the CPace-derived secret to
// this specific TLS session via the RFC 5705 exporter. A MITM that
// terminates the TLS session ends up with a different exporter and
// fails that tag check — including the pairing server itself, which
// never learns the PAKE secret (it sees only a hashed room ID) and so cannot
// run the PAKE with either side.
func ReceiverTLSConfig() *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{ALPNStripe, ALPN},
		MinVersion:         tls.VersionTLS13,
		CurvePreferences:   pqCurvePreferences,
	}
}

// QuicConfig returns the shared quic-go config.
func QuicConfig() *quic.Config {
	idle := 30 * time.Second
	// Undocumented test knob: peer-death detection latency equals the
	// idle timeout, and the e2e suite can't wait 30 s per scenario.
	if v := os.Getenv("FSEND_QUIC_IDLE_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			idle = d
		}
	}
	keepAlive := 10 * time.Second
	if keepAlive > idle/2 {
		keepAlive = idle / 2
	}
	// Windows start small and quic-go auto-tunes them up to the max, so a
	// large max only costs memory on paths whose BDP needs it. 64 MiB keeps
	// the single data stream near 1.7 Gbps at 300 ms RTT.
	return &quic.Config{
		HandshakeIdleTimeout:           HandshakeTimeout,
		MaxIdleTimeout:                 idle,
		KeepAlivePeriod:                keepAlive,
		InitialStreamReceiveWindow:     512 * 1024,
		MaxStreamReceiveWindow:         64 * 1024 * 1024,
		InitialConnectionReceiveWindow: 1024 * 1024,
		MaxConnectionReceiveWindow:     80 * 1024 * 1024,
	}
}

// maxPendingHandshakes caps concurrent PAKE handshakes per listener, so a
// connection flood can't pile up goroutines and live connections.
const maxPendingHandshakes = 8

// Failed PAKE handshakes slow the listener down: after the n-th failure in
// a row it waits failPenaltyBase·2^(n-1), at most failPenaltyMax, before
// starting the next handshake. Guessing a code was hopeless already; the
// pause keeps a flood of junk handshakes from monopolising the listener
// while staying far inside a real receiver's HandshakeTimeout.
const (
	failPenaltyBase = 250 * time.Millisecond
	failPenaltyMax  = 4 * time.Second
)

// failPenalty is the pause after the n-th failure in a row.
func failPenalty(n int) time.Duration {
	if n <= 0 {
		return 0
	}
	d := failPenaltyBase
	for i := 1; i < n && d < failPenaltyMax; i++ {
		d *= 2
	}
	return min(d, failPenaltyMax)
}

// ListenOption configures a Listener.
type ListenOption func(*Listener)

// WithPeerFilter admits only peers whose remote address allow accepts.
// Others are closed before any PAKE work and are not reported as failed
// handshakes: they never reached the code.
func WithPeerFilter(allow func(net.Addr) bool) ListenOption {
	return func(l *Listener) { l.allow = allow }
}

// WithAttemptLimiter installs a guard called immediately before a sender
// evaluates a peer's well-formed PAKE confirmation message. It receives the
// listener's secret for that handshake; false rejects the attempt without
// evaluating it. A nil guard disables the limit. Used to make the per-code
// attempt cap strict even when several handshakes are in flight.
func WithAttemptLimiter(allow func(secret string) bool) ListenOption {
	return func(l *Listener) { l.allowAttempt = allow }
}

// Listener wraps a quic.Listener and runs the PAKE handshake for each
// inbound connection in its own goroutine, bounded by HandshakeTimeout:
// a stalling impostor can't block the real receiver queued behind it.
type Listener struct {
	ln           *quic.Listener
	allow        func(net.Addr) bool      // nil admits every peer
	allowAttempt func(secret string) bool // nil leaves PAKE attempts uncapped

	mu        sync.Mutex
	secret    string
	failsRun  int       // failed PAKEs since the last success
	nextStart time.Time // no handshake starts before this

	sem     chan struct{}             // PAKE handshakes in progress, QUIC and TCP together
	tcp     net.Listener              // the TCP route, when served (tcp.go)
	pending map[string]chan *tls.Conn // TCP data connections awaited, by id; under mu
	results chan *AcceptResult
	fails   chan error // failed handshakes; dropped when full

	laneSessions map[[laneIDLen]byte]*laneSession // striped sessions open to lanes; under mu
	done         chan struct{}
	err          error // set before done closes
	once         sync.Once
}

// NewListener wraps ln, authenticating each peer with secret.
func NewListener(ln *quic.Listener, secret string, opts ...ListenOption) *Listener {
	l := &Listener{
		ln:      ln,
		secret:  secret,
		sem:     make(chan struct{}, maxPendingHandshakes),
		results: make(chan *AcceptResult),
		fails:   make(chan error, 64),
		done:    make(chan struct{}),
	}
	for _, o := range opts {
		o(l)
	}
	go l.acceptLoop()
	return l
}

// SetSecret changes the PAKE secret for handshakes that start afterwards.
func (l *Listener) SetSecret(secret string) {
	l.mu.Lock()
	l.secret = secret
	l.mu.Unlock()
}

func (l *Listener) currentSecret() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.secret
}

// attemptGuard returns the per-handshake PAKE attempt guard, or nil when no
// limiter is installed. The secret is captured once so a later SetSecret
// does not change which budget this handshake debits.
func (l *Listener) attemptGuard(secret string) func() bool {
	if l == nil || l.allowAttempt == nil {
		return nil
	}
	return func() bool { return l.allowAttempt(secret) }
}

// Close stops listening and abandons pending handshakes.
func (l *Listener) Close() error {
	l.mu.Lock()
	tcp := l.tcp
	l.mu.Unlock()
	if tcp != nil {
		_ = tcp.Close()
	}
	err := l.ln.Close()
	l.stop(errors.New("quicconn: listener closed"))
	return err
}

func (l *Listener) stop(err error) {
	l.once.Do(func() {
		l.err = err
		close(l.done)
	})
}

// handshakeDone records a handshake's outcome for the failure penalty.
// Only a failed PAKE counts: a peer that gave up or timed out proved
// nothing about the code.
func (l *Listener) handshakeDone(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case err == nil:
		l.failsRun, l.nextStart = 0, time.Time{}
	case errors.Is(err, fserrors.ErrPeerAuthFailed) && !errors.Is(err, ErrMalformedPake):
		l.failsRun++
		l.nextStart = time.Now().Add(failPenalty(l.failsRun))
	}
}

// pause waits out the failure penalty. False when the listener closed.
func (l *Listener) pause() bool {
	l.mu.Lock()
	d := time.Until(l.nextStart)
	l.mu.Unlock()
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-l.done:
		return false
	}
}

func (l *Listener) acceptLoop() {
	sem := l.sem
	for {
		c, err := l.ln.Accept(context.Background())
		if err != nil {
			l.stop(fmt.Errorf("quicconn: accept: %w", err))
			return
		}
		if l.allow != nil && !l.allow(c.RemoteAddr()) {
			_ = c.CloseWithError(closeRefused, "refused")
			continue
		}
		if c.ConnectionState().TLS.NegotiatedProtocol == ALPNAttach {
			// An extra lane: no code exchange, so no failure penalty, but
			// it shares the bound on handshakes in progress.
			select {
			case sem <- struct{}{}:
				go func() {
					defer func() { <-sem }()
					_ = l.acceptLane(c)
				}()
			default:
				_ = c.CloseWithError(closeBusy, "busy")
			}
			continue
		}
		if !l.pause() {
			_ = c.CloseWithError(closeBusy, "closed")
			return
		}
		select {
		case sem <- struct{}{}:
		default:
			_ = c.CloseWithError(closeBusy, "busy")
			continue
		}
		go func() {
			defer func() { <-sem }()
			res, err := l.senderHandshake(context.Background(), c, l.currentSecret())
			l.handshakeDone(err)
			if err != nil {
				select {
				case l.fails <- fmt.Errorf("%w: %w", ErrHandshakeFailed, err):
				default:
				}
				return
			}
			select {
			case l.results <- res:
			case <-l.done:
				res.Close()
			}
		}()
	}
}

// ErrHandshakeFailed wraps one peer's failed handshake as returned by
// Listener.Accept: the listener itself is still accepting.
var ErrHandshakeFailed = errors.New("quicconn: peer handshake failed")

// Accept returns the next authenticated connection. A failed handshake
// (an impostor, a wrong code) comes back as an ErrHandshakeFailed error —
// also wrapping fserrors.ErrPeerAuthFailed when the PAKE itself failed —
// so the caller can count it and keep accepting.
func (l *Listener) Accept(ctx context.Context) (*AcceptResult, error) {
	select {
	case res := <-l.results:
		return res, nil
	case err := <-l.fails:
		return nil, err
	case <-l.done:
		return nil, l.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// SenderHandshake opens the control stream, authenticates the peer via
// CPace + TLS channel binding, then opens and primes the data stream.
// The prime byte lets the receiver's AcceptUniStream return before the
// first real chunk — without it an empty transfer (e.g. a directory tar
// with no entries) would deadlock the receiver.
//
// The handshake is bounded by HandshakeTimeout, and a failure closes the
// connection: keepalives would otherwise hold it open.
func SenderHandshake(ctx context.Context, c *quic.Conn, secret string) (res *AcceptResult, err error) {
	var l *Listener
	return l.senderHandshake(ctx, c, secret)
}

// senderHandshake is SenderHandshake for a connection l accepted: a
// striped session is filed with l, so the receiver's extra lanes can join
// it. Without a listener (l nil) a striped session keeps one lane.
func (l *Listener) senderHandshake(ctx context.Context, c *quic.Conn, secret string) (res *AcceptResult, err error) {
	ctx, cancel := context.WithTimeout(ctx, HandshakeTimeout)
	defer cancel()
	defer closeOnFailure(c, &err)
	ctrl, err := c.OpenStreamSync(ctx)
	if err != nil {
		return nil, fmt.Errorf("quicconn: open control: %w", err)
	}
	// Bound the handshake reads so a peer that connects and then stalls
	// can't pin this side until the 30s QUIC idle timeout. Cleared on
	// success so the transfer's own control reads are not capped.
	_ = ctrl.SetReadDeadline(time.Now().Add(HandshakeTimeout))
	binding, err := authenticatePeer(c.ConnectionState().TLS, ctrl, secret, roleSender, l.attemptGuard(secret))
	if err != nil {
		return nil, err
	}
	_ = ctrl.SetReadDeadline(time.Time{})
	data, err := c.OpenUniStreamSync(ctx)
	if err != nil {
		return nil, fmt.Errorf("quicconn: open data: %w", err)
	}
	out := wrapUniOut(data)
	if striped(c) {
		so := newStripeOut(&sendLane{data})
		if l != nil {
			// Filed before the prime goes out: the receiver dials its
			// lanes once it has read it.
			key, id := laneSecrets(binding)
			l.addLaneSession(id, &laneSession{key: key, out: so, primary: c})
			so.onClose = func() { l.dropLaneSession(id) }
			go func() {
				<-c.Context().Done()
				l.dropLaneSession(id)
			}()
		}
		out = so
	}
	if _, err := data.Write([]byte{0}); err != nil {
		return nil, fmt.Errorf("quicconn: prime data: %w", err)
	}
	return &AcceptResult{
		Conn: c,
		Streams: transfer.Streams{
			Control: &streamCloser{stream: ctrl},
			Data:    out,
			Binding: binding,
		},
	}, nil
}

// closeOnFailure closes c when *errp is set, so a failed handshake never
// leaves a live connection behind.
func closeOnFailure(c *quic.Conn, errp *error) {
	if *errp == nil {
		return
	}
	_ = c.CloseWithError(closeHandshakeFailed, "handshake failed")
}

// peerRejected reports whether err is the peer closing with
// closeHandshakeFailed. Only meaningful to a receiver whose confirmation
// tag is out: the sender judges the code from that tag, and its close
// then takes the place of its own. At any other point the same close is
// a peer giving up (cancelled, timed out), not a wrong code.
func peerRejected(err error) bool {
	var appErr *quic.ApplicationError
	return errors.As(err, &appErr) && appErr.Remote && appErr.ErrorCode == closeHandshakeFailed
}

// ListenAddr binds a QUIC listener on addr. secret is the PAKE secret
// (the short code, or a resume secret) every incoming peer must know.
func ListenAddr(addr, secret string, opts ...ListenOption) (*Listener, error) {
	tlsCfg, err := SenderTLSConfig()
	if err != nil {
		return nil, err
	}
	ln, err := quic.ListenAddr(addr, tlsCfg, QuicConfig())
	if err != nil {
		return nil, fmt.Errorf("quicconn: listen: %w", err)
	}
	return NewListener(ln, secret, opts...), nil
}

// Addr returns the address the listener is bound to. It is stable for
// the listener's lifetime and useful when the kernel chose the port.
func (l *Listener) Addr() net.Addr { return l.ln.Addr() }

// Dial connects to a sender-side QUIC listener and returns the
// negotiated streams from the receiver's perspective. secret is the
// PAKE secret used to authenticate the sender.
func Dial(ctx context.Context, addr, secret string) (*AcceptResult, error) {
	return DialTimeout(ctx, addr, secret, HandshakeTimeout)
}

// DialTimeout is Dial with a separate budget for the QUIC connect. Once
// QUIC is up the sender is reachable, so the PAKE always gets the full
// HandshakeTimeout: abandoning it midway could strand a sender that has
// already committed to this connection.
func DialTimeout(ctx context.Context, addr, secret string, connectTimeout time.Duration) (*AcceptResult, error) {
	cctx, cancel := context.WithTimeout(ctx, connectTimeout)
	c, err := quic.DialAddr(cctx, addr, ReceiverTLSConfig(), QuicConfig())
	cancel()
	if err != nil {
		return nil, fmt.Errorf("quicconn: dial: %w", err)
	}
	return ReceiverHandshake(ctx, c, secret)
}

// ReceiverHandshake accepts the sender's control stream, authenticates
// the peer via CPace + TLS channel binding, then accepts the data
// stream and consumes the priming byte. Bounded and closed on failure
// like SenderHandshake.
func ReceiverHandshake(ctx context.Context, c *quic.Conn, secret string) (res *AcceptResult, err error) {
	return ReceiverHandshakeOver(ctx, nil, c, secret)
}

// ReceiverHandshakeOver is ReceiverHandshake for a connection dialed on
// tr: a striped session then opens its extra lanes on tr, on the same
// path. With tr nil a striped session keeps one lane.
func ReceiverHandshakeOver(ctx context.Context, tr *quic.Transport, c *quic.Conn, secret string) (res *AcceptResult, err error) {
	ctx, cancel := context.WithTimeout(ctx, HandshakeTimeout)
	defer cancel()
	defer closeOnFailure(c, &err)
	ctrl, err := c.AcceptStream(ctx)
	if err != nil {
		return nil, fmt.Errorf("quicconn: accept control: %w", err)
	}
	// Bound the handshake reads (see SenderHandshake); cleared on success.
	_ = ctrl.SetReadDeadline(time.Now().Add(HandshakeTimeout))
	binding, err := authenticatePeer(c.ConnectionState().TLS, ctrl, secret, roleReceiver, nil)
	if err != nil {
		return nil, err
	}
	_ = ctrl.SetReadDeadline(time.Time{})
	data, err := c.AcceptUniStream(ctx)
	if err != nil {
		return nil, fmt.Errorf("quicconn: accept data: %w", err)
	}
	var prime [1]byte
	if _, err := io.ReadFull(data, prime[:]); err != nil {
		return nil, fmt.Errorf("quicconn: read data prime: %w", err)
	}
	in := wrapUniIn(data)
	if striped(c) {
		si := newStripeIn(&recvLane{data})
		if tr != nil {
			dialLanes(tr, c, binding, si)
		}
		in = si
	}
	return &AcceptResult{
		Conn: c,
		Streams: transfer.Streams{
			Control: &streamCloser{stream: ctrl},
			Data:    in,
			Binding: binding,
		},
	}, nil
}

// streamCloser wraps a bidi quic.Stream so the transfer package can
// treat it as an io.ReadWriteCloser. Close() shuts the write side and
// lets reads continue until peer EOF, matching the wire-protocol
// shutdown contract.
type streamCloser struct{ stream *quic.Stream }

func (s *streamCloser) Read(p []byte) (int, error)         { return s.stream.Read(p) }
func (s *streamCloser) Write(p []byte) (int, error)        { return s.stream.Write(p) }
func (s *streamCloser) Close() error                       { return s.stream.Close() }
func (s *streamCloser) SetReadDeadline(t time.Time) error  { return s.stream.SetReadDeadline(t) }
func (s *streamCloser) SetWriteDeadline(t time.Time) error { return s.stream.SetWriteDeadline(t) }

// uniInCloser adapts a quic.ReceiveStream (read-only) to io.ReadWriteCloser.
type uniInCloser struct{ s *quic.ReceiveStream }

func (u *uniInCloser) Read(p []byte) (int, error) { return u.s.Read(p) }
func (u *uniInCloser) Write(_ []byte) (int, error) {
	return 0, errors.New("quicconn: stream is receive-only")
}
func (u *uniInCloser) Close() error                      { u.s.CancelRead(0); return nil }
func (u *uniInCloser) SetReadDeadline(t time.Time) error { return u.s.SetReadDeadline(t) }

func wrapUniIn(s *quic.ReceiveStream) io.ReadWriteCloser { return &uniInCloser{s: s} }

// uniOutCloser adapts a quic.SendStream (write-only) to io.ReadWriteCloser.
type uniOutCloser struct{ s *quic.SendStream }

func (u *uniOutCloser) Read(_ []byte) (int, error)         { return 0, io.EOF }
func (u *uniOutCloser) Write(p []byte) (int, error)        { return u.s.Write(p) }
func (u *uniOutCloser) Close() error                       { return u.s.Close() }
func (u *uniOutCloser) SetWriteDeadline(t time.Time) error { return u.s.SetWriteDeadline(t) }

func wrapUniOut(s *quic.SendStream) io.ReadWriteCloser { return &uniOutCloser{s: s} }

// selfSignedCert returns a fresh self-signed Ed25519 cert valid for 1 hour.
func selfSignedCert() (tls.Certificate, error) {
	pub, priv, err := generateEd25519()
	if err != nil {
		return tls.Certificate{}, err
	}

	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("quicconn: cert serial: %w", err)
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		NotBefore:    time.Now().Add(-1 * time.Minute),
		NotAfter:     time.Now().Add(1 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, pub, priv)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("quicconn: create cert: %w", err)
	}
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
		Leaf: &x509.Certificate{
			NotBefore: template.NotBefore,
			NotAfter:  template.NotAfter,
		},
	}, nil
}

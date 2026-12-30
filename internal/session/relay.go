package session

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/polius/fsend/internal/connpath"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/iceconn"
	"github.com/polius/fsend/internal/relay"
	"github.com/polius/fsend/internal/server"
	"github.com/polius/fsend/internal/signaling"
)

// Default relay timing knobs. They are exported so the CLI can preserve its
// test-tunable package variables while sharing the dial implementation.
const (
	DefaultRelayUDPWait      = 2 * time.Second
	DefaultRelayTCPHeadStart = 700 * time.Millisecond
	relayTCPWait             = 15 * time.Second
)

// RelayOptions tunes DialRelay. Zero timings use the defaults.
type RelayOptions struct {
	UDPWait      time.Duration
	TCPHeadStart time.Duration
	// DisableUDP skips raw UDP, for browser/WASM clients that can only use
	// the WebSocket transport.
	DisableUDP bool
}

// DefaultRelayOptions returns the standard timings.
func DefaultRelayOptions() RelayOptions {
	return RelayOptions{UDPWait: DefaultRelayUDPWait, TCPHeadStart: DefaultRelayTCPHeadStart}
}

// AllocateAndDialRelay performs the relay allocation and dial steps, mapping
// allocation failures to the same user-facing errors for every caller.
func AllocateAndDialRelay(ctx context.Context, client *signaling.Client, sessionID, roleToken string, opts RelayOptions) (net.PacketConn, connpath.Info, error) {
	alloc, err := client.AllocateRelay(ctx, sessionID, roleToken)
	if err != nil {
		return nil, connpath.Info{}, fmt.Errorf("%w: %v", fserrors.ErrConnectFailed, err)
	}
	if alloc.BudgetExhausted {
		return nil, connpath.Info{}, fserrors.ErrRelayBudgetExhausted
	}
	if alloc.ForwardingDisabled {
		return nil, connpath.Info{}, fmt.Errorf("%w: this server has relay forwarding disabled", fserrors.ErrConnectFailed)
	}
	return DialRelay(ctx, client, alloc, sessionID, roleToken, opts)
}

// DialRelay connects to the relay for alloc and registers this side,
// returning a net.PacketConn ready for QUIC and the path to show the user.
// UDP first; if the relay never answers over UDP (or UDP fails outright),
// the same relay frames go over a WebSocket on the server's HTTPS port,
// opened while UDP was still being tried (see TCPHeadStart).
func DialRelay(ctx context.Context, client *signaling.Client, alloc *server.RelayAllocateResponse, sessionID, roleToken string, opts RelayOptions) (net.PacketConn, connpath.Info, error) {
	if opts.UDPWait <= 0 {
		opts.UDPWait = DefaultRelayUDPWait
	}
	if opts.TCPHeadStart <= 0 {
		opts.TCPHeadStart = DefaultRelayTCPHeadStart
	}
	tok, err := relay.ParseToken(alloc.SessionToken)
	if err != nil {
		return nil, connpath.Info{}, fmt.Errorf("%w: parsing relay token: %v", fserrors.ErrConnectFailed, err)
	}
	// Stable per side, so a re-dial (or the switch to TCP) reclaims this
	// side's relay slot.
	id := relay.PeerIDFor(roleToken)
	// TCP first: the stream path measured ~2x the UDP relay for QUIC
	// (99 vs 48 MB/s on loopback), so prefer it when the server offers it.
	// UDP stays the fallback, and FSEND_RELAY_TRANSPORT=udp forces the old
	// UDP-first behavior.
	if alloc.TCPFallback && !forceRelayUDP() {
		if pc, info, err := dialRelayTCP(ctx, client, alloc.WSTicket, sessionID, roleToken, tok, id); err == nil {
			return pc, info, nil
		} else if ctx.Err() != nil {
			return nil, connpath.Info{}, ctx.Err()
		} else if opts.DisableUDP {
			return nil, connpath.Info{}, fmt.Errorf("%w: %v", fserrors.ErrConnectFailed, err)
		}
	}
	if opts.DisableUDP {
		if !alloc.TCPFallback {
			return nil, connpath.Info{}, fmt.Errorf("%w: this server does not offer the WebSocket relay", fserrors.ErrConnectFailed)
		}
		return nil, connpath.Info{}, fmt.Errorf("%w: this server's WebSocket relay failed", fserrors.ErrConnectFailed)
	}
	var ws *wsPrep
	if !forceRelayTCP() {
		if alloc.TCPFallback {
			ws = prepareRelayWS(ctx, client, alloc.WSTicket, sessionID, roleToken, opts.TCPHeadStart)
		}
		pc, err := dialRelayUDP(ctx, alloc.RelayAddr, client.ServerHost(), tok, id, opts.UDPWait)
		switch {
		case err == nil:
			ws.discard()
			return pc, connpath.FromRelay(alloc.RelayAddr), nil
		case ctx.Err() != nil:
			ws.discard()
			return nil, connpath.Info{}, ctx.Err()
		case !alloc.TCPFallback && errors.Is(err, relay.ErrNoReply):
			//nolint:staticcheck // ST1005: shown verbatim as E042's detail line
			return nil, connpath.Info{}, fmt.Errorf("%w: No UDP reply from the relay, and this server has no TCP fallback (it may need an update).", fserrors.ErrUDPBlocked)
		case !alloc.TCPFallback:
			return nil, connpath.Info{}, fmt.Errorf("%w: %v", fserrors.ErrConnectFailed, err)
		}
	} else if !alloc.TCPFallback {
		return nil, connpath.Info{}, fmt.Errorf("%w: this server has no relay TCP fallback", fserrors.ErrConnectFailed)
	}
	if ws == nil {
		ws = prepareRelayWS(ctx, client, alloc.WSTicket, sessionID, roleToken, 0)
	}
	defer ws.cancel() // bounds the dial only; an open link outlives it
	var pc net.PacketConn
	link, err := ws.wait()
	if err == nil {
		rctx, cancel := context.WithTimeout(ctx, relayTCPWait)
		defer cancel()
		pc, err = link.Register(rctx, tok, id)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, connpath.Info{}, ctx.Err()
		}
		//nolint:staticcheck // ST1005: shown verbatim as E042's detail line
		return nil, connpath.Info{}, fmt.Errorf("%w: The relay was unreachable over UDP, and the TCP fallback failed (%v).", fserrors.ErrUDPBlocked, err)
	}
	return pc, connpath.FromRelay(client.ServerHost() + " over TCP"), nil
}

// wsPrep is the TCP fallback's WebSocket being opened in the background.
type wsPrep struct {
	done   chan struct{}
	now    chan struct{} // closed by wait: stop holding back
	once   sync.Once
	cancel context.CancelFunc
	link   *relay.WSLink
	err    error
}

// prepareRelayWS opens the fallback's WebSocket once delay has passed or
// wait is called, whichever comes first, unless discarded before that.
func prepareRelayWS(ctx context.Context, client *signaling.Client, ticket, sessionID, roleToken string, delay time.Duration) *wsPrep {
	wctx, cancel := context.WithTimeout(ctx, delay+relayTCPWait)
	p := &wsPrep{done: make(chan struct{}), now: make(chan struct{}), cancel: cancel}
	go func() {
		defer close(p.done)
		t := time.NewTimer(delay)
		defer t.Stop()
		select {
		case <-t.C:
		case <-p.now:
		case <-wctx.Done():
			p.err = wctx.Err()
			return
		}
		wsURL, hdr := client.RelayWSEndpoint(sessionID, roleToken)
		p.link, p.err = relay.ConnectWS(wctx, wsURL, hdr, relaySubprotocols(ticket)...)
	}()
	return p
}

// wait returns the open link (or why there is none), opening it now if the
// delay is still running: UDP has been given up on.
func (p *wsPrep) wait() (*relay.WSLink, error) {
	p.once.Do(func() { close(p.now) })
	<-p.done
	return p.link, p.err
}

// discard abandons the WebSocket: UDP answered. Nil-safe.
func (p *wsPrep) discard() {
	if p == nil {
		return
	}
	p.cancel()
	go func() {
		<-p.done
		if p.link != nil {
			p.link.Close()
		}
	}()
}

func relaySubprotocols(ticket string) []string {
	if ticket == "" {
		return nil
	}
	return []string{relay.WSSubprotocol, relay.WSTicketSubprotocolPrefix + ticket}
}

func forceRelayTCP() bool { return os.Getenv("FSEND_RELAY_TRANSPORT") == "tcp" }
func forceRelayUDP() bool { return os.Getenv("FSEND_RELAY_TRANSPORT") == "udp" }

// dialRelayTCP registers with the relay over the WebSocket on the server's
// HTTPS port: the same relay frames, carried by TCP.
func dialRelayTCP(ctx context.Context, client *signaling.Client, ticket, sessionID, roleToken string, tok relay.Token, id relay.PeerID) (net.PacketConn, connpath.Info, error) {
	wsURL, hdr := client.RelayWSEndpoint(sessionID, roleToken)
	wctx, cancel := context.WithTimeout(ctx, relayTCPWait)
	defer cancel()
	link, err := relay.ConnectWS(wctx, wsURL, hdr, relaySubprotocols(ticket)...)
	if err != nil {
		return nil, connpath.Info{}, err
	}
	pc, err := link.Register(wctx, tok, id)
	if err != nil {
		link.Close()
		return nil, connpath.Info{}, err
	}
	return pc, connpath.FromRelay(client.ServerHost() + " over TCP"), nil
}

// dialRelayUDP registers with the relay over UDP. It returns
// relay.ErrNoReply when the relay stays silent for udpWait.
func dialRelayUDP(ctx context.Context, relayAddr, serverHost string, tok relay.Token, id relay.PeerID, udpWait time.Duration) (net.PacketConn, error) {
	if err := ValidateRelayAddr(relayAddr, serverHost); err != nil {
		return nil, err
	}
	relayUDPAddr, err := net.ResolveUDPAddr("udp", relayAddr)
	if err != nil {
		return nil, fmt.Errorf("resolving relay: %w", err)
	}
	myUDP, err := net.ListenUDP("udp", &net.UDPAddr{Port: 0})
	if err != nil {
		return nil, fmt.Errorf("local UDP: %w", err)
	}
	iceconn.SizeBuffers(myUDP) // bursts at relay speed overflow the OS default
	rc := relay.NewClient(myUDP, relayUDPAddr, tok).WithPeerID(id)
	regCtx, cancel := context.WithTimeout(ctx, udpWait)
	defer cancel()
	if err := rc.Register(regCtx); err != nil {
		_ = rc.Close()
		return nil, err
	}
	return rc, nil
}

// ValidateRelayAddr refuses a relay address the signaling server chose
// unless it is the same host we trusted enough to speak signaling to, or a
// public address. relayAddrFor normally pairs the client's Host with the
// relay's UDP port, so the trusted case is exact-host equality — even for a
// single-box deploy whose server host is loopback or a LAN IP. Anything else
// is a redirect we didn't ask for: a hostile/misconfigured server could
// otherwise aim our QUIC dialer at loopback, RFC1918, link-local, multicast,
// or a cloud-metadata address.
func ValidateRelayAddr(relayAddr, serverHost string) error {
	host, port, err := net.SplitHostPort(relayAddr)
	if err != nil {
		return fmt.Errorf("relay address %q: %w", relayAddr, err)
	}
	if host == "" || port == "" {
		return fmt.Errorf("relay address %q: missing host or port", relayAddr)
	}
	if serverHost != "" && strings.EqualFold(host, serverHost) {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil {
		// A name pointing somewhere other than our server. Resolving it
		// would invite DNS-rebinding, and the supported relay layout never
		// advertises a different host, so refuse.
		return fmt.Errorf("relay address %q: host is not the signaling server %q", relayAddr, serverHost)
	}
	if UnsafeRelayIP(ip) {
		return fmt.Errorf("relay address %q: refusing non-public relay host", relayAddr)
	}
	return nil
}

// UnsafeRelayIP reports whether ip is anything other than a globally
// routable address — the set a relay must never redirect a client to.
func UnsafeRelayIP(ip net.IP) bool {
	return ip.IsUnspecified() || ip.IsLoopback() || ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsInterfaceLocalMulticast()
}

// Package iceconn wraps pion/ice/v4 into a small API the rest of fsend
// can use to establish a direct UDP path between two peers, then hand the
// resulting socket to quic-go's Transport.
//
// Critical wiring note: pion's *ice.Agent produces an *ice.Conn after
// Dial/Accept that is stream-shaped (net.Conn). quic-go's Transport
// expects a net.PacketConn. Because each ice.Conn.Write produces
// exactly one UDP datagram on the wire (and each Read returns exactly
// one), we can adapt the two with a thin wrapper that injects a
// synthetic peer address — the same trick internal/relay.Conn uses on
// the relay path.
//
// The PacketConn handed to quic.Transport must NOT be the agent's
// gathered candidate socket directly — it must be the post-Dial/Accept
// *ice.Conn so the data flows over the selected candidate pair (with the
// punched NAT mapping). Any other wiring wastes the hole-punch.
//
// Roles:
//
//   - The "controlling" agent uses Dial (sender, by fsend convention).
//   - The "controlled" agent uses Accept (receiver).
//
// Either ordering works as long as exactly one side is controlling; the
// roles are independent of the QUIC server/client roles layered on top.
package iceconn

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/stun/v4"
	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/stdnet"
)

// Options bundle the inputs callers must supply.
//
// LocalUfrag/LocalPwd are the ICE credentials this side has already
// shared with the peer via the signaling channel. RemoteUfrag/RemotePwd
// likewise come from the peer's signaling response. Both pairs are short
// random strings; see internal/server.newIceCreds.
//
// STUNAddr is the "host:port" of the STUN server used to gather
// server-reflexive candidates — in fsend, the relay's UDP socket, which
// answers STUN alongside its own framing (see internal/relay.handleSTUN).
// Without srflx candidates, two NATed peers only exchange private
// addresses and can never hole-punch. Empty disables srflx gathering
// (host candidates only), e.g. when the server has no relay.
type Options struct {
	LocalUfrag  string
	LocalPwd    string
	RemoteUfrag string
	RemotePwd   string
	STUNAddr    string
}

// Agent is fsend's ICE coordinator.
//
// Lifecycle:
//
//	a, _ := iceconn.New(opts)
//	defer a.Close()
//	// goroutine: pump local candidates out via signaling
//	for c := range a.LocalCandidates() { signaling.PushCandidates(c) }
//	// goroutine: pump remote candidates in from signaling
//	for c := range signaling.PullCandidates() { a.AddRemoteCandidate(c) }
//	conn, _ := a.Dial(ctx)   // or a.Accept(ctx)
//	// hand conn to a quic.Transport
type Agent struct {
	inner *ice.Agent
	opts  Options

	// localCh receives the string-marshalled form of each gathered local
	// candidate. It closes when gathering completes (pion signals this by
	// invoking OnCandidate with nil) or on Close. localMu serializes sends
	// against close: pion's gathering goroutine can still deliver a
	// candidate while Close runs, and a send on a closed channel panics
	// even inside a select-with-default.
	localMu     sync.Mutex
	localClosed bool
	localCh     chan string
}

// defaultTimeouts returns fsend's pion ICE agent timings. Kept as a
// function so callers can't mutate the package's defaults.
func defaultTimeouts() (disconnected, failed, keepalive time.Duration) {
	return 5 * time.Second, 15 * time.Second, 2 * time.Second
}

// New constructs a configured ICE agent and starts candidate gathering.
//
// Returns once the agent is alive and gathering is in flight; the caller
// must then immediately start draining LocalCandidates so pion's
// OnCandidate callback doesn't back up.
func New(opts Options) (*Agent, error) {
	if opts.LocalUfrag == "" || opts.LocalPwd == "" {
		return nil, fmt.Errorf("iceconn: LocalUfrag and LocalPwd are required")
	}

	disc, fail, ka := defaultTimeouts()

	agentOpts := []ice.AgentOption{
		ice.WithNetworkTypes([]ice.NetworkType{
			ice.NetworkTypeUDP4,
			ice.NetworkTypeUDP6,
		}),
		ice.WithCandidateTypes([]ice.CandidateType{
			ice.CandidateTypeHost,
			ice.CandidateTypeServerReflexive,
		}),
		ice.WithLocalCredentials(opts.LocalUfrag, opts.LocalPwd),
		ice.WithDisconnectedTimeout(disc),
		ice.WithFailedTimeout(fail),
		ice.WithKeepaliveInterval(ka),
	}
	if opts.STUNAddr != "" {
		// Built as a struct rather than stun.ParseURI: the RFC 7064 URI
		// grammar (and pion's parser) mishandles IPv6 literals.
		host, portStr, err := net.SplitHostPort(opts.STUNAddr)
		if err != nil {
			return nil, fmt.Errorf("iceconn: STUNAddr: %w", err)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil {
			return nil, fmt.Errorf("iceconn: STUNAddr port: %w", err)
		}
		agentOpts = append(agentOpts, ice.WithUrls([]*stun.URI{
			{Scheme: stun.SchemeTypeSTUN, Host: host, Port: port},
		}))
	}

	agentOpts = append(agentOpts,
		ice.WithInterfaceFilter(hostInterface),
		ice.WithIPFilter(hostIP),
		ice.WithRemoteIPFilter(remoteIP),
	)
	if n, err := stdnet.NewNet(); err == nil {
		agentOpts = append(agentOpts, ice.WithNet(bufferedNet{n}))
	}

	inner, err := ice.NewAgentWithOptions(agentOpts...)
	if err != nil {
		return nil, fmt.Errorf("iceconn: new agent: %w", err)
	}

	a := &Agent{
		inner:   inner,
		opts:    opts,
		localCh: make(chan string, maxLocalCandidates),
	}

	// OnCandidate fires for each gathered local candidate. A nil candidate
	// means gathering finished. We translate both into a single channel
	// stream — close on nil.
	if err := inner.OnCandidate(func(c ice.Candidate) {
		if c == nil {
			a.closeLocal()
			return
		}
		a.sendLocal(c.Marshal())
	}); err != nil {
		_ = inner.Close()
		return nil, fmt.Errorf("iceconn: register OnCandidate: %w", err)
	}

	if err := inner.GatherCandidates(); err != nil {
		_ = inner.Close()
		return nil, fmt.Errorf("iceconn: gather: %w", err)
	}

	return a, nil
}

// LocalCandidates returns the channel of string-marshalled local
// candidates. Callers should push each to the signaling channel.
//
// The channel closes when gathering finishes.
func (a *Agent) LocalCandidates() <-chan string { return a.localCh }

// AddRemoteCandidate parses and feeds a candidate received from the peer
// via signaling.
//
// Malformed candidates are returned as errors rather than silently
// dropped — pion's pairing only succeeds when both sides see a workable
// candidate, so a peer that emitted garbage will fail the connection
// check anyway. We surface the error so it shows up in --debug logs.
func (a *Agent) AddRemoteCandidate(raw string) error {
	if raw == "" {
		return nil
	}
	c, err := ice.UnmarshalCandidate(raw)
	if err != nil {
		return fmt.Errorf("iceconn: parse remote candidate %q: %w", raw, err)
	}
	// Candidates arrive through the pairing server: an IP literal only (no
	// name for us to resolve), and never one that would aim our STUN checks
	// at this host or a link-local service such as cloud metadata.
	if ip := net.ParseIP(c.Address()); ip == nil || !remoteIP(ip) {
		return fmt.Errorf("iceconn: refusing remote candidate address %q", c.Address())
	}
	if err := a.inner.AddRemoteCandidate(c); err != nil {
		return fmt.Errorf("iceconn: add remote candidate: %w", err)
	}
	return nil
}

// Dial drives the ICE connection check as the controlling agent.
// Returns a net.PacketConn ready to be handed to quic.Transport.
//
// Blocks until either a candidate pair is selected or ctx expires.
func (a *Agent) Dial(ctx context.Context) (net.PacketConn, error) {
	c, err := a.inner.Dial(ctx, a.opts.RemoteUfrag, a.opts.RemotePwd)
	if err != nil {
		return nil, fmt.Errorf("iceconn: dial: %w", err)
	}
	return wrapAsPacket(c), nil
}

// Accept drives the ICE connection check as the controlled agent.
// Returns a net.PacketConn ready to be handed to quic.Transport.
func (a *Agent) Accept(ctx context.Context) (net.PacketConn, error) {
	c, err := a.inner.Accept(ctx, a.opts.RemoteUfrag, a.opts.RemotePwd)
	if err != nil {
		return nil, fmt.Errorf("iceconn: accept: %w", err)
	}
	return wrapAsPacket(c), nil
}

// Close releases the agent's resources. Safe to call multiple times.
func (a *Agent) Close() error {
	a.closeLocal()
	return a.inner.Close()
}

// SelectedPair returns the ICE candidate types of the pair pion selected
// for data flow. Only meaningful after Dial or Accept has returned
// successfully — before that, ok is false.
//
// The strings come from pion's own CandidateType.String() and are stable:
// "host", "srflx", "prflx", or "relay". Callers (e.g. internal/connpath)
// can rely on these exact values.
//
// Returning strings rather than pion types keeps the rest of the codebase
// free of a transitive pion/ice dependency for what is otherwise pure
// display logic.
func (a *Agent) SelectedPair() (localType, remoteType string, ok bool) {
	pair, err := a.inner.GetSelectedCandidatePair()
	if err != nil || pair == nil {
		return "", "", false
	}
	return pair.Local.Type().String(), pair.Remote.Type().String(), true
}

// maxLocalCandidates buffers every candidate a peer may publish (the
// server caps a side at 64), so a slow pump never loses one.
const maxLocalCandidates = 64

// sendLocal delivers a candidate without blocking pion's internal
// goroutine: the buffer holds as many candidates as the server accepts,
// so only surplus beyond that is dropped.
func (a *Agent) sendLocal(candidate string) {
	a.localMu.Lock()
	defer a.localMu.Unlock()
	if a.localClosed {
		return
	}
	select {
	case a.localCh <- candidate:
	default:
	}
}

// skipIfacePrefixes are interfaces whose addresses we never publish as
// host candidates: VPN tunnels, container and VM bridges, and Apple's
// virtual links. The pairing server would learn them (internal topology,
// a VPN's address) and a peer can rarely use them; srflx and the relay
// cover the cross-network case.
var skipIfacePrefixes = []string{
	"utun", "tun", "tap", "wg", "tailscale", "zt", "ipsec", "ppp",
	"docker", "virbr", "veth", "br-", "vmnet", "vboxnet",
	"awdl", "llw", "anpi", "bridge",
}

func hostInterface(name string) bool {
	n := strings.ToLower(name)
	for _, p := range skipIfacePrefixes {
		if strings.HasPrefix(n, p) {
			return false
		}
	}
	return true
}

// hostIP keeps addresses a peer could reach: link-local is meaningless
// off-link and can embed the interface's MAC.
func hostIP(ip net.IP) bool {
	return !ip.IsLinkLocalUnicast() && !ip.IsUnspecified() && !ip.IsMulticast()
}

// awsMetadataV6 is the IPv6 instance-metadata address (IPv4's is
// link-local and already refused).
var awsMetadataV6 = net.ParseIP("fd00:ec2::254")

// remoteIP screens peer candidates. Private addresses stay: same-LAN
// peers pair over them.
func remoteIP(ip net.IP) bool {
	return !ip.IsLoopback() && !ip.IsUnspecified() && !ip.IsMulticast() &&
		!ip.IsLinkLocalUnicast() && !ip.Equal(awsMetadataV6)
}

// udpBufferSize matches what quic-go asks for on its own sockets. The ICE
// conn reaches quic-go wrapped, so quic-go can't size it; we do it here.
const udpBufferSize = 7 << 20

// bufferedNet sizes the buffers of every UDP socket pion opens, so bursts
// at gigabit rates aren't dropped by Linux's 208 KiB default.
type bufferedNet struct{ *stdnet.Net }

func (n bufferedNet) ListenUDP(network string, laddr *net.UDPAddr) (transport.UDPConn, error) {
	c, err := n.Net.ListenUDP(network, laddr)
	if err == nil {
		sizeBuffers(c)
		setSocketDF(c)
	}
	return c, err
}

func (n bufferedNet) ListenPacket(network, address string) (net.PacketConn, error) {
	c, err := n.Net.ListenPacket(network, address)
	if err == nil {
		sizeBuffers(c)
		setSocketDF(c)
	}
	return c, err
}

// SizeBuffers gives a UDP socket the buffers quic-go asks for on its own
// sockets, for the ones fsend opens itself (the relay's, on both ends).
// Best effort: the OS may cap or refuse the size.
func SizeBuffers(c any) { sizeBuffers(c) }

// sizeBuffers is best effort: the OS may cap or refuse the size.
func sizeBuffers(c any) {
	if b, ok := c.(interface {
		SetReadBuffer(int) error
		SetWriteBuffer(int) error
	}); ok {
		_ = b.SetReadBuffer(udpBufferSize)
		_ = b.SetWriteBuffer(udpBufferSize)
	}
}

func (a *Agent) closeLocal() {
	a.localMu.Lock()
	defer a.localMu.Unlock()
	if !a.localClosed {
		a.localClosed = true
		close(a.localCh)
	}
}

// Package landisc handles same-LAN peer discovery via mDNS.
//
// The sender announces a service name derived from the code
// (`fsend-<hash>.local`); the receiver queries for the same name and gets
// back the sender's LAN address. The name is an argon2id stretch of the
// code, not the code itself: the name is multicast to the whole broadcast
// domain, the code is the PAKE secret, and the code has only ~45 bits of
// entropy — a fast hash would let a passive LAN observer recover it by
// offline brute force. argon2id makes each guess cost 8 MiB of memory and
// 5 passes over it (code.Stretch), putting a full sweep out of practical
// reach.
//
// This package only does discovery — the actual connection is established
// via internal/quicconn after we have an address.
//
// LAN discovery short-circuits the pairing-server + ICE path entirely: when
// both peers are on the same broadcast domain, we never hit the internet.
package landisc

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/pion/mdns/v2"

	"github.com/polius/fsend/internal/code"
	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

// derive returns 18 key bytes from the code's argon2id stretch: 16 for
// the service name, 2 for the port. The peers share no prior state, so
// the salt is a domain label plus the UTC day (code.Epoch): the
// memory-hardness carries the defense, and a precomputed table expires
// daily. The stretch is shared with the pairing slot (code.Stretch).
func derive(c string, epoch int64) []byte {
	return code.Stretch(c, epoch, "fsend-landisc-v3", 18)
}

// serviceName builds the mDNS name we publish/query for a given code.
//
// We use `.local` so the name lives in the .local domain that every mDNS
// stack on the planet honors. Both peers derive identically, so announce
// and query still line up.
func serviceName(code string, epoch int64) string {
	return "fsend-" + hex.EncodeToString(derive(code, epoch)[:16]) + ".local"
}

// unusableIfacePrefixes extends virtualIface with Apple-only interfaces
// that can never carry a peer we could usefully dial: AWDL (AirDrop) and
// its low-latency sibling, Apple's network probe interfaces, and the
// internet-sharing bridges.
var unusableIfacePrefixes = append([]string{
	"awdl", "llw", "anpi", "bridge", "ap",
}, virtualIfacePrefixes...)

// discoveryIface filters one interface for mDNS use. Only interfaces a
// peer could actually live on are kept: up, multicast-capable, not a
// VPN tunnel / container bridge / Apple virtual link, and carrying an IP
// address fsend could announce or dial (any IPv4, or a global-unicast
// IPv6 for IPv6-only networks).
func discoveryIface(ifc net.Interface, addrs []net.Addr) bool {
	if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagMulticast == 0 {
		return false
	}
	if virtualIface(ifc.Name) {
		return false
	}
	n := strings.ToLower(ifc.Name)
	for _, p := range unusableIfacePrefixes {
		if strings.HasPrefix(n, p) {
			return false
		}
	}
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		if ipnet.IP.To4() != nil {
			return true
		}
		if ipnet.IP.IsGlobalUnicast() && !ipnet.IP.IsLinkLocalUnicast() {
			return true
		}
	}
	return false
}

// discoveryInterfaces returns the interface list mDNS should join, announce
// and query on, loopback first. Restricting the list matters for
// reliability, not just tidiness: pion/mdns writes each question once per
// interface, sequentially, with no write deadline. Two failure modes were
// observed on macOS 15 (Local Network Privacy enforcement):
//
//   - A stalled interface write parks the query goroutine forever,
//     ignoring the caller's context. Anything written before the stall is
//     already on the wire, so ordering loopback first guarantees the
//     self-test/same-machine copy always flies.
//   - Writes to the blocked physical interface stall rather than error,
//     delaying every interface after it in the list.
//
// Fewer interfaces, fewer stalls — and none of the skipped ones can carry
// a legitimate fsend peer anyway.
func discoveryInterfacesWithAddrs() []ifaceWithAddrs {
	entries, err := systemInterfaces()
	if err != nil {
		return nil
	}
	var out []ifaceWithAddrs
	for i := range entries {
		if discoveryIface(entries[i].iface, entries[i].addrs) {
			out = append(out, entries[i])
		}
	}
	sort.Slice(out, func(i, j int) bool {
		li, lj := out[i].iface.Flags&net.FlagLoopback != 0, out[j].iface.Flags&net.FlagLoopback != 0
		if li != lj {
			return li
		}
		return out[i].iface.Index < out[j].iface.Index
	})
	return out
}

func discoveryInterfaces() []net.Interface {
	entries := discoveryInterfacesWithAddrs()
	if len(entries) == 0 {
		return nil
	}
	out := make([]net.Interface, len(entries))
	for i := range entries {
		out[i] = entries[i].iface
	}
	return out
}

// closePacketConns tears down the multicast sockets. pion/mdns does not
// close caller-supplied conns on its own error paths, so every failure
// return after openMulticast must do it here or leak one UDP socket per
// call.
func closePacketConns(v4 *ipv4.PacketConn, v6 *ipv6.PacketConn) {
	_ = v4.Close()
	if v6 != nil {
		_ = v6.Close()
	}
}

// Announce publishes the given local address under the code-derived service
// name. Call Close on the returned *mdns.Conn to stop announcing.
//
// The sender calls this just before listening for QUIC connections, so the
// receiver can discover it. ip pins the address receivers dial; nil (the
// sender's choice) answers each query with the address of the interface it
// arrived on, which is right on multi-homed hosts where any single pick
// (a bridge, a VM network) may be unreachable from the asker.
//
// The port is not part of the announcement: pion/mdns only carries the
// IP, and both sides derive the UDP port from the code via PortForCode.
// epoch must match the one passed to PortForCode (see code.Epoch).
func Announce(code string, epoch int64, ip net.IP) (*mdns.Conn, error) {
	v4Conn, v6Conn, err := openMulticast()
	if err != nil {
		return nil, fmt.Errorf("landisc: opening multicast: %w", err)
	}

	name := serviceName(code, epoch)

	opts := []mdns.ServerOption{
		mdns.WithName("fsend-sender"),
		mdns.WithLocalNames(name),
		mdns.WithIncludeLoopback(true),
		mdns.WithInterfaces(discoveryInterfaces()...),
		// Legacy parity: answer only A/AAAA (WebRTC/ICE-style naming),
		// no proactive cache refresh.
		mdns.WithRecordTypes(dnsmessage.TypeA, dnsmessage.TypeAAAA),
		mdns.WithCacheRefresh(false),
	}
	if ip != nil {
		opts = append(opts, mdns.WithLocalAddress(ip))
	}
	conn, err := mdns.NewServer(v4Conn, v6Conn, opts...)
	if err != nil {
		closePacketConns(v4Conn, v6Conn)
		return nil, fmt.Errorf("landisc: mdns server: %w", err)
	}
	return conn, nil
}

// StopAnnounce closes an announcement conn, but never blocks past
// watchdogGrace: pion/mdns's Close has been observed to wedge forever. Past
// the grace we abandon it, leaking the goroutine until process exit — the
// same tradeoff Query makes.
func StopAnnounce(conn io.Closer) {
	if conn == nil {
		return
	}
	done := make(chan struct{})
	go func() { _ = conn.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(watchdogGrace):
	}
}

// QueryResult bundles the discovered peer's address + port.
type QueryResult struct {
	IP   net.IP
	Port int
}

// watchdogGrace is how long past the caller's timeout Query waits for
// pion/mdns before force-closing the sockets and declaring a LAN miss.
// QueryAddr is supposed to honor its context deadline, but a wedged
// read/close path inside the library has been observed to block forever
// while re-multicasting the query every QueryInterval — and that spam
// in turn wedges the next receiver querying the same name, so one stuck
// process poisons every later transfer with that code on the LAN.
const watchdogGrace = 2 * time.Second

// queryRetries is the gap before each re-issued question within one
// window; the last repeats. Wi-Fi power save can hold multicast for
// 100–300 ms per hop, so one question (or a fixed short window) misses
// senders a growing re-query catches. See the retry loop in queryOn.
var queryRetries = []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond}

// Query searches for a sender announcing the given code, up to timeout,
// returning as soon as one answers.
//
// Two concurrent attempts on separate sockets:
//
//   - loopback — finds a sender on THIS machine (tests, scripted pipes).
//     Loopback multicast is never filtered by the OS, so this attempt is
//     deterministic. It must run on its own socket: a sending socket that
//     also targets a privacy-blocked physical interface loses even its
//     loopback copies (observed on macOS 15 — 0/5 vs 5/5).
//   - LAN — the physical interfaces, for senders on other devices. When
//     the OS blocks multicast there (macOS 15 Local Network Privacy) this
//     attempt simply misses and the caller falls through to the
//     pairing-server path.
//
// Returns a QueryResult if found; otherwise an error (usually
// context.DeadlineExceeded — the caller should fall through to the
// pairing-server path).
//
// pion/mdns's QueryAddr blocks until it gets a response or the context
// expires. The library runs on its own goroutine behind a watchdog: if it
// blows past the deadline (see watchdogGrace), Query closes the multicast
// sockets out from under it — which both unblocks its read loop and stops
// the query spam — and reports a miss.
func Query(ctx context.Context, code string, timeout time.Duration) (*QueryResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("landisc: query: %w", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	loop := func(ifc net.Interface, _ []net.Addr) bool {
		return ifc.Flags&net.FlagLoopback != 0
	}
	lan := func(ifc net.Interface, _ []net.Addr) bool {
		return ifc.Flags&net.FlagLoopback == 0
	}
	type outcome struct {
		res *QueryResult
		err error
	}
	ch := make(chan outcome, 2)
	for _, filter := range []func(net.Interface, []net.Addr) bool{loop, lan} {
		go func() {
			res, err := queryOn(ctx, code, timeout, filter)
			ch <- outcome{res, err}
		}()
	}
	var firstErr error
	for range 2 {
		o := <-ch
		if o.err == nil {
			return o.res, nil // the deferred cancel stops the other attempt
		}
		if firstErr == nil {
			firstErr = o.err
		}
	}
	return nil, firstErr
}

// QueryLoopback is Query restricted to loopback interfaces: it only ever
// finds a sender on this machine, but it is deterministic — no OS or AP
// can filter loopback multicast. Used by `fsend doctor` to separate "is
// fsend's mDNS machinery working" from "does multicast cross the
// physical network".
func QueryLoopback(ctx context.Context, code string, timeout time.Duration) (*QueryResult, error) {
	return queryOn(ctx, code, timeout, func(ifc net.Interface, _ []net.Addr) bool {
		return ifc.Flags&net.FlagLoopback != 0
	})
}

// QueryInterface is Query restricted to the interface that owns ip (the
// interface whose address list contains it). Used by `fsend doctor` to
// test the physical LAN path in isolation: loopback multicast always
// works, so only a scoped query tells the truth about the Wi-Fi/ethernet
// interface — macOS 15's Local Network Privacy and some APs silently
// block or stall multicast there.
func QueryInterface(ctx context.Context, code string, timeout time.Duration, ip net.IP) (*QueryResult, error) {
	return queryOn(ctx, code, timeout, func(ifc net.Interface, addrs []net.Addr) bool {
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok && ipnet.Contains(ip) {
				return true
			}
		}
		return false
	})
}

func queryOn(ctx context.Context, c string, timeout time.Duration, extra func(net.Interface, []net.Addr) bool) (*QueryResult, error) {
	v4Conn, v6Conn, err := openMulticast()
	if err != nil {
		return nil, fmt.Errorf("landisc: opening multicast: %w", err)
	}

	qCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// pion/mdns doesn't expose service-browsing — only name queries. So
	// the port is not part of the announcement: both sides derive it
	// from the code via PortForCode, and we just query the well-known
	// service name to discover the sender's IP. Near a UTC day boundary
	// the sender may have used the neighbouring epoch, so questions
	// alternate between the candidate names.
	epochs := code.EpochsFor(time.Now())
	names := make([]string, len(epochs))
	for i, e := range epochs {
		names[i] = serviceName(c, e)
	}
	name := names[0]

	entries := discoveryInterfacesWithAddrs()
	if extra != nil {
		kept := entries[:0]
		for _, entry := range entries {
			if extra(entry.iface, entry.addrs) {
				kept = append(kept, entry)
			}
		}
		entries = kept
	}
	if len(entries) == 0 {
		closePacketConns(v4Conn, v6Conn)
		return nil, fmt.Errorf("landisc: query: no usable interface for %s", name)
	}
	ifaces := make([]net.Interface, len(entries))
	for i := range entries {
		ifaces[i] = entries[i].iface
	}

	type outcome struct {
		addr netip.Addr
		err  error
		port int
	}
	ch := make(chan outcome, 1)
	// connCh hands the mDNS conn to the watchdog as soon as it exists, so
	// a wedged query (pion parks in a deadline-less interface write) can
	// be fully torn down: conn.Close unblocks QueryAddr and kills the
	// question loop, instead of leaking a goroutine that spams the LAN
	// until process exit.
	connCh := make(chan *mdns.Conn, 1)
	go func() {
		conn, err := mdns.NewServer(v4Conn, v6Conn,
			mdns.WithName("fsend-receiver"),
			mdns.WithIncludeLoopback(true),
			mdns.WithInterfaces(ifaces...),
			// Legacy parity: answer only A/AAAA, no proactive cache refresh.
			mdns.WithRecordTypes(dnsmessage.TypeA, dnsmessage.TypeAAAA),
			mdns.WithCacheRefresh(false),
		)
		if err != nil {
			closePacketConns(v4Conn, v6Conn)
			ch <- outcome{err: fmt.Errorf("landisc: mdns server: %w", err)}
			return
		}
		connCh <- conn

		// pion/mdns v2.2.0 has no functional option for the query retry
		// interval (NewServer pins it to 1s). Re-issue QueryAddr with fresh
		// sub-contexts instead — each call sends one question immediately —
		// on the queryRetries schedule. Loop only while the miss came from
		// the sub-window itself: any other error, or the caller's window
		// closing, ends the attempt.
		var addr netip.Addr
		var qerr error
		var epoch int64
		for i := 0; ; i++ {
			epoch = epochs[i%len(epochs)]
			sub, subCancel := context.WithTimeout(qCtx, queryRetries[min(i, len(queryRetries)-1)])
			_, addr, qerr = conn.QueryAddr(sub, names[i%len(names)])
			subCancel()
			if qerr == nil || qCtx.Err() != nil || sub.Err() == nil {
				break
			}
		}

		// Deliver the result before Close: a wedged Close leaks this
		// goroutine until process exit but can no longer hang the caller.
		ch <- outcome{addr: addr, err: qerr, port: PortForCode(c, epoch)}
		_ = conn.Close()
		closePacketConns(v4Conn, v6Conn)
	}()

	watchdog := time.NewTimer(timeout + watchdogGrace)
	defer watchdog.Stop()
	select {
	case o := <-ch:
		if o.err != nil {
			return nil, fmt.Errorf("landisc: query: %w", o.err)
		}
		ip := net.IP(o.addr.AsSlice())
		// mDNS is link-scoped multicast, so a legitimate sender's address
		// must sit on one of this machine's own subnets. Anything else is
		// a spoofed answer steering us at an arbitrary third party — drop
		// it and let the caller fall through to the pairing-server path.
		if !o.addr.IsValid() || !onLinkSubnet(ip) {
			return nil, fmt.Errorf("landisc: query: answer %v is not on-link", o.addr)
		}
		return &QueryResult{IP: ip, Port: o.port}, nil
	case <-ctx.Done():
		// Caller is shutting down (e.g. SIGINT). Don't wait out the
		// watchdog — kill the sockets so the query goroutine unblocks.
		select {
		case c := <-connCh:
			go func() { _ = c.Close() }()
		default:
		}
		closePacketConns(v4Conn, v6Conn)
		return nil, fmt.Errorf("landisc: query: %w", ctx.Err())
	case <-watchdog.C:
		select {
		case c := <-connCh:
			go func() { _ = c.Close() }()
		default:
		}
		closePacketConns(v4Conn, v6Conn)
		return nil, fmt.Errorf("landisc: query stuck past its %v deadline (watchdog)", timeout)
	}
}

// PortForCode deterministically derives a UDP port from the code so that
// the receiver knows which port to dial without a second mDNS round-trip.
//
// We hash the code into the 50000-50999 range (1000 ports, far enough
// above 49152 to avoid OS ephemeral port conflicts on most systems).
//
// Collisions across two concurrent sessions on the same LAN are rare
// (1-in-1000). When they happen, the second sender's bind fails and the
// LAN path returns ErrLANListenerFailed; the internet path keeps running
// (sendpair.go always races the two) so the transfer still completes,
// just without the same-LAN shortcut. A proper fix would require mDNS
// service-browsing, which pion/mdns doesn't expose today.
func PortForCode(code string, epoch int64) int {
	return 50000 + int(binary.BigEndian.Uint16(derive(code, epoch)[16:18]))%1000
}

// openMulticast creates the IPv4 and IPv6 multicast packet conns mDNS needs.
// On systems without IPv6, v6 will be nil but mDNS handles that.
func openMulticast() (*ipv4.PacketConn, *ipv6.PacketConn, error) {
	addr4, err := net.ResolveUDPAddr("udp4", mdns.DefaultAddressIPv4)
	if err != nil {
		return nil, nil, err
	}
	l4, err := net.ListenUDP("udp4", addr4)
	if err != nil {
		return nil, nil, fmt.Errorf("listen v4: %w", err)
	}
	v4 := ipv4.NewPacketConn(l4)

	// IPv6 is best-effort; if we can't bind, just go v4-only.
	var v6 *ipv6.PacketConn
	addr6, err := net.ResolveUDPAddr("udp6", mdns.DefaultAddressIPv6)
	if err == nil {
		l6, err6 := net.ListenUDP("udp6", addr6)
		if err6 == nil {
			v6 = ipv6.NewPacketConn(l6)
		}
	}
	return v4, v6, nil
}

// virtualIfacePrefixes are the name prefixes of VPN tunnels and container
// bridges: macOS (utun*), WireGuard (wg*, tun*), Tailscale, OpenVPN
// (tun*/tap*), ZeroTier, IPsec, PPP, and Linux bridges (docker*, virbr*,
// veth*, br-*).
var virtualIfacePrefixes = []string{
	"utun", "tun", "tap", "wg", "tailscale", "zt", "ipsec", "ppp",
	"docker", "virbr", "veth", "br-",
}

// virtualIface reports whether the interface looks like a VPN tunnel or
// container bridge rather than LAN hardware. Announcing such an address
// would hand receivers an IP they cannot reach, silently losing the LAN
// shortcut. See virtualIfacePrefixes.
func virtualIface(name string) bool {
	n := strings.ToLower(name)
	for _, p := range virtualIfacePrefixes {
		if strings.HasPrefix(n, p) {
			return true
		}
	}
	return false
}

// onLinkSubnet reports whether ip falls within one of this machine's own
// interface subnets (loopback included). Used to vet mDNS answers, which
// are link-scoped by construction.
func onLinkSubnet(ip net.IP) bool {
	if ip == nil {
		return false
	}
	entries, err := systemInterfaces()
	if err != nil {
		return false
	}
	for _, entry := range entries {
		for _, a := range entry.addrs {
			if ipnet, ok := a.(*net.IPNet); ok && ipnet.Contains(ip) {
				return true
			}
		}
	}
	return false
}

// LocalPeer reports whether addr could be a peer that found this machine
// through mDNS: loopback, link-local, a private range, or inside the
// subnet of an interface discovery uses. The sender's LAN listener admits
// only these, so a host across the internet cannot reach it even when this
// machine has a public address.
func LocalPeer(addr net.Addr) bool {
	var ip net.IP
	switch a := addr.(type) {
	case *net.UDPAddr:
		ip = a.IP
	case *net.TCPAddr:
		ip = a.IP
	default:
		return false
	}
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsPrivate() {
		return true
	}
	for _, entry := range discoveryInterfacesWithAddrs() {
		for _, a := range entry.addrs {
			if ipnet, ok := a.(*net.IPNet); ok && ipnet.Contains(ip) {
				return true
			}
		}
	}
	return false
}

// PreferredLocalIP returns the best IPv4 address to publish for LAN
// discovery, or a global-unicast IPv6 on IPv6-only networks.
//
// Selection, in order: the first private IPv4 (RFC 1918) on a physical
// interface, then any other IPv4 (public or CGNAT), then a global-unicast
// IPv6. Loopback, link-local v6, and virtual interfaces (VPN tunnels,
// container bridges) are skipped — see virtualIface.
//
// Falls back to 127.0.0.1 if nothing else is available — useful for
// loopback-only test environments.
func PreferredLocalIP() net.IP {
	entries, err := systemInterfaces()
	if err != nil {
		return net.IPv4(127, 0, 0, 1)
	}
	var v4, v4Any, v6 net.IP
	for i := range entries {
		if virtualIface(entries[i].iface.Name) {
			continue
		}
		for _, a := range entries[i].addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok || ipnet.IP.IsLoopback() {
				continue
			}
			if v := ipnet.IP.To4(); v != nil {
				if v4 == nil && v.IsPrivate() {
					v4 = v
				}
				if v4Any == nil {
					v4Any = v
				}
				continue
			}
			if v6 == nil && ipnet.IP.IsGlobalUnicast() && !ipnet.IP.IsLinkLocalUnicast() {
				v6 = ipnet.IP
			}
		}
	}
	if v4 != nil {
		return v4
	}
	if v4Any != nil {
		return v4Any
	}
	if v6 != nil {
		return v6
	}
	return net.IPv4(127, 0, 0, 1)
}

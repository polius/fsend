// Package landisc handles same-LAN peer discovery via mDNS.
//
// The sender announces an opaque service name derived from the full
// room + secret pair with a memory-hard KDF (`fsend-<hex>.local`); a receiver
// queries for the same name and gets back one responder's LAN address. The
// name reveals neither the 4-letter room nor the 6-letter PAKE secret, and
// an observer cannot cheaply brute-force the full code offline. Two codes
// that share a room but differ in secret get different names, so LAN
// discovery is collision-free across different codes by name (ports have a
// 1-in-1000 collision and fall back to the server path).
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
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pion/mdns/v2"
	"golang.org/x/crypto/argon2"
	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"

	"github.com/polius/fsend/internal/code"
)

// The mDNS name and port are derived from the full room + secret pair with
// Argon2id so a passive LAN observer cannot cheaply brute-force the code
// from the multicast name. 8 MiB and 5 passes match the previous code
// stretch, a little above one OWASP setting; it costs ~6.7 ms once per
// process/code and is cached below. The salt is fixed and named for this
// derivation, not the wire protocol version: a precomputed 45-bit table is
// already infeasible at this memory cost, and a clock-independent salt means
// clock skew cannot hide a sender.
const (
	deriveSalt     = "fsend-landisc"
	deriveMemKiB   = 8 * 1024
	derivePasses   = 5
	deriveOutput   = 18 // 16 name bytes + 2 port bytes
	deriveCacheMax = 8
)

type deriveID struct{ room, secret string }

var (
	deriveMu    sync.Mutex
	deriveCache = map[deriveID][]byte{}
)

func derive(room, secret string) []byte {
	id := deriveID{room, secret}
	// Hold the lock across the KDF: loopback and LAN query goroutines ask for
	// the same key concurrently, and serializing makes them share one
	// computation instead of paying for several memory-hard runs at once.
	deriveMu.Lock()
	defer deriveMu.Unlock()
	if k, ok := deriveCache[id]; ok {
		return k
	}
	// Use NUL separation so ("abcd","efgjkm") and ("abcde","fgjkm") cannot
	// collide by concatenation.
	input := []byte(room + "\x00" + secret)
	k := argon2.IDKey(input, []byte(deriveSalt), derivePasses, deriveMemKiB, 4, deriveOutput)
	if len(deriveCache) >= deriveCacheMax {
		clear(deriveCache)
	}
	deriveCache[id] = k
	return k
}

// serviceName builds the opaque mDNS name we publish/query for room+secret.
func serviceName(room, secret string) string {
	return "fsend-" + hex.EncodeToString(derive(room, secret)[:16]) + ".local"
}

func validateKey(room, secret string) error {
	if err := code.ValidateRoom(room); err != nil {
		return fmt.Errorf("landisc: invalid room: %w", err)
	}
	if secret == "" {
		return errors.New("landisc: empty secret")
	}
	return nil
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
func discoveryInterfaces() []net.Interface {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []net.Interface
	for i := range ifaces {
		addrs, err := ifaces[i].Addrs()
		if err != nil {
			continue
		}
		if discoveryIface(ifaces[i], addrs) {
			out = append(out, ifaces[i])
		}
	}
	sort.Slice(out, func(i, j int) bool {
		li, lj := out[i].Flags&net.FlagLoopback != 0, out[j].Flags&net.FlagLoopback != 0
		if li != lj {
			return li
		}
		return out[i].Index < out[j].Index
	})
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

// Announce publishes the given local address under the opaque, full-code
// service name. Call Close on the returned *mdns.Conn to stop announcing.
//
// The sender calls this just before listening for QUIC connections, so the
// receiver can discover it. ip pins the address receivers dial; nil (the
// sender's choice) answers each query with the address of the interface it
// arrived on, which is right on multi-homed hosts where any single pick
// (a bridge, a VM network) may be unreachable from the asker.
//
// The port is not part of the announcement: pion/mdns only carries the
// IP, and both sides derive the UDP port from room+secret via PortFor.
func Announce(room, secret string, ip net.IP) (*mdns.Conn, error) {
	if err := validateKey(room, secret); err != nil {
		return nil, err
	}
	v4Conn, v6Conn, err := openMulticast()
	if err != nil {
		return nil, fmt.Errorf("landisc: opening multicast: %w", err)
	}

	name := serviceName(room, secret)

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

// watchdogGrace is how long past the caller's timeout Query waits for
// pion/mdns before force-closing the sockets and declaring a LAN miss.
// QueryAddr is supposed to honor its context deadline, but a wedged
// read/close path inside the library has been observed to block forever
// while re-multicasting the query every QueryInterval.
const watchdogGrace = 2 * time.Second

// queryRetries is the gap before each re-issued question within one
// window; the last repeats. Wi-Fi power save can hold multicast for
// 100–300 ms per hop, so one question misses senders a growing re-query
// catches.
var queryRetries = []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond}

// QueryResult bundles the discovered peer's address + port.
type QueryResult struct {
	IP   net.IP
	Port int
}

// Query searches for a sender announcing the given room+secret, up to
// timeout, returning as soon as one answers.
//
// Two concurrent attempts run on separate sockets:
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
// The mDNS name is derived from the full room+secret, so two codes that
// share a room have different names and no candidate-style multi-responder
// collection is needed: one responder is the expected case. pion/mdns's
// QueryAddr runs behind a watchdog because a wedged query can otherwise
// block forever and keep multicasting the question.
func Query(ctx context.Context, room, secret string, timeout time.Duration) (*QueryResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("landisc: query: %w", err)
	}
	if err := validateKey(room, secret); err != nil {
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
			res, err := queryOn(ctx, room, secret, timeout, filter)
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
func QueryLoopback(ctx context.Context, room, secret string, timeout time.Duration) (*QueryResult, error) {
	if err := validateKey(room, secret); err != nil {
		return nil, fmt.Errorf("landisc: query: %w", err)
	}
	return queryOn(ctx, room, secret, timeout, func(ifc net.Interface, _ []net.Addr) bool {
		return ifc.Flags&net.FlagLoopback != 0
	})
}

// QueryInterface is Query restricted to the interface that owns ip (the
// interface whose address list contains it). Used by `fsend doctor` to
// test the physical LAN path in isolation: loopback multicast always
// works, so only a scoped query tells the truth about the Wi-Fi/ethernet
// interface — macOS 15's Local Network Privacy and some APs silently
// block or stall multicast there.
func QueryInterface(ctx context.Context, room, secret string, timeout time.Duration, ip net.IP) (*QueryResult, error) {
	if err := validateKey(room, secret); err != nil {
		return nil, fmt.Errorf("landisc: query: %w", err)
	}
	return queryOn(ctx, room, secret, timeout, func(ifc net.Interface, addrs []net.Addr) bool {
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok && ipnet.Contains(ip) {
				return true
			}
		}
		return false
	})
}

func queryOn(ctx context.Context, room, secret string, timeout time.Duration, extra func(net.Interface, []net.Addr) bool) (*QueryResult, error) {
	ifaces := discoveryInterfaces()
	if extra != nil {
		kept := ifaces[:0]
		for _, ifc := range ifaces {
			addrs, err := ifc.Addrs()
			if err != nil {
				continue
			}
			if extra(ifc, addrs) {
				kept = append(kept, ifc)
			}
		}
		ifaces = kept
	}
	name := serviceName(room, secret)
	port := PortFor(room, secret)
	if len(ifaces) == 0 {
		return nil, fmt.Errorf("landisc: query: no usable interface for %s", name)
	}

	v4Conn, v6Conn, err := openMulticast()
	if err != nil {
		return nil, fmt.Errorf("landisc: opening multicast: %w", err)
	}
	qCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	type outcome struct {
		addr netip.Addr
		err  error
	}
	ch := make(chan outcome, 1)
	// connCh hands the mDNS conn to the watchdog as soon as it exists, so
	// a wedged query (pion parks in a deadline-less interface write) can
	// be fully torn down: conn.Close unblocks QueryAddr and kills the
	// question loop, instead of leaking a goroutine that spams the LAN.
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
		// on the queryRetries schedule.
		var addr netip.Addr
		var qerr error
		for i := 0; ; i++ {
			sub, subCancel := context.WithTimeout(qCtx, queryRetries[min(i, len(queryRetries)-1)])
			_, addr, qerr = conn.QueryAddr(sub, name)
			subCancel()
			if qerr == nil || qCtx.Err() != nil || sub.Err() == nil {
				break
			}
		}

		// Deliver the result before Close: a wedged Close leaks this
		// goroutine until process exit but can no longer hang the caller.
		ch <- outcome{addr: addr, err: qerr}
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
		return &QueryResult{IP: ip, Port: port}, nil
	case <-ctx.Done():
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

// PortFor deterministically derives the LAN UDP/TCP port from the same
// memory-hard room+secret key as the mDNS name, so the receiver knows where
// to dial without a second mDNS round-trip and an observer cannot narrow the
// room from the port.
//
// The port is in 50000-50999 (1000 ports, above the OS ephemeral range on
// most systems). Different codes can still collide 1-in-1000; the sender's
// LAN listen then fails and the server path continues.
func PortFor(room, secret string) int {
	k := derive(room, secret)
	return 50000 + int(binary.BigEndian.Uint16(k[16:18]))%1000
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
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok && ipnet.Contains(ip) {
			return true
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
	for _, ifc := range discoveryInterfaces() {
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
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
	ifaces, err := net.Interfaces()
	if err != nil {
		return net.IPv4(127, 0, 0, 1)
	}
	var v4, v4Any, v6 net.IP
	for i := range ifaces {
		if virtualIface(ifaces[i].Name) {
			continue
		}
		addrs, err := ifaces[i].Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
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

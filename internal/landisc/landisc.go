// Package landisc handles same-LAN peer discovery via mDNS.
//
// The sender announces a service name derived from the 4-letter room
// (`fsend-<room>.local`); receivers query for the same name and get back
// every responder's LAN address. The room is already public to the pairing
// server and is only ~18.1 bits; the PAKE secret (the remaining 6 letters)
// never appears in mDNS, so a passive LAN observer learns only the room.
//
// This package only does discovery — the actual connection is established
// via internal/quicconn after we have an address. Multiple senders in the
// same room can answer the same query; the receiver tries each candidate
// and runs the PAKE against it.
//
// LAN discovery short-circuits the pairing-server + ICE path entirely: when
// both peers are on the same broadcast domain, we never hit the internet.
package landisc

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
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

	"github.com/polius/fsend/internal/code"
	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

// serviceName builds the mDNS name we publish/query for a given room.
func serviceName(room string) string {
	return "fsend-" + room + ".local"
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

// Announce publishes the given local address under the room-derived service
// name. Call Close on the returned *mdns.Conn to stop announcing.
//
// The sender calls this just before listening for QUIC connections, so the
// receiver can discover it. ip pins the address receivers dial; nil (the
// sender's choice) answers each query with the address of the interface it
// arrived on, which is right on multi-homed hosts where any single pick
// (a bridge, a VM network) may be unreachable from the asker.
//
// The port is not part of the announcement: pion/mdns only carries the
// IP, and both sides derive the UDP port from the room via PortForRoom.
func Announce(room string, ip net.IP) (*mdns.Conn, error) {
	if err := code.ValidateRoom(room); err != nil {
		return nil, fmt.Errorf("landisc: invalid room: %w", err)
	}
	v4Conn, v6Conn, err := openMulticast()
	if err != nil {
		return nil, fmt.Errorf("landisc: opening multicast: %w", err)
	}

	name := serviceName(room)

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

// QueryResult bundles one discovered peer's address + port.
type QueryResult struct {
	IP   net.IP
	Port int
}

// watchdogGrace is kept as the StopAnnounce bound; raw queries no longer
// depend on pion/mdns's wedged query path.
const watchdogGrace = 2 * time.Second

// queryRetries is the gap before each re-issued question within one
// window; the last repeats. Wi-Fi power save can hold multicast for
// 100–300 ms per hop, so one question misses senders a growing re-query
// catches.
var queryRetries = []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond}

// querySettle is how long a query keeps collecting answers after the first
// responder is heard. Multiple senders can announce the same room; a short
// settle window gathers the rest without making every LAN transfer wait out
// the full discovery window.
const querySettle = 200 * time.Millisecond

// Query searches for senders announcing the given room, up to timeout,
// returning every distinct responder heard. It races a loopback attempt and
// a LAN attempt, returning the first attempt that heard anything (the LAN
// attempt is given the full window when loopback is unavailable).
func Query(ctx context.Context, room string, timeout time.Duration) ([]QueryResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("landisc: query: %w", err)
	}
	if err := code.ValidateRoom(room); err != nil {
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
		res []QueryResult
		err error
	}
	// Run both attempts concurrently and prefer the first non-empty result;
	// wait for both only when neither answered.
	out := make(chan outcome, 2)
	go func() {
		res, err := queryOn(ctx, room, timeout, loop)
		out <- outcome{res, err}
	}()
	go func() {
		res, err := queryOn(ctx, room, timeout, lan)
		out <- outcome{res, err}
	}()
	var firstErr error
	for range 2 {
		o := <-out
		if o.err == nil && len(o.res) > 0 {
			return o.res, nil
		}
		if o.err != nil && !errors.Is(o.err, context.Canceled) && firstErr == nil {
			firstErr = o.err
		}
	}
	if firstErr == nil {
		firstErr = context.DeadlineExceeded
	}
	return nil, firstErr
}

// QueryLoopback is Query restricted to loopback interfaces: it only ever
// finds a sender on this machine, but it is deterministic — no OS or AP
// can filter loopback multicast. Used by `fsend doctor` to separate "is
// fsend's mDNS machinery working" from "does multicast cross the
// physical network".
func QueryLoopback(ctx context.Context, room string, timeout time.Duration) ([]QueryResult, error) {
	if err := code.ValidateRoom(room); err != nil {
		return nil, fmt.Errorf("landisc: query: %w", err)
	}
	return queryOn(ctx, room, timeout, func(ifc net.Interface, _ []net.Addr) bool {
		return ifc.Flags&net.FlagLoopback != 0
	})
}

// QueryInterface is Query restricted to the interface that owns ip (the
// interface whose address list contains it). Used by `fsend doctor` to
// test the physical LAN path in isolation: loopback multicast always
// works, so only a scoped query tells the truth about the Wi-Fi/ethernet
// interface — macOS 15's Local Network Privacy and some APs silently
// block or stall multicast there.
func QueryInterface(ctx context.Context, room string, timeout time.Duration, ip net.IP) ([]QueryResult, error) {
	if err := code.ValidateRoom(room); err != nil {
		return nil, fmt.Errorf("landisc: query: %w", err)
	}
	return queryOn(ctx, room, timeout, func(ifc net.Interface, addrs []net.Addr) bool {
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok && ipnet.Contains(ip) {
				return true
			}
		}
		return false
	})
}

// queryOn sends raw mDNS questions on the selected interfaces and collects
// every matching A/AAAA answer until timeout or a short settle window after
// the first answer. It deliberately uses its own sockets and parser rather
// than pion/mdns's QueryAddr, which returns only the first responder and
// removes the query after one answer.
func queryOn(ctx context.Context, room string, timeout time.Duration, extra func(net.Interface, []net.Addr) bool) ([]QueryResult, error) {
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
	name := serviceName(room)
	if len(ifaces) == 0 {
		return nil, fmt.Errorf("landisc: query: no usable interface for %s", name)
	}
	qctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	v4, l4, v6, l6, err := openQuerySockets(ifaces)
	if err != nil {
		return nil, fmt.Errorf("landisc: opening multicast: %w", err)
	}
	defer closeQuerySockets(v4, l4, v6, l6)

	// Two packets (A and AAAA) per send: Chromium responders reject
	// queries with multiple questions.
	packets, err := queryPackets(name)
	if err != nil {
		return nil, fmt.Errorf("landisc: query: %w", err)
	}
	send := func() {
		for i := range ifaces {
			ifc := ifaces[i]
			for _, b := range packets {
				if v4 != nil {
					if err := v4.SetMulticastInterface(&ifc); err == nil {
						_, _ = v4.WriteTo(b, &ipv4.ControlMessage{IfIndex: ifc.Index}, dstV4)
					}
				}
				if v6 != nil {
					if err := v6.SetMulticastInterface(&ifc); err == nil {
						_, _ = v6.WriteTo(b, &ipv6.ControlMessage{IfIndex: ifc.Index}, dstV6)
					}
				}
			}
		}
	}

	answers := make(chan netip.Addr, 32)
	var wg sync.WaitGroup
	readV4 := func() {
		defer wg.Done()
		buf := make([]byte, 9000)
		for {
			n, _, _, err := v4.ReadFrom(buf)
			if err != nil {
				return
			}
			for _, a := range parseAnswers(buf[:n], name) {
				select {
				case answers <- a:
				default:
				}
			}
		}
	}
	readV6 := func() {
		defer wg.Done()
		buf := make([]byte, 9000)
		for {
			n, _, _, err := v6.ReadFrom(buf)
			if err != nil {
				return
			}
			for _, a := range parseAnswers(buf[:n], name) {
				select {
				case answers <- a:
				default:
				}
			}
		}
	}
	if v4 != nil {
		wg.Add(1)
		go readV4()
	}
	if v6 != nil {
		wg.Add(1)
		go readV6()
	}
	defer func() {
		closeQuerySockets(v4, l4, v6, l6)
		wg.Wait()
	}()

	send()
	retryIdx := 0
	retryTimer := time.NewTimer(queryRetries[retryIdx])
	defer retryTimer.Stop()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	var settle *time.Timer
	var settleC <-chan time.Time
	var results []QueryResult
	seen := map[string]bool{}
	for {
		select {
		case <-qctx.Done():
			if len(results) > 0 && ctx.Err() == nil {
				return results, nil
			}
			return nil, fmt.Errorf("landisc: query: %w", qctx.Err())
		case <-deadline.C:
			if len(results) > 0 {
				return results, nil
			}
			return nil, fmt.Errorf("landisc: query: %w", context.DeadlineExceeded)
		case <-retryTimer.C:
			send()
			retryIdx++
			if retryIdx >= len(queryRetries) {
				retryIdx = len(queryRetries) - 1
			}
			retryTimer.Reset(queryRetries[retryIdx])
		case a := <-answers:
			if !a.IsValid() || !onLinkSubnet(net.IP(a.AsSlice())) {
				continue
			}
			ip := net.IP(a.AsSlice())
			key := ip.String()
			if seen[key] {
				continue
			}
			seen[key] = true
			results = append(results, QueryResult{IP: ip, Port: PortForRoom(room)})
			if settle == nil {
				settle = time.NewTimer(querySettle)
				settleC = settle.C
			}
		case <-settleC:
			return results, nil
		}
	}
}

// parseAnswers extracts A/AAAA addresses for name from one mDNS packet.
func parseAnswers(pkt []byte, name string) []netip.Addr {
	var msg dnsmessage.Message
	if err := msg.Unpack(pkt); err != nil {
		return nil
	}
	want := strings.ToLower(strings.TrimSuffix(name, ".") + ".")
	var out []netip.Addr
	for _, ans := range msg.Answers {
		if !strings.EqualFold(ans.Header.Name.String(), want) {
			continue
		}
		switch body := ans.Body.(type) {
		case *dnsmessage.AResource:
			if a, ok := netip.AddrFromSlice(body.A[:]); ok {
				out = append(out, a.Unmap())
			}
		case *dnsmessage.AAAAResource:
			if a, ok := netip.AddrFromSlice(body.AAAA[:]); ok {
				out = append(out, a)
			}
		}
	}
	return out
}

func queryPackets(name string) ([][]byte, error) {
	packed, err := dnsmessage.NewName(name + ".")
	if err != nil {
		return nil, err
	}
	var out [][]byte
	for _, typ := range []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA} {
		msg := dnsmessage.Message{Questions: []dnsmessage.Question{{
			Type:  typ,
			Class: dnsmessage.ClassINET,
			Name:  packed,
		}}}
		b, err := msg.Pack()
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

var (
	dstV4 = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}
	dstV6 = &net.UDPAddr{IP: net.ParseIP("ff02::fb"), Port: 5353}
)

func openQuerySockets(ifaces []net.Interface) (*ipv4.PacketConn, *net.UDPConn, *ipv6.PacketConn, *net.UDPConn, error) {
	addr4 := &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}
	l4, err := net.ListenUDP("udp4", addr4)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("listen v4: %w", err)
	}
	v4 := ipv4.NewPacketConn(l4)
	_ = v4.SetControlMessage(ipv4.FlagInterface|ipv4.FlagDst, true)
	_ = v4.SetMulticastLoopback(true)
	joined4 := false
	for i := range ifaces {
		ifc := ifaces[i]
		if v4.JoinGroup(&ifc, &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251)}) == nil {
			joined4 = true
		}
	}
	var v6 *ipv6.PacketConn
	var l6 *net.UDPConn
	addr6 := &net.UDPAddr{IP: net.ParseIP("ff02::fb"), Port: 5353}
	if l, err6 := net.ListenUDP("udp6", addr6); err6 == nil {
		l6 = l
		v6 = ipv6.NewPacketConn(l6)
		_ = v6.SetControlMessage(ipv6.FlagInterface|ipv6.FlagDst, true)
		_ = v6.SetMulticastLoopback(true)
		for i := range ifaces {
			ifc := ifaces[i]
			_ = v6.JoinGroup(&ifc, &net.UDPAddr{IP: net.ParseIP("ff02::fb")})
		}
	}
	if !joined4 && v6 == nil {
		_ = l4.Close()
		return nil, nil, nil, nil, errors.New("could not join multicast group")
	}
	return v4, l4, v6, l6, nil
}

func closeQuerySockets(v4 *ipv4.PacketConn, l4 *net.UDPConn, v6 *ipv6.PacketConn, l6 *net.UDPConn) {
	if v4 != nil {
		_ = v4.Close()
	} else if l4 != nil {
		_ = l4.Close()
	}
	if v6 != nil {
		_ = v6.Close()
	} else if l6 != nil {
		_ = l6.Close()
	}
}

// PortForRoom deterministically derives a UDP port from the room so the
// receiver knows which port to dial without a second mDNS round-trip.
//
// The room is hashed into the 50000-50999 range (1000 ports, far enough
// above 49152 to avoid OS ephemeral port conflicts on most systems). The
// hash is not a security boundary: the room is public to the server and the
// LAN, and PAKE protects the transfer.
func PortForRoom(room string) int {
	sum := sha256.Sum256([]byte("fsend-lan-port-v1/" + room))
	return 50000 + int(binary.BigEndian.Uint16(sum[:2]))%1000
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

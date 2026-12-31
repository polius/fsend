package landisc

import (
	"context"
	"net"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestQuery_MissIsBounded pins the watchdog contract: with no sender
// announcing the code, Query must report a miss within timeout +
// watchdogGrace — never hang. A wedged pion/mdns query used to block
// forever (and keep multicasting, poisoning later receivers); callers
// rely on a prompt miss to fall through to the pairing-server path.
func TestQuery_MissIsBounded(t *testing.T) {
	const timeout = 300 * time.Millisecond
	start := time.Now()
	res, err := Query(context.Background(), "zzzz", "zzzzzz", timeout)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("Query found a sender for a code nobody announces: %+v", res)
	}
	// Generous bound: timeout + watchdogGrace plus slack for -race CI.
	if limit := timeout + watchdogGrace + 2*time.Second; elapsed > limit {
		t.Errorf("Query took %v, want < %v", elapsed, limit)
	}
}

// TestQuery_CancelledContext documents shutdown behavior: a cancelled
// context must surface as a prompt error, not wait out the watchdog —
// SIGINT during the LAN probe should not stall the exit path.
func TestQuery_CancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if _, err := Query(ctx, "zzzz", "zzzzzz", 300*time.Millisecond); err == nil {
		t.Fatal("Query with cancelled context returned no error")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("cancelled Query took %v, want < 1s", elapsed)
	}
}

// TestAnnounceQuery_Roundtrip exercises the LAN-discovery path on the
// loopback-capable host: announce under a code-derived name, then query
// for it and get our own address back (pion/mdns enables multicast
// loopback, so a same-host pair converse). Multicast itself drops frames
// capriciously (Wi-Fi APs especially), so the query is retried; the
// contract under test is that *a legitimate answer passes validation* and
// carries the announced address — an over-strict check here would
// silently kill LAN discovery. A miss after all retries is an
// environment limitation, not a code regression, so it skips.
func TestAnnounceQuery_Roundtrip(t *testing.T) {
	ip := PreferredLocalIP()
	ann, err := Announce("rtch", "abcdef", ip)
	if err != nil {
		skipNoMulticast(t, "multicast unavailable on this host: %v", err)
	}
	defer StopAnnounce(ann)

	// Give the announcer a beat to join the multicast group before asking.
	time.Sleep(200 * time.Millisecond)

	var res []QueryResult
	for attempt := 0; attempt < 3 && len(res) == 0; attempt++ {
		res, err = Query(context.Background(), "rtch", "abcdef", 2*time.Second)
	}
	if len(res) == 0 {
		skipNoMulticast(t, "no mDNS answer after 3 queries (%v) — multicast dropped on this host", err)
	}
	if !res[0].IP.Equal(ip) {
		t.Errorf("Query returned %v, want the announced %v", res[0].IP, ip)
	}
	if res[0].Port != PortFor("rtch", "abcdef") {
		t.Errorf("Query port = %d, want %d", res[0].Port, PortFor("rtch", "abcdef"))
	}
}

// With no pinned address the sender answers with the address of the
// interface the query arrived on: a loopback query gets a loopback
// address, not whichever LAN IP a multi-homed host happened to pick.
func TestAnnounceQuery_AnswersWithQueriedInterface(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Seen on the GitHub runners: loopback multicast gets no answer on
		// Windows, and Go reports its loopback MTU as -1, which pion/mdns
		// refuses. Discovery over a real interface is still tested there.
		t.Skip("loopback mDNS does not work on Windows")
	}
	ann, err := Announce("facd", "abcdef", nil)
	if err != nil {
		skipNoMulticast(t, "multicast unavailable on this host: %v", err)
	}
	defer StopAnnounce(ann)
	time.Sleep(200 * time.Millisecond)

	var res []QueryResult
	for attempt := 0; attempt < 3 && len(res) == 0; attempt++ {
		res, err = QueryLoopback(context.Background(), "facd", "abcdef", 2*time.Second)
	}
	if len(res) == 0 {
		skipNoMulticast(t, "no loopback mDNS answer (%v)", err)
	}
	if !res[0].IP.IsLoopback() {
		t.Errorf("loopback query answered with %v, want a loopback address", res[0].IP)
	}
}

// Query re-asks on a growing schedule rather than a fixed 100 ms tick.
func TestQueryRetries_Grow(t *testing.T) {
	for i := 1; i < len(queryRetries); i++ {
		if queryRetries[i] <= queryRetries[i-1] {
			t.Fatalf("queryRetries not increasing: %v", queryRetries)
		}
	}
}

// TestPortForCode_Deterministic locks in the property both peers depend
// on: same code derives the same UDP port, so the receiver knows where
// to dial without a second mDNS round-trip.
func TestPortFor_Deterministic(t *testing.T) {
	const room, secret = "abcd", "efgjkm"
	a, b := PortFor(room, secret), PortFor(room, secret)
	if a != b {
		t.Errorf("PortFor is not deterministic: %d vs %d", a, b)
	}
	if c := PortFor(room, "efgjkh"); c == a {
		t.Errorf("different secrets in one room shared port %d", a)
	}
}

// TestStopAnnounce_BoundedOnWedgedClose pins the watchdog: a Close that
// never returns (a wedged pion/mdns) must not hang the caller past the grace.
func TestStopAnnounce_BoundedOnWedgedClose(t *testing.T) {
	unblock := make(chan struct{})
	t.Cleanup(func() { close(unblock) }) // release the abandoned goroutine
	start := time.Now()
	StopAnnounce(blockingCloser{unblock})
	elapsed := time.Since(start)
	if elapsed < watchdogGrace {
		t.Errorf("returned in %v, before the %v grace — watchdog skipped?", elapsed, watchdogGrace)
	}
	if limit := watchdogGrace + 2*time.Second; elapsed > limit {
		t.Errorf("took %v, want < %v", elapsed, limit)
	}
}

// TestStopAnnounce_FastPath: a Close that returns promptly must not wait out
// the grace (the common case — the watchdog is only for a wedge).
func TestStopAnnounce_FastPath(t *testing.T) {
	start := time.Now()
	StopAnnounce(nopCloser{})
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("blocked %v on a fast Close, want < 1s", elapsed)
	}
}

type blockingCloser struct{ ch chan struct{} }

func (b blockingCloser) Close() error { <-b.ch; return nil }

type nopCloser struct{}

func (nopCloser) Close() error { return nil }

// TestPortForCode_InRange guards the 50000–50999 window the package
// promises: the lower bound stays clear of the OS ephemeral range on
// most systems, and the upper bound stops the hash from wrapping into
// unallocated territory.
func TestPortFor_InRange(t *testing.T) {
	cases := []string{"", "a", "abcd", "zzzz", "0123456789", strings.Repeat("x", 64)}
	for _, c := range cases {
		p := PortFor("abcd", c)
		if p < 50000 || p >= 51000 {
			t.Errorf("PortFor(abcd, %q) = %d, want [50000, 51000)", c, p)
		}
	}
}

// TestServiceName_Opaque keeps announce/query naming aligned and pins the
// privacy property: the multicast name must not contain the room or the
// secret, and two different codes (even sharing a room) get different names.
func TestServiceName_Opaque(t *testing.T) {
	const room, secret = "abcd", "efgjkm"
	got := serviceName(room, secret)
	if !strings.HasPrefix(got, "fsend-") || !strings.HasSuffix(got, ".local") {
		t.Errorf("serviceName = %q, want fsend-<hex>.local", got)
	}
	if strings.Contains(got, room) || strings.Contains(got, secret) || strings.Contains(got, "defgjkm") {
		t.Errorf("serviceName(%q, %q) = %q leaks code material", room, secret, got)
	}
	if got != serviceName(room, secret) {
		t.Errorf("serviceName is not deterministic")
	}
	if sameRoom := serviceName(room, "efgjkh"); sameRoom == got {
		t.Errorf("different secrets in the same room share the mDNS name %q", got)
	}
	if sameSecret := serviceName("abce", secret); sameSecret == got {
		t.Errorf("different rooms with the same secret share the mDNS name %q", got)
	}
}

// TestPreferredLocalIP documents the fallback contract: even on a
// loopback-only host (some CI sandboxes), the function returns a usable
// IPv4 address rather than nil — Announce relies on that.
func TestPreferredLocalIP(t *testing.T) {
	ip := PreferredLocalIP()
	if ip == nil {
		t.Fatal("PreferredLocalIP returned nil")
	}
	if ip.To4() == nil {
		t.Errorf("PreferredLocalIP returned non-IPv4: %v", ip)
	}
}

// TestVirtualIface pins the tunnel/bridge filter: VPN and container
// interfaces must be excluded from announcement, real hardware kept.
func TestVirtualIface(t *testing.T) {
	cases := map[string]bool{
		"utun0": true, "tun0": true, "tap9": true, "wg0": true,
		"tailscale0": true, "ztwyifhajk": true, "ipsec0": true, "ppp0": true,
		"docker0": true, "virbr1": true, "veth8a2b1c0": true, "br-4f2a": true,
		"en0": false, "eth0": false, "wlan0": false, "Ethernet 2": false,
		"enp5s0": false, "bridge0": false, "awdl0": false, "llw0": false,
	}
	for name, want := range cases {
		if got := virtualIface(name); got != want {
			t.Errorf("virtualIface(%q) = %v, want %v", name, got, want)
		}
	}
}

// TestDiscoveryIface pins the mDNS interface filter: only interfaces a
// peer could live on (and fsend could dial) are kept. Beyond the virtual
// prefixes, Apple-only links (AWDL/AirDrop, its low-latency sibling, the
// network probe interfaces) and internet-sharing bridges are excluded,
// and an interface must carry an address to announce.
func TestDiscoveryIface(t *testing.T) {
	v4 := func(ip string) []net.Addr {
		return []net.Addr{&net.IPNet{IP: net.ParseIP(ip), Mask: net.CIDRMask(24, 32)}}
	}
	up := net.FlagUp | net.FlagMulticast
	cases := []struct {
		name string
		ifc  net.Interface
		want bool
	}{
		{"en0 with LAN v4", net.Interface{Name: "en0", Flags: up}, true},
		{"loopback", net.Interface{Name: "lo0", Flags: up | net.FlagLoopback}, true},
		{"ethernet with LAN v4", net.Interface{Name: "enp5s0", Flags: up}, true},
		{"awdl (AirDrop)", net.Interface{Name: "awdl0", Flags: up}, false},
		{"llw (AWDL low-latency)", net.Interface{Name: "llw0", Flags: up}, false},
		{"anpi (Apple probe)", net.Interface{Name: "anpi0", Flags: up}, false},
		{"bridge (internet sharing)", net.Interface{Name: "bridge0", Flags: up}, false},
		{"utun (VPN)", net.Interface{Name: "utun3", Flags: up}, false},
		{"down interface", net.Interface{Name: "en0"}, false},
	}
	for _, tc := range cases {
		addrs := v4("192.168.1.115")
		if tc.name == "loopback" {
			addrs = v4("127.0.0.1")
		}
		if got := discoveryIface(tc.ifc, addrs); got != tc.want {
			t.Errorf("discoveryIface(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
	// Without any address, an interface can't announce or be dialed —
	// only skip it (loopback in practice always carries 127.0.0.1, so
	// this only bites synthetic interfaces).
	if discoveryIface(net.Interface{Name: "en0", Flags: up}, nil) {
		t.Error("discoveryIface(en0, no addrs) = true, want false")
	}
}

// TestDiscoveryInterfaces_LoopbackFirst pins the ordering contract the
// query ladder depends on: loopback interfaces come first, so the
// copy that never gets filtered by the OS is already on the wire before
// any physical-interface write can stall behind Local Network Privacy.
func TestDiscoveryInterfaces_LoopbackFirst(t *testing.T) {
	ifaces := discoveryInterfaces()
	if len(ifaces) == 0 {
		skipNoMulticast(t, "no usable interfaces on this host")
	}
	for i, ifc := range ifaces {
		isLoop := ifc.Flags&net.FlagLoopback != 0
		if !isLoop {
			continue
		}
		for _, prev := range ifaces[:i] {
			if prev.Flags&net.FlagLoopback == 0 {
				t.Errorf("loopback %s listed after non-loopback %s", ifc.Name, prev.Name)
			}
		}
	}
}

// TestOnLinkSubnet vets the mDNS-answer filter: loopback (the loopback
// interface's own subnet) is on-link everywhere; TEST-NET-3 is reserved
// documentation space that can never be a local subnet.
func TestOnLinkSubnet(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "::1"} {
		if !onLinkSubnet(net.ParseIP(ip)) {
			t.Errorf("onLinkSubnet(%s) = false, want true", ip)
		}
	}
	for _, ip := range []string{"203.0.113.9", "198.51.100.7"} {
		if onLinkSubnet(net.ParseIP(ip)) {
			t.Errorf("onLinkSubnet(%s) = true, want false", ip)
		}
	}
	if onLinkSubnet(nil) {
		t.Error("onLinkSubnet(nil) = true, want false")
	}
}

// Two responders for the same full code (e.g. a duplicate instance) must
// both be discoverable: the query returns every responder, not just the
// fastest one.
func TestQuery_MultipleResponders(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Loopback multicast does not answer on Windows (see the same skip
		// in TestAnnounceQuery_AnswersWithQueriedInterface).
		t.Skip("loopback mDNS does not work on Windows")
	}
	room, secret := "mrsp", "abcdef"
	a1, err := Announce(room, secret, net.IPv4(127, 0, 0, 1))
	if err != nil {
		skipNoMulticast(t, "multicast unavailable on this host: %v", err)
	}
	defer StopAnnounce(a1)
	a2, err := Announce(room, secret, net.IPv4(127, 0, 0, 2))
	if err != nil {
		skipNoMulticast(t, "second announcement unavailable: %v", err)
	}
	defer StopAnnounce(a2)
	time.Sleep(200 * time.Millisecond)

	var got []QueryResult
	for attempt := 0; attempt < 3; attempt++ {
		got, err = QueryLoopback(context.Background(), room, secret, 2*time.Second)
		if len(got) >= 2 {
			break
		}
	}
	if len(got) < 2 {
		skipNoMulticast(t, "got %d responder(s), want 2 (%v)", len(got), err)
	}
	seen := map[string]bool{}
	for _, r := range got {
		seen[r.IP.String()] = true
		if r.Port != PortFor(room, secret) {
			t.Errorf("port = %d, want %d", r.Port, PortFor(room, secret))
		}
	}
	if !seen["127.0.0.1"] || !seen["127.0.0.2"] {
		t.Errorf("responders = %v, want 127.0.0.1 and 127.0.0.2", seen)
	}
}

// skipNoMulticast skips a test that needs working multicast, unless
// FSEND_TEST_REQUIRE_MULTICAST is set. CI sets it on the runners where
// multicast works, so LAN discovery can't pass there by not running.
func skipNoMulticast(t *testing.T, format string, args ...any) {
	t.Helper()
	if os.Getenv("FSEND_TEST_REQUIRE_MULTICAST") != "" {
		t.Fatalf("FSEND_TEST_REQUIRE_MULTICAST is set, but: "+format, args...)
	}
	t.Skipf(format, args...)
}

// The LAN listener admits peers that could have found it through mDNS and
// refuses public addresses that are not on this machine's own links.
func TestLocalPeer(t *testing.T) {
	udp := func(s string) net.Addr { return &net.UDPAddr{IP: net.ParseIP(s), Port: 50000} }
	for _, ip := range []string{"127.0.0.1", "::1", "192.168.1.20", "10.0.0.7", "172.16.4.4", "fe80::1", "fd00::5", "::ffff:192.168.1.20"} {
		if !LocalPeer(udp(ip)) {
			t.Errorf("LocalPeer(%s) = false, want true", ip)
		}
	}
	for _, ip := range []string{"8.8.8.8", "2001:4860:4860::8888"} {
		if LocalPeer(udp(ip)) && !onLinkSubnet(net.ParseIP(ip)) {
			t.Errorf("LocalPeer(%s) = true for an off-link public address", ip)
		}
	}
	if LocalPeer(&net.UnixAddr{Name: "x"}) {
		t.Error("LocalPeer accepted a non-IP address")
	}
}

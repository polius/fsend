package main

import (
	"encoding/binary"
	"fmt"
	"net"
	"sort"
	"strings"
)

// The route row of `fsend doctor` answers one question: does traffic to
// another device on this machine's LAN subnet actually leave through the
// LAN interface, or does a VPN / policy route send it into a tunnel? A
// tunnel can carry packets away from the LAN even though the interface
// address is present, which makes local transfers time out while every
// simpler check passes. The OS-specific probe supplies the routing table
// and performs route lookups; the judging below has no build tag so tests
// can feed it captured output.

type routeEntry struct {
	dst   string
	dev   string
	table string
}

// routeLookup is the path the kernel chose for one destination address.
type routeLookup struct {
	dev   string
	table string
}

type routeConflict struct {
	peer  net.IP
	dev   string
	table string
}

// parseRouteLine reads one line of `ip route show` or `ip route get`.
// Lines for local/broadcast and special routes don't describe paths to
// another device and are ignored.
func parseRouteLine(line string) (routeEntry, bool) {
	f := strings.Fields(line)
	if len(f) < 3 {
		return routeEntry{}, false
	}
	switch f[0] {
	case "local", "broadcast", "anycast", "multicast", "blackhole", "unreachable", "prohibit", "throw":
		return routeEntry{}, false
	}
	e := routeEntry{dst: f[0], table: "main"}
	for i := 1; i+1 < len(f); i++ {
		switch f[i] {
		case "dev":
			e.dev = f[i+1]
		case "table":
			e.table = f[i+1]
		}
	}
	if e.dev == "" {
		return routeEntry{}, false
	}
	return e, true
}

func parseRoutes(out string) []routeEntry {
	var routes []routeEntry
	for _, line := range strings.Split(out, "\n") {
		if e, ok := parseRouteLine(line); ok {
			routes = append(routes, e)
		}
	}
	return routes
}

// parseIPv4Route reads an IPv4 destination route: "default", a CIDR, or a
// single host address (which has no "/32" in `ip route` output).
func parseIPv4Route(dst string) (base uint32, ones int, ok bool) {
	switch dst {
	case "":
		return 0, 0, false
	case "default":
		return 0, 0, true
	}
	if ip := net.ParseIP(dst); ip != nil {
		v4 := ip.To4()
		if v4 == nil {
			return 0, 0, false
		}
		return binary.BigEndian.Uint32(v4), 32, true
	}
	_, n, err := net.ParseCIDR(dst)
	if err != nil || len(n.Mask) != net.IPv4len {
		return 0, 0, false
	}
	v4 := n.IP.To4()
	if v4 == nil {
		return 0, 0, false
	}
	ones, bits := n.Mask.Size()
	if bits != 32 {
		return 0, 0, false
	}
	return binary.BigEndian.Uint32(v4), ones, true
}

func mask4(ones int) uint32 {
	ones = min(max(ones, 0), 32)
	if ones == 0 {
		return 0
	}
	return ^uint32(0) << uint(32-ones)
}

func addr4(v uint32) net.IP {
	ip := make(net.IP, net.IPv4len)
	binary.BigEndian.PutUint32(ip, v)
	return ip
}

// lanIPv4 returns the network and broadcast bounds of lan's IPv4 subnet
// and the local address as a uint32.
func lanIPv4(lan lanNet) (base, end, local uint32, ok bool) {
	if lan.ip == nil || lan.subnet == nil || len(lan.subnet.Mask) != net.IPv4len {
		return 0, 0, 0, false
	}
	v4 := lan.ip.To4()
	if v4 == nil {
		return 0, 0, 0, false
	}
	if _, bits := lan.subnet.Mask.Size(); bits != 32 {
		return 0, 0, 0, false
	}
	mask := binary.BigEndian.Uint32(lan.subnet.Mask)
	local = binary.BigEndian.Uint32(v4)
	base = local & mask
	end = base | ^mask
	return base, end, local, true
}

// routeCandidates picks addresses in the LAN subnet worth asking the
// kernel about: first and last usable hosts for a subnet-wide override,
// and one address inside every route that overlaps the subnet on another
// interface (Cloudflare WARP's Include mode installs a per-host /32, for
// example, so a single generic sample would miss it).
func routeCandidates(lan lanNet, routes []routeEntry) []net.IP {
	lanBase, lanEnd, local, ok := lanIPv4(lan)
	if !ok || lanEnd <= lanBase {
		return nil
	}
	seen := map[uint32]bool{}
	add := func(v uint32) {
		if v <= lanBase || v >= lanEnd || v == local || seen[v] {
			return
		}
		seen[v] = true
	}
	add(lanBase + 1)
	if lanEnd > lanBase+1 {
		add(lanEnd - 1)
	}
	for _, r := range routes {
		if r.dev == lan.iface {
			continue
		}
		pBase, pOnes, ok := parseIPv4Route(r.dst)
		if !ok {
			continue
		}
		pMask := mask4(pOnes)
		pBase &= pMask
		pEnd := pBase | ^pMask
		if pEnd < lanBase || pBase > lanEnd {
			continue
		}
		lo, hi := max(pBase, lanBase), min(pEnd, lanEnd)
		v := lo
		if v == lanBase && v < hi {
			v++
		}
		if v == local {
			switch {
			case v < hi:
				v++
			case v > lo:
				v--
			}
		}
		if v >= lo && v <= hi {
			add(v)
		}
	}
	vals := make([]uint32, 0, len(seen))
	for v := range seen {
		vals = append(vals, v)
	}
	sort.Slice(vals, func(i, j int) bool { return vals[i] < vals[j] })
	out := make([]net.IP, 0, len(vals))
	for _, v := range vals {
		out = append(out, addr4(v))
	}
	return out
}

func routeConflicts(lan lanNet, routes []routeEntry, probe func(net.IP) (routeLookup, error)) []routeConflict {
	var conflicts []routeConflict
	for _, peer := range routeCandidates(lan, routes) {
		got, err := probe(peer)
		if err != nil || got.dev == "" || got.dev == lan.iface {
			continue
		}
		conflicts = append(conflicts, routeConflict{peer: peer, dev: got.dev, table: got.table})
	}
	return conflicts
}

// routeCheckFrom turns the routing table and kernel lookups into the
// route row.
func routeCheckFrom(lan lanNet, routes []routeEntry, probe func(net.IP) (routeLookup, error)) doctorCheck {
	if _, _, _, ok := lanIPv4(lan); !ok || lan.iface == "" {
		return noteRow("route", "could not inspect routes: no IPv4 LAN interface found")
	}
	conflicts := routeConflicts(lan, routes, probe)
	if len(conflicts) == 0 {
		return passRow("route", fmt.Sprintf("local network %s routes via %s", lan.subnet, lan.iface))
	}
	first := conflicts[0]
	extra := ""
	if n := len(conflicts) - 1; n > 0 {
		extra = fmt.Sprintf(" (and %d more)", n)
	}
	msg := fmt.Sprintf("VPN or policy route sends %s through %s instead of %s%s — local-network transfers to that address will fail",
		first.peer, first.dev, lan.iface, extra)
	return warnRow("route", msg).
		with(fmt.Sprintf("Exclude local addresses (%s) from the VPN's split tunnel, or disconnect the VPN for transfers on this network.", lan.subnet)).
		run("ip route get " + first.peer.String())
}

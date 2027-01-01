package main

import (
	"errors"
	"net"
	"strings"
	"testing"
)

const ipRouteShowAllSample = `162.159.36.1 dev CloudflareWARP table 65743 proto static scope link
192.168.1.10 dev CloudflareWARP table 65743 proto static scope link
default via 192.168.1.1 dev wlp4s0 proto dhcp src 192.168.1.5 metric 600
192.168.1.0/24 dev wlp4s0 proto kernel scope link src 192.168.1.5 metric 600
local 192.168.1.5 dev wlp4s0 table local proto kernel scope host src 192.168.1.5
broadcast 192.168.1.255 dev wlp4s0 table local proto kernel scope link src 192.168.1.5
`

func testLAN(t *testing.T, ip, cidr, iface string) lanNet {
	t.Helper()
	_, subnet, err := net.ParseCIDR(cidr)
	if err != nil {
		t.Fatal(err)
	}
	return lanNet{ip: net.ParseIP(ip), iface: iface, subnet: subnet}
}

func TestParseRoutes(t *testing.T) {
	routes := parseRoutes(ipRouteShowAllSample)
	if len(routes) != 4 {
		t.Fatalf("got %d routes, want 4: %+v", len(routes), routes)
	}
	want := routeEntry{dst: "192.168.1.10", dev: "CloudflareWARP", table: "65743"}
	if routes[1] != want {
		t.Errorf("WARP route = %+v, want %+v", routes[1], want)
	}
	got, ok := parseRouteLine("192.168.1.10 dev CloudflareWARP table 65743 src 100.96.0.15 uid 1000")
	if !ok || got.dev != "CloudflareWARP" || got.table != "65743" {
		t.Errorf("route get line = %+v, %v", got, ok)
	}
	if _, ok := parseRouteLine("RTNETLINK answers: Network is unreachable"); ok {
		t.Error("an error line parsed as a route")
	}
}

func TestRouteCheck_WARPHostOverride(t *testing.T) {
	lan := testLAN(t, "192.168.1.5", "192.168.1.0/24", "wlp4s0")
	routes := parseRoutes(ipRouteShowAllSample)
	probes := 0
	c := routeCheckFrom(lan, routes, func(ip net.IP) (routeLookup, error) {
		probes++
		if ip.String() == "192.168.1.10" {
			return routeLookup{dev: "CloudflareWARP", table: "65743"}, nil
		}
		return routeLookup{dev: "wlp4s0", table: "main"}, nil
	})
	if c.ok || c.note {
		t.Fatalf("WARP override: got %+v, want a failed row", c)
	}
	for _, want := range []string{"192.168.1.10", "CloudflareWARP", "wlp4s0"} {
		if !strings.Contains(c.msg, want) {
			t.Errorf("message %q does not mention %q", c.msg, want)
		}
	}
	detail := detailText(c)
	if !strings.Contains(detail, "split tunnel") || !strings.Contains(detail, "ip route get 192.168.1.10") {
		t.Errorf("details = %q, want split-tunnel advice and lookup command", detail)
	}
	if probes == 0 {
		t.Error("no route lookups were made")
	}
}

func TestRouteCheck_Healthy(t *testing.T) {
	lan := testLAN(t, "192.168.1.5", "192.168.1.0/24", "wlp4s0")
	// The tunnel route exists in another table, but if the policy rules
	// don't select it for this process the kernel still uses wlp4s0.
	routes := parseRoutes(ipRouteShowAllSample)
	c := routeCheckFrom(lan, routes, func(net.IP) (routeLookup, error) {
		return routeLookup{dev: "wlp4s0", table: "main"}, nil
	})
	if !c.ok || c.note || !strings.Contains(c.msg, "192.168.1.0/24 routes via wlp4s0") {
		t.Errorf("healthy route: %+v", c)
	}
}

func TestRouteCheck_PolicyDefaultOverride(t *testing.T) {
	lan := testLAN(t, "192.168.1.5", "192.168.1.0/24", "wlp4s0")
	routes := parseRoutes("default dev wg0 table 51820 proto static\n192.168.1.0/24 dev wlp4s0 scope link\n")
	c := routeCheckFrom(lan, routes, func(net.IP) (routeLookup, error) {
		return routeLookup{dev: "wg0", table: "51820"}, nil
	})
	if c.ok || !strings.Contains(c.msg, "wg0") || !strings.Contains(c.msg, "wlp4s0") {
		t.Errorf("policy default override: %+v", c)
	}
}

func TestRouteCheck_IgnoresUnrelatedOrInactiveRoutes(t *testing.T) {
	lan := testLAN(t, "192.168.1.5", "192.168.1.0/24", "wlp4s0")
	routes := parseRoutes("10.0.0.0/8 dev tun0 table 123 proto static\n192.168.1.99 dev tun0 table 456 proto static\n")
	var probed []string
	c := routeCheckFrom(lan, routes, func(ip net.IP) (routeLookup, error) {
		probed = append(probed, ip.String())
		return routeLookup{dev: "wlp4s0", table: "main"}, nil
	})
	if !c.ok {
		t.Fatalf("unrelated/inactive routes were flagged: %+v (probed %v)", c, probed)
	}
	for _, p := range probed {
		if p == "10.0.0.1" {
			t.Errorf("probed unrelated 10/8 route")
		}
	}
}

func TestRouteCheck_MultipleConflictsAndLookupErrors(t *testing.T) {
	lan := testLAN(t, "192.168.1.5", "192.168.1.0/24", "wlp4s0")
	routes := parseRoutes("192.168.1.10 dev CloudflareWARP table 65743\n192.168.1.20 dev CloudflareWARP table 65743\n")
	c := routeCheckFrom(lan, routes, func(ip net.IP) (routeLookup, error) {
		if ip.String() == "192.168.1.20" {
			return routeLookup{}, errors.New("lookup failed")
		}
		if ip.String() == "192.168.1.10" {
			return routeLookup{dev: "CloudflareWARP", table: "65743"}, nil
		}
		return routeLookup{dev: "wlp4s0", table: "main"}, nil
	})
	if c.ok || !strings.Contains(c.msg, "192.168.1.10") {
		t.Errorf("single surviving conflict: %+v", c)
	}
	if strings.Contains(c.msg, "more") {
		t.Errorf("lookup error was counted as a conflict: %+v", c)
	}

	// Two real conflicts mention only the first and say how many more.
	routes = parseRoutes("192.168.1.10 dev CloudflareWARP table 65743\n192.168.1.20 dev CloudflareWARP table 65743\n")
	c = routeCheckFrom(lan, routes, func(ip net.IP) (routeLookup, error) {
		if ip.String() == "192.168.1.10" || ip.String() == "192.168.1.20" {
			return routeLookup{dev: "CloudflareWARP", table: "65743"}, nil
		}
		return routeLookup{dev: "wlp4s0", table: "main"}, nil
	})
	if c.ok || !strings.Contains(c.msg, "192.168.1.10") || !strings.Contains(c.msg, "and 1 more") {
		t.Errorf("two conflicts: %+v", c)
	}
}

//go:build linux

package main

import (
	"errors"
	"fmt"
	"net"
	"strings"
)

// routeCheck asks Linux's policy-aware route lookup whether addresses
// inside this machine's LAN subnet actually leave through the LAN
// interface. `ip route show table all` finds routes overlapping the subnet
// that name another interface (Cloudflare WARP's Include mode installs
// e.g. 192.168.1.10 dev CloudflareWARP table 65743), and `ip route get`
// confirms the rules in force select them for this process.
func routeCheck(ip net.IP) (doctorCheck, bool) {
	lan := lanNetFor(ip)
	if lan.ip == nil || lan.ip.To4() == nil || lan.subnet == nil || lan.iface == "" || lan.ip.IsLoopback() {
		return doctorCheck{}, false
	}
	out, found, err := sysTool("ip", "-4", "route", "show", "table", "all")
	if !found {
		return noteRow("route", "could not inspect routes: the ip command is unavailable"), true
	}
	routes := parseRoutes(out)
	if err != nil && len(routes) == 0 {
		reason := firstLine(out)
		if reason == "" {
			reason = err.Error()
		}
		return noteRow("route", "could not read the routing table ("+reason+")"), true
	}
	probe := func(addr net.IP) (routeLookup, error) {
		out, found, err := sysTool("ip", "-4", "route", "get", addr.String())
		if !found {
			return routeLookup{}, errors.New("ip command unavailable")
		}
		if err != nil {
			return routeLookup{}, fmt.Errorf("route lookup: %w", err)
		}
		e, ok := parseRouteLine(firstLine(out))
		if !ok {
			return routeLookup{}, errors.New("unreadable route lookup")
		}
		return routeLookup{dev: e.dev, table: e.table}, nil
	}
	return routeCheckFrom(lan, routes, probe), true
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

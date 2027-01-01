//go:build !linux

package main

import "net"

// routeCheck is implemented on Linux (doctor_route_linux.go); elsewhere
// doctor omits the row rather than claiming the local route is clean.
func routeCheck(net.IP) (doctorCheck, bool) { return doctorCheck{}, false }

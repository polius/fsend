//go:build android && cgo

package landisc

/*
#include <ifaddrs.h>
#include <net/if.h>
#include <netinet/in.h>
#include <sys/socket.h>
*/
import "C"

import (
	"fmt"
	"net"
	"unsafe"
)

// systemInterfaces enumerates network interfaces and their IPv4/IPv6
// addresses via Bionic's getifaddrs(3). Android 11+ (API 30+) blocks
// unprivileged NETLINK_ROUTE bind() via SELinux, causing Go's standard
// net.Interfaces() and Interface.Addrs() to fail with EACCES.
func systemInterfaces() ([]ifaceWithAddrs, error) {
	var head *C.struct_ifaddrs
	if rc, err := C.getifaddrs(&head); rc != 0 {
		if ifaces, nerr := net.Interfaces(); nerr == nil {
			out := make([]ifaceWithAddrs, 0, len(ifaces))
			for i := range ifaces {
				addrs, aerr := ifaces[i].Addrs()
				if aerr == nil {
					out = append(out, ifaceWithAddrs{iface: ifaces[i], addrs: addrs})
				}
			}
			return out, nil
		}
		return nil, fmt.Errorf("getifaddrs: %w", err)
	}
	defer C.freeifaddrs(head)

	var raw []rawIfAddr
	for cur := head; cur != nil; cur = cur.ifa_next {
		if cur.ifa_name == nil {
			continue
		}
		name := C.GoString(cur.ifa_name)
		idx := int(C.if_nametoindex(cur.ifa_name))
		entry := rawIfAddr{
			name:      name,
			index:     idx,
			up:        cur.ifa_flags&C.IFF_UP != 0,
			broadcast: cur.ifa_flags&C.IFF_BROADCAST != 0,
			loopback:  cur.ifa_flags&C.IFF_LOOPBACK != 0,
			p2p:       cur.ifa_flags&C.IFF_POINTOPOINT != 0,
			running:   cur.ifa_flags&C.IFF_RUNNING != 0,
			multicast: cur.ifa_flags&C.IFF_MULTICAST != 0,
		}
		if cur.ifa_addr != nil {
			switch cur.ifa_addr.sa_family {
			case C.AF_INET:
				sa := (*C.struct_sockaddr_in)(unsafe.Pointer(cur.ifa_addr))
				ip := C.GoBytes(unsafe.Pointer(&sa.sin_addr), 4)
				var mask net.IPMask
				if cur.ifa_netmask != nil && cur.ifa_netmask.sa_family == C.AF_INET {
					sm := (*C.struct_sockaddr_in)(unsafe.Pointer(cur.ifa_netmask))
					mask = net.IPMask(C.GoBytes(unsafe.Pointer(&sm.sin_addr), 4))
				} else {
					mask = net.CIDRMask(32, 32)
				}
				entry.ipNet = &net.IPNet{IP: net.IP(ip), Mask: mask}
			case C.AF_INET6:
				sa := (*C.struct_sockaddr_in6)(unsafe.Pointer(cur.ifa_addr))
				ip := C.GoBytes(unsafe.Pointer(&sa.sin6_addr), 16)
				var mask net.IPMask
				if cur.ifa_netmask != nil && cur.ifa_netmask.sa_family == C.AF_INET6 {
					sm := (*C.struct_sockaddr_in6)(unsafe.Pointer(cur.ifa_netmask))
					mask = net.IPMask(C.GoBytes(unsafe.Pointer(&sm.sin6_addr), 16))
				} else {
					mask = net.CIDRMask(128, 128)
				}
				entry.ipNet = &net.IPNet{IP: net.IP(ip), Mask: mask}
			}
		}
		raw = append(raw, entry)
	}
	return groupRawIfAddrs(raw), nil
}

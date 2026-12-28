package landisc

import "net"

// ifaceWithAddrs pairs a network interface with its resolved addresses so
// callers never re-invoke Interface.Addrs() (which opens a banned
// NETLINK_ROUTE socket on Android 11+).
type ifaceWithAddrs struct {
	iface net.Interface
	addrs []net.Addr
}

type rawIfAddr struct {
	name      string
	index     int
	up        bool
	broadcast bool
	loopback  bool
	p2p       bool
	running   bool
	multicast bool
	ipNet     *net.IPNet
}

func groupRawIfAddrs(raw []rawIfAddr) []ifaceWithAddrs {
	byName := make(map[string]int, len(raw))
	var out []ifaceWithAddrs
	for _, r := range raw {
		if r.name == "" {
			continue
		}
		var flags net.Flags
		if r.up {
			flags |= net.FlagUp
		}
		if r.broadcast {
			flags |= net.FlagBroadcast
		}
		if r.loopback {
			flags |= net.FlagLoopback
		}
		if r.p2p {
			flags |= net.FlagPointToPoint
		}
		if r.running {
			flags |= net.FlagRunning
		}
		if r.multicast {
			flags |= net.FlagMulticast
		}
		pos, exists := byName[r.name]
		if !exists {
			idx := r.index
			if idx <= 0 {
				idx = len(out) + 1
			}
			pos = len(out)
			byName[r.name] = pos
			out = append(out, ifaceWithAddrs{
				iface: net.Interface{
					Index: idx,
					MTU:   1500,
					Name:  r.name,
					Flags: flags,
				},
			})
		} else {
			out[pos].iface.Flags |= flags
		}
		if r.ipNet != nil {
			out[pos].addrs = append(out[pos].addrs, r.ipNet)
		}
	}
	return out
}

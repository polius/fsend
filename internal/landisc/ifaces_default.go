//go:build !android || !cgo

package landisc

import "net"

func systemInterfaces() ([]ifaceWithAddrs, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	out := make([]ifaceWithAddrs, 0, len(ifaces))
	for i := range ifaces {
		addrs, err := ifaces[i].Addrs()
		if err != nil {
			continue
		}
		out = append(out, ifaceWithAddrs{
			iface: ifaces[i],
			addrs: addrs,
		})
	}
	return out, nil
}

package fsend

import "net"

// SetTestPacketConnWrapper installs a data-plane PacketConn wrapper for
// fault-injection tests and returns a restore function.
func SetTestPacketConnWrapper(fn func(net.PacketConn) net.PacketConn) func() {
	prev := wrapTestPacketConn
	wrapTestPacketConn = fn
	return func() { wrapTestPacketConn = prev }
}

package fsend

import (
	"net"

	"github.com/polius/fsend/internal/client"
)

// SetTestPacketConnWrapper installs a data-plane PacketConn wrapper for
// fault-injection tests and returns a restore function.
func SetTestPacketConnWrapper(fn func(net.PacketConn) net.PacketConn) func() {
	prev := client.TestWrapPacketConn
	client.TestWrapPacketConn = fn
	return func() { client.TestWrapPacketConn = prev }
}

// SetTestDisableLAN forces pairing through the server path in tests.
func SetTestDisableLAN(disabled bool) func() {
	prev := disableLAN
	disableLAN = disabled
	return func() { disableLAN = prev }
}

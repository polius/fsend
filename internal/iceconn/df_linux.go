//go:build linux

package iceconn

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// setSocketDF sets Don't Fragment on a freshly opened UDP socket, as
// quic-go's own UDP wrapper does. quic-go cannot do it through the ICE
// PacketConn, so the sockets pion opens are prepared here and the wrapper
// reports DF support to quic-go.
func setSocketDF(c any) {
	sc, ok := c.(interface {
		SyscallConn() (syscall.RawConn, error)
	})
	if !ok {
		return
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return
	}
	_ = raw.Control(func(fd uintptr) {
		_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_MTU_DISCOVER, unix.IP_PMTUDISC_PROBE)
		_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_MTU_DISCOVER, unix.IPV6_PMTUDISC_PROBE)
	})
}

// SyscallConn tells quic-go the ICE data socket supports DF. DF is already
// set on every socket pion opens (setSocketDF); quic-go's setDF check
// succeeds on the no-op RawConn without touching a socket, which enables
// DPLPMTUD.
func (*icePacketConn) SyscallConn() (syscall.RawConn, error) {
	return noopRawConn{}, nil
}

type noopRawConn struct{}

func (noopRawConn) Control(func(uintptr)) error    { return nil }
func (noopRawConn) Read(func(uintptr) bool) error  { return nil }
func (noopRawConn) Write(func(uintptr) bool) error { return nil }

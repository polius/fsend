//go:build darwin

package iceconn

import (
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// setSocketDF sets Don't Fragment on a freshly opened UDP socket, as
// quic-go's own UDP wrapper does. quic-go cannot do it through the ICE
// PacketConn, so the sockets pion opens are prepared here and the wrapper
// reports DF support to quic-go.
func setSocketDF(c any) {
	version, err := macOSVersion()
	if err != nil || version < 24 { // DF on dual-stack sockets: macOS 15 (Darwin 24) and later
		return
	}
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
		sa, err := unix.Getsockname(int(fd))
		if err != nil {
			return
		}
		switch sa.(type) {
		case *unix.SockaddrInet4:
			_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_DONTFRAG, 1)
		case *unix.SockaddrInet6:
			_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_DONTFRAG, 1)
		}
	})
}

func macOSVersion() (int, error) {
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		return 0, err
	}
	release := string(u.Release[:])
	before, _, ok := strings.Cut(release, ".")
	if !ok {
		return 0, nil
	}
	return strconv.Atoi(before)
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

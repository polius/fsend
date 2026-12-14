//go:build darwin || freebsd || openbsd || netbsd || dragonfly

package uxlog

import "golang.org/x/sys/unix"

const (
	ioctlGetTermios = unix.TIOCGETA
	ioctlSetTermios = unix.TIOCSETA
	// FIONREAD: bytes available to read (same value on Darwin/BSD).
	ioctlBytesAvailable = 0x4004667f
)

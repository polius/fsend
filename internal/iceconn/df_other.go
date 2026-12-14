//go:build !linux && !darwin

package iceconn

// No DF socket option is set here; icePacketConn deliberately does not
// implement SyscallConn on these platforms, so quic-go keeps DPLPMTUD off.
func setSocketDF(any) {}

//go:build !v5

package wire

// protocolVersion is 3 in normal builds. The v5 build raises it to 4.
const protocolVersion = 0x03
const minProtocolVersion = 0x03

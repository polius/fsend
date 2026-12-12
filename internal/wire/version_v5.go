//go:build v5 && (amd64 || arm64 || v5all)

package wire

// protocolVersion is 4 in the v5 build. v5 is a hard cut: no v3 peer.
const protocolVersion = 0x04
const minProtocolVersion = 0x04

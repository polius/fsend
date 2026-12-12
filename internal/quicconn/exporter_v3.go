//go:build !v5

package quicconn

// exporterLabel is the TLS 1.3 RFC 5705 keying-material exporter label
// used to bind the v3 PAKE run and the data/lane paths to their TLS
// sessions. Bumping this is a wire-protocol-major event.
const exporterLabel = "EXPORTER-fsend-channel-binding-v3"

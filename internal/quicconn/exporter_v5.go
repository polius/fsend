//go:build v5 && (amd64 || arm64 || v5all)

package quicconn

// exporterLabel is the TLS 1.3 RFC 5705 keying-material exporter label
// used to bind the v5 PAKE run and the data/lane paths to their TLS
// sessions. It is distinct from v3 because the binding input changed
// (the public context includes the role identifiers).
const exporterLabel = "EXPORTER-fsend-channel-binding-v4"

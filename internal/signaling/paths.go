package signaling

import (
	"net"
	"strings"
)

// Path-choice pseudo-candidates published through the signaling channel.
// Sender and receiver use them to agree on ICE vs. relay even when a direct
// path completes on only one side or, for browser clients, is never possible.
const (
	PathChoicePrefix = "fsend-path "
	PathChoiceICE    = PathChoicePrefix + "ice"
	PathChoiceRelay  = PathChoicePrefix + "relay"
)

// BaseURL maps a configured server address to an http(s) base URL: HTTPS
// for non-local addresses, HTTP for localhost so dev loops work without a
// cert. A user-supplied URL is preserved as-is.
func BaseURL(addr string) string {
	if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
		return addr
	}
	if IsLocalAddr(addr) {
		return "http://" + addr
	}
	return "https://" + addr
}

// IsLocalAddr reports whether addr names the local machine (empty host,
// localhost, or a loopback IP), for which plain HTTP is acceptable.
func IsLocalAddr(addr string) bool {
	h, _, err := net.SplitHostPort(addr)
	if err != nil {
		h = addr
	}
	return h == "" || h == "localhost" || h == "127.0.0.1" || h == "::1"
}

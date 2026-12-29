package server

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"github.com/polius/fsend/internal/relay"
)

const (
	wsTicketBytes          = 32
	wsTicketTTL            = 30 * time.Second
	maxWSTicketsPerSession = 8
)

// relayWSServer is the relay's TCP fallback (internal/relay.Server). It is
// optional on the allocator, so test fakes and relays without it still fit.
type relayWSServer interface {
	ServeWS(http.ResponseWriter, *http.Request, relay.Token)
	ProbeWS(http.ResponseWriter, *http.Request)
}

// relayTCPFallback returns the relay's WebSocket side, or nil when there is
// none to offer (no relay, no WebSocket support, or forwarding disabled).
func (s *Server) relayTCPFallback() relayWSServer {
	if s.relayAllocator == nil || !s.relayAllocator.Forwarding() {
		return nil
	}
	ws, _ := s.relayAllocator.(relayWSServer)
	return ws
}

// mintWSTicket appends a fresh browser WebSocket ticket. Caller holds s.mu.
func (sess *session) mintWSTicket(now time.Time) (string, error) {
	keep := sess.wsTickets[:0]
	for _, entry := range sess.wsTickets {
		if now.Before(entry.expires) {
			keep = append(keep, entry)
		}
	}
	if len(keep) >= maxWSTicketsPerSession {
		keep = keep[len(keep)-maxWSTicketsPerSession+1:]
	}
	var raw [wsTicketBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		sess.wsTickets = keep
		return "", err
	}
	ticket := hex.EncodeToString(raw[:])
	sess.wsTickets = append(keep, wsTicketEntry{ticket: ticket, expires: now.Add(wsTicketTTL)})
	return ticket, nil
}

// consumeWSTicket validates and removes ticket. Caller holds s.mu.
func (sess *session) consumeWSTicket(got string, now time.Time) bool {
	if len(got) != wsTicketBytes*2 {
		return false
	}
	keep := sess.wsTickets[:0]
	matched := false
	for _, entry := range sess.wsTickets {
		if !now.Before(entry.expires) {
			continue
		}
		if !matched && subtle.ConstantTimeCompare([]byte(entry.ticket), []byte(got)) == 1 {
			matched = true
			continue
		}
		keep = append(keep, entry)
	}
	sess.wsTickets = keep
	return matched
}

// extractRelayWSTicket reads the browser ticket from the subprotocol list.
func extractRelayWSTicket(r *http.Request) string {
	for _, hdr := range r.Header.Values("Sec-WebSocket-Protocol") {
		for part := range strings.SplitSeq(hdr, ",") {
			tok := strings.TrimSpace(part)
			if ticket, ok := strings.CutPrefix(tok, relay.WSTicketSubprotocolPrefix); ok && len(ticket) == wsTicketBytes*2 {
				return ticket
			}
		}
	}
	return ""
}

// relayWebSocket is GET /v1/relay/ws: the relay over a WebSocket, for
// clients whose network blocks UDP (or browsers, which have no raw UDP).
// With a session_id it is authenticated either by the usual HTTP headers or
// by a single-use ticket minted by allocateRelay (browsers cannot set
// custom headers on a WebSocket upgrade). Without a session_id it is a
// reachability probe for `fsend doctor`, which also learns the relay's UDP
// address from the RelayAddrHeader.
func (s *Server) relayWebSocket(w http.ResponseWriter, r *http.Request) {
	ws := s.relayTCPFallback()
	if ws == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "relay TCP fallback not available on this server")
		return
	}
	id := r.URL.Query().Get("session_id")
	if id == "" {
		w.Header().Set(RelayAddrHeader, s.relayAddrFor(r))
		ws.ProbeWS(w, r)
		return
	}
	ticket := extractRelayWSTicket(r)
	s.mu.Lock()
	sess, ok := s.byID[id]
	if !ok || !sess.relayTokenSet {
		s.mu.Unlock()
		if ticket != "" {
			writeJSONError(w, http.StatusUnauthorized, "missing or invalid relay ticket")
			return
		}
		writeJSONError(w, http.StatusNotFound, "relay not allocated for this session")
		return
	}
	_, authed := sess.sideForToken(bearerToken(r))
	if !authed && ticket != "" {
		authed = sess.consumeWSTicket(ticket, time.Now())
	}
	if !authed {
		s.mu.Unlock()
		writeJSONError(w, http.StatusUnauthorized, "missing or invalid role token or relay ticket")
		return
	}
	tok := sess.relayToken
	s.mu.Unlock()
	ws.ServeWS(w, r, tok)
}

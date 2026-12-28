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

func (sess *session) mintWSTicket(now time.Time) (string, error) {
	keep := sess.wsTickets[:0]
	for _, entry := range sess.wsTickets {
		if now.Before(entry.expires) {
			keep = append(keep, entry)
		}
	}
	if len(keep) >= maxWSTicketsPerSession {
		keep = keep[len(keep)-(maxWSTicketsPerSession-1):]
	}
	var raw [wsTicketBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		sess.wsTickets = keep
		return "", err
	}
	ticket := hex.EncodeToString(raw[:])
	sess.wsTickets = append(keep, wsTicketEntry{
		ticket:  ticket,
		expires: now.Add(wsTicketTTL),
	})
	return ticket, nil
}

func (sess *session) consumeWSTicket(got string, now time.Time) bool {
	if len(got) != wsTicketBytes*2 {
		return false
	}
	matched := -1
	keep := sess.wsTickets[:0]
	for _, entry := range sess.wsTickets {
		if !now.Before(entry.expires) {
			continue
		}
		eq := subtle.ConstantTimeCompare([]byte(entry.ticket), []byte(got)) == 1
		if eq && matched < 0 {
			matched = len(keep)
			continue
		}
		keep = append(keep, entry)
	}
	sess.wsTickets = keep
	return matched >= 0
}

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
// clients whose network blocks UDP (or browser clients without raw UDP).
// With a session_id it is authenticated either via headers (like allocateRelay)
// or via a single-use Sec-WebSocket-Protocol ticket minted by allocateRelay;
// without a session_id it is a reachability probe for `fsend doctor`.
func (s *Server) relayWebSocket(w http.ResponseWriter, r *http.Request) {
	headerAuthed := s.cfg.ServerPassword == "" || authTokenEqual(s.cfg.ServerPassword, r.Header.Get(AuthHeader))
	rejectServerAuth := func() {
		s.met.rejAuth.Add(1)
		w.Header().Set("WWW-Authenticate", `X-Fsend-Auth realm="fsend"`)
		writeJSONError(w, http.StatusUnauthorized, "server password required")
	}

	id := r.URL.Query().Get("session_id")
	if id == "" {
		if !headerAuthed {
			rejectServerAuth()
			return
		}
		ws := s.relayTCPFallback()
		if ws == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "relay TCP fallback not available on this server")
			return
		}
		w.Header().Set(RelayAddrHeader, s.relayAddrFor(r))
		ws.ProbeWS(w, r)
		return
	}

	ticket := extractRelayWSTicket(r)
	s.mu.Lock()
	sess, ok := s.byID[id]
	if !ok || !sess.relayTokenSet {
		s.mu.Unlock()
		if !headerAuthed {
			rejectServerAuth()
			return
		}
		if s.relayTCPFallback() == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "relay TCP fallback not available on this server")
			return
		}
		writeJSONError(w, http.StatusNotFound, "relay not allocated for this session")
		return
	}
	authed := false
	if headerAuthed {
		_, authed = sess.sideForToken(bearerToken(r))
	}
	if !authed && ticket != "" {
		authed = sess.consumeWSTicket(ticket, time.Now())
	}
	if !authed {
		s.mu.Unlock()
		if !headerAuthed {
			rejectServerAuth()
			return
		}
		writeJSONError(w, http.StatusUnauthorized, "missing or invalid role token")
		return
	}
	tok := sess.relayToken
	s.mu.Unlock()

	ws := s.relayTCPFallback()
	if ws == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "relay TCP fallback not available on this server")
		return
	}
	ws.ServeWS(w, r, tok)
}

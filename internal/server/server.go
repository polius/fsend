package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/relay"
	"github.com/polius/fsend/internal/update"
	"github.com/polius/fsend/internal/wire"
)

// Config holds runtime tuning for the signaling server.
type Config struct {
	ServerVersion        string
	UnpairedTTL          time.Duration // default 1h
	AbandonedTTL         time.Duration // default 5m
	PairedTTL            time.Duration // default 600s
	LongPollTimeout      time.Duration // default 25s
	MaxSessionsPerIP     int           // 0 = unlimited (the default; the caps are opt-in)
	MaxNewSessionsPerMin int           // 0 = unlimited (the default; the caps are opt-in)
	Logger               *slog.Logger

	// ServerPassword, when non-empty, gates every endpoint except
	// /health behind a constant-time match on the X-Fsend-Auth
	// header. Empty leaves the server open (the default for the public
	// fsend.alzina.dev pairing server and for the canonical Docker stack).
	ServerPassword string

	// MinClientVersion, when set, makes create/join answer 426 to fsend
	// releases below it (by the User-Agent semver). Dev builds pass.
	MinClientVersion string

	// RelayPublicAddr, when set, is the host:port advertised for STUN and
	// the relay instead of host(request.Host):relayUDPPort — for a CDN-
	// proxied or split signaling hostname.
	RelayPublicAddr string

	// TrustedProxies lists the reverse proxies whose X-Forwarded-For the
	// server believes. A request whose direct peer is in the list is
	// keyed on the rightmost address in that header that is not itself a
	// trusted proxy; every other request on its direct peer. Empty (the
	// default) ignores forwarded headers entirely: behind a proxy, every
	// client then shares the proxy's per-IP limits.
	TrustedProxies []netip.Prefix
}

// Default fills in zero values with sensible defaults.
func (c *Config) Default() {
	if c.UnpairedTTL == 0 {
		// One hour. The sender is expected to hold the terminal open for
		// as long as they're waiting for a receiver; a tight cap here
		// would surface as a confusing "code expired" failure even when
		// the sender's process is still alive.
		c.UnpairedTTL = time.Hour
	}
	if c.AbandonedTTL == 0 {
		// Live senders touch their session every /wait long-poll
		// (≤LongPollTimeout apart). A session not seen for 5 minutes
		// has a dead client — reclaim it so a crashed or killed fsend
		// doesn't hold one of the MaxSessionsPerIP slots for the full
		// UnpairedTTL hour.
		c.AbandonedTTL = 5 * time.Minute
	}
	if c.PairedTTL == 0 {
		c.PairedTTL = 600 * time.Second
	}
	if c.LongPollTimeout == 0 {
		c.LongPollTimeout = 25 * time.Second
	}
	// MaxSessionsPerIP / MaxNewSessionsPerMin are not defaulted here: 0
	// means unlimited, which is also what the env layer passes for an
	// unset var — the caps are opt-in (see docs/self-hosting.md). Mapping
	// 0→a positive default here would make "unlimited" unreachable.
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
}

// Resource limits on signaling requests. Constants rather than Config
// fields because no operator should ever need to tune them — they exist
// to keep one buggy or malicious peer from exhausting server memory,
// not to express a product knob.
const (
	// MaxHeaderBytes is the HTTP header limit the server command applies.
	// It also bounds the server-password header, so auth comparison can use
	// a fixed-width buffer without an unbounded allocation.
	MaxHeaderBytes = 16 << 10

	// maxRequestBodyBytes caps any inbound JSON body. Every legitimate
	// request payload (CreateSessionRequest, JoinSessionRequest,
	// CandidatesPushRequest, RelayAllocateRequest, WaitRequest) is well
	// under 1 KiB; 16 KiB leaves several orders of magnitude of headroom
	// for ICE candidate batches without admitting a multi-MB push.
	maxRequestBodyBytes = 16 * 1024

	// maxCandidatesPerSide bounds how many ICE candidates one peer can
	// accumulate on the pairing server before further pushes are rejected.
	// pion typically gathers fewer than 10 (host + srflx pairs across
	// interfaces); 64 is generous and still cheap to keep in memory.
	maxCandidatesPerSide = 64

	// maxSignalPayloadBytes and maxSignalsPerSide bound the opaque WebRTC
	// signaling mailbox. A DataChannel-only SDP is a few KiB and a peer
	// gathers a handful of ICE candidates; the limits stop a peer from
	// filling the session table with unbounded strings.
	maxSignalPayloadBytes = 12 << 10
	maxSignalsPerSide     = 64
)

// Server implements the HTTP signaling layer.
//
// Concurrency model: a single sync.Mutex guards the session table. The
// table is small (one entry per active pairing, sessions live <60s
// typically), so contention is negligible. A janitor goroutine sweeps
// expired entries every 10 seconds.
type Server struct {
	cfg      Config
	started  time.Time
	mu       sync.Mutex
	bySlot   map[string]*session
	byID     map[string]*session
	ipCounts map[string]int         // active sessions per source IP
	ipBucket map[string]*rateBucket // new-session rate limiter per source IP
	// consumed tombstones slots whose code was used (slot → expiry), so a
	// late second receiver hears 409 "already claimed", not 404.
	consumed map[string]time.Time

	// Relay-fallback wiring (optional). When non-nil, the server exposes
	// POST /v1/relay/allocate and returns "host(request.Host):relayUDPPort"
	// — the same hostname the client used to reach signaling, paired with
	// the configured UDP port. No operator config needed for stock setups.
	relayAllocator RelayAllocator
	relayUDPPort   int

	met serverMetrics

	stopping chan struct{} // closed by ReleaseWaiters
	stopOnce sync.Once
}

// serverMetrics holds aggregate counters for /metrics (cumulative
// since boot). sessions_active is read from the live map at scrape time.
type serverMetrics struct {
	sessionsCreated atomic.Uint64
	sessionsPaired  atomic.Uint64 // sessions a receiver successfully joined
	rejRate         atomic.Uint64 // rate-limit rejections
	rejConcurrency  atomic.Uint64 // concurrency-cap rejections
	rejAuth         atomic.Uint64 // wrong/missing server password
}

// RelayAllocator is the minimal interface internal/relay.Server exposes
// for our purposes — abstracting it lets us test the signaling layer
// without standing up real UDP sockets.
type RelayAllocator interface {
	Allocate() (relay.Token, error)
	Status(relay.Token) string
	MaxBytesPerSession() uint64
	Forwarding() bool
	Metrics() relay.Metrics
}

// WithRelay wires a relay allocator into the signaling layer.
// udpPort is the UDP port the relay listens on; the public address
// advertised to clients is host(request.Host):udpPort.
func (s *Server) WithRelay(allocator RelayAllocator, udpPort int) *Server {
	s.relayAllocator = allocator
	s.relayUDPPort = udpPort
	return s
}

// relayAddrFor builds the host:port to advertise to a client by pairing
// the request's Host header (what the client used to reach signaling)
// with the relay's UDP port.
func (s *Server) relayAddrFor(r *http.Request) string {
	if s.cfg.RelayPublicAddr != "" {
		return s.cfg.RelayPublicAddr
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return net.JoinHostPort(host, strconv.Itoa(s.relayUDPPort))
}

// stunAddrFor returns the STUN/relay address to advertise, or "" when no
// relay is wired (nothing to offer for srflx gathering).
func (s *Server) stunAddrFor(r *http.Request) string {
	if s.relayAllocator == nil {
		return ""
	}
	return s.relayAddrFor(r)
}

// relayForwardingDisabled reports whether a relay is wired but STUN-only, so
// clients whose ICE fails can fail fast instead of attempting a doomed alloc.
func (s *Server) relayForwardingDisabled() bool {
	return s.relayAllocator != nil && !s.relayAllocator.Forwarding()
}

// New constructs a Server with defaults filled in.
func New(cfg Config) *Server {
	cfg.Default()
	return &Server{
		cfg:      cfg,
		started:  time.Now(),
		bySlot:   make(map[string]*session),
		byID:     make(map[string]*session),
		ipCounts: make(map[string]int),
		ipBucket: make(map[string]*rateBucket),
		stopping: make(chan struct{}),
		consumed: make(map[string]time.Time),
	}
}

// rateBucket is a tiny token bucket: at most N events per window.
type rateBucket struct {
	stamps []time.Time
}

func (b *rateBucket) allow(now time.Time, limit int, window time.Duration) bool {
	cutoff := now.Add(-window)
	keep := b.stamps[:0]
	for _, t := range b.stamps {
		if t.After(cutoff) {
			keep = append(keep, t)
		}
	}
	b.stamps = keep
	if len(b.stamps) >= limit {
		return false
	}
	b.stamps = append(b.stamps, now)
	return true
}

// AuthHeader is the HTTP header clients use to present a self-hosted
// server's shared password. Distinct from the Authorization: Bearer
// scheme, which carries the per-session role token issued by Create /
// Join — the two auth surfaces are independent.
const AuthHeader = "X-Fsend-Auth"

// ProtocolHeader carries the client's newest wire protocol version
// (wire.ProtocolVersion, decimal) on every pairing request.
const ProtocolHeader = "X-Fsend-Protocol"

// clientUpgradeMsg is the 426 body. Old clients without E060 print it raw.
const clientUpgradeMsg = "fsend client too old for this server; run `fsend --update` " +
	"or reinstall: https://github.com/polius/fsend#install"

// clientAllowed answers 426 Upgrade Required for a client that cannot pair
// through this server: one speaking a wire protocol older than this build
// supports (its peer would fail the HELLO anyway), or a release below
// Config.MinClientVersion. Checked at create/join, where every flow starts.
func (s *Server) clientAllowed(w http.ResponseWriter, r *http.Request) bool {
	p, err := strconv.Atoi(r.Header.Get(ProtocolHeader))
	ok := err == nil && p >= int(wire.MinProtocolVersion)
	if ok && s.cfg.MinClientVersion != "" {
		v, _ := strings.CutPrefix(r.UserAgent(), "fsend/")
		ok = !update.Newer(s.cfg.MinClientVersion, v)
	}
	if !ok {
		writeJSONError(w, http.StatusUpgradeRequired, clientUpgradeMsg)
	}
	return ok
}

// Handler returns the HTTP handler the server should expose. When
// Config.ServerPassword is set, every endpoint except /health is
// wrapped in a constant-time password check; /health stays open so
// Docker HEALTHCHECK and monitoring don't need to share the secret.
func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("POST /v1/session", s.createSession)
	m.HandleFunc("POST /v1/session/{slot}/join", s.joinSession)
	m.HandleFunc("POST /v1/session/{slot}/wait", s.waitSession)
	m.HandleFunc("POST /v1/session/{id}/candidates", s.pushCandidates)
	m.HandleFunc("GET /v1/session/{id}/candidates", s.pullCandidates)
	m.HandleFunc("POST /v1/session/{id}/signal", s.pushSignal)
	m.HandleFunc("GET /v1/session/{id}/signal", s.pullSignal)
	m.HandleFunc("DELETE /v1/session/{id}", s.deleteSession)
	m.HandleFunc("POST /v1/relay/allocate", s.allocateRelay)
	m.HandleFunc("GET /v1/relay/status", s.relayStatus)
	m.HandleFunc("GET /v1/relay/ws", s.relayWebSocket)
	// /health is the legacy combined probe (kept for existing monitors and
	// the documented Docker HEALTHCHECK); /healthz is pure liveness (always
	// 200 — the process is up); /readyz is readiness (503 while a wired
	// relay's read loop is dead, so an orchestrator stops routing here).
	m.HandleFunc("GET /health", s.health)
	m.HandleFunc("GET /healthz", s.liveness)
	m.HandleFunc("GET /readyz", s.readiness)
	// {$} matches exactly "/" so unknown paths still 404.
	m.HandleFunc("GET /{$}", s.root)
	var h http.Handler = m
	if s.cfg.ServerPassword != "" {
		h = s.withServerAuth(h)
	}
	h = withCORS(h)
	h = s.accessLog(m, h)
	return withSecurityHeaders(h)
}

// withCORS lets browser library consumers call the API from their own
// origin. Auth remains header- or ticket-based; no cookies are used, so a
// wildcard origin is safe for public/self-hosted servers alike.
func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" {
			h := w.Header()
			h.Set("Access-Control-Allow-Origin", "*")
			h.Set("Vary", "Origin")
			allowHeaders := r.Header.Get("Access-Control-Request-Headers")
			if allowHeaders == "" {
				allowHeaders = "Content-Type, Authorization, " + AuthHeader + ", " + ProtocolHeader
			}
			h.Set("Access-Control-Allow-Headers", allowHeaders)
			h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
			h.Set("Access-Control-Max-Age", "600")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// withSecurityHeaders sets the low-cost hardening headers on every response.
// HSTS is only acted on over HTTPS (the TLS terminator sits in front); on
// plaintext it is ignored by browsers, so one unconditional set is safe.
func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Strict-Transport-Security", "max-age=31536000")
		next.ServeHTTP(w, r)
	})
}

// accessLog emits one structured line per request. Failures (4xx/5xx) log at
// info so an operator gets an audit trail out of the box; successes log at
// debug so a busy public server isn't drowned at the default level.
//
// Privacy: the default level records only the route pattern. The raw path
// (it carries the slot or session ID) and the client IP are debug-only.
func (s *Server) accessLog(mux *http.ServeMux, inner http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		inner.ServeHTTP(rec, r)
		level := slog.LevelDebug
		if rec.status >= http.StatusBadRequest {
			level = slog.LevelInfo
		}
		ctx := r.Context()
		if !s.cfg.Logger.Enabled(ctx, level) {
			return
		}
		route := r.Pattern
		if route == "" { // a gate answered before the mux ran
			_, route = mux.Handler(r)
		}
		attrs := []any{"method", r.Method, "route", route, "status", rec.status,
			"bytes", rec.written, "duration_ms", time.Since(start).Milliseconds()}
		if s.cfg.Logger.Enabled(ctx, slog.LevelDebug) {
			attrs = append(attrs, "path", r.URL.Path, "ip", s.clientIP(r))
		}
		s.cfg.Logger.Log(ctx, level, "http request", attrs...)
	})
}

// statusRecorder captures the status and byte count of a response for the
// access log. Unwrap exposes the underlying writer's optional interfaces
// (the relay's WebSocket upgrade needs Hijacker).
type statusRecorder struct {
	http.ResponseWriter
	status  int
	written int
}

// Unwrap lets http.ResponseController reach the underlying writer
// (Flush, Hijack) through the recorder.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(b)
	r.written += n
	return n, err
}

// withServerAuth wraps inner with a header check that constant-time
// compares X-Fsend-Auth against the configured password. The probe
// endpoints (/health, /healthz, /readyz) and / pass through so Docker
// HEALTHCHECK and monitoring don't need to share the secret.
func (s *Server) withServerAuth(inner http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health", "/healthz", "/readyz", "/":
			inner.ServeHTTP(w, r)
			return
		}
		// Browser WebSocket upgrades cannot carry X-Fsend-Auth. A ticket is
		// minted only by an authenticated allocateRelay call, so presenting
		// a well-formed ticket lets relayWebSocket do the real check.
		if r.URL.Path == "/v1/relay/ws" &&
			r.URL.Query().Get("session_id") != "" &&
			extractRelayWSTicket(r) != "" {
			inner.ServeHTTP(w, r)
			return
		}
		got := r.Header.Get(AuthHeader)
		if !authTokenEqual(s.cfg.ServerPassword, got) {
			s.met.rejAuth.Add(1)
			w.Header().Set("WWW-Authenticate", `X-Fsend-Auth realm="fsend"`)
			writeJSONError(w, http.StatusUnauthorized, "server password required")
			return
		}
		inner.ServeHTTP(w, r)
	})
}

// authTokenEqual compares the configured server password with a request
// header using fixed-width, length-independent work. Padding both sides to
// MaxHeaderBytes avoids ConstantTimeCompare's unequal-length short-circuit
// (which would reveal the password length) without hashing the secret with
// a fast hash; the HTTP header ceiling bounds both inputs.
func authTokenEqual(want, got string) bool {
	if want == "" || got == "" || len(want) > MaxHeaderBytes || len(got) > MaxHeaderBytes {
		return false
	}
	var a, b [MaxHeaderBytes]byte
	copy(a[:], want)
	copy(b[:], got)
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

// relayStatus reports the eviction reason for a relay allocation,
// keyed by the session's token. Used by the CLI to translate an opaque
// "relay path dropped" into an actionable message (cap hit, idle).
func (s *Server) relayStatus(w http.ResponseWriter, r *http.Request) {
	if s.relayAllocator == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "relay not enabled")
		return
	}
	id := r.URL.Query().Get("session_id")
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "missing session_id")
		return
	}
	s.mu.Lock()
	sess, ok := s.byID[id]
	// Bearer-gate the probe with the session's role token, matching
	// allocateRelay. A missing session and an unauthorized caller both
	// return "unknown" so this leaks no existence oracle to a third party
	// who only sniffed the session_id.
	if !ok || !sess.relayTokenSet {
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, RelayStatusResponse{State: "unknown"})
		return
	}
	if _, authed := sess.sideForToken(bearerToken(r)); !authed {
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, RelayStatusResponse{State: "unknown"})
		return
	}
	tok := sess.relayToken
	s.mu.Unlock()
	reason := s.relayAllocator.Status(tok)
	if reason == "" {
		writeJSON(w, http.StatusOK, RelayStatusResponse{State: "active"})
		return
	}
	resp := RelayStatusResponse{State: "evicted", Reason: reason}
	if reason == relay.ReasonCapHit {
		resp.LimitBytes = s.relayAllocator.MaxBytesPerSession()
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) allocateRelay(w http.ResponseWriter, r *http.Request) {
	if s.relayAllocator == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "relay not enabled on this server")
		return
	}
	var body RelayAllocateRequest
	if err := decodeJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad json")
		return
	}
	if body.SessionID == "" {
		writeJSONError(w, http.StatusBadRequest, "missing session_id")
		return
	}
	tok := bearerToken(r)
	s.mu.Lock()
	sess, ok := s.byID[body.SessionID]
	if !ok {
		s.mu.Unlock()
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	// Bearer-gate the alloc: a session_id is a ULID and effectively
	// unguessable, but defense-in-depth — without this check, a leaked
	// or sniffed session_id alone would let a third party mint the relay
	// token and race the legitimate peer to register as peerA on the
	// relay's UDP demux.
	if _, ok := sess.sideForToken(tok); !ok {
		s.mu.Unlock()
		writeJSONError(w, http.StatusUnauthorized, "missing or invalid role token")
		return
	}
	// One token per session: both peers must end up with the same value
	// so the relay's source-addr de-mux pairs them. Allocate lazily on
	// first call; subsequent calls reuse. So only the first caller sees a
	// budget-exhausted refusal here; if the budget is spent between the two
	// calls, the second peer gets the cached token and instead converges on
	// the same reason via the in-flight breaker (handle → status probe).
	if !sess.relayTokenSet {
		t, err := s.relayAllocator.Allocate()
		if err != nil {
			s.mu.Unlock()
			// Budget spent: answer 200 with a flag (like ForwardingDisabled)
			// so the client fails fast with a specific reason rather than
			// treating an opaque 5xx as a generic connectivity failure.
			if errors.Is(err, relay.ErrBudgetExhausted) {
				writeJSON(w, http.StatusOK, RelayAllocateResponse{BudgetExhausted: true})
				return
			}
			if errors.Is(err, relay.ErrDraining) { // restarting: retry shortly
				w.Header().Set("Retry-After", "5")
				writeJSONError(w, http.StatusServiceUnavailable, "server restarting")
				return
			}
			writeJSONError(w, http.StatusInternalServerError, "alloc failed")
			return
		}
		sess.relayToken = t
		sess.relayTokenSet = true
	}
	relayTok := sess.relayToken
	wsTicket := ""
	if s.relayTCPFallback() != nil {
		t, err := sess.mintWSTicket(time.Now())
		if err != nil {
			s.mu.Unlock()
			writeJSONError(w, http.StatusInternalServerError, "alloc failed")
			return
		}
		wsTicket = t
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, RelayAllocateResponse{
		RelayAddr:          s.relayAddrFor(r),
		SessionToken:       relayTok.String(),
		TTLSeconds:         int(s.cfg.PairedTTL.Seconds()),
		ForwardingDisabled: !s.relayAllocator.Forwarding(),
		TCPFallback:        s.relayTCPFallback() != nil,
		WSTicket:           wsTicket,
	})
}

// StartJanitor launches the background eviction loop. It exits when ctx
// is cancelled.
func (s *Server) StartJanitor(ctx context.Context) {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			s.evictSafe(now)
		}
	}
}

// evictSafe runs one eviction sweep with panic recovery, so a bug in evict
// can't silently kill the janitor and let the session maps grow unbounded.
func (s *Server) evictSafe(now time.Time) {
	defer func() {
		if r := recover(); r != nil {
			s.cfg.Logger.Error("recovered panic in session janitor", "panic", r)
		}
	}()
	s.evict(now)
}

func (s *Server) evict(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, sess := range s.byID {
		switch sess.State {
		case "waiting":
			expired := now.Sub(sess.CreatedAt) > s.cfg.UnpairedTTL
			abandoned := now.Sub(sess.LastSeen) > s.cfg.AbandonedTTL
			if expired || abandoned {
				delete(s.byID, id)
				delete(s.bySlot, sess.Slot)
				s.releaseIP(sess.SenderRateKey)
				close(sess.waiters)
				reason := "expired"
				if abandoned && !expired {
					reason = "abandoned"
				}
				s.cfg.Logger.Debug("session evicted", "slot", sess.Slot, "reason", reason)
			}
		case "paired":
			if now.Sub(sess.PairedAt) > s.cfg.PairedTTL {
				delete(s.byID, id)
				delete(s.bySlot, sess.Slot)
				s.releaseIP(sess.SenderRateKey)
				s.releaseIP(sess.ReceiverRateKey)
				s.cfg.Logger.Debug("session evicted", "slot", sess.Slot, "reason", "paired_ttl")
			}
		}
	}
	for slot, exp := range s.consumed {
		if now.After(exp) {
			delete(s.consumed, slot)
		}
	}
	// Drop rate-limit buckets whose stamps have all aged out. Without
	// this, every IP that ever connected lives in ipBucket forever — the
	// allowNewSession write path only creates entries.
	cutoff := now.Add(-time.Minute)
	for key, b := range s.ipBucket {
		keep := b.stamps[:0]
		for _, t := range b.stamps {
			if t.After(cutoff) {
				keep = append(keep, t)
			}
		}
		b.stamps = keep
		if len(b.stamps) == 0 {
			delete(s.ipBucket, key)
		}
	}
}

// root is a human-friendly liveness banner for browsers hitting "/".
// Machine clients use /health; this stays plain text and version-free.
func (s *Server) root(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "fsend server is up and running\n")
}

// health is the legacy combined probe: same semantics as readiness, kept so
// existing monitors and the documented Docker HEALTHCHECK keep working.
func (s *Server) health(w http.ResponseWriter, r *http.Request) { s.readiness(w, r) }

// liveness reports only that the process is up, so an orchestrator can
// distinguish "restart me" from "don't route to me yet".
func (s *Server) liveness(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, HealthResponse{Status: "ok"})
}

// readiness reports whether the server is ready to take traffic. If a relay is
// wired and its read loop has died, report the degradation so an orchestrator
// restarts the container instead of trusting a zombie that still hands out
// relay tokens for a relay that forwards nothing.
func (s *Server) readiness(w http.ResponseWriter, _ *http.Request) {
	status, code := "ok", http.StatusOK
	if h, ok := s.relayAllocator.(interface{ Healthy() bool }); ok && !h.Healthy() {
		status, code = "degraded", http.StatusServiceUnavailable
	}
	writeJSON(w, code, HealthResponse{Status: status})
}

func (s *Server) createSession(w http.ResponseWriter, r *http.Request) {
	if !s.clientAllowed(w, r) {
		return
	}
	clientIP := s.clientIP(r)
	rateKey := rateLimitKey(clientIP)

	// The slot is required and client-derived: the client generates the
	// code locally and sends only its argon2id stretch (internal/code.Slot).
	// The server never sees the code, so it can't run the PAKE against
	// either peer. Validate the shape so the session table only ever
	// holds well-formed slots.
	var body CreateSessionRequest
	if err := decodeJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad json")
		return
	}
	slot := strings.ToLower(strings.TrimSpace(body.Slot))
	if code.ValidateSlot(slot) != nil {
		writeJSONError(w, http.StatusBadRequest, "missing or malformed slot")
		return
	}

	s.mu.Lock()
	if !s.allowNewSession(clientIP, time.Now()) {
		s.mu.Unlock()
		s.met.rejRate.Add(1)
		writeJSONError(w, http.StatusTooManyRequests, "rate limit hit")
		return
	}
	if s.cfg.MaxSessionsPerIP > 0 && s.ipCounts[rateKey] >= s.cfg.MaxSessionsPerIP {
		s.mu.Unlock()
		s.met.rejConcurrency.Add(1)
		writeJSONError(w, http.StatusTooManyRequests, "too many concurrent sessions for this IP")
		return
	}

	// Taken slot → 409; the client owns code generation, so it retries
	// with a fresh code+slot. With ~2^45 codes an honest collision is
	// effectively impossible, so this is bounded-retry insurance, not a
	// hot path.
	if _, taken := s.bySlot[slot]; taken || s.isConsumed(slot) {
		s.mu.Unlock()
		writeJSONError(w, http.StatusConflict, "slot already in use")
		return
	}

	// crypto/rand entropy: session IDs must be unguessable, not just unique.
	sid := ulid.MustNew(ulid.Now(), rand.Reader).String()
	senderTok, err := newRoleToken()
	if err != nil {
		s.mu.Unlock()
		s.cfg.Logger.Error("session create: role token", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	senderICE, err := newIceCreds()
	if err != nil {
		s.mu.Unlock()
		s.cfg.Logger.Error("session create: ICE credentials", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	sess := &session{
		ID:            sid,
		Slot:          slot,
		SenderRateKey: rateKey,
		SenderICE:     senderICE,
		SenderToken:   senderTok,
		SenderBrowser: body.Browser,
		State:         "waiting",
		CreatedAt:     time.Now(),
		LastSeen:      time.Now(),
		waiters:       make(chan struct{}),
	}
	s.bySlot[slot] = sess
	s.byID[sid] = sess
	s.ipCounts[rateKey]++
	s.mu.Unlock()
	s.met.sessionsCreated.Add(1)
	s.cfg.Logger.Debug("session created", "slot", slot, "ip", clientIP)

	writeJSON(w, http.StatusOK, CreateSessionResponse{
		SessionID:               sid,
		IceCredentials:          sess.SenderICE,
		TTLSeconds:              int(s.cfg.UnpairedTTL.Seconds()),
		ServerVersion:           s.cfg.ServerVersion,
		RoleToken:               senderTok,
		RelayAddr:               s.stunAddrFor(r),
		RelayForwardingDisabled: s.relayForwardingDisabled(),
	})
}

func (s *Server) joinSession(w http.ResponseWriter, r *http.Request) {
	if !s.clientAllowed(w, r) {
		return
	}
	slot := strings.ToLower(r.PathValue("slot"))
	clientIP := s.clientIP(r)
	rateKey := rateLimitKey(clientIP)
	// The body is optional: older clients' bodies carry nothing the
	// server needs, so a missing or malformed one just means no nonce.
	var req JoinSessionRequest
	_ = decodeJSON(w, r, &req)
	if len(req.Nonce) > MaxJoinNonceLen {
		req.Nonce = ""
	}

	s.mu.Lock()
	// Rate-limit symmetrically with createSession: a join is the same
	// shape of new-session activity from the server's perspective, and
	// without this an attacker could probe the code space (each guess
	// submitted as its derived slot) or churn joins against a known
	// slot at line rate.
	if !s.allowNewSession(clientIP, time.Now()) {
		s.mu.Unlock()
		s.met.rejRate.Add(1)
		writeJSONError(w, http.StatusTooManyRequests, "rate limit hit")
		return
	}
	if s.isConsumed(slot) {
		s.mu.Unlock()
		writeJSONError(w, http.StatusConflict, "code already used")
		return
	}
	sess, ok := s.bySlot[slot]
	if !ok {
		s.mu.Unlock()
		writeJSONError(w, http.StatusNotFound, "code not found")
		return
	}
	if sess.State == "paired" && req.Nonce != "" &&
		subtle.ConstantTimeCompare([]byte(req.Nonce), []byte(sess.ReceiverNonce)) == 1 {
		// The same receiver retrying after a lost response.
		resp := s.joinResponse(r, sess)
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, resp)
		return
	}
	if sess.State != "waiting" {
		s.mu.Unlock()
		writeJSONError(w, http.StatusConflict, "session already paired")
		return
	}
	if s.cfg.MaxSessionsPerIP > 0 && s.ipCounts[rateKey] >= s.cfg.MaxSessionsPerIP {
		s.mu.Unlock()
		s.met.rejConcurrency.Add(1)
		writeJSONError(w, http.StatusTooManyRequests, "too many concurrent sessions for this IP")
		return
	}
	recvICE, err := newIceCreds()
	if err != nil {
		s.mu.Unlock()
		s.cfg.Logger.Error("session join: ICE credentials", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	recvTok, err := newRoleToken()
	if err != nil {
		s.mu.Unlock()
		s.cfg.Logger.Error("session join: role token", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	sess.ReceiverRateKey = rateKey
	sess.ReceiverICE = recvICE
	sess.ReceiverToken = recvTok
	sess.ReceiverNonce = req.Nonce
	sess.ReceiverBrowser = req.Browser
	sess.State = "paired"
	sess.PairedAt = time.Now()
	s.ipCounts[rateKey]++
	s.met.sessionsPaired.Add(1)
	close(sess.waiters)
	resp := s.joinResponse(r, sess)
	s.mu.Unlock()
	s.cfg.Logger.Debug("session paired", "slot", slot, "ip", clientIP)
	writeJSON(w, http.StatusOK, resp)
}

// joinResponse is the receiver's answer for a paired session. Called with
// s.mu held.
func (s *Server) joinResponse(r *http.Request, sess *session) JoinSessionResponse {
	return JoinSessionResponse{
		SessionID:               sess.ID,
		PeerIceCredentials:      sess.SenderICE,
		YourIceCredentials:      sess.ReceiverICE,
		RoleToken:               sess.ReceiverToken,
		PeerBrowser:             sess.SenderBrowser,
		RelayAddr:               s.stunAddrFor(r),
		RelayForwardingDisabled: s.relayForwardingDisabled(),
	}
}

func (s *Server) waitSession(w http.ResponseWriter, r *http.Request) {
	slot := strings.ToLower(r.PathValue("slot"))
	s.mu.Lock()
	sess, ok := s.bySlot[slot]
	// Only the sender may wait: the answer carries the receiver's address
	// and ICE credentials. A bad token is a 404 too, so the slot leaks no
	// existence oracle beyond what join already exposes.
	if ok {
		side, authed := sess.sideForToken(bearerToken(r))
		ok = authed && side == "sender"
	}
	if !ok {
		// Same rate limit as create/join for anything but the session's
		// own sender. Without it, /wait is an unthrottled existence
		// oracle over the slot space (404 vs 204 for the same lookup join
		// performs). The sender's own polls are free: charging them let
		// a handful of waiting senders behind one address use up the
		// budget everyone else at that address needs to create and join.
		limited := !s.allowNewSession(s.clientIP(r), time.Now())
		s.mu.Unlock()
		if limited {
			s.met.rejRate.Add(1)
			writeJSONError(w, http.StatusTooManyRequests, "rate limit hit")
			return
		}
		writeJSONError(w, http.StatusNotFound, "code not found")
		return
	}
	// Each /wait poll doubles as the sender's liveness heartbeat.
	sess.LastSeen = time.Now()
	// Snapshot what we need under the lock so concurrent joinSession
	// writes don't race the reads below.
	state := sess.State
	sessID := sess.ID
	receiverICE := sess.ReceiverICE
	receiverBrowser := sess.ReceiverBrowser
	waiters := sess.waiters
	s.mu.Unlock()
	if state == "paired" {
		writeJSON(w, http.StatusOK, WaitResponse{
			PeerIceCredentials: receiverICE,
			PeerBrowser:        receiverBrowser,
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.LongPollTimeout)
	defer cancel()
	select {
	case <-ctx.Done():
		w.WriteHeader(http.StatusNoContent)
	case <-s.stopping: // shutting down: let the sender re-poll the next process
		w.WriteHeader(http.StatusNoContent)
	case <-waiters:
		// Re-fetch in case janitor evicted between wakeup and now. Compare the
		// session ID too: the slot may have been reclaimed and reused by a new
		// session while we were parked, and reporting the new session's peer
		// address to this sender would pair it with the wrong session.
		s.mu.Lock()
		final, ok := s.bySlot[slot]
		var finalICE IceCreds
		var finalBrowser bool
		if ok && final.ID == sessID {
			finalICE = final.ReceiverICE
			finalBrowser = final.ReceiverBrowser
		} else {
			ok = false
		}
		s.mu.Unlock()
		if !ok {
			// 404, not 410: clients read 410 as "server retired" (E018).
			writeJSONError(w, http.StatusNotFound, "session expired")
			return
		}
		writeJSON(w, http.StatusOK, WaitResponse{
			PeerIceCredentials: finalICE,
			PeerBrowser:        finalBrowser,
		})
	}
}

func (s *Server) pushCandidates(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body CandidatesPushRequest
	if err := decodeJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad json")
		return
	}
	tok := bearerToken(r)
	s.mu.Lock()
	sess, ok := s.byID[id]
	if !ok {
		s.mu.Unlock()
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	side, ok := sess.sideForToken(tok)
	if !ok {
		s.mu.Unlock()
		writeJSONError(w, http.StatusUnauthorized, "missing or invalid role token")
		return
	}
	target := &sess.SenderCandidates
	if side == "receiver" {
		target = &sess.ReceiverCandidates
	}
	// Cap the accumulated count per side. A legitimate peer never gathers
	// near maxCandidatesPerSide; a peer that does is either misbehaving
	// or compromised. Reject the whole batch rather than silently truncating
	// so the client surfaces the misconfiguration in --debug.
	if len(*target)+len(body.Candidates) > maxCandidatesPerSide {
		s.mu.Unlock()
		writeJSONError(w, http.StatusRequestEntityTooLarge, "candidate cap reached")
		return
	}
	*target = append(*target, body.Candidates...)
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) pullCandidates(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	since := 0
	if v := r.URL.Query().Get("since"); v != "" {
		// A non-numeric or negative value means "start from 0" — a negative
		// index would panic the slice below.
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			since = n
		}
	}
	tok := bearerToken(r)
	s.mu.Lock()
	sess, ok := s.byID[id]
	if !ok {
		s.mu.Unlock()
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	side, ok := sess.sideForToken(tok)
	if !ok {
		s.mu.Unlock()
		writeJSONError(w, http.StatusUnauthorized, "missing or invalid role token")
		return
	}
	var theirs []string
	if side == "sender" {
		theirs = sess.ReceiverCandidates
	} else {
		theirs = sess.SenderCandidates
	}
	s.mu.Unlock()

	if since < len(theirs) {
		writeJSON(w, http.StatusOK, CandidatesPullResponse{
			Candidates: theirs[since:],
			NextSince:  len(theirs),
		})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// pushSignal stores one opaque WebRTC signaling message for this side.
func (s *Server) pushSignal(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body SignalPushRequest
	if err := decodeJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad json")
		return
	}
	if len(body.Payload) == 0 || len(body.Payload) > maxSignalPayloadBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "invalid signal payload")
		return
	}
	tok := bearerToken(r)
	s.mu.Lock()
	sess, ok := s.byID[id]
	if !ok {
		s.mu.Unlock()
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	side, ok := sess.sideForToken(tok)
	if !ok {
		s.mu.Unlock()
		writeJSONError(w, http.StatusUnauthorized, "missing or invalid role token")
		return
	}
	target := &sess.senderSignals
	if side == "receiver" {
		target = &sess.receiverSignals
	}
	if len(*target) >= maxSignalsPerSide {
		s.mu.Unlock()
		writeJSONError(w, http.StatusRequestEntityTooLarge, "signal queue full")
		return
	}
	*target = append(*target, body.Payload)
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// pullSignal returns the peer's signaling messages pushed since `since`.
func (s *Server) pullSignal(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	since := 0
	if v := r.URL.Query().Get("since"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			since = n
		}
	}
	tok := bearerToken(r)
	s.mu.Lock()
	sess, ok := s.byID[id]
	if !ok {
		s.mu.Unlock()
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	side, ok := sess.sideForToken(tok)
	if !ok {
		s.mu.Unlock()
		writeJSONError(w, http.StatusUnauthorized, "missing or invalid role token")
		return
	}
	var theirs []string
	if side == "sender" {
		theirs = sess.receiverSignals
	} else {
		theirs = sess.senderSignals
	}
	if since > len(theirs) {
		since = len(theirs)
	}
	out := append([]string(nil), theirs[since:]...)
	next := len(theirs)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, SignalPullResponse{Messages: out, NextSince: next})
}

func (s *Server) deleteSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	tok := bearerToken(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.byID[id]
	if !ok {
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	// Gate on the role token like every other {id} endpoint: a session ID
	// alone (it travels over the pairing channel) must not let a third
	// party tear down someone else's session.
	if _, ok := sess.sideForToken(tok); !ok {
		writeJSONError(w, http.StatusUnauthorized, "missing or invalid role token")
		return
	}
	delete(s.byID, id)
	delete(s.bySlot, sess.Slot)
	s.releaseIP(sess.SenderRateKey)
	s.releaseIP(sess.ReceiverRateKey)
	if r.URL.Query().Get("consumed") != "" {
		s.consumed[sess.Slot] = time.Now().Add(consumedTTL)
	}
	s.cfg.Logger.Debug("session deleted", "slot", sess.Slot)
	w.WriteHeader(http.StatusNoContent)
}

// consumedTTL is how long a used code's slot answers 409: long enough for
// any late second receiver, short enough to hold no lasting state.
const consumedTTL = 10 * time.Minute

// isConsumed must be called with s.mu held.
func (s *Server) isConsumed(slot string) bool {
	exp, ok := s.consumed[slot]
	return ok && time.Now().Before(exp)
}

// v6SiteFactor scales the per-minute budget for an IPv6 /48. A /48 is
// typically one site (RFC 6177), so an abuser holding one can't mint 65k
// /64 buckets; the headroom spares sites with several busy hosts.
const v6SiteFactor = 4

// allowNewSession must be called with s.mu held. ip is the raw client IP:
// it is limited by rateLimitKey (v4 /32, v6 /64), and IPv6 also by its /48.
func (s *Server) allowNewSession(ip string, now time.Time) bool {
	limit := s.cfg.MaxNewSessionsPerMin
	if limit <= 0 {
		return true // unlimited
	}
	if !s.bucket(rateLimitKey(ip)).allow(now, limit, time.Minute) {
		return false
	}
	if site := v6SiteKey(ip); site != "" {
		return s.bucket(site).allow(now, limit*v6SiteFactor, time.Minute)
	}
	return true
}

func (s *Server) bucket(key string) *rateBucket {
	b := s.ipBucket[key]
	if b == nil {
		b = &rateBucket{}
		s.ipBucket[key] = b
	}
	return b
}

// v6SiteKey returns the /48 bucket key for an IPv6 address, or "" for IPv4
// and unparseable input.
func v6SiteKey(ip string) string {
	parsed := net.ParseIP(ip)
	if parsed == nil || parsed.To4() != nil {
		return ""
	}
	return parsed.Mask(net.CIDRMask(48, 128)).String() + "/48"
}

// releaseIP must be called with s.mu held. key is the
// rateLimitKey-collapsed identity used to increment ipCounts at create
// or join — passing anything else would leak slots.
func (s *Server) releaseIP(key string) {
	if key == "" {
		return
	}
	s.ipCounts[key]--
	if s.ipCounts[key] <= 0 {
		delete(s.ipCounts, key)
	}
}

// iceCredEnc is Crockford-style base32 (no padding) used for ICE
// credential strings.
var iceCredEnc = base32.NewEncoding("ABCDEFGHJKMNPQRSTVWXYZ0123456789").
	WithPadding(base32.NoPadding)

// newRoleToken returns an opaque 128-bit bearer credential used to
// identify which side (sender/receiver) is making a candidate call.
// Replaces the older source-IP heuristic that broke whenever both
// peers shared a public IP (same NAT, corporate network, VPN exit).
// Fails closed on a CSPRNG error rather than minting an all-zero token.
func newRoleToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("server: role token entropy: %w", err)
	}
	return iceCredEnc.EncodeToString(b[:]), nil
}

// bearerToken extracts the bearer token from the Authorization header.
// Returns "" if the header is missing or malformed; callers treat that
// as "no token supplied" and respond with 401.
func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if h == "" {
		return ""
	}
	const prefix = "Bearer "
	if len(h) <= len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return ""
	}
	return h[len(prefix):]
}

// sideForToken identifies which peer a bearer token belongs to.
// crypto/subtle.ConstantTimeCompare keeps the auth check from leaking
// timing — it also handles the length-mismatch short-circuit safely.
func (s *session) sideForToken(tok string) (string, bool) {
	if tok == "" {
		return "", false
	}
	if s.SenderToken != "" && subtle.ConstantTimeCompare([]byte(s.SenderToken), []byte(tok)) == 1 {
		return "sender", true
	}
	if s.ReceiverToken != "" && subtle.ConstantTimeCompare([]byte(s.ReceiverToken), []byte(tok)) == 1 {
		return "receiver", true
	}
	return "", false
}

// newIceCreds returns a fresh ICE ufrag+pwd pair. ICE expects ufrag at
// least 4 chars and pwd at least 22 chars (RFC 5245 §15.4). Fails closed
// on a CSPRNG error rather than issuing predictable credentials.
func newIceCreds() (IceCreds, error) {
	var u [4]byte
	var p [16]byte
	if _, err := rand.Read(u[:]); err != nil {
		return IceCreds{}, fmt.Errorf("server: ICE ufrag entropy: %w", err)
	}
	if _, err := rand.Read(p[:]); err != nil {
		return IceCreds{}, fmt.Errorf("server: ICE password entropy: %w", err)
	}
	return IceCreds{
		Ufrag: iceCredEnc.EncodeToString(u[:]),
		Pwd:   iceCredEnc.EncodeToString(p[:]),
	}, nil
}

// clientIP returns the address the per-IP limits apply to: the
// connection's source, or, when that is a trusted proxy, the client it
// forwarded for (see Config.TrustedProxies). Forwarded headers from
// anyone else are attacker-controlled and ignored.
func (s *Server) clientIP(r *http.Request) string {
	direct := r.RemoteAddr
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		direct = host
	}
	if len(s.cfg.TrustedProxies) == 0 || !s.trustedProxy(direct) {
		return direct
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	// Walk from the nearest hop outwards: entries left of the first
	// untrusted one were written by the client and prove nothing.
	for i := len(hops) - 1; i >= 0; i-- {
		addr, ok := parseHop(hops[i])
		if !ok {
			return direct // garbled header: the proxy's own key, never a forged one
		}
		if !s.trustedProxy(addr.String()) {
			return addr.String()
		}
	}
	return direct
}

// trustedProxy reports whether ip is in Config.TrustedProxies.
func (s *Server) trustedProxy(ip string) bool {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, p := range s.cfg.TrustedProxies {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// parseHop parses one X-Forwarded-For entry: an address, optionally with
// a port.
func parseHop(h string) (netip.Addr, bool) {
	h = strings.TrimSpace(h)
	if a, err := netip.ParseAddr(h); err == nil {
		return a.Unmap(), true
	}
	if ap, err := netip.ParseAddrPort(h); err == nil {
		return ap.Addr().Unmap(), true
	}
	return netip.Addr{}, false
}

// rateLimitKey collapses a client IP into the unit we want to throttle.
// IPv4 → the full /32. IPv6 → the /64 prefix.
//
// Why /64 for v6: every end host gets at least a /64 from its ISP (RFC
// 6177) and can rotate /128 addresses inside that prefix freely. Keying
// on the raw /128 lets a single hostile peer mint sessions without
// bound, while penalising no one legitimate; keying on the /64 matches
// the smallest prefix a normal network ever assigns to one customer.
//
// On unparseable input we return the original string — that keeps the
// existing behaviour for tests that pass arbitrary tokens as the "IP",
// and means a malformed source address is still rate-limited (just on
// whatever raw bytes arrived).
func rateLimitKey(ip string) string {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return ip
	}
	if v4 := parsed.To4(); v4 != nil {
		return v4.String()
	}
	mask := net.CIDRMask(64, 128)
	return parsed.Mask(mask).String() + "/64"
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

func writeJSONError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, ErrorResponse{Error: msg})
}

// decodeJSON reads at most maxRequestBodyBytes from r.Body and decodes
// it into v. The ResponseWriter is handed to MaxBytesReader so an oversize
// body trips the reader's Close (and the deferred 400) instead of silently
// streaming a truncated document. Callers handle the error as a 400 — we
// don't try to distinguish "malformed JSON" from "body too large" because
// either way the right response is the same.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)).Decode(v)
}

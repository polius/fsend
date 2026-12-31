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
	randv2 "math/rand/v2"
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
	AbandonedTTL         time.Duration // default 90s
	PairedTTL            time.Duration // default 600s
	TentativeTTL         time.Duration // default 45s; unconfirmed pairs return to the room
	LongPollTimeout      time.Duration // default 25s
	MaxSessionsPerIP     int           // 0 = unlimited
	MaxNewSessionsPerMin int           // 0 = unlimited
	MaxWaitersPerRoom    int           // 0 = unlimited; bounded candidate list per room
	MaxWaitingSessions   int           // 0 = unlimited; global active session cap
	MaxRoomJoinsPerMin   int           // 0 = unlimited; join lookups + pair attempts per room per minute
	MaxJoinsPerMin       int           // 0 = unlimited; join lookups + pair attempts globally per minute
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
		// (≤LongPollTimeout apart). Three missed 25s polls (90s) means a
		// dead client; reclaim it quickly so a crashed sender does not
		// hold a per-IP slot or a dead candidate in a room for the full
		// UnpairedTTL hour.
		c.AbandonedTTL = 90 * time.Second
	}
	if c.PairedTTL == 0 {
		c.PairedTTL = 600 * time.Second
	}
	if c.TentativeTTL == 0 {
		// A receiver that pairs a candidate gets an exclusive window to
		// establish the path and complete PAKE. If it stalls or vanishes, the
		// sender returns to the room instead of being hidden for the full
		// accept timeout. Receiver ICE can take 10s and the QUIC handshake
		// another 10s; 45s covers that plus the candidate-trial timeout and
		// confirmation margin on lossy paths.
		c.TentativeTTL = 45 * time.Second
	}
	if c.LongPollTimeout == 0 {
		c.LongPollTimeout = 25 * time.Second
	}
	// The caps are not defaulted here: 0 means unlimited for every
	// Config field, so a test or embedded server can opt out cleanly.
	// `fsend server` supplies positive defaults for self-hosted
	// deployments (see cmd/fsend/server.go and docs/self-hosting.md).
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
)

// roomShardCount shards the room index. A room ID always hashes to one
// shard, so both peers for a room touch the same lock; unrelated rooms
// proceed in parallel. 64 is enough to remove lock contention at 1M waiting
// senders without making the maps expensive to sweep.
const roomShardCount = 64

// roomShard is one slice of the room/session index. Lock order is always
// Server.limitMu (if held) -> roomShard.mu; locMu is never held while a
// shard is locked.
type roomShard struct {
	mu        sync.Mutex
	rooms     map[string]*roomEntry
	sessions  map[string]*session
	roomJoins map[string]*rateBucket
}

// roomEntry is the ephemeral index for a room with at least one waiting
// sender. Only waiting sessions appear here; a paired session leaves the
// room immediately (and returns on a failed candidate trial via /release).
type roomEntry struct {
	waiters []*session
}

// Server implements the HTTP signaling layer.
//
// Concurrency model: the session/room index is sharded by room ID;
// per-IP and global rate/capacity state sits behind limitMu. A janitor
// goroutine sweeps expired entries every 10 seconds.
type Server struct {
	cfg     Config
	started time.Time

	shards [roomShardCount]roomShard

	locMu sync.RWMutex
	loc   map[string]string // session ID -> room ID, for ID-addressed endpoints

	limitMu     sync.Mutex
	total       int                    // live sessions across all shards
	ipCounts    map[string]int         // active sessions per source IP
	ipBucket    map[string]*rateBucket // new-session rate limiter per source IP
	globalJoins rateBucket             // join lookups + pair attempts globally

	// Relay-fallback wiring (optional). When non-nil, the server exposes
	// POST /v1/relay/allocate and returns "host(request.Host):relayUDPPort"
	// — the same hostname the client used to reach signaling, paired with
	// the configured UDP port. No operator config needed for stock setups.
	relayAllocator RelayAllocator
	relayUDPPort   int

	met serverMetrics

	stopping chan struct{} // closed by ReleaseWaiters
	stopOnce sync.Once

	activeRooms atomic.Int64
}

// serverMetrics holds aggregate counters for /metrics (cumulative
// since boot).
type serverMetrics struct {
	sessionsCreated atomic.Uint64
	sessionsPaired  atomic.Uint64 // pairings the sender confirmed after PAKE
	rejRate         atomic.Uint64 // per-IP/global rate-limit rejections
	rejConcurrency  atomic.Uint64 // per-IP concurrency-cap rejections
	rejRoomLimit    atomic.Uint64 // per-room candidate-list full
	rejCapacity     atomic.Uint64 // global waiting-session capacity full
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
	s := &Server{
		cfg:      cfg,
		started:  time.Now(),
		loc:      make(map[string]string),
		ipCounts: make(map[string]int),
		ipBucket: make(map[string]*rateBucket),
		stopping: make(chan struct{}),
	}
	for i := range s.shards {
		s.shards[i].rooms = make(map[string]*roomEntry)
		s.shards[i].sessions = make(map[string]*session)
		s.shards[i].roomJoins = make(map[string]*rateBucket)
	}
	return s
}

// shardFor maps a room ID to its shard. FNV-1a is deterministic and spreads
// the random-looking SHA-256 room IDs across shards.
func (s *Server) shardFor(roomID string) *roomShard {
	h := uint32(2166136261)
	for i := 0; i < len(roomID); i++ {
		h ^= uint32(roomID[i])
		h *= 16777619
	}
	return &s.shards[h%roomShardCount]
}

// lockSession looks up a session by ID and returns its shard locked. The
// caller must unlock sh.mu when ok is true. The session pointer is only
// valid while the shard lock is held.
func (s *Server) lockSession(id string) (*roomShard, *session, bool) {
	s.locMu.RLock()
	roomID, ok := s.loc[id]
	s.locMu.RUnlock()
	if !ok {
		return nil, nil, false
	}
	sh := s.shardFor(roomID)
	sh.mu.Lock()
	sess, ok := sh.sessions[id]
	if !ok {
		sh.mu.Unlock()
		return nil, nil, false
	}
	return sh, sess, true
}

// addWaiterLocked puts sess in its room's waiting list, creating the
// ephemeral room entry if needed. roomShard.mu must be held.
func (s *Server) addWaiterLocked(sh *roomShard, sess *session) {
	r := sh.rooms[sess.RoomID]
	if r == nil {
		r = &roomEntry{}
		sh.rooms[sess.RoomID] = r
		s.activeRooms.Add(1)
	}
	r.waiters = append(r.waiters, sess)
}

// removeWaiterLocked removes sess from its room's waiting list and drops
// the room entry once the last waiter leaves. roomShard.mu must be held.
func (s *Server) removeWaiterLocked(sh *roomShard, sess *session) {
	r := sh.rooms[sess.RoomID]
	if r == nil {
		return
	}
	for i, w := range r.waiters {
		if w == sess {
			copy(r.waiters[i:], r.waiters[i+1:])
			r.waiters[len(r.waiters)-1] = nil
			r.waiters = r.waiters[:len(r.waiters)-1]
			break
		}
	}
	if len(r.waiters) == 0 {
		delete(sh.rooms, sess.RoomID)
		s.activeRooms.Add(-1)
	}
}

// rateBucket is an O(1) token bucket: limit tokens per window, refilled
// continuously. Its memory is constant, unlike a timestamp slice whose
// per-request pruning cost grows with the global join rate.
type rateBucket struct {
	tokens float64
	last   time.Time
}

// allow consumes one token if available. now may be the same instant across
// calls (tests) or real time.
func (b *rateBucket) allow(now time.Time, limit int, window time.Duration) bool {
	if limit <= 0 {
		return true
	}
	if b.last.IsZero() {
		b.tokens = float64(limit)
		b.last = now
	} else if now.After(b.last) && window > 0 {
		refill := now.Sub(b.last).Seconds() * float64(limit) / window.Seconds()
		b.tokens = min(float64(limit), b.tokens+refill)
		b.last = now
	}
	if b.tokens < 1-1e-9 {
		return false
	}
	b.tokens--
	return true
}

// prune resets a bucket idle since before cutoff, bounding map memory.
func (b *rateBucket) prune(cutoff time.Time) {
	if b.last.IsZero() || b.last.Before(cutoff) {
		*b = rateBucket{}
	}
}

// AuthHeader is the HTTP header clients use to present a self-hosted
// server's shared password. Distinct from the Authorization: Bearer
// scheme, which carries the per-session role token issued by Create /
// Join — the two auth surfaces are independent.
const AuthHeader = "X-Fsend-Auth"

// ProtocolHeader carries the wire protocol version (wire.ProtocolVersion,
// decimal) on every pairing request and response. Clients use its absence
// on a 404 join response to distinguish an old slot-based server from a new
// server that simply has no waiting sender in that room.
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
	m.HandleFunc("POST /v1/session/join", s.joinRoom)
	// Legacy protocol-4 receivers still POST /v1/session/{slot}/join. Keep
	// a gate here so they receive the clean 426/E060 upgrade error instead
	// of an unrelated 404 from the mux. New clients never use this route.
	m.HandleFunc("POST /v1/session/{room}/join", s.legacyJoin)
	m.HandleFunc("POST /v1/session/{id}/pair", s.pairSession)
	m.HandleFunc("POST /v1/session/{id}/wait", s.waitSession)
	m.HandleFunc("GET /v1/session/{id}/state", s.sessionState)
	m.HandleFunc("POST /v1/session/{id}/confirm", s.confirmSession)
	m.HandleFunc("POST /v1/session/{id}/release", s.releaseSession)
	m.HandleFunc("POST /v1/session/{id}/candidates", s.pushCandidates)
	m.HandleFunc("GET /v1/session/{id}/candidates", s.pullCandidates)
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
	h = withProtocolHeader(h)
	h = s.accessLog(m, h)
	return withSecurityHeaders(h)
}

// withProtocolHeader stamps the server's wire protocol on /v1 API responses
// so a new client can tell a new server's ordinary 404 from an old server
// that does not speak the room protocol. Non-API endpoints like /health stay
// version-free to preserve their minimal fingerprint.
func withProtocolHeader(next http.Handler) http.Handler {
	ver := strconv.Itoa(int(wire.ProtocolVersion))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/") {
			w.Header().Set(ProtocolHeader, ver)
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
// (it carries the session ID) and the client IP are debug-only; the room ID
// travels in the JSON body, not the path.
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
	sh, sess, ok := s.lockSession(id)
	// Bearer-gate the probe with the session's role token, matching
	// allocateRelay. A missing session and an unauthorized caller both
	// return "unknown" so this leaks no existence oracle to a third party
	// who only sniffed the session_id.
	if !ok {
		writeJSON(w, http.StatusOK, RelayStatusResponse{State: "unknown"})
		return
	}
	if !sess.relayTokenSet {
		sh.mu.Unlock()
		writeJSON(w, http.StatusOK, RelayStatusResponse{State: "unknown"})
		return
	}
	if _, authed := sess.sideForToken(bearerToken(r)); !authed {
		sh.mu.Unlock()
		writeJSON(w, http.StatusOK, RelayStatusResponse{State: "unknown"})
		return
	}
	tok := sess.relayToken
	sh.mu.Unlock()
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
	sh, sess, ok := s.lockSession(body.SessionID)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	// Bearer-gate the alloc: a session_id is a ULID and effectively
	// unguessable, but defense-in-depth — without this check, a leaked
	// or sniffed session_id alone would let a third party mint the relay
	// token and race the legitimate peer to register as peerA on the
	// relay's UDP demux.
	if _, ok := sess.sideForToken(tok); !ok {
		sh.mu.Unlock()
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
			sh.mu.Unlock()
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
	sh.mu.Unlock()
	writeJSON(w, http.StatusOK, RelayAllocateResponse{
		RelayAddr:          s.relayAddrFor(r),
		SessionToken:       relayTok.String(),
		TTLSeconds:         int(s.cfg.PairedTTL.Seconds()),
		ForwardingDisabled: !s.relayAllocator.Forwarding(),
		TCPFallback:        s.relayTCPFallback() != nil,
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

// releasedSession is what a removal owes the global locator and limit
// counters once the shard lock is dropped.
type releasedSession struct {
	id          string
	senderKey   string
	receiverKey string
}

// finishRelease applies locator and limit accounting for sessions removed
// from shards. Must not be called with a shard lock held.
func (s *Server) finishRelease(rels []releasedSession) {
	if len(rels) == 0 {
		return
	}
	s.locMu.Lock()
	for _, rel := range rels {
		delete(s.loc, rel.id)
	}
	s.locMu.Unlock()
	s.limitMu.Lock()
	for _, rel := range rels {
		s.total--
		s.releaseIPLocked(rel.senderKey)
		s.releaseIPLocked(rel.receiverKey)
	}
	s.limitMu.Unlock()
}

func (s *Server) evict(now time.Time) {
	var released []releasedSession
	var receiverKeys []string
	for i := range s.shards {
		sh := &s.shards[i]
		sh.mu.Lock()
		for id, sess := range sh.sessions {
			switch sess.State {
			case "waiting":
				expired := now.Sub(sess.CreatedAt) > s.cfg.UnpairedTTL
				abandoned := now.Sub(sess.LastSeen) > s.cfg.AbandonedTTL
				if expired || abandoned {
					s.removeWaiterLocked(sh, sess)
					delete(sh.sessions, id)
					close(sess.waiters)
					released = append(released, releasedSession{
						id: id, senderKey: sess.SenderRateKey, receiverKey: sess.ReceiverRateKey,
					})
					reason := "expired"
					if abandoned && !expired {
						reason = "abandoned"
					}
					s.cfg.Logger.Debug("session evicted", "room", sess.RoomID, "reason", reason)
				}
			case "paired":
				if !sess.Confirmed && now.Sub(sess.PairedAt) > s.cfg.TentativeTTL {
					eff := s.requeuePairedLocked(sh, sess, now)
					receiverKeys = append(receiverKeys, eff.receiverKey)
					released = append(released, eff.victims...)
					s.cfg.Logger.Debug("session tentative expired", "room", sess.RoomID)
				} else if now.Sub(sess.PairedAt) > s.cfg.PairedTTL {
					delete(sh.sessions, id)
					released = append(released, releasedSession{
						id: id, senderKey: sess.SenderRateKey, receiverKey: sess.ReceiverRateKey,
					})
					s.cfg.Logger.Debug("session evicted", "room", sess.RoomID, "reason", "paired_ttl")
				}
			}
		}
		// Per-room join buckets are ephemeral like the rooms themselves.
		cutoff := now.Add(-time.Minute)
		for key, b := range sh.roomJoins {
			b.prune(cutoff)
			if b.last.IsZero() {
				delete(sh.roomJoins, key)
			}
		}
		sh.mu.Unlock()
	}
	s.finishRelease(released)
	if len(receiverKeys) > 0 {
		s.limitMu.Lock()
		for _, key := range receiverKeys {
			s.releaseIPLocked(key)
		}
		s.limitMu.Unlock()
	}
	// Drop rate-limit buckets whose ids have all aged out. Without
	// this, every IP that ever connected lives in ipBucket forever — the
	// allowNewSession write path only creates entries.
	s.limitMu.Lock()
	cutoff := now.Add(-time.Minute)
	for key, b := range s.ipBucket {
		b.prune(cutoff)
		if b.last.IsZero() {
			delete(s.ipBucket, key)
		}
	}
	s.globalJoins.prune(cutoff)
	s.limitMu.Unlock()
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

	// RoomID is required and client-derived: the client generates the full
	// code locally and sends only an opaque ID derived from its first four
	// letters. Neither the literal room nor the six PAKE-secret letters
	// reach the server.
	var body CreateSessionRequest
	if err := decodeJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad json")
		return
	}
	roomID := strings.TrimSpace(body.RoomID)
	if err := code.ValidateRoomID(roomID); err != nil {
		writeJSONError(w, http.StatusBadRequest, "missing or malformed room_id")
		return
	}

	// crypto/rand entropy: session IDs/tokens must be unguessable, not just
	// unique. Generate before taking locks so no CSPRNG wait blocks others.
	sid := ulid.MustNew(ulid.Now(), rand.Reader).String()
	senderTok, err := newRoleToken()
	if err != nil {
		s.cfg.Logger.Error("session create: role token", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	senderICE, err := newIceCreds()
	if err != nil {
		s.cfg.Logger.Error("session create: ICE credentials", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}

	now := time.Now()
	sh := s.shardFor(roomID)

	s.limitMu.Lock()
	if !s.allowNewSessionLocked(clientIP, now) {
		s.limitMu.Unlock()
		s.met.rejRate.Add(1)
		writeJSONError(w, http.StatusTooManyRequests, "rate limit hit")
		return
	}
	if s.cfg.MaxSessionsPerIP > 0 && s.ipCounts[rateKey] >= s.cfg.MaxSessionsPerIP {
		s.limitMu.Unlock()
		s.met.rejConcurrency.Add(1)
		writeJSONError(w, http.StatusTooManyRequests, "too many concurrent sessions for this IP")
		return
	}
	if s.cfg.MaxWaitingSessions > 0 && s.total >= s.cfg.MaxWaitingSessions {
		s.limitMu.Unlock()
		s.met.rejCapacity.Add(1)
		writeJSONError(w, http.StatusServiceUnavailable, "server busy")
		return
	}

	sh.mu.Lock()
	if r := sh.rooms[roomID]; s.cfg.MaxWaitersPerRoom > 0 && r != nil && len(r.waiters) >= s.cfg.MaxWaitersPerRoom {
		sh.mu.Unlock()
		s.limitMu.Unlock()
		s.met.rejRoomLimit.Add(1)
		writeJSONError(w, http.StatusServiceUnavailable, "room full")
		return
	}
	sess := &session{
		ID:            sid,
		RoomID:        roomID,
		SenderRateKey: rateKey,
		SenderICE:     senderICE,
		SenderToken:   senderTok,
		State:         "waiting",
		CreatedAt:     now,
		LastSeen:      now,
		waiters:       make(chan struct{}),
	}
	sh.sessions[sid] = sess
	s.addWaiterLocked(sh, sess)
	sh.mu.Unlock()
	s.ipCounts[rateKey]++
	s.total++
	s.limitMu.Unlock()

	s.locMu.Lock()
	s.loc[sid] = roomID
	s.locMu.Unlock()

	s.met.sessionsCreated.Add(1)
	s.cfg.Logger.Debug("session created", "room", roomID, "ip", clientIP)

	writeJSON(w, http.StatusOK, CreateSessionResponse{
		SessionID:               sid,
		IceCredentials:          senderICE,
		TTLSeconds:              int(s.cfg.UnpairedTTL.Seconds()),
		ServerVersion:           s.cfg.ServerVersion,
		RoleToken:               senderTok,
		RelayAddr:               s.stunAddrFor(r),
		RelayForwardingDisabled: s.relayForwardingDisabled(),
	})
}

// legacyJoin rejects protocol-4 receivers cleanly; current clients use the
// body-carried POST /v1/session/join route.
func (s *Server) legacyJoin(w http.ResponseWriter, r *http.Request) {
	if !s.clientAllowed(w, r) {
		return
	}
	writeJSONError(w, http.StatusNotFound, "code not found")
}

// joinRoom lists the waiting candidates in a room without pairing. The
// candidate list is bounded by MaxWaitersPerRoom and shuffled so a receiver
// does not systematically burn the earliest sender.
func (s *Server) joinRoom(w http.ResponseWriter, r *http.Request) {
	if !s.clientAllowed(w, r) {
		return
	}
	var req JoinRoomRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad json")
		return
	}
	roomID := strings.TrimSpace(req.RoomID)
	if err := code.ValidateRoomID(roomID); err != nil {
		writeJSONError(w, http.StatusBadRequest, "missing or malformed room_id")
		return
	}
	clientIP := s.clientIP(r)
	now := time.Now()
	sh := s.shardFor(roomID)

	s.limitMu.Lock()
	if !s.allowNewSessionLocked(clientIP, now) || !s.allowGlobalJoinLocked(now) {
		s.limitMu.Unlock()
		s.met.rejRate.Add(1)
		writeJSONError(w, http.StatusTooManyRequests, "rate limit hit")
		return
	}
	sh.mu.Lock()
	entry := sh.rooms[roomID]
	if entry == nil || len(entry.waiters) == 0 {
		sh.mu.Unlock()
		s.limitMu.Unlock()
		writeJSONError(w, http.StatusNotFound, "code not found")
		return
	}
	if !s.allowRoomJoinLocked(sh, roomID, now) {
		sh.mu.Unlock()
		s.limitMu.Unlock()
		s.met.rejRate.Add(1)
		writeJSONError(w, http.StatusTooManyRequests, "rate limit hit")
		return
	}
	candidates := make([]Candidate, 0, len(entry.waiters))
	for _, sess := range entry.waiters {
		if sess.State != "waiting" {
			continue
		}
		candidates = append(candidates, Candidate{
			SessionID:      sess.ID,
			IceCredentials: sess.SenderICE,
		})
	}
	sh.mu.Unlock()
	s.limitMu.Unlock()

	if len(candidates) == 0 {
		writeJSONError(w, http.StatusNotFound, "code not found")
		return
	}
	// Random order avoids systematically burning the same candidate.
	randv2.Shuffle(len(candidates), func(i, j int) { candidates[i], candidates[j] = candidates[j], candidates[i] })

	writeJSON(w, http.StatusOK, JoinRoomResponse{
		Candidates:              candidates,
		RelayAddr:               s.stunAddrFor(r),
		RelayForwardingDisabled: s.relayForwardingDisabled(),
	})
}

// pairSession claims one waiting candidate for a receiver. It returns the
// receiver's own ICE credentials/token and wakes the sender's /wait.
func (s *Server) pairSession(w http.ResponseWriter, r *http.Request) {
	if !s.clientAllowed(w, r) {
		return
	}
	id := r.PathValue("id")
	clientIP := s.clientIP(r)
	rateKey := rateLimitKey(clientIP)
	var req JoinSessionRequest
	_ = decodeJSON(w, r, &req)
	if len(req.Nonce) > MaxJoinNonceLen {
		req.Nonce = ""
	}

	s.locMu.RLock()
	roomID, located := s.loc[id]
	s.locMu.RUnlock()

	now := time.Now()
	var recvICE IceCreds
	var recvTok, pairID string
	var err error

	s.limitMu.Lock()
	var sh *roomShard
	var sess *session
	if located {
		sh = s.shardFor(roomID)
		sh.mu.Lock()
		sess = sh.sessions[id]
	}
	if sess == nil {
		if sh != nil {
			sh.mu.Unlock()
		}
		s.limitMu.Unlock()
		writeJSONError(w, http.StatusNotFound, "code not found")
		return
	}
	// Idempotent retry of a lost pair response: same nonce gets the same
	// answer without burning another join allowance.
	if sess.State == "paired" && req.Nonce != "" &&
		subtle.ConstantTimeCompare([]byte(req.Nonce), []byte(sess.ReceiverNonce)) == 1 {
		resp := s.joinResponse(r, sess)
		sh.mu.Unlock()
		s.limitMu.Unlock()
		writeJSON(w, http.StatusOK, resp)
		return
	}

	if !s.allowNewSessionLocked(clientIP, now) || !s.allowGlobalJoinLocked(now) {
		sh.mu.Unlock()
		s.limitMu.Unlock()
		s.met.rejRate.Add(1)
		writeJSONError(w, http.StatusTooManyRequests, "rate limit hit")
		return
	}
	if !s.allowRoomJoinLocked(sh, roomID, now) {
		sh.mu.Unlock()
		s.limitMu.Unlock()
		s.met.rejRate.Add(1)
		writeJSONError(w, http.StatusTooManyRequests, "rate limit hit")
		return
	}
	if sess.State != "waiting" {
		sh.mu.Unlock()
		s.limitMu.Unlock()
		writeJSONError(w, http.StatusConflict, "session already paired")
		return
	}
	if s.cfg.MaxSessionsPerIP > 0 && s.ipCounts[rateKey] >= s.cfg.MaxSessionsPerIP {
		sh.mu.Unlock()
		s.limitMu.Unlock()
		s.met.rejConcurrency.Add(1)
		writeJSONError(w, http.StatusTooManyRequests, "too many concurrent sessions for this IP")
		return
	}

	recvICE, err = newIceCreds()
	if err != nil {
		sh.mu.Unlock()
		s.limitMu.Unlock()
		s.cfg.Logger.Error("session pair: ICE credentials", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	recvTok, err = newRoleToken()
	if err != nil {
		sh.mu.Unlock()
		s.limitMu.Unlock()
		s.cfg.Logger.Error("session pair: role token", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	pairID, err = newRoleToken()
	if err != nil {
		sh.mu.Unlock()
		s.limitMu.Unlock()
		s.cfg.Logger.Error("session pair: pair id", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	sess.ReceiverRateKey = rateKey
	sess.ReceiverICE = recvICE
	sess.ReceiverToken = recvTok
	sess.ReceiverNonce = req.Nonce
	sess.PairID = pairID
	sess.Confirmed = false
	sess.State = "paired"
	sess.PairedAt = now
	s.ipCounts[rateKey]++
	s.removeWaiterLocked(sh, sess)
	close(sess.waiters)
	resp := s.joinResponse(r, sess)
	sh.mu.Unlock()
	s.limitMu.Unlock()
	s.cfg.Logger.Debug("session paired", "room", roomID, "ip", clientIP)
	writeJSON(w, http.StatusOK, resp)
}

// joinResponse is the receiver's answer for a paired session. Called with
// the session's shard lock held.
func (s *Server) joinResponse(r *http.Request, sess *session) JoinSessionResponse {
	return JoinSessionResponse{
		SessionID:               sess.ID,
		PeerIceCredentials:      sess.SenderICE,
		YourIceCredentials:      sess.ReceiverICE,
		RoleToken:               sess.ReceiverToken,
		RelayAddr:               s.stunAddrFor(r),
		RelayForwardingDisabled: s.relayForwardingDisabled(),
	}
}

// waitSession long-polls until a receiver pairs this session.
func (s *Server) waitSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.locMu.RLock()
	roomID, located := s.loc[id]
	s.locMu.RUnlock()

	// probeReject answers an unknown/unauthorized /wait through the same
	// per-IP budget as create/join so it can't be used as a free existence
	// oracle over the session ID space.
	probeReject := func() {
		if !s.allowNewSession(s.clientIP(r), time.Now()) {
			s.met.rejRate.Add(1)
			writeJSONError(w, http.StatusTooManyRequests, "rate limit hit")
			return
		}
		writeJSONError(w, http.StatusNotFound, "code not found")
	}

	if !located {
		probeReject()
		return
	}
	sh := s.shardFor(roomID)
	sh.mu.Lock()
	sess, ok := sh.sessions[id]
	if ok {
		side, authed := sess.sideForToken(bearerToken(r))
		ok = authed && side == "sender"
	}
	if !ok {
		sh.mu.Unlock()
		probeReject()
		return
	}
	// Each /wait poll doubles as the sender's liveness heartbeat.
	sess.LastSeen = time.Now()
	state := sess.State
	sessID := sess.ID
	receiverICE := sess.ReceiverICE
	pairID := sess.PairID
	waiters := sess.waiters
	sh.mu.Unlock()
	if state == "paired" {
		writeJSON(w, http.StatusOK, WaitResponse{PeerIceCredentials: receiverICE, PairID: pairID})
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
		// Re-fetch: the session may have been released (a failed candidate
		// trial) or evicted while we were parked.
		sh2, final, ok := s.lockSession(id)
		if !ok || final.ID != sessID {
			writeJSONError(w, http.StatusNotFound, "session expired")
			return
		}
		state := final.State
		ice := final.ReceiverICE
		pid := final.PairID
		sh2.mu.Unlock()
		if state != "paired" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSON(w, http.StatusOK, WaitResponse{PeerIceCredentials: ice, PairID: pid})
	}
}

// sessionState reports whether a sender's session is still paired, and with
// which receiver. Authenticated by the sender's role token; missing and
// unauthorized callers get the same rate-limited 404 as /wait so it is not
// an existence oracle.
func (s *Server) sessionState(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sh, sess, ok := s.lockSession(id)
	if ok {
		side, authed := sess.sideForToken(bearerToken(r))
		if authed && side == "sender" {
			now := time.Now()
			if sess.State == "paired" && !sess.Confirmed && now.Sub(sess.PairedAt) > s.cfg.TentativeTTL {
				eff := s.requeuePairedLocked(sh, sess, now)
				sh.mu.Unlock()
				s.applyRequeue(eff)
				writeJSON(w, http.StatusOK, SessionStateResponse{State: "waiting"})
				return
			}
			resp := SessionStateResponse{State: sess.State}
			if sess.State == "paired" {
				resp.PairID = sess.PairID
			}
			sh.mu.Unlock()
			writeJSON(w, http.StatusOK, resp)
			return
		}
		sh.mu.Unlock()
	}
	if !s.allowNewSession(s.clientIP(r), time.Now()) {
		s.met.rejRate.Add(1)
		writeJSONError(w, http.StatusTooManyRequests, "rate limit hit")
		return
	}
	writeJSONError(w, http.StatusNotFound, "session not found")
}

// confirmSession marks a sender's tentative pairing as having completed
// PAKE. Only confirmed sessions stop being eligible for tentative expiry;
// the sender calls this immediately after AcceptSenderQUICWith succeeds.
func (s *Server) confirmSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req ConfirmRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad json")
		return
	}
	if req.PairID == "" {
		writeJSONError(w, http.StatusBadRequest, "missing pair_id")
		return
	}
	sh, sess, ok := s.lockSession(id)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	side, authed := sess.sideForToken(bearerToken(r))
	if !authed || side != "sender" {
		sh.mu.Unlock()
		writeJSONError(w, http.StatusUnauthorized, "missing or invalid role token")
		return
	}
	if sess.State != "paired" || sess.PairID == "" || sess.PairID != req.PairID {
		sh.mu.Unlock()
		writeJSONError(w, http.StatusConflict, "pairing is not current")
		return
	}
	now := time.Now()
	if !sess.Confirmed && now.Sub(sess.PairedAt) > s.cfg.TentativeTTL {
		eff := s.requeuePairedLocked(sh, sess, now)
		sh.mu.Unlock()
		s.applyRequeue(eff)
		writeJSONError(w, http.StatusConflict, "pairing expired")
		return
	}
	if !sess.Confirmed {
		sess.Confirmed = true
		sess.PairedAt = now
		s.met.sessionsPaired.Add(1)
	}
	sh.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

type requeueEffects struct {
	receiverKey string
	victims     []releasedSession
}

// requeuePairedLocked returns a paired session to its room's waiting list,
// clearing the tentative receiver and evicting the oldest waiter if the room
// filled while it was paired. roomShard.mu must be held.
func (s *Server) requeuePairedLocked(sh *roomShard, sess *session, now time.Time) requeueEffects {
	var eff requeueEffects
	if s.cfg.MaxWaitersPerRoom > 0 {
		if entry := sh.rooms[sess.RoomID]; entry != nil && len(entry.waiters) >= s.cfg.MaxWaitersPerRoom {
			v := entry.waiters[0]
			s.removeWaiterLocked(sh, v)
			delete(sh.sessions, v.ID)
			close(v.waiters)
			eff.victims = append(eff.victims, releasedSession{
				id: v.ID, senderKey: v.SenderRateKey, receiverKey: v.ReceiverRateKey,
			})
		}
	}
	eff.receiverKey = sess.ReceiverRateKey
	sess.ReceiverRateKey = ""
	sess.ReceiverICE = IceCreds{}
	sess.ReceiverToken = ""
	sess.ReceiverNonce = ""
	sess.PairID = ""
	sess.Confirmed = false
	sess.State = "waiting"
	sess.PairedAt = time.Time{}
	sess.LastSeen = now
	sess.waiters = make(chan struct{})
	s.addWaiterLocked(sh, sess)
	return eff
}

// applyRequeue applies the limit/locator effects of requeuePairedLocked
// after the shard lock is dropped.
func (s *Server) applyRequeue(eff requeueEffects) {
	if eff.receiverKey != "" {
		s.limitMu.Lock()
		s.releaseIPLocked(eff.receiverKey)
		s.limitMu.Unlock()
	}
	s.finishRelease(eff.victims)
}

// releaseSession returns a tentatively paired session to the waiting room.
// It is called by either peer when a candidate PAKE trial fails (the sender
// releasing its own session, or the receiver abandoning a candidate).
func (s *Server) releaseSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	tok := bearerToken(r)
	var req ReleaseRequest
	if err := decodeJSON(w, r, &req); err != nil && !errors.Is(err, io.EOF) {
		writeJSONError(w, http.StatusBadRequest, "bad json")
		return
	}

	s.locMu.RLock()
	roomID, located := s.loc[id]
	s.locMu.RUnlock()
	if !located {
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	sh := s.shardFor(roomID)

	s.limitMu.Lock()
	sh.mu.Lock()
	sess, ok := sh.sessions[id]
	if !ok {
		sh.mu.Unlock()
		s.limitMu.Unlock()
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	side, authed := sess.sideForToken(tok)
	if !authed {
		sh.mu.Unlock()
		s.limitMu.Unlock()
		writeJSONError(w, http.StatusUnauthorized, "missing or invalid role token")
		return
	}
	if sess.State == "waiting" {
		// Already waiting (e.g. the other peer released first): idempotent
		// for the sender, harmless for the receiver.
		sh.mu.Unlock()
		s.limitMu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if sess.State != "paired" {
		sh.mu.Unlock()
		s.limitMu.Unlock()
		writeJSONError(w, http.StatusConflict, "session not paired")
		return
	}
	if req.PairID != "" && sess.PairID != req.PairID {
		// The pairing already moved on to another receiver; this stale
		// release must not disturb it.
		sh.mu.Unlock()
		s.limitMu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	_ = side
	eff := s.requeuePairedLocked(sh, sess, time.Now())
	if eff.receiverKey != "" {
		s.releaseIPLocked(eff.receiverKey)
	}
	sh.mu.Unlock()
	s.limitMu.Unlock()
	s.finishRelease(eff.victims)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) pushCandidates(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body CandidatesPushRequest
	if err := decodeJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad json")
		return
	}
	tok := bearerToken(r)
	sh, sess, ok := s.lockSession(id)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	side, ok := sess.sideForToken(tok)
	if !ok {
		sh.mu.Unlock()
		writeJSONError(w, http.StatusUnauthorized, "missing or invalid role token")
		return
	}
	target := &sess.SenderCandidates
	if side == "receiver" {
		target = &sess.ReceiverCandidates
	}
	if len(*target)+len(body.Candidates) > maxCandidatesPerSide {
		sh.mu.Unlock()
		writeJSONError(w, http.StatusRequestEntityTooLarge, "candidate cap reached")
		return
	}
	*target = append(*target, body.Candidates...)
	sh.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) pullCandidates(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	since := 0
	if v := r.URL.Query().Get("since"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			since = n
		}
	}
	tok := bearerToken(r)
	sh, sess, ok := s.lockSession(id)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	side, ok := sess.sideForToken(tok)
	if !ok {
		sh.mu.Unlock()
		writeJSONError(w, http.StatusUnauthorized, "missing or invalid role token")
		return
	}
	var theirs []string
	if side == "sender" {
		theirs = sess.ReceiverCandidates
	} else {
		theirs = sess.SenderCandidates
	}
	var out []string
	if since < len(theirs) {
		out = append([]string(nil), theirs[since:]...)
	}
	next := len(theirs)
	sh.mu.Unlock()

	if out != nil {
		writeJSON(w, http.StatusOK, CandidatesPullResponse{
			Candidates: out,
			NextSince:  next,
		})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	tok := bearerToken(r)
	s.locMu.RLock()
	roomID, located := s.loc[id]
	s.locMu.RUnlock()
	if !located {
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	sh := s.shardFor(roomID)

	s.limitMu.Lock()
	sh.mu.Lock()
	sess, ok := sh.sessions[id]
	if !ok {
		sh.mu.Unlock()
		s.limitMu.Unlock()
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}
	if _, ok := sess.sideForToken(tok); !ok {
		sh.mu.Unlock()
		s.limitMu.Unlock()
		writeJSONError(w, http.StatusUnauthorized, "missing or invalid role token")
		return
	}
	if sess.State == "waiting" {
		s.removeWaiterLocked(sh, sess)
		close(sess.waiters)
	}
	delete(sh.sessions, id)
	rel := releasedSession{id: id, senderKey: sess.SenderRateKey, receiverKey: sess.ReceiverRateKey}
	sh.mu.Unlock()
	s.limitMu.Unlock()
	s.finishRelease([]releasedSession{rel})
	s.cfg.Logger.Debug("session deleted", "room", roomID)
	w.WriteHeader(http.StatusNoContent)
}

// v6SiteFactor scales the per-minute budget for an IPv6 /48. A /48 is
// typically one site (RFC 6177), so an abuser holding one can't mint 65k
// /64 buckets; the headroom spares sites with several busy hosts.
const v6SiteFactor = 4

// allowGlobalJoinLocked charges the global join bucket. Must be called with
// limitMu held.
func (s *Server) allowGlobalJoinLocked(now time.Time) bool {
	limit := s.cfg.MaxJoinsPerMin
	if limit <= 0 {
		return true
	}
	return s.globalJoins.allow(now, limit, time.Minute)
}

// allowRoomJoinLocked charges the per-room join bucket. Must be called with
// the room's shard lock held.
func (s *Server) allowRoomJoinLocked(sh *roomShard, roomID string, now time.Time) bool {
	limit := s.cfg.MaxRoomJoinsPerMin
	if limit <= 0 {
		return true
	}
	b := sh.roomJoins[roomID]
	if b == nil {
		b = &rateBucket{}
		sh.roomJoins[roomID] = b
	}
	return b.allow(now, limit, time.Minute)
}

// allowNewSessionLocked must be called with limitMu held. ip is the raw
// client IP: it is limited by rateLimitKey (v4 /32, v6 /64), and IPv6 also
// by its /48.
func (s *Server) allowNewSessionLocked(ip string, now time.Time) bool {
	limit := s.cfg.MaxNewSessionsPerMin
	if limit <= 0 {
		return true
	}
	if !s.bucketLocked(rateLimitKey(ip)).allow(now, limit, time.Minute) {
		return false
	}
	if site := v6SiteKey(ip); site != "" {
		return s.bucketLocked(site).allow(now, limit*v6SiteFactor, time.Minute)
	}
	return true
}

// allowNewSession is allowNewSessionLocked for callers without limitMu.
func (s *Server) allowNewSession(ip string, now time.Time) bool {
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	return s.allowNewSessionLocked(ip, now)
}

// bucketLocked must be called with limitMu held.
func (s *Server) bucketLocked(key string) *rateBucket {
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

// releaseIPLocked must be called with limitMu held. key is the
// rateLimitKey-collapsed identity used to increment ipCounts at create
// or join — passing anything else would leak session counts.
func (s *Server) releaseIPLocked(key string) {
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

package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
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

	"github.com/polius/fsend/internal/protocol"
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
	TentativeTTL         time.Duration // default 45s
	LongPollTimeout      time.Duration // default 25s
	MaxSessionsPerIP     int           // 0 = unlimited
	MaxNewSessionsPerMin int           // 0 = unlimited
	MaxJoinsPerIPPerMin  int           // 0 = unlimited
	MaxJoinsPerMin       int           // 0 = unlimited
	MaxWaitingSessions   int           // 0 = unlimited
	Logger               *slog.Logger

	// ServerPassword gates every endpoint except probes behind X-Fsend-Auth.
	ServerPassword string

	// MinClientVersion makes create/join answer 426 to older releases.
	MinClientVersion string

	// RelayPublicAddr overrides the advertised STUN/relay host:port.
	RelayPublicAddr string

	// TrustedProxies lists reverse proxies whose X-Forwarded-For is trusted.
	TrustedProxies []netip.Prefix
}

// Default fills in zero values with sensible defaults.
func (c *Config) Default() {
	if c.UnpairedTTL == 0 {
		c.UnpairedTTL = time.Hour
	}
	if c.AbandonedTTL == 0 {
		c.AbandonedTTL = 90 * time.Second
	}
	if c.PairedTTL == 0 {
		c.PairedTTL = 600 * time.Second
	}
	if c.TentativeTTL == 0 {
		c.TentativeTTL = 45 * time.Second
	}
	if c.LongPollTimeout == 0 {
		c.LongPollTimeout = 25 * time.Second
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
}

// Resource limits on signaling requests.
const (
	MaxHeaderBytes                    = 16 << 10
	maxRequestBodyBytes               = 32 << 10
	maxSignalingBlobBytes             = 12 << 10
	maxSignalEnvelopesPerRolePerEpoch = 128
	maxSignalKindBytes                = 64
	maxSessionIDBytes                 = 26
)

// Server implements the HTTP signaling layer. A single mutex guards the
// in-memory session table.
type Server struct {
	cfg      Config
	started  time.Time
	mu       sync.Mutex
	bySlot   map[string]*session
	byID     map[string]*session
	waiting  int
	ipCounts map[string]int
	ipBucket map[string]*rateBucket

	relayAllocator RelayAllocator
	relayUDPPort   int

	met serverMetrics

	stopping chan struct{}
	stopOnce sync.Once
}

type serverMetrics struct {
	sessionsCreated atomic.Uint64
	sessionsPaired  atomic.Uint64
	rejRate         atomic.Uint64
	rejConcurrency  atomic.Uint64
	rejAuth         atomic.Uint64
}

// RelayAllocator is the minimal interface internal/relay.Server exposes.
type RelayAllocator interface {
	Allocate() (relay.Token, error)
	Status(relay.Token) string
	MaxBytesPerSession() uint64
	Forwarding() bool
	Metrics() relay.Metrics
}

// WithRelay wires a relay allocator into the signaling layer.
func (s *Server) WithRelay(allocator RelayAllocator, udpPort int) *Server {
	s.relayAllocator = allocator
	s.relayUDPPort = udpPort
	return s
}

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

func (s *Server) stunAddrFor(r *http.Request) string {
	if s.relayAllocator == nil {
		return ""
	}
	return s.relayAddrFor(r)
}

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
	}
}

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

// AuthHeader is the shared-secret self-hosted server password header.
const AuthHeader = "X-Fsend-Auth"

// ProtocolHeader carries the client's wire protocol version on every pairing
// request.
const ProtocolHeader = "X-Fsend-Protocol"

const clientUpgradeMsg = "fsend client too old for this server; run `fsend --update` " +
	"or reinstall: https://github.com/polius/fsend#install"

// clientAllowed answers 426 when a client speaks an older protocol or release.
func (s *Server) clientAllowed(w http.ResponseWriter, r *http.Request) bool {
	p, err := strconv.Atoi(r.Header.Get(ProtocolHeader))
	ok := err == nil && p >= int(wire.MinProtocolVersion)
	if ok && s.cfg.MinClientVersion != "" {
		v, _ := strings.CutPrefix(r.UserAgent(), "fsend/")
		ok = !update.Newer(s.cfg.MinClientVersion, v)
	}
	if !ok {
		writeJSONErrorCode(w, http.StatusUpgradeRequired, ErrCodeClientTooOld, clientUpgradeMsg)
	}
	return ok
}

// Handler returns the HTTP handler the server exposes.
func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("POST /v1/session", s.createSession)
	m.HandleFunc("POST /v1/session/join/challenge", s.joinChallenge)
	m.HandleFunc("POST /v1/session/join", s.joinSession)
	m.HandleFunc("POST /v1/session/{slot}/join", s.legacyJoin)
	m.HandleFunc("POST /v1/session/{id}/wait", s.waitSession)
	m.HandleFunc("POST /v1/session/{id}/confirm", s.confirmSession)
	m.HandleFunc("POST /v1/session/{id}/release", s.releaseSession)
	m.HandleFunc("POST /v1/session/{id}/signal", s.pushSignal)
	m.HandleFunc("GET /v1/session/{id}/signal", s.pullSignals)
	m.HandleFunc("DELETE /v1/session/{id}", s.deleteSession)
	m.HandleFunc("POST /v1/relay/allocate", s.allocateRelay)
	m.HandleFunc("GET /v1/relay/status", s.relayStatus)
	m.HandleFunc("GET /v1/relay/ws", s.relayWebSocket)
	m.HandleFunc("GET /health", s.health)
	m.HandleFunc("GET /healthz", s.liveness)
	m.HandleFunc("GET /readyz", s.readiness)
	m.HandleFunc("GET /{$}", s.root)
	var h http.Handler = m
	if s.cfg.ServerPassword != "" {
		h = s.withServerAuth(h)
	}
	h = withProtocolHeader(h)
	h = s.accessLog(m, h)
	return withSecurityHeaders(h)
}

// withProtocolHeader stamps the server's wire protocol on /v1 responses.
// Clients use it as a fast-path version marker, but also tolerate proxies
// stripping it (current coded errors still parse); old servers never send
// it. Probes stay version-free.
func withProtocolHeader(next http.Handler) http.Handler {
	ver := strconv.Itoa(int(wire.ProtocolVersion))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/") {
			w.Header().Set(ProtocolHeader, ver)
		}
		next.ServeHTTP(w, r)
	})
}

// legacyJoin is the old protocol-4 join path. Current clients never use it;
// old clients get the same 426/E060 upgrade response as old senders rather
// than a mux 404.
func (s *Server) legacyJoin(w http.ResponseWriter, r *http.Request) {
	if !s.clientAllowed(w, r) {
		return
	}
	writeJSONErrorCode(w, http.StatusNotFound, ErrCodeCodeNotFound, "unknown endpoint")
}

func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Strict-Transport-Security", "max-age=31536000")
		next.ServeHTTP(w, r)
	})
}

// accessLog emits one structured line per request with only route-pattern
// and non-identifying request metadata. Paths, IPs, headers, and bodies are
// never logged.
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
		if route == "" {
			_, route = mux.Handler(r)
		}
		s.cfg.Logger.Log(ctx, level, "http request",
			"method", r.Method, "route", route, "status", rec.status,
			"bytes", rec.written, "duration_ms", time.Since(start).Milliseconds())
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status  int
	written int
}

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
			writeJSONErrorCode(w, http.StatusUnauthorized, ErrCodeServerPassword, "server password required")
			return
		}
		inner.ServeHTTP(w, r)
	})
}

func authTokenEqual(want, got string) bool {
	if want == "" || got == "" || len(want) > MaxHeaderBytes || len(got) > MaxHeaderBytes {
		return false
	}
	var a, b [MaxHeaderBytes]byte
	copy(a[:], want)
	copy(b[:], got)
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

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
	if !ok || !sess.relayTokenSet {
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, RelayStatusResponse{State: "unknown"})
		return
	}
	if _, authed := s.sideForToken(sess, bearerToken(r)); !authed {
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
		writeDecodeError(w, err)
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
		writeJSONErrorCode(w, http.StatusNotFound, ErrCodeSessionNotFound, "session not found")
		return
	}
	if _, ok := s.sideForToken(sess, tok); !ok {
		s.mu.Unlock()
		writeJSONErrorCode(w, http.StatusUnauthorized, ErrCodeInvalidToken, "missing or invalid role token")
		return
	}
	if !sess.relayTokenSet {
		t, err := s.relayAllocator.Allocate()
		if err != nil {
			s.mu.Unlock()
			if errors.Is(err, relay.ErrBudgetExhausted) {
				writeJSON(w, http.StatusOK, RelayAllocateResponse{BudgetExhausted: true})
				return
			}
			if errors.Is(err, relay.ErrDraining) {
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
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, RelayAllocateResponse{
		RelayAddr:          s.relayAddrFor(r),
		SessionToken:       relayTok.String(),
		TTLSeconds:         int(s.cfg.PairedTTL.Seconds()),
		ForwardingDisabled: !s.relayAllocator.Forwarding(),
		TCPFallback:        s.relayTCPFallback() != nil,
	})
}

// StartJanitor launches the background eviction loop.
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
	for _, sess := range s.byID {
		switch sess.State {
		case "waiting":
			expired := now.Sub(sess.CreatedAt) > s.cfg.UnpairedTTL
			abandoned := now.Sub(sess.LastSeen) > s.cfg.AbandonedTTL
			if expired || abandoned {
				s.removeSessionLocked(sess)
			}
		case "paired_unconfirmed":
			if now.Sub(sess.PairedAt) > s.cfg.TentativeTTL {
				if now.Sub(sess.CreatedAt) > s.cfg.UnpairedTTL {
					s.removeSessionLocked(sess)
					continue
				}
				if err := s.requeueLocked(sess); err != nil {
					s.cfg.Logger.Error("session requeue failed", "err", err)
					s.removeSessionLocked(sess)
				}
			}
		case "confirmed":
			if now.Sub(sess.ConfirmedAt) > s.cfg.PairedTTL {
				s.removeSessionLocked(sess)
			}
		}
	}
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

func (s *Server) removeSessionLocked(sess *session) {
	if sess.State == "waiting" && s.waiting > 0 {
		s.waiting--
	}
	delete(s.byID, sess.ID)
	if s.bySlot[sess.Slot] == sess {
		delete(s.bySlot, sess.Slot)
	}
	if sess.SenderRateKey != "" {
		s.releaseIP(sess.SenderRateKey)
		sess.SenderRateKey = ""
	}
	if sess.ReceiverRateKey != "" {
		s.releaseIP(sess.ReceiverRateKey)
		sess.ReceiverRateKey = ""
	}
	closeWaiters(sess)
}

func closeWaiters(sess *session) {
	if sess.waiters != nil {
		close(sess.waiters)
		sess.waiters = nil
	}
}

func wakeWaiters(sess *session) {
	if sess.waiters != nil {
		close(sess.waiters)
	}
	sess.waiters = make(chan struct{})
}

var errWaitingSessionLimit = errors.New("waiting session limit reached")

// requeueLocked returns a paired_unconfirmed session to waiting with a fresh
// epoch and challenge. Must be called with s.mu held.
func (s *Server) requeueLocked(sess *session) error {
	if s.cfg.MaxWaitingSessions > 0 && s.waiting >= s.cfg.MaxWaitingSessions {
		return errWaitingSessionLimit
	}
	challenge, err := newChallenge()
	if err != nil {
		return err
	}
	if sess.ReceiverRateKey != "" {
		s.releaseIP(sess.ReceiverRateKey)
		sess.ReceiverRateKey = ""
	}
	sess.receiverTokenSet = false
	sess.receiverTokenHash = [32]byte{}
	sess.ReceiverBlob = nil
	if sess.State != "waiting" {
		s.waiting++
	}
	sess.State = "waiting"
	sess.Epoch++
	sess.Challenge = challenge
	sess.PairedAt = time.Time{}
	sess.signals = map[string][]SignalEnvelope{}
	sess.maxSeq = map[string]uint64{}
	wakeWaiters(sess)
	return nil
}

func (s *Server) root(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "fsend server is up and running\n")
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) { s.readiness(w, r) }

func (s *Server) liveness(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, HealthResponse{Status: "ok"})
}

func (s *Server) readiness(w http.ResponseWriter, _ *http.Request) {
	status, code := "ok", http.StatusOK
	if h, ok := s.relayAllocator.(interface{ Healthy() bool }); ok && !h.Healthy() {
		status, code = "degraded", http.StatusServiceUnavailable
	}
	writeJSON(w, code, HealthResponse{Status: status})
}

func newChallenge() (string, error) {
	b, err := protocol.Random32()
	if err != nil {
		return "", err
	}
	return protocol.Hex(b), nil
}

func newRoleToken() (string, [32]byte, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", [32]byte{}, fmt.Errorf("server: role token entropy: %w", err)
	}
	return hex.EncodeToString(raw[:]), sha256.Sum256(raw[:]), nil
}

func tokenHash(token string) ([32]byte, bool) {
	if len(token) != 64 || token != strings.ToLower(token) {
		return [32]byte{}, false
	}
	raw, err := hex.DecodeString(token)
	if err != nil || len(raw) != 32 {
		return [32]byte{}, false
	}
	return sha256.Sum256(raw), true
}

func tokenHashEqual(want [32]byte, set bool, token string) bool {
	if !set {
		return false
	}
	got, ok := tokenHash(token)
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare(want[:], got[:]) == 1
}

func (s *Server) createSession(w http.ResponseWriter, r *http.Request) {
	if !s.clientAllowed(w, r) {
		return
	}
	var body CreateSessionRequest
	if err := decodeJSON(w, r, &body); err != nil {
		writeDecodeError(w, err)
		return
	}
	slot, err := protocol.ParseSlot(body.Slot)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "missing or malformed slot")
		return
	}
	pk, err := protocol.ParsePublicKey(body.SenderPublicKey)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "missing or malformed sender_public_key")
		return
	}
	wantSlot, err := protocol.SlotForPublicKey(pk)
	if err != nil || protocol.Hex(wantSlot) != body.Slot {
		writeJSONError(w, http.StatusBadRequest, "slot does not match sender_public_key")
		return
	}
	nonce, err := protocol.ParseNonce(body.SenderNonce)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "missing or malformed sender_nonce")
		return
	}
	signaling, err := protocol.DecodeBlob(body.SenderSignaling)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "malformed sender_signaling")
		return
	}
	if len(signaling) > maxSignalingBlobBytes {
		writeJSONErrorCode(w, http.StatusRequestEntityTooLarge, ErrCodeBodyTooLarge, "sender_signaling too large")
		return
	}
	sig, err := protocol.ParseSignature(body.Signature)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "malformed signature")
		return
	}
	input, err := protocol.CreateInput(slot, nonce, signaling)
	if err != nil {
		writeJSONErrorCode(w, http.StatusBadRequest, ErrCodeBadRequest, "invalid create input")
		return
	}
	clientIP := s.clientIP(r)
	rateKey := rateLimitKey(clientIP)
	now := time.Now()
	if !s.allowNewSessionRate(clientIP, now) {
		s.met.rejRate.Add(1)
		writeJSONErrorCode(w, http.StatusTooManyRequests, ErrCodeRateLimited, "rate limit hit")
		return
	}
	if !protocol.Verify(pk, input, sig) {
		writeJSONErrorCode(w, http.StatusForbidden, ErrCodeInvalidSig, "invalid signature")
		return
	}
	sid := ulid.MustNew(ulid.Now(), rand.Reader).String()
	challenge, err := newChallenge()
	if err != nil {
		s.cfg.Logger.Error("session create: challenge", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	senderToken, senderHash, err := newRoleToken()
	if err != nil {
		s.cfg.Logger.Error("session create: role token", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}

	s.mu.Lock()
	if s.cfg.MaxSessionsPerIP > 0 && s.ipCounts[rateKey] >= s.cfg.MaxSessionsPerIP {
		s.mu.Unlock()
		s.met.rejConcurrency.Add(1)
		writeJSONErrorCode(w, http.StatusTooManyRequests, ErrCodeRateLimited, "too many concurrent sessions for this IP")
		return
	}
	if s.cfg.MaxWaitingSessions > 0 && s.waitingCountLocked() >= s.cfg.MaxWaitingSessions {
		s.mu.Unlock()
		s.met.rejRate.Add(1)
		writeJSONErrorCode(w, http.StatusTooManyRequests, ErrCodeRateLimited, "waiting session limit reached")
		return
	}
	if _, taken := s.bySlot[body.Slot]; taken {
		s.mu.Unlock()
		writeJSONErrorCode(w, http.StatusConflict, ErrCodeSlotTaken, "slot already in use")
		return
	}
	sess := &session{
		ID:            sid,
		Slot:          body.Slot,
		PublicKey:     pk,
		SenderRateKey: rateKey,
		SenderBlob: SenderBlob{
			Slot:            body.Slot,
			SenderNonce:     body.SenderNonce,
			SenderSignaling: body.SenderSignaling,
			Signature:       body.Signature,
		},
		senderTokenHash: senderHash,
		State:           "waiting",
		Epoch:           1,
		Challenge:       challenge,
		CreatedAt:       now,
		LastSeen:        now,
		signals:         map[string][]SignalEnvelope{},
		maxSeq:          map[string]uint64{},
		waiters:         make(chan struct{}),
	}
	s.bySlot[sess.Slot] = sess
	s.byID[sid] = sess
	s.waiting++
	s.ipCounts[rateKey]++
	s.mu.Unlock()
	s.met.sessionsCreated.Add(1)

	writeJSON(w, http.StatusOK, CreateSessionResponse{
		SessionID:               sid,
		SenderToken:             senderToken,
		TTLSeconds:              int(s.cfg.UnpairedTTL.Seconds()),
		ServerVersion:           s.cfg.ServerVersion,
		RelayAddr:               s.stunAddrFor(r),
		RelayForwardingDisabled: s.relayForwardingDisabled(),
	})
}

func (s *Server) waitingCountLocked() int {
	return s.waiting
}

func (s *Server) joinChallenge(w http.ResponseWriter, r *http.Request) {
	if !s.clientAllowed(w, r) {
		return
	}
	var body JoinChallengeRequest
	if err := decodeJSON(w, r, &body); err != nil {
		writeDecodeError(w, err)
		return
	}
	slot, err := protocol.ParseSlot(body.Slot)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "missing or malformed slot")
		return
	}
	slotHex := hex.EncodeToString(slot)
	clientIP := s.clientIP(r)
	s.mu.Lock()
	if !s.allowJoin(clientIP, time.Now()) {
		s.mu.Unlock()
		s.met.rejRate.Add(1)
		writeJSONErrorCode(w, http.StatusTooManyRequests, ErrCodeRateLimited, "rate limit hit")
		return
	}
	sess, ok := s.bySlot[slotHex]
	if !ok || sess.State != "waiting" {
		s.mu.Unlock()
		writeJSONErrorCode(w, http.StatusNotFound, ErrCodeCodeNotFound, "code not found")
		return
	}
	resp := JoinChallengeResponse{SessionID: sess.ID, Challenge: sess.Challenge, Epoch: sess.Epoch}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) joinSession(w http.ResponseWriter, r *http.Request) {
	if !s.clientAllowed(w, r) {
		return
	}
	var body JoinSessionRequest
	if err := decodeJSON(w, r, &body); err != nil {
		writeDecodeError(w, err)
		return
	}
	slot, err := protocol.ParseSlot(body.Slot)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "missing or malformed slot")
		return
	}
	challenge, err := protocol.ParseNonce(body.Challenge)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "missing or malformed challenge")
		return
	}
	nonce, err := protocol.ParseNonce(body.ReceiverNonce)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "missing or malformed receiver_nonce")
		return
	}
	signaling, err := protocol.DecodeBlob(body.ReceiverSignaling)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "malformed receiver_signaling")
		return
	}
	if len(signaling) > maxSignalingBlobBytes {
		writeJSONErrorCode(w, http.StatusRequestEntityTooLarge, ErrCodeBodyTooLarge, "receiver_signaling too large")
		return
	}
	sig, err := protocol.ParseSignature(body.Signature)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "malformed signature")
		return
	}
	if !ValidSessionID(body.SessionID) {
		writeJSONErrorCode(w, http.StatusBadRequest, ErrCodeBadRequest, "malformed session_id")
		return
	}
	input, err := protocol.JoinInput(slot, body.SessionID, body.Epoch, challenge, nonce, signaling)
	if err != nil {
		writeJSONErrorCode(w, http.StatusBadRequest, ErrCodeBadRequest, "invalid join input")
		return
	}
	slotHex := hex.EncodeToString(slot)
	clientIP := s.clientIP(r)
	rateKey := rateLimitKey(clientIP)
	if !s.allowJoinRate(clientIP, time.Now()) {
		s.met.rejRate.Add(1)
		writeJSONErrorCode(w, http.StatusTooManyRequests, ErrCodeRateLimited, "rate limit hit")
		return
	}
	// The session holds the public key; look it up before verifying so the
	// ML-DSA-87 check stays outside the global lock.
	s.mu.Lock()
	sess, ok := s.byID[body.SessionID]
	if !ok || sess.Slot != slotHex {
		s.mu.Unlock()
		writeJSONErrorCode(w, http.StatusNotFound, ErrCodeCodeNotFound, "session not found")
		return
	}
	publicKey := sess.PublicKey
	s.mu.Unlock()
	if !protocol.Verify(publicKey, input, sig) {
		writeJSONErrorCode(w, http.StatusForbidden, ErrCodeInvalidSig, "invalid signature")
		return
	}

	receiverToken, receiverHash, err := newRoleToken()
	if err != nil {
		s.cfg.Logger.Error("session join: role token", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}

	s.mu.Lock()
	sess, ok = s.byID[body.SessionID]
	if !ok || sess.Slot != slotHex {
		s.mu.Unlock()
		writeJSONErrorCode(w, http.StatusNotFound, ErrCodeCodeNotFound, "session not found")
		return
	}
	if sess.State != "waiting" || sess.Epoch != body.Epoch || sess.Challenge != body.Challenge {
		s.mu.Unlock()
		writeJSONErrorCode(w, http.StatusConflict, ErrCodeNotJoinable, "session is not joinable")
		return
	}
	if s.cfg.MaxSessionsPerIP > 0 && s.ipCounts[rateKey] >= s.cfg.MaxSessionsPerIP {
		s.mu.Unlock()
		s.met.rejConcurrency.Add(1)
		writeJSONErrorCode(w, http.StatusTooManyRequests, ErrCodeRateLimited, "too many concurrent sessions for this IP")
		return
	}
	blob := &ReceiverBlob{
		Slot:              body.Slot,
		SessionID:         body.SessionID,
		Epoch:             body.Epoch,
		Challenge:         body.Challenge,
		ReceiverNonce:     body.ReceiverNonce,
		ReceiverSignaling: body.ReceiverSignaling,
		Signature:         body.Signature,
	}
	sess.ReceiverRateKey = rateKey
	sess.receiverTokenHash = receiverHash
	sess.receiverTokenSet = true
	sess.ReceiverBlob = blob
	if sess.State == "waiting" && s.waiting > 0 {
		s.waiting--
	}
	sess.State = "paired_unconfirmed"
	sess.PairedAt = time.Now()
	s.ipCounts[rateKey]++
	s.met.sessionsPaired.Add(1)
	wakeWaiters(sess)
	resp := JoinSessionResponse{
		SessionID:               sess.ID,
		Epoch:                   sess.Epoch,
		Challenge:               sess.Challenge,
		SenderBlob:              sess.SenderBlob,
		ReceiverToken:           receiverToken,
		RelayAddr:               s.stunAddrFor(r),
		RelayForwardingDisabled: s.relayForwardingDisabled(),
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, resp)
}

// ValidSessionID reports whether id is a canonical 26-character ULID.
func ValidSessionID(id string) bool {
	if len(id) != maxSessionIDBytes {
		return false
	}
	u, err := ulid.ParseStrict(id)
	return err == nil && u.String() == id
}

func (s *Server) waitSession(w http.ResponseWriter, r *http.Request) {
	if !s.clientAllowed(w, r) {
		return
	}
	id := r.PathValue("id")
	tok := bearerToken(r)
	s.mu.Lock()
	sess, ok := s.byID[id]
	if !ok {
		s.mu.Unlock()
		writeJSONErrorCode(w, http.StatusNotFound, ErrCodeSessionNotFound, "session not found")
		return
	}
	side, authed := s.sideForToken(sess, tok)
	if !authed {
		s.mu.Unlock()
		writeJSONErrorCode(w, http.StatusUnauthorized, ErrCodeInvalidToken, "missing or invalid role token")
		return
	}
	if side != "sender" {
		s.mu.Unlock()
		writeJSONErrorCode(w, http.StatusForbidden, ErrCodeRoleForbidden, "sender token required")
		return
	}
	sess.LastSeen = time.Now()
	if resp, done := waitResponseLocked(sess); done {
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, resp)
		return
	}
	waiters := sess.waiters
	timeout := s.cfg.LongPollTimeout
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	select {
	case <-ctx.Done():
		writeJSON(w, http.StatusOK, WaitResponse{State: "waiting"})
	case <-s.stopping:
		writeJSON(w, http.StatusOK, WaitResponse{State: "waiting"})
	case <-waiters:
		s.mu.Lock()
		final, ok := s.byID[id]
		if !ok {
			s.mu.Unlock()
			writeJSONErrorCode(w, http.StatusNotFound, ErrCodeSessionNotFound, "session expired")
			return
		}
		resp, done := waitResponseLocked(final)
		s.mu.Unlock()
		if !done {
			resp = WaitResponse{State: "waiting"}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func waitResponseLocked(sess *session) (WaitResponse, bool) {
	if (sess.State == "paired_unconfirmed" || sess.State == "confirmed") && sess.ReceiverBlob != nil {
		blob := *sess.ReceiverBlob
		return WaitResponse{
			State:        "paired",
			Epoch:        sess.Epoch,
			Challenge:    sess.Challenge,
			ReceiverBlob: &blob,
		}, true
	}
	return WaitResponse{State: "waiting"}, false
}

func (s *Server) confirmSession(w http.ResponseWriter, r *http.Request) {
	if !s.clientAllowed(w, r) {
		return
	}
	id := r.PathValue("id")
	var body ConfirmRequest
	if err := decodeJSON(w, r, &body); err != nil {
		writeDecodeError(w, err)
		return
	}
	tok := bearerToken(r)
	s.mu.Lock()
	sess, ok := s.byID[id]
	if !ok {
		s.mu.Unlock()
		writeJSONErrorCode(w, http.StatusNotFound, ErrCodeSessionNotFound, "session not found")
		return
	}
	side, authed := s.sideForToken(sess, tok)
	if !authed {
		s.mu.Unlock()
		writeJSONErrorCode(w, http.StatusUnauthorized, ErrCodeInvalidToken, "missing or invalid role token")
		return
	}
	if side != "sender" {
		s.mu.Unlock()
		writeJSONErrorCode(w, http.StatusForbidden, ErrCodeRoleForbidden, "sender token required")
		return
	}
	if sess.State != "paired_unconfirmed" || sess.Epoch != body.Epoch {
		s.mu.Unlock()
		writeJSONErrorCode(w, http.StatusConflict, ErrCodeNotConfirmable, "session is not confirmable at this epoch")
		return
	}
	sess.State = "confirmed"
	sess.ConfirmedAt = time.Now()
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) releaseSession(w http.ResponseWriter, r *http.Request) {
	if !s.clientAllowed(w, r) {
		return
	}
	id := r.PathValue("id")
	var body ReleaseRequest
	if err := decodeJSON(w, r, &body); err != nil {
		writeDecodeError(w, err)
		return
	}
	tok := bearerToken(r)
	s.mu.Lock()
	sess, ok := s.byID[id]
	if !ok {
		s.mu.Unlock()
		writeJSONErrorCode(w, http.StatusNotFound, ErrCodeSessionNotFound, "session not found")
		return
	}
	if _, authed := s.sideForToken(sess, tok); !authed {
		s.mu.Unlock()
		writeJSONErrorCode(w, http.StatusUnauthorized, ErrCodeInvalidToken, "missing or invalid role token")
		return
	}
	if sess.State != "paired_unconfirmed" || sess.Epoch != body.Epoch {
		s.mu.Unlock()
		writeJSONErrorCode(w, http.StatusConflict, ErrCodeNotReleasable, "session is not releasable at this epoch")
		return
	}
	if err := s.requeueLocked(sess); err != nil {
		if errors.Is(err, errWaitingSessionLimit) {
			s.removeSessionLocked(sess)
			s.mu.Unlock()
			s.met.rejRate.Add(1)
			writeJSONErrorCode(w, http.StatusTooManyRequests, ErrCodeRateLimited, "waiting session limit reached")
			return
		}
		s.mu.Unlock()
		s.cfg.Logger.Error("session release failed", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteSession(w http.ResponseWriter, r *http.Request) {
	if !s.clientAllowed(w, r) {
		return
	}
	id := r.PathValue("id")
	tok := bearerToken(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.byID[id]
	if !ok {
		writeJSONErrorCode(w, http.StatusNotFound, ErrCodeSessionNotFound, "session not found")
		return
	}
	side, authed := s.sideForToken(sess, tok)
	if !authed {
		writeJSONErrorCode(w, http.StatusUnauthorized, ErrCodeInvalidToken, "missing or invalid role token")
		return
	}
	if side != "sender" {
		writeJSONErrorCode(w, http.StatusForbidden, ErrCodeRoleForbidden, "sender token required")
		return
	}
	s.removeSessionLocked(sess)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) pushSignal(w http.ResponseWriter, r *http.Request) {
	if !s.clientAllowed(w, r) {
		return
	}
	id := r.PathValue("id")
	var env SignalEnvelope
	if err := decodeJSON(w, r, &env); err != nil {
		writeDecodeError(w, err)
		return
	}
	if env.SessionID != id {
		writeJSONErrorCode(w, http.StatusBadRequest, ErrCodeBadRequest, "session_id mismatch")
		return
	}
	if env.Epoch == 0 || env.Seq == 0 || env.Kind == "" || len(env.Kind) > maxSignalKindBytes {
		writeJSONErrorCode(w, http.StatusBadRequest, ErrCodeBadRequest, "malformed signal envelope")
		return
	}
	if env.Role != "sender" && env.Role != "receiver" {
		writeJSONErrorCode(w, http.StatusBadRequest, ErrCodeBadRequest, "malformed role")
		return
	}
	if !ValidSessionID(env.SessionID) {
		writeJSONErrorCode(w, http.StatusBadRequest, ErrCodeBadRequest, "malformed session_id")
		return
	}
	slot, err := protocol.ParseSlot(env.Slot)
	if err != nil {
		writeJSONErrorCode(w, http.StatusBadRequest, ErrCodeBadRequest, "malformed slot")
		return
	}
	body, err := protocol.DecodeBlob(env.Body)
	if err != nil {
		writeJSONErrorCode(w, http.StatusBadRequest, ErrCodeBadRequest, "malformed body")
		return
	}
	if len(body) > maxSignalingBlobBytes {
		writeJSONErrorCode(w, http.StatusRequestEntityTooLarge, ErrCodeBodyTooLarge, "signal body too large")
		return
	}
	sig, err := protocol.ParseSignature(env.Signature)
	if err != nil {
		writeJSONErrorCode(w, http.StatusBadRequest, ErrCodeBadRequest, "malformed signature")
		return
	}
	input, err := protocol.SignalInput(slot, env.SessionID, env.Epoch, env.Role, env.Seq, env.Kind, body)
	if err != nil {
		writeJSONErrorCode(w, http.StatusBadRequest, ErrCodeBadRequest, "malformed signal input")
		return
	}
	tok := bearerToken(r)

	// Authenticate and check current session state without holding the
	// global lock during ML-DSA-87 verification. The session owns the
	// public key; the envelope carries only the slot hash.
	s.mu.Lock()
	sess, ok := s.byID[id]
	if !ok {
		s.mu.Unlock()
		writeJSONErrorCode(w, http.StatusNotFound, ErrCodeSessionNotFound, "session not found")
		return
	}
	side, authed := s.sideForToken(sess, tok)
	if !authed {
		s.mu.Unlock()
		writeJSONErrorCode(w, http.StatusUnauthorized, ErrCodeInvalidToken, "missing or invalid role token")
		return
	}
	if side != env.Role {
		s.mu.Unlock()
		writeJSONErrorCode(w, http.StatusForbidden, ErrCodeRoleForbidden, "token role mismatch")
		return
	}
	if sess.Slot != env.Slot || sess.Epoch != env.Epoch ||
		(sess.State != "paired_unconfirmed" && sess.State != "confirmed") {
		s.mu.Unlock()
		writeJSONErrorCode(w, http.StatusConflict, ErrCodeSignalConflict, "signal epoch or state mismatch")
		return
	}
	publicKey := sess.PublicKey
	s.mu.Unlock()

	if !protocol.Verify(publicKey, input, sig) {
		writeJSONErrorCode(w, http.StatusForbidden, ErrCodeInvalidSig, "invalid signature")
		return
	}

	// Re-check state after verification (a release/requeue may have raced)
	// before mutating the session under the lock.
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok = s.byID[id]
	if !ok {
		writeJSONErrorCode(w, http.StatusNotFound, ErrCodeSessionNotFound, "session not found")
		return
	}
	side, authed = s.sideForToken(sess, tok)
	if !authed {
		writeJSONErrorCode(w, http.StatusUnauthorized, ErrCodeInvalidToken, "missing or invalid role token")
		return
	}
	if side != env.Role {
		writeJSONErrorCode(w, http.StatusForbidden, ErrCodeRoleForbidden, "token role mismatch")
		return
	}
	if sess.Slot != env.Slot || sess.Epoch != env.Epoch ||
		(sess.State != "paired_unconfirmed" && sess.State != "confirmed") {
		writeJSONErrorCode(w, http.StatusConflict, ErrCodeSignalConflict, "signal epoch or state mismatch")
		return
	}
	if maxSeq := sess.maxSeq[env.Role]; env.Seq > maxSeq {
		if len(sess.signals[env.Role]) >= maxSignalEnvelopesPerRolePerEpoch {
			writeJSONErrorCode(w, http.StatusRequestEntityTooLarge, ErrCodeBodyTooLarge, "signal envelope limit reached")
			return
		}
		sess.signals[env.Role] = append(sess.signals[env.Role], env)
		sess.maxSeq[env.Role] = env.Seq
		w.WriteHeader(http.StatusNoContent)
		return
	}
	for _, existing := range sess.signals[env.Role] {
		if existing.Seq == env.Seq {
			if existing == env {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			writeJSONErrorCode(w, http.StatusConflict, ErrCodeSignalConflict, "signal sequence conflict")
			return
		}
	}
	writeJSONErrorCode(w, http.StatusConflict, ErrCodeSignalConflict, "stale signal sequence")
}

func (s *Server) pullSignals(w http.ResponseWriter, r *http.Request) {
	if !s.clientAllowed(w, r) {
		return
	}
	id := r.PathValue("id")
	var after uint64
	if v := r.URL.Query().Get("after_seq"); v != "" {
		if n, err := strconv.ParseUint(v, 10, 64); err == nil {
			after = n
		}
	}
	tok := bearerToken(r)
	s.mu.Lock()
	sess, ok := s.byID[id]
	if !ok {
		s.mu.Unlock()
		writeJSONErrorCode(w, http.StatusNotFound, ErrCodeSessionNotFound, "session not found")
		return
	}
	side, authed := s.sideForToken(sess, tok)
	if !authed {
		s.mu.Unlock()
		writeJSONErrorCode(w, http.StatusUnauthorized, ErrCodeInvalidToken, "missing or invalid role token")
		return
	}
	other := "receiver"
	if side == "receiver" {
		other = "sender"
	}
	envelopes := make([]SignalEnvelope, 0)
	for _, env := range sess.signals[other] {
		if env.Seq > after {
			envelopes = append(envelopes, env)
		}
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, SignalPullResponse{Envelopes: envelopes})
}

// v6SiteFactor scales the per-minute budget for an IPv6 /48.
const v6SiteFactor = 4

func (s *Server) allowNewSessionRate(ip string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.allowNewSession(ip, now)
}

func (s *Server) allowJoinRate(ip string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.allowJoin(ip, now)
}

func (s *Server) allowNewSession(ip string, now time.Time) bool {
	limit := s.cfg.MaxNewSessionsPerMin
	if limit <= 0 {
		return true
	}
	if !s.bucket(rateLimitKey(ip)).allow(now, limit, time.Minute) {
		return false
	}
	if site := v6SiteKey(ip); site != "" {
		return s.bucket(site).allow(now, limit*v6SiteFactor, time.Minute)
	}
	return true
}

func (s *Server) allowJoin(ip string, now time.Time) bool {
	if s.cfg.MaxJoinsPerMin > 0 {
		if !s.bucket("join:global").allow(now, s.cfg.MaxJoinsPerMin, time.Minute) {
			return false
		}
	}
	limit := s.cfg.MaxJoinsPerIPPerMin
	if limit <= 0 {
		return true
	}
	key := rateLimitKey(ip)
	if !s.bucket("join:"+key).allow(now, limit, time.Minute) {
		return false
	}
	if site := v6SiteKey(ip); site != "" {
		return s.bucket("join:"+site).allow(now, limit*v6SiteFactor, time.Minute)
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

func v6SiteKey(ip string) string {
	parsed := net.ParseIP(ip)
	if parsed == nil || parsed.To4() != nil {
		return ""
	}
	return parsed.Mask(net.CIDRMask(48, 128)).String() + "/48"
}

func (s *Server) releaseIP(key string) {
	if key == "" {
		return
	}
	s.ipCounts[key]--
	if s.ipCounts[key] <= 0 {
		delete(s.ipCounts, key)
	}
}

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

// sideForToken identifies which peer a bearer token belongs to. The caller
// must hold s.mu.
func (s *Server) sideForToken(sess *session, tok string) (string, bool) {
	if tok == "" {
		return "", false
	}
	if tokenHashEqual(sess.senderTokenHash, true, tok) {
		return "sender", true
	}
	if tokenHashEqual(sess.receiverTokenHash, sess.receiverTokenSet, tok) {
		return "receiver", true
	}
	return "", false
}

func (s *Server) clientIP(r *http.Request) string {
	direct := r.RemoteAddr
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		direct = host
	}
	if len(s.cfg.TrustedProxies) == 0 || !s.trustedProxy(direct) {
		return direct
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		addr, ok := parseHop(hops[i])
		if !ok {
			return direct
		}
		if !s.trustedProxy(addr.String()) {
			return addr.String()
		}
	}
	return direct
}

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

func writeJSONErrorCode(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, ErrorResponse{Error: msg, Code: code})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes))
	if err != nil {
		return err
	}
	return json.Unmarshal(body, v)
}

func writeDecodeError(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeJSONErrorCode(w, http.StatusRequestEntityTooLarge, ErrCodeBodyTooLarge, "request body too large")
		return
	}
	writeJSONErrorCode(w, http.StatusBadRequest, ErrCodeBadRequest, "bad json")
}

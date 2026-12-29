// Package signaling is the client-side counterpart to internal/server.
//
// It speaks the same JSON HTTP API and exposes a tiny Go API to the rest
// of fsend so the CLI's send and receive flows don't need to know about
// URL paths, JSON shapes, or long-poll mechanics.
//
// The share code never leaves the client: it is the PAKE secret, and a
// pairing server that learned it could MITM the transfer. Every server
// round-trip identifies the session by the code's argon2id slot
// (internal/code.Slot) — in URLs, bodies, everywhere.
package signaling

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/server"
	"github.com/polius/fsend/internal/syserr"
	"github.com/polius/fsend/internal/wire"
)

// DefaultRequestTimeout is the http.Client ceiling applied to every
// request. Must stay comfortably above the server's LongPollTimeout
// (25s) so /wait long-polls complete via a server-side 204 rather than
// a client-side transport timeout that wastes the round-trip.
const DefaultRequestTimeout = 40 * time.Second

// connectTimeout bounds the TCP connect and the TLS handshake separately
// from the long-poll ceiling above: an unreachable server should fail in
// seconds, not after DefaultRequestTimeout.
const connectTimeout = 5 * time.Second

// Client talks to a fsend signaling endpoint.
type Client struct {
	baseURL  string
	hc       *http.Client
	version  string
	password string // optional: self-hosted server's shared secret
	browser  bool   // client runs in a browser and uses WebRTC transport

	// pinned maps a created code to its slot, so a sender's /wait polls
	// keep hitting the same slot across a UTC day boundary. senderTok holds
	// the role token /wait must present.
	pinMu     sync.Mutex
	pinned    map[string]string
	senderTok map[string]string

	// skew is the server's clock minus ours, from the Date header of the
	// latest response; skewKnown says whether any response carried one.
	clockMu   sync.Mutex
	skew      time.Duration
	skewKnown bool
	clock     func() time.Time // this device's clock; tests skew it
}

// ClockTolerance is how far this device's clock may drift from the
// server's before slots are derived from the server's time instead. Below
// it the two agree on the UTC day except within minutes of midnight, which
// code.EpochsFor already covers.
const ClockTolerance = 5 * time.Minute

// ClockSkew returns how far this device's clock is behind the server's
// (negative: ahead), as of the latest response; ok is false before any
// response carried a Date header.
func (c *Client) ClockSkew() (skew time.Duration, ok bool) {
	c.clockMu.Lock()
	defer c.clockMu.Unlock()
	return c.skew, c.skewKnown
}

// recordDate notes the server's clock from a response's Date header.
func (c *Client) recordDate(h http.Header) {
	if d, ok := ServerSkew(h, c.clock()); ok {
		c.clockMu.Lock()
		c.skew, c.skewKnown = d, true
		c.clockMu.Unlock()
	}
}

// ServerSkew returns the server's clock (from h's Date header) minus now,
// rounded to the second the header carries.
func ServerSkew(h http.Header, now time.Time) (time.Duration, bool) {
	t, err := http.ParseTime(h.Get("Date"))
	if err != nil {
		return 0, false
	}
	return t.Sub(now).Round(time.Second), true
}

// now is the clock slots are derived from: this device's, unless it is
// more than ClockTolerance away from the server's. A device with a wrong
// clock (a dual-boot machine, a board with no clock battery) would
// otherwise salt its slot with a different UTC day than its peer and find
// no sender.
func (c *Client) now() time.Time {
	if d, ok := c.ClockSkew(); ok && (d > ClockTolerance || d < -ClockTolerance) {
		return c.clock().Add(d)
	}
	return c.clock()
}

// slotFor returns the slot pinned at Create, or the current one.
func (c *Client) slotFor(codeStr string) string {
	c.pinMu.Lock()
	defer c.pinMu.Unlock()
	if s, ok := c.pinned[codeStr]; ok {
		return s
	}
	return code.SlotAt(codeStr, code.Epoch(c.now()))
}

// New builds a client for the given http(s) base URL.
//
// `https://fsend.alzina.dev` and `http://localhost:8080` are both valid. The
// scheme is preserved as-is — callers control TLS via the URL.
func New(baseURL, clientVersion string) *Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	// Browsers (GOOS=js) perform HTTP through fetch(); a non-nil DialContext
	// makes net/http bypass that transport. Leave the browser defaults alone.
	if runtime.GOOS != "js" {
		tr.DialContext = (&net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}).DialContext
		tr.TLSHandshakeTimeout = connectTimeout
	}
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		hc:      &http.Client{Timeout: DefaultRequestTimeout, Transport: tr},
		version: clientVersion,
		clock:   time.Now,
	}
}

// WithBrowser marks this client as a browser client so the server tells its
// peer that WebRTC DataChannel transport is available.
func (c *Client) WithBrowser() *Client {
	c.browser = true
	return c
}

// WithPassword attaches a shared-secret server password that the client
// presents in the X-Fsend-Auth header on every request. Empty disables
// the header. Returns c so the call composes with New.
func (c *Client) WithPassword(pw string) *Client {
	c.password = pw
	return c
}

// ServerHost returns the host (no port) of the signaling base URL, or ""
// if the URL can't be parsed. Callers use it to decide whether a relay
// address handed out by the server is peer-to-peer-safe: a relay on the
// same host as the server is the operator's own, so loopback/private
// relay addresses are expected and allowed there.
func (c *Client) ServerHost() string {
	u, err := url.Parse(c.baseURL)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// CreateResult is Create's return value: the server's session metadata
// plus the client-owned code. The server never returns (or sees) the
// code — only its argon2id slot — so it lives here, not in
// server.CreateSessionResponse.
type CreateResult struct {
	server.CreateSessionResponse
	Code string
}

// createAttempts bounds how many fresh codes Create tries when the
// server reports the slot taken (409). With ~2^45 codes an honest
// collision is effectively impossible, so one retry round-trip is
// already generous insurance.
const createAttempts = 3

// Create registers a new session, keyed server-side by the argon2id
// slot of the code — the raw code is never sent.
//
// codeStr is the code the caller has already shown the user (e.g., the
// LAN-phase code); a slot collision then surfaces as
// fserrors.ErrCodeAlreadyClaimed, because silently switching to a code
// the user never saw would strand the receiver. When codeStr is empty,
// Create generates the code itself and owns it — a 409 just means
// regenerate and retry. Callers read the final code from the result.
func (c *Client) Create(ctx context.Context, codeStr string) (*CreateResult, error) {
	generated := codeStr == ""
	for attempt := 1; ; attempt++ {
		if generated {
			var err error
			codeStr, err = code.Generate()
			if err != nil {
				return nil, fmt.Errorf("generating code: %w", err)
			}
		}
		var out server.CreateSessionResponse
		slot := c.slotFor(codeStr)
		err := c.do(ctx, http.MethodPost, "/v1/session",
			server.CreateSessionRequest{ClientVersion: c.version, Slot: slot, Browser: c.browser}, &out, nil)
		if err == nil && slot != c.slotFor(codeStr) {
			// That response showed our clock is on a different UTC day
			// than the server's: receivers will look for the server's day.
			// Move the session there.
			_ = c.Delete(ctx, out.SessionID, out.RoleToken)
			slot = c.slotFor(codeStr)
			out = server.CreateSessionResponse{}
			err = c.do(ctx, http.MethodPost, "/v1/session",
				server.CreateSessionRequest{ClientVersion: c.version, Slot: slot, Browser: c.browser}, &out, nil)
		}
		if err == nil {
			c.pinMu.Lock()
			if c.pinned == nil {
				c.pinned = map[string]string{}
				c.senderTok = map[string]string{}
			}
			c.pinned[codeStr] = slot
			c.senderTok[codeStr] = out.RoleToken
			c.pinMu.Unlock()
			return &CreateResult{CreateSessionResponse: out, Code: codeStr}, nil
		}
		if generated && errors.Is(err, fserrors.ErrCodeAlreadyClaimed) && attempt < createAttempts {
			continue
		}
		return nil, err
	}
}

// Join attempts to pair as a receiver, returning the sender's reflected
// address and ICE credentials. The session is addressed by the code's
// slot; the code itself stays on this machine. Near a UTC day boundary
// the sender may have used the neighbouring epoch, so a not-found there
// retries with it. A not-found that reveals this device's clock is off
// retries with the server's day, and otherwise comes back as a
// *ClockSkewError so the user hears about the clock.
func (c *Client) Join(ctx context.Context, codeStr string) (*server.JoinSessionResponse, error) {
	var out server.JoinSessionResponse
	var err error
	tried := map[int64]bool{}
	for range 2 {
		for _, epoch := range code.EpochsFor(c.now()) {
			if tried[epoch] {
				continue
			}
			tried[epoch] = true
			out = server.JoinSessionResponse{}
			err = c.joinSlot(ctx, code.SlotAt(codeStr, epoch), &out)
			if !errors.Is(err, fserrors.ErrCodeNotFound) {
				return &out, err
			}
		}
	}
	if d, ok := c.ClockSkew(); ok && (d > ClockTolerance || d < -ClockTolerance) {
		err = &ClockSkewError{Skew: d, Err: err}
	}
	return &out, err
}

// joinSlot joins one slot. The request carries a fresh nonce, so when the
// response is lost in transit (the server paired us, but we never heard)
// the single retry gets the same answer instead of 409 "already claimed".
func (c *Client) joinSlot(ctx context.Context, slot string, out *server.JoinSessionResponse) error {
	var n [16]byte
	if _, err := rand.Read(n[:]); err != nil {
		return fmt.Errorf("join nonce: %w", err)
	}
	req := server.JoinSessionRequest{ClientVersion: c.version, Browser: c.browser, Nonce: hex.EncodeToString(n[:])}
	err := c.do(ctx, http.MethodPost, "/v1/session/"+slot+"/join", req, out, nil)
	if mayHaveArrived(err) && ctx.Err() == nil {
		*out = server.JoinSessionResponse{}
		err = c.do(ctx, http.MethodPost, "/v1/session/"+slot+"/join", req, out, nil)
	}
	return err
}

// mayHaveArrived reports whether a failed request could still have reached
// the server: a transport failure after the connection was up, not a
// failed lookup or dial.
func mayHaveArrived(err error) bool {
	if !errors.Is(err, fserrors.ErrServerUnreachable) {
		return false
	}
	var dnsErr *net.DNSError
	var opErr *net.OpError
	if errors.As(err, &dnsErr) {
		return false
	}
	return !errors.As(err, &opErr) || opErr.Op != "dial"
}

// ClockSkewError is a not-found from a device whose clock is more than
// ClockTolerance off the server's. errors.Is still matches the wrapped
// error (fserrors.ErrCodeNotFound).
type ClockSkewError struct {
	Skew time.Duration // the server's clock minus this device's
	Err  error
}

func (e *ClockSkewError) Error() string { return e.Err.Error() + ": " + e.Detail() }
func (e *ClockSkewError) Unwrap() error { return e.Err }

// Detail says how far off this device's clock is, for the error's second
// line.
func (e *ClockSkewError) Detail() string { return ClockSkewDetail(e.Skew) }

// ClockSkewDetail describes a clock skew (the server's clock minus this
// device's) in words.
func ClockSkewDetail(skew time.Duration) string {
	return "This device's clock is " + ClockSkewPhrase(skew) + " the server's: set the correct date and time."
}

// ClockSkewPhrase is "30 h behind", "3 h 05 min behind" or "7 min ahead
// of", to precede "the server's".
func ClockSkewPhrase(skew time.Duration) string {
	if skew < 0 {
		return roughDuration(-skew) + " ahead of"
	}
	return roughDuration(skew) + " behind"
}

// roughDuration renders a clock skew at the precision that matters, in
// the form every duration on screen takes (uxlog.HumanDuration, which this
// package does not import): a space before the unit, the units min, h and
// d, and two-digit minutes after hours ("3 h 05 min").
func roughDuration(d time.Duration) string {
	d = d.Round(time.Minute) // the Date header carries whole seconds
	switch {
	case d >= 48*time.Hour:
		return strconv.Itoa(int(d/(24*time.Hour))) + " d"
	case d >= time.Hour:
		h, m := int(d/time.Hour), int(d%time.Hour/time.Minute)
		if m == 0 {
			return strconv.Itoa(h) + " h"
		}
		return fmt.Sprintf("%d h %02d min", h, m)
	}
	return strconv.Itoa(int(d/time.Minute)) + " min"
}

// Wait long-polls until a receiver pairs with this session. Addressed
// by slot, like Join (code.Slot memoizes, so the repeated polls don't
// re-pay the argon2id stretch).
//
// Returns (nil, nil) on timeout (HTTP 204) — caller should retry until
// the session TTL expires.
func (c *Client) Wait(ctx context.Context, codeStr string) (*server.WaitResponse, error) {
	var out server.WaitResponse
	c.pinMu.Lock()
	tok := c.senderTok[codeStr]
	c.pinMu.Unlock()
	err := c.do(ctx, http.MethodPost, "/v1/session/"+c.slotFor(codeStr)+"/wait",
		server.WaitRequest{}, &out, withAuth(tok).withNoContent())
	if errors.Is(err, errNoContent) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// PushCandidates uploads a batch of ICE candidates for this peer.
// roleToken is the bearer credential returned from Create/Join; it
// tells the server which side this caller is, independent of source IP.
func (c *Client) PushCandidates(ctx context.Context, sessionID, roleToken string, candidates []string) error {
	return c.do(ctx, http.MethodPost, "/v1/session/"+sessionID+"/candidates",
		server.CandidatesPushRequest{Candidates: candidates}, nil, withAuth(roleToken))
}

// PullCandidates fetches candidates the peer has pushed since the `since`
// index. Returns (nil, nil) if nothing new is available yet.
func (c *Client) PullCandidates(ctx context.Context, sessionID, roleToken string, since int) (*server.CandidatesPullResponse, error) {
	var out server.CandidatesPullResponse
	path := fmt.Sprintf("/v1/session/%s/candidates?since=%d", sessionID, since)
	err := c.do(ctx, http.MethodGet, path, nil, &out, withAuth(roleToken).withNoContent())
	if errors.Is(err, errNoContent) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// PushSignal sends one opaque WebRTC signaling message (SDP or ICE) for
// this session side. The server stores it for the peer to pull.
func (c *Client) PushSignal(ctx context.Context, sessionID, roleToken, payload string) error {
	return c.do(ctx, http.MethodPost, "/v1/session/"+sessionID+"/signal",
		server.SignalPushRequest{Payload: payload}, nil, withAuth(roleToken))
}

// PullSignal fetches peer signaling messages pushed after `since`.
func (c *Client) PullSignal(ctx context.Context, sessionID, roleToken string, since int) ([]string, int, error) {
	var out server.SignalPullResponse
	path := fmt.Sprintf("/v1/session/%s/signal?since=%d", sessionID, since)
	if err := c.do(ctx, http.MethodGet, path, nil, &out, withAuth(roleToken)); err != nil {
		return nil, since, err
	}
	return out.Messages, out.NextSince, nil
}

// Delete cleans up a session after a successful handshake. roleToken
// authenticates the caller as a party to the session — the server gates
// the delete on it so a third party who learns a session ID can't tear
// down someone else's session.
func (c *Client) Delete(ctx context.Context, sessionID, roleToken string) error {
	return c.do(ctx, http.MethodDelete, "/v1/session/"+sessionID, nil, nil, withAuth(roleToken))
}

// Consume ends a session whose code was used: the server keeps a short
// tombstone on the slot, so a late second receiver gets 409 (E003, "already
// claimed") instead of 404 (E002, "no sender"). Servers without tombstones
// treat it as a plain Delete.
func (c *Client) Consume(ctx context.Context, sessionID, roleToken string) error {
	return c.do(ctx, http.MethodDelete, "/v1/session/"+sessionID+"?consumed=1", nil, nil, withAuth(roleToken))
}

// AllocateRelay asks the server for a relay token for this session.
//
// roleToken is the bearer credential the caller obtained from Create or
// Join. The server uses it to confirm the caller is actually one of the
// session's peers before minting a relay token.
func (c *Client) AllocateRelay(ctx context.Context, sessionID, roleToken string) (*server.RelayAllocateResponse, error) {
	var out server.RelayAllocateResponse
	err := c.do(ctx, http.MethodPost, "/v1/relay/allocate",
		server.RelayAllocateRequest{SessionID: sessionID}, &out, withAuth(roleToken))
	return &out, err
}

// RelayWSEndpoint returns the URL and auth headers for the relay's TCP
// fallback (GET /v1/relay/ws), which the caller dials as a WebSocket.
func (c *Client) RelayWSEndpoint(sessionID, roleToken string) (string, http.Header) {
	h := http.Header{}
	h.Set("User-Agent", "fsend/"+c.version)
	h.Set("Authorization", "Bearer "+roleToken)
	if c.password != "" {
		h.Set(server.AuthHeader, c.password)
	}
	return c.baseURL + "/v1/relay/ws?session_id=" + url.QueryEscape(sessionID), h
}

// RelayStatus probes the pairing server for the current state of a
// relay allocation. Used after a relay-path drop to surface the real
// reason (e.g. cap_hit) instead of looping on retry forever. roleToken
// authenticates the caller as a party to the session.
//
// Network errors are treated as "unknown" — we don't want a probe
// failure to mask the underlying transfer failure the caller is
// already handling.
func (c *Client) RelayStatus(ctx context.Context, sessionID, roleToken string) (*server.RelayStatusResponse, error) {
	var out server.RelayStatusResponse
	path := "/v1/relay/status?session_id=" + sessionID
	if err := c.do(ctx, http.MethodGet, path, nil, &out, withAuth(roleToken)); err != nil {
		return nil, err
	}
	return &out, nil
}

// errNoContent is the sentinel `do` returns when the server replied 204
// AND the caller opted into noContentOK behavior. Callers translate it
// to a typed nil-response.
var errNoContent = errors.New("signaling: no content")

// doOption mutates the request behavior. Used to surface optional
// 204-handling and bearer-auth without growing the do() signature.
type doOption struct {
	noContentOK bool
	bearerToken string
}

func allowNoContent() *doOption { return &doOption{noContentOK: true} }

func withAuth(token string) *doOption { return &doOption{bearerToken: token} }

func (o *doOption) withNoContent() *doOption {
	if o == nil {
		return allowNoContent()
	}
	o.noContentOK = true
	return o
}

// do is the common path for "send JSON, expect JSON" round-trips.
//
// in/out may be nil. When out is set, the response body is decoded into
// it. Status-code mapping:
//
//   - 2xx with body → decode into out (if non-nil)
//   - 204           → returns errNoContent if opt.noContentOK, else nil
//   - 404           → fserrors.ErrCodeNotFound
//   - 409           → fserrors.ErrCodeAlreadyClaimed
//   - 410           → fserrors.ErrServerRetired
//   - 426           → fserrors.ErrClientTooOld
//   - 429           → fserrors.ErrRateLimited
//   - other 4xx/5xx → opaque error with body excerpt
func (c *Client) do(ctx context.Context, method, path string, in, out any, opt *doOption) error {
	var rdr io.Reader
	if in != nil {
		var buf bytes.Buffer
		if err := json.NewEncoder(&buf).Encode(in); err != nil {
			return err
		}
		rdr = &buf
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, rdr)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("User-Agent", "fsend/"+c.version)
	req.Header.Set(server.ProtocolHeader, strconv.Itoa(int(wire.ProtocolVersion)))
	if opt != nil && opt.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+opt.bearerToken)
	}
	if c.password != "" {
		req.Header.Set("X-Fsend-Auth", c.password)
	}

	resp, err := c.hc.Do(req)
	if err != nil {
		return mapNetworkErr(err)
	}
	defer func() { _ = resp.Body.Close() }()
	c.recordDate(resp.Header)

	if resp.StatusCode == http.StatusNoContent {
		if opt != nil && opt.noContentOK {
			return errNoContent
		}
		return nil
	}
	if err := statusToFsendErr(resp); err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	// Cap the decode at 1 MiB: every signaling response is a small JSON
	// document, so a hostile or buggy endpoint returning an unbounded
	// stream should fail fast rather than balloon the client's memory.
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

func statusToFsendErr(resp *http.Response) error {
	if resp.StatusCode < 400 {
		return nil
	}
	switch resp.StatusCode {
	case http.StatusNotFound:
		return fserrors.ErrCodeNotFound
	case http.StatusConflict:
		return fserrors.ErrCodeAlreadyClaimed
	case http.StatusGone:
		return fserrors.ErrServerRetired
	case http.StatusUpgradeRequired:
		return fserrors.ErrClientTooOld
	case http.StatusTooManyRequests:
		return fserrors.ErrRateLimited
	case http.StatusUnauthorized:
		return fserrors.ErrServerAuthRequired
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	return fmt.Errorf("signaling: status %d: %s", resp.StatusCode, bytes.TrimSpace(body))
}

// NetError carries why the server was unreachable, in words a user can act
// on ("DNS lookup failed"), alongside the raw error.
type NetError struct {
	Reason string
	Err    error
}

func (e *NetError) Error() string { return e.Reason + ": " + e.Err.Error() }
func (e *NetError) Unwrap() error { return e.Err }

func mapNetworkErr(err error) error {
	if err == nil {
		return nil
	}
	// User-initiated cancel (Ctrl-C) must surface as-is so the CLI can
	// distinguish "user aborted" from "server didn't respond".
	if errors.Is(err, context.Canceled) {
		return err
	}
	// A failed certificate check is a captive portal or an intercepting
	// proxy far more often than an outage; say so instead of "unreachable".
	var unknownCA x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var invalid x509.CertificateInvalidError
	var verifyErr *tls.CertificateVerificationError
	if errors.As(err, &unknownCA) || errors.As(err, &hostErr) ||
		errors.As(err, &invalid) || errors.As(err, &verifyErr) {
		return fmt.Errorf("%w: %v", fserrors.ErrServerCertUntrusted, err)
	}
	return fmt.Errorf("%w: %w", fserrors.ErrServerUnreachable, &NetError{Reason: netReason(err), Err: err})
}

// netReason names the failure class of a transport error.
func netReason(err error) string {
	var dnsErr *net.DNSError
	var netErr net.Error
	switch {
	case errors.As(err, &dnsErr):
		return "DNS lookup failed"
	case syserr.IsConnRefused(err):
		return "connection refused"
	case syserr.IsNoRoute(err):
		return "no network route"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "timed out"
	}
	return "connection failed"
}

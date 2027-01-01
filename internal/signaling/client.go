// Package signaling is the client-side counterpart to internal/server.
//
// It speaks the same JSON HTTP API and exposes a tiny Go API to the rest
// of fsend so the CLI's send and receive flows don't need to know about
// URL paths, JSON shapes, or long-poll mechanics.
//
// The pairing server receives only an opaque room ID derived (SHA-256,
// domain-separated, 128-bit truncation) from the first four letters of the
// share code — never the literal room and never the remaining six letters,
// which are the PAKE secret and stay on the two devices. The room ID is
// prefix/log hygiene, not secrecy: the room space is only ~18 bits and is
// trivially enumerable by the server. The server cannot run the PAKE or
// MITM the transfer.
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
	"strconv"
	"strings"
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

}

// ClockTolerance is how far this device's clock may drift from the
// server's before `fsend doctor` warns. Rendezvous no longer depends on
// the clock (rooms are not day-salted), but TLS and updates still care.
const ClockTolerance = 5 * time.Minute

// ServerSkew returns the server's clock (from h's Date header) minus now,
// rounded to the second the header carries.
func ServerSkew(h http.Header, now time.Time) (time.Duration, bool) {
	t, err := http.ParseTime(h.Get("Date"))
	if err != nil {
		return 0, false
	}
	return t.Sub(now).Round(time.Second), true
}

// New builds a client for the given http(s) base URL.
//
// `https://fsend.alzina.dev` and `http://localhost:8080` are both valid. The
// scheme is preserved as-is — callers control TLS via the URL.
func New(baseURL, clientVersion string) *Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = (&net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}).DialContext
	tr.TLSHandshakeTimeout = connectTimeout
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		hc:      &http.Client{Timeout: DefaultRequestTimeout, Transport: tr},
		version: clientVersion,
	}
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
// plus the client-owned code. The server never returns (or sees) the full
// code or literal room — only the opaque room ID — so the code lives here,
// not in server.CreateSessionResponse.
type CreateResult struct {
	server.CreateSessionResponse
	Code string
}

// roomOf accepts either a canonical share code or a bare 4-letter room and
// returns the opaque room ID to send to the server. Keeping the split here
// means every signaling call that takes a rendezvous (fresh or resume) can
// pass resume.Key.Rendezvous directly.
func roomOf(rendezvous string) (string, error) {
	var room string
	switch {
	case code.IsRoom(rendezvous):
		room = rendezvous
	case code.IsCode(rendezvous):
		var err error
		room, err = code.RoomOf(rendezvous)
		if err != nil {
			return "", fserrors.ErrInvalidCodeFormat
		}
	default:
		return "", fserrors.ErrInvalidCodeFormat
	}
	id, err := code.RoomID(room)
	if err != nil {
		return "", fserrors.ErrInvalidCodeFormat
	}
	return id, nil
}

// Create registers a new sender session under the code's 4-letter room.
// The six-letter PAKE secret is never sent.
//
// codeStr is the code the caller has already shown the user (e.g., the
// LAN-phase code, or a resume rendezvous room). When codeStr is empty,
// Create generates the full code itself. A busy/full room surfaces as
// ErrServerBusy; the caller can retry with a fresh code.
func (c *Client) Create(ctx context.Context, codeStr string) (*CreateResult, error) {
	if codeStr == "" {
		var err error
		codeStr, err = code.Generate()
		if err != nil {
			return nil, fmt.Errorf("generating code: %w", err)
		}
	}
	room, err := roomOf(codeStr)
	if err != nil {
		return nil, err
	}
	var out server.CreateSessionResponse
	if err := c.do(ctx, http.MethodPost, "/v1/session",
		server.CreateSessionRequest{ClientVersion: c.version, RoomID: room}, &out, nil); err != nil {
		return nil, err
	}
	return &CreateResult{CreateSessionResponse: out, Code: codeStr}, nil
}

// JoinRoom fetches the waiting candidates in a room. The receiver trials
// candidates with its PAKE secret (hedging slow ones); the room lookup
// itself never creates a room entry.
func (c *Client) JoinRoom(ctx context.Context, rendezvous string) (*server.JoinRoomResponse, error) {
	room, err := roomOf(rendezvous)
	if err != nil {
		return nil, err
	}
	var out server.JoinRoomResponse
	if err := c.do(ctx, http.MethodPost, "/v1/session/join",
		server.JoinRoomRequest{ClientVersion: c.version, RoomID: room}, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// Pair claims one candidate session for this receiver, returning the
// receiver's ICE credentials and role token plus the sender's ICE
// credentials. A fresh nonce makes a retry after a lost response
// idempotent. A candidate already paired by someone else returns
// ErrCodeAlreadyClaimed and can be skipped.
func (c *Client) Pair(ctx context.Context, sessionID string) (*server.JoinSessionResponse, error) {
	var n [16]byte
	if _, err := rand.Read(n[:]); err != nil {
		return nil, fmt.Errorf("pair nonce: %w", err)
	}
	req := server.JoinSessionRequest{ClientVersion: c.version, Nonce: hex.EncodeToString(n[:])}
	started := ctx.Err() == nil
	var out server.JoinSessionResponse
	err := c.do(ctx, http.MethodPost, "/v1/session/"+sessionID+"/pair", req, &out, nil)
	if mayHaveArrived(err) && ctx.Err() == nil {
		out = server.JoinSessionResponse{}
		err = c.do(ctx, http.MethodPost, "/v1/session/"+sessionID+"/pair", req, &out, nil)
	}
	if err != nil && started && (ctx.Err() != nil || mayHaveArrived(err)) {
		// The pair request may have reached the server before the caller
		// canceled or the response was lost. The nonce is stored on the
		// tentative pairing, so a best-effort release returns the sender to
		// its room instead of hiding it until TentativeTTL.
		c.releaseNonce(sessionID, req.Nonce)
	}
	return &out, err
}

// releaseNonce releases a tentative pairing when Pair could not return the
// receiver token. It is deliberately bounded and best-effort: on an older
// server or on a pairing that already moved on it is a harmless no-op.
func (c *Client) releaseNonce(sessionID, nonce string) {
	if nonce == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = c.do(ctx, http.MethodPost, "/v1/session/"+sessionID+"/release",
		server.ReleaseRequest{Nonce: nonce}, nil, nil)
}

// Release returns a tentatively paired session to the waiting room after
// a failed candidate PAKE trial. roleToken authenticates either peer.
func (c *Client) Release(ctx context.Context, sessionID, roleToken string) error {
	return c.ReleasePairing(ctx, sessionID, roleToken, "")
}

// ReleasePairing is Release conditional on the pairing-generation token
// returned by Wait. A late sender reacting to a stale candidate passes its
// pair ID, so it cannot tear down a newer receiver's pairing.
func (c *Client) ReleasePairing(ctx context.Context, sessionID, roleToken, pairID string) error {
	return c.do(ctx, http.MethodPost, "/v1/session/"+sessionID+"/release",
		server.ReleaseRequest{PairID: pairID}, nil, withAuth(roleToken))
}

// Confirm tells the server that the sender completed PAKE for the tentative
// pairing identified by pairID. Until confirmed, a stale tentative pairing
// can be expired back into the room.
func (c *Client) Confirm(ctx context.Context, sessionID, roleToken, pairID string) error {
	return c.do(ctx, http.MethodPost, "/v1/session/"+sessionID+"/confirm",
		server.ConfirmRequest{PairID: pairID}, nil, withAuth(roleToken))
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

// State reports whether the sender's session is currently waiting or
// paired, and the paired receiver's ICE ufrag. Used by the sender's
// accept-phase watcher to notice a receiver release promptly.
func (c *Client) State(ctx context.Context, sessionID, roleToken string) (*server.SessionStateResponse, error) {
	var out server.SessionStateResponse
	err := c.do(ctx, http.MethodGet, "/v1/session/"+sessionID+"/state", nil, &out, withAuth(roleToken))
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// Wait long-polls until a receiver pairs this session. Addressed by
// session ID and authenticated by the sender's role token.
//
// Returns (nil, nil) on timeout (HTTP 204) — caller should retry until
// the session TTL expires.
func (c *Client) Wait(ctx context.Context, sessionID, roleToken string) (*server.WaitResponse, error) {
	var out server.WaitResponse
	err := c.do(ctx, http.MethodPost, "/v1/session/"+sessionID+"/wait",
		server.WaitRequest{}, &out, withAuth(roleToken).withNoContent())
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

// Delete cleans up a session after a successful handshake. roleToken
// authenticates the caller as a party to the session — the server gates
// the delete on it so a third party who learns a session ID can't tear
// down someone else's session.
func (c *Client) Delete(ctx context.Context, sessionID, roleToken string) error {
	return c.do(ctx, http.MethodDelete, "/v1/session/"+sessionID, nil, nil, withAuth(roleToken))
}

// Consume ends a paired session. With room collisions there is no
// room-level tombstone (a late receiver may still find another waiting
// sender in the same room), so this is a plain Delete kept as a named
// operation for callers that mark a used code.
func (c *Client) Consume(ctx context.Context, sessionID, roleToken string) error {
	return c.Delete(ctx, sessionID, roleToken)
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

	if resp.StatusCode == http.StatusNoContent {
		if opt != nil && opt.noContentOK {
			return errNoContent
		}
		return nil
	}
	// A join lookup against an old slot-based server hits the old handler's
	// 404 and carries no protocol response header. Distinguish that from a
	// new server's ordinary empty room so receivers get E064, not E002.
	if resp.StatusCode == http.StatusNotFound && strings.HasSuffix(path, "/join") &&
		resp.Header.Get(server.ProtocolHeader) == "" {
		return fserrors.ErrServerTooOld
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
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	msg := string(bytes.TrimSpace(body))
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
	case http.StatusBadRequest:
		// An older server rejects the room_id field as a malformed slot
		// with 400 "missing or malformed slot". Surface that as a version
		// mismatch instead of an opaque status.
		if strings.Contains(msg, "slot") {
			return fserrors.ErrServerTooOld
		}
		return fmt.Errorf("%w: %s", fserrors.ErrProtocolError, msg)
	case http.StatusServiceUnavailable:
		if strings.Contains(msg, "room full") || strings.Contains(msg, "server busy") {
			return fserrors.ErrServerBusy
		}
	}
	return fmt.Errorf("signaling: status %d: %s", resp.StatusCode, msg)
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

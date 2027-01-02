// Package signaling is the client-side counterpart to internal/server.
//
// It speaks the v5 signed HTTP API and hides URL paths, JSON shapes and
// long-poll mechanics from the rest of fsend. The share code never leaves
// the client; the server sees only the code-derived ML-DSA-87 public key
// (sent once on Create), its hashed "slot", and signed payloads.
package signaling

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/base32"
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
	"github.com/polius/fsend/internal/protocol"
	"github.com/polius/fsend/internal/server"
	"github.com/polius/fsend/internal/syserr"
	"github.com/polius/fsend/internal/wire"
)

// DefaultRequestTimeout is the http.Client ceiling applied to every
// request. It must stay above the server's LongPollTimeout (25s).
const DefaultRequestTimeout = 40 * time.Second

const connectTimeout = 5 * time.Second

// ErrJoinOutcomeUnknown marks a Join whose response was lost after the
// request may have reached the server. The receiver cannot replay the
// signed Join; it must fetch a fresh challenge in a later epoch.
var ErrJoinOutcomeUnknown = errors.New("signaling: join outcome unknown")

// ErrCreateOutcomeUnknown marks a Create whose response was lost after the
// request may have reached the server. Fresh share codes must be discarded
// and regenerated rather than reused.
var ErrCreateOutcomeUnknown = errors.New("signaling: create outcome unknown")

// maxResponseBytes bounds response decoding. A signal pull can carry 128
// signed envelopes of up to 12 KiB body plus an ML-DSA-87 signature each
// (about 3.3 MiB as JSON), so the limit must exceed the smallest
// request/response while still bounding a hostile endpoint.
const maxResponseBytes = 4 << 20

// Client talks to a fsend signaling endpoint.
type Client struct {
	baseURL  string
	hc       *http.Client
	version  string
	password string // optional self-hosted server shared secret
}

// ClockTolerance is kept for doctor reporting of the server clock; v5
// rendezvous no longer depends on the device clock.
const ClockTolerance = 5 * time.Minute

// New builds a client for the given http(s) base URL.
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

// WithPassword attaches a shared-secret server password sent in
// X-Fsend-Auth on every request.
func (c *Client) WithPassword(pw string) *Client {
	c.password = pw
	return c
}

// ServerHost returns the host (no port) of the signaling base URL.
func (c *Client) ServerHost() string {
	u, err := url.Parse(c.baseURL)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// ServerSkew returns the server's clock (from h's Date header) minus now.
func ServerSkew(h http.Header, now time.Time) (time.Duration, bool) {
	t, err := http.ParseTime(h.Get("Date"))
	if err != nil {
		return 0, false
	}
	return t.Sub(now).Round(time.Second), true
}

// ClockSkewDetail describes a clock skew (server minus device) in words.
func ClockSkewDetail(skew time.Duration) string {
	return "This device's clock is " + ClockSkewPhrase(skew) + " the server's: set the correct date and time."
}

// ClockSkewPhrase is "30 h behind", "3 h 05 min behind" or "7 min ahead of".
func ClockSkewPhrase(skew time.Duration) string {
	if skew < 0 {
		return roughDuration(-skew) + " ahead of"
	}
	return roughDuration(skew) + " behind"
}

func roughDuration(d time.Duration) string {
	d = d.Round(time.Minute)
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

// CreateResult is Create's return value: server metadata plus the
// client-owned code, derived identity, and local ICE credentials.
type CreateResult struct {
	server.CreateSessionResponse
	Code     string
	Identity *code.Identity
	LocalICE server.IceCreds
}

// JoinResult is Join's return value: the server response, verified peer
// ICE credentials, and client-local state.
type JoinResult struct {
	server.JoinSessionResponse
	Code     string
	Identity *code.Identity
	LocalICE server.IceCreds
	PeerICE  server.IceCreds
}

// WaitResult is one sender long-poll result. When State is "paired",
// ReceiverBlob has been verified against the slot and PeerICE parsed.
type WaitResult struct {
	server.WaitResponse
	PeerICE server.IceCreds
}

const createAttempts = 3

// Create registers a new session. If codeStr is empty a fresh 16- or
// 32-character code is generated internally; a 409 or uncertain network
// outcome discards that code and retries a fresh one of the same length,
// bounded by createAttempts. If the caller supplies a code, a single
// attempt is made and conflicts surface to the caller.
func (c *Client) Create(ctx context.Context, codeStr string, codeLength int) (*CreateResult, error) {
	generated := codeStr == ""
	if generated && codeLength == 0 {
		codeLength = code.DefaultLength
	}
	var canonical string
	if generated {
		if !code.ValidLength(codeLength) {
			return nil, code.ErrInvalidLength
		}
	} else {
		var ok bool
		canonical, ok = code.Normalize(codeStr)
		if !ok {
			return nil, fserrors.ErrInvalidCodeFormat
		}
	}
	for attempt := 1; ; attempt++ {
		if generated {
			var err error
			canonical, err = code.Generate(codeLength)
			if err != nil {
				return nil, fmt.Errorf("generating code: %w", err)
			}
		}
		res, err := c.createOnce(ctx, canonical)
		if err == nil {
			return res, nil
		}
		if !generated || attempt >= createAttempts {
			return nil, err
		}
		if !errors.Is(err, fserrors.ErrCodeAlreadyClaimed) && !mayHaveArrived(err) {
			return nil, err
		}
	}
}

func (c *Client) createOnce(ctx context.Context, canonical string) (*CreateResult, error) {
	id, err := code.Derive(canonical)
	if err != nil {
		return nil, fserrors.ErrInvalidCodeFormat
	}
	return c.createOnceWithIdentity(ctx, canonical, id)
}

// CreateIdentity creates a session for an already-derived identity (used by
// resume keys, whose rendezvous is not a share code). It makes one attempt
// so callers retain control over conflict handling.
func (c *Client) CreateIdentity(ctx context.Context, id *code.Identity) (*CreateResult, error) {
	if id == nil {
		return nil, errors.New("signaling: nil identity")
	}
	return c.createOnceWithIdentity(ctx, "", id)
}

func (c *Client) createOnceWithIdentity(ctx context.Context, canonical string, id *code.Identity) (*CreateResult, error) {
	ice, err := newIceCreds()
	if err != nil {
		return nil, err
	}
	signalingBytes, err := marshalIceCreds(ice)
	if err != nil {
		return nil, err
	}
	nonce, err := protocol.Random32()
	if err != nil {
		return nil, err
	}
	sig, err := signCreate(id, nonce, signalingBytes)
	if err != nil {
		return nil, err
	}
	var out server.CreateSessionResponse
	req := server.CreateSessionRequest{
		ClientVersion:   c.version,
		Slot:            id.Slot,
		SenderPublicKey: protocol.Hex(id.Public),
		SenderNonce:     protocol.Hex(nonce),
		SenderSignaling: protocol.EncodeBlob(signalingBytes),
		Signature:       protocol.Hex(sig),
	}
	if err := c.do(ctx, http.MethodPost, "/v1/session", req, &out, nil); err != nil {
		var ne *NetError
		if errors.As(err, &ne) && mayHaveArrived(err) {
			return nil, fmt.Errorf("%w: %w", ErrCreateOutcomeUnknown, err)
		}
		return nil, err
	}
	if err := validateCreateResponse(out); err != nil {
		return nil, err
	}
	return &CreateResult{
		CreateSessionResponse: out,
		Code:                  canonical,
		Identity:              id,
		LocalICE:              ice,
	}, nil
}

func validateCreateResponse(out server.CreateSessionResponse) error {
	if !server.ValidSessionID(out.SessionID) {
		return malformedResponse("session id")
	}
	if _, err := protocol.ParseNonce(out.SenderToken); err != nil {
		return malformedResponse("sender token")
	}
	if out.TTLSeconds < 0 {
		return malformedResponse("ttl")
	}
	return nil
}

func signCreate(id *code.Identity, nonce, signaling []byte) ([]byte, error) {
	input, err := protocol.CreateInput(id.SlotBytes, nonce, signaling)
	if err != nil {
		return nil, err
	}
	return protocol.Sign(id.Private, input)
}

func signJoin(id *code.Identity, sessionID string, epoch uint64, challenge, nonce, signaling []byte) ([]byte, error) {
	input, err := protocol.JoinInput(id.SlotBytes, sessionID, epoch, challenge, nonce, signaling)
	if err != nil {
		return nil, err
	}
	return protocol.Sign(id.Private, input)
}

// Join performs the challenge + signed Join flow for a share code.
func (c *Client) Join(ctx context.Context, codeStr string) (*JoinResult, error) {
	canonical, ok := code.Normalize(codeStr)
	if !ok {
		return nil, fserrors.ErrInvalidCodeFormat
	}
	id, err := code.Derive(canonical)
	if err != nil {
		return nil, fserrors.ErrInvalidCodeFormat
	}
	out, err := c.JoinIdentity(ctx, id)
	if out != nil {
		out.Code = canonical
	}
	return out, err
}

// JoinIdentity performs the challenge + signed Join flow for an existing
// identity (share-code or resume), verifies the sender blob, and returns the
// peer's ICE credentials.
func (c *Client) JoinIdentity(ctx context.Context, id *code.Identity) (*JoinResult, error) {
	if id == nil {
		return nil, fserrors.ErrInvalidCodeFormat
	}
	var challenge server.JoinChallengeResponse
	if err := c.do(ctx, http.MethodPost, "/v1/session/join/challenge",
		server.JoinChallengeRequest{ClientVersion: c.version, Slot: id.Slot}, &challenge, nil); err != nil {
		return nil, err
	}
	if !server.ValidSessionID(challenge.SessionID) || challenge.Epoch == 0 {
		return nil, malformedResponse("challenge state")
	}
	challengeBytes, err := protocol.ParseNonce(challenge.Challenge)
	if err != nil {
		return nil, malformedResponse("challenge")
	}
	ice, err := newIceCreds()
	if err != nil {
		return nil, err
	}
	signalingBytes, err := marshalIceCreds(ice)
	if err != nil {
		return nil, err
	}
	nonce, err := protocol.Random32()
	if err != nil {
		return nil, err
	}
	sig, err := signJoin(id, challenge.SessionID, challenge.Epoch, challengeBytes, nonce, signalingBytes)
	if err != nil {
		return nil, err
	}
	var out server.JoinSessionResponse
	req := server.JoinSessionRequest{
		ClientVersion:     c.version,
		Slot:              id.Slot,
		SessionID:         challenge.SessionID,
		Epoch:             challenge.Epoch,
		Challenge:         challenge.Challenge,
		ReceiverNonce:     protocol.Hex(nonce),
		ReceiverSignaling: protocol.EncodeBlob(signalingBytes),
		Signature:         protocol.Hex(sig),
	}
	if err := c.do(ctx, http.MethodPost, "/v1/session/join", req, &out, nil); err != nil {
		if mayHaveArrived(err) {
			return nil, fmt.Errorf("%w: %w", ErrJoinOutcomeUnknown, err)
		}
		return nil, err
	}
	if out.SessionID != challenge.SessionID || out.Epoch != challenge.Epoch || out.Challenge != challenge.Challenge {
		return nil, malformedResponse("join state")
	}
	if _, err := protocol.ParseNonce(out.ReceiverToken); err != nil {
		return nil, malformedResponse("receiver token")
	}
	peerICE, err := verifySenderBlob(id, out.SenderBlob)
	if err != nil {
		return nil, err
	}
	return &JoinResult{
		JoinSessionResponse: out,
		Identity:            id,
		LocalICE:            ice,
		PeerICE:             peerICE,
	}, nil
}

// Wait long-polls the sender's session. A waiting timeout is returned as a
// WaitResponse with State "waiting"; callers re-poll.
func (c *Client) Wait(ctx context.Context, sessionID, senderToken string, id *code.Identity) (*WaitResult, error) {
	if !server.ValidSessionID(sessionID) {
		return nil, malformedResponse("session id")
	}
	var out server.WaitResponse
	if err := c.do(ctx, http.MethodPost, "/v1/session/"+sessionID+"/wait",
		server.WaitRequest{}, &out, withAuth(senderToken)); err != nil {
		return nil, err
	}
	result := &WaitResult{WaitResponse: out}
	if out.State == "waiting" {
		return result, nil
	}
	if out.State != "paired" || out.ReceiverBlob == nil || out.Epoch == 0 {
		return nil, malformedResponse("wait state")
	}
	challenge, err := protocol.ParseNonce(out.Challenge)
	if err != nil {
		return nil, malformedResponse("wait challenge")
	}
	peerICE, err := verifyReceiverBlob(id, sessionID, out.Epoch, out.Challenge, challenge, *out.ReceiverBlob)
	if err != nil {
		return nil, err
	}
	result.PeerICE = peerICE
	return result, nil
}

// Confirm marks the paired epoch confirmed after a successful PAKE.
func (c *Client) Confirm(ctx context.Context, sessionID, senderToken string, epoch uint64) error {
	return c.do(ctx, http.MethodPost, "/v1/session/"+sessionID+"/confirm",
		server.ConfirmRequest{Epoch: epoch}, nil, withAuth(senderToken))
}

// Release requeues a paired_unconfirmed session to the next epoch.
func (c *Client) Release(ctx context.Context, sessionID, roleToken string, epoch uint64) error {
	return c.do(ctx, http.MethodPost, "/v1/session/"+sessionID+"/release",
		server.ReleaseRequest{Epoch: epoch}, nil, withAuth(roleToken))
}

// Delete removes the session immediately (sender token only).
func (c *Client) Delete(ctx context.Context, sessionID, senderToken string) error {
	return c.do(ctx, http.MethodDelete, "/v1/session/"+sessionID, nil, nil, withAuth(senderToken))
}

// PushSignal uploads one signed signaling envelope.
func (c *Client) PushSignal(ctx context.Context, sessionID, roleToken string, env server.SignalEnvelope) error {
	return c.do(ctx, http.MethodPost, "/v1/session/"+sessionID+"/signal", env, nil, withAuth(roleToken))
}

// PullSignals fetches the other role's envelopes with seq > afterSeq.
func (c *Client) PullSignals(ctx context.Context, sessionID, roleToken string, afterSeq uint64) ([]server.SignalEnvelope, error) {
	var out server.SignalPullResponse
	path := fmt.Sprintf("/v1/session/%s/signal?after_seq=%d", sessionID, afterSeq)
	if err := c.do(ctx, http.MethodGet, path, nil, &out, withAuth(roleToken)); err != nil {
		return nil, err
	}
	return out.Envelopes, nil
}

// AllocateRelay asks the server for a relay token for this session.
func (c *Client) AllocateRelay(ctx context.Context, sessionID, roleToken string) (*server.RelayAllocateResponse, error) {
	var out server.RelayAllocateResponse
	err := c.do(ctx, http.MethodPost, "/v1/relay/allocate",
		server.RelayAllocateRequest{SessionID: sessionID}, &out, withAuth(roleToken))
	return &out, err
}

// RelayWSEndpoint returns the URL and auth headers for the relay TCP fallback.
func (c *Client) RelayWSEndpoint(sessionID, roleToken string) (string, http.Header) {
	h := http.Header{}
	h.Set("User-Agent", "fsend/"+c.version)
	h.Set("Authorization", "Bearer "+roleToken)
	if c.password != "" {
		h.Set(server.AuthHeader, c.password)
	}
	return c.baseURL + "/v1/relay/ws?session_id=" + url.QueryEscape(sessionID), h
}

// RelayStatus probes the current relay allocation status.
func (c *Client) RelayStatus(ctx context.Context, sessionID, roleToken string) (*server.RelayStatusResponse, error) {
	var out server.RelayStatusResponse
	path := "/v1/relay/status?session_id=" + sessionID
	if err := c.do(ctx, http.MethodGet, path, nil, &out, withAuth(roleToken)); err != nil {
		return nil, err
	}
	return &out, nil
}

func newIceCreds() (server.IceCreds, error) {
	var u [4]byte
	var p [16]byte
	if _, err := rand.Read(u[:]); err != nil {
		return server.IceCreds{}, fmt.Errorf("ICE ufrag entropy: %w", err)
	}
	if _, err := rand.Read(p[:]); err != nil {
		return server.IceCreds{}, fmt.Errorf("ICE password entropy: %w", err)
	}
	enc := base32.NewEncoding("ABCDEFGHJKMNPQRSTVWXYZ0123456789").WithPadding(base32.NoPadding)
	return server.IceCreds{Ufrag: enc.EncodeToString(u[:]), Pwd: enc.EncodeToString(p[:])}, nil
}

func marshalIceCreds(c server.IceCreds) ([]byte, error) {
	return json.Marshal(c) //nolint:gosec // G117: ICE credentials are public signed signaling, not a secret
}

func parseIceCreds(raw []byte) (server.IceCreds, error) {
	var c server.IceCreds
	if err := json.Unmarshal(raw, &c); err != nil {
		return server.IceCreds{}, malformedResponse("peer signaling")
	}
	if c.Ufrag == "" || c.Pwd == "" || len(c.Ufrag) > 128 || len(c.Pwd) > 256 {
		return server.IceCreds{}, malformedResponse("peer ICE credentials")
	}
	return c, nil
}

func verifySenderBlob(id *code.Identity, blob server.SenderBlob) (server.IceCreds, error) {
	slot, err := protocol.ParseSlot(blob.Slot)
	if err != nil || subtle.ConstantTimeCompare(slot, id.SlotBytes) != 1 {
		return server.IceCreds{}, malformedResponse("sender slot")
	}
	nonce, err := protocol.ParseNonce(blob.SenderNonce)
	if err != nil {
		return server.IceCreds{}, malformedResponse("sender nonce")
	}
	signalingBytes, err := protocol.DecodeBlob(blob.SenderSignaling)
	if err != nil || len(signalingBytes) > protocol.MaxSignalingBlobBytes {
		return server.IceCreds{}, malformedResponse("sender signaling")
	}
	sig, err := protocol.ParseSignature(blob.Signature)
	if err != nil {
		return server.IceCreds{}, malformedResponse("sender signature")
	}
	input, err := protocol.CreateInput(slot, nonce, signalingBytes)
	if err != nil {
		return server.IceCreds{}, malformedResponse("sender input")
	}
	if !protocol.Verify(id.Public, input, sig) {
		return server.IceCreds{}, fmt.Errorf("%w: sender Create signature", fserrors.ErrPeerAuthFailed)
	}
	return parseIceCreds(signalingBytes)
}

func verifyReceiverBlob(id *code.Identity, sessionID string, epoch uint64, challengeHex string, challenge []byte, blob server.ReceiverBlob) (server.IceCreds, error) {
	if blob.SessionID != sessionID || blob.Epoch != epoch || blob.Challenge != challengeHex {
		return server.IceCreds{}, malformedResponse("receiver blob state")
	}
	slot, err := protocol.ParseSlot(blob.Slot)
	if err != nil || subtle.ConstantTimeCompare(slot, id.SlotBytes) != 1 {
		return server.IceCreds{}, malformedResponse("receiver slot")
	}
	nonce, err := protocol.ParseNonce(blob.ReceiverNonce)
	if err != nil {
		return server.IceCreds{}, malformedResponse("receiver nonce")
	}
	signalingBytes, err := protocol.DecodeBlob(blob.ReceiverSignaling)
	if err != nil || len(signalingBytes) > protocol.MaxSignalingBlobBytes {
		return server.IceCreds{}, malformedResponse("receiver signaling")
	}
	sig, err := protocol.ParseSignature(blob.Signature)
	if err != nil {
		return server.IceCreds{}, malformedResponse("receiver signature")
	}
	input, err := protocol.JoinInput(slot, sessionID, epoch, challenge, nonce, signalingBytes)
	if err != nil {
		return server.IceCreds{}, malformedResponse("receiver input")
	}
	if !protocol.Verify(id.Public, input, sig) {
		return server.IceCreds{}, fmt.Errorf("%w: receiver Join signature", fserrors.ErrPeerAuthFailed)
	}
	return parseIceCreds(signalingBytes)
}

func malformedResponse(what string) error {
	return fmt.Errorf("%w: malformed %s from server", fserrors.ErrProtocolError, what)
}

// doOption mutates request behavior.
type doOption struct {
	bearerToken string
}

func withAuth(token string) *doOption { return &doOption{bearerToken: token} }

// do is the common "send JSON, expect JSON" path.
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
		return nil
	}
	if strings.HasPrefix(path, "/v1/") && resp.Header.Get(server.ProtocolHeader) == "" && resp.StatusCode >= 400 {
		// A reverse proxy may strip the response header. Current servers
		// still send coded JSON errors; an old fsend server (or a proxy
		// error page) does not. Do not treat current responses as old
		// just because the header is missing.
		if resp.StatusCode >= 500 {
			return fmt.Errorf("%w: server returned HTTP %d", fserrors.ErrServerUnreachable, resp.StatusCode)
		}
		if resp.StatusCode == http.StatusRequestEntityTooLarge {
			return fmt.Errorf("%w: request too large (HTTP 413)", fserrors.ErrProtocolError)
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body = io.NopCloser(bytes.NewReader(body))
		if !looksLikeFsendError(resp, body) {
			if resp.StatusCode == http.StatusTooManyRequests {
				return fserrors.ErrRateLimited
			}
			return fmt.Errorf("%w: server returned HTTP %d", fserrors.ErrServerUnreachable, resp.StatusCode)
		}
		var er server.ErrorResponse
		_ = json.Unmarshal(body, &er)
		if er.Code == "" {
			return fserrors.ErrServerTooOld
		}
		// A current server's coded error: fall through to normal mapping.
	}
	if err := statusToFsendErr(resp); err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

func looksLikeFsendError(resp *http.Response, body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if resp.StatusCode == http.StatusNotFound && string(trimmed) == "404 page not found" {
		return true
	}
	if !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "json") {
		return false
	}
	var er server.ErrorResponse
	return json.Unmarshal(body, &er) == nil && er.Error != ""
}

func statusToFsendErr(resp *http.Response) error {
	if resp.StatusCode < 400 {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	var er server.ErrorResponse
	_ = json.Unmarshal(body, &er)
	switch er.Code {
	case server.ErrCodeServerPassword:
		return fserrors.ErrServerAuthRequired
	case server.ErrCodeClientTooOld:
		return fserrors.ErrClientTooOld
	case server.ErrCodeRateLimited:
		return fserrors.ErrRateLimited
	case server.ErrCodeSlotTaken:
		return fserrors.ErrCodeAlreadyClaimed
	case server.ErrCodeCodeNotFound:
		return fserrors.ErrCodeNotFound
	case server.ErrCodeSessionNotFound:
		return fserrors.ErrSessionExpired
	case server.ErrCodeNotJoinable, server.ErrCodeNotConfirmable,
		server.ErrCodeNotReleasable, server.ErrCodeSignalConflict,
		server.ErrCodeInvalidToken:
		return fserrors.ErrSessionConflict
	case server.ErrCodeRoleForbidden, server.ErrCodeBodyTooLarge,
		server.ErrCodeBadRequest:
		return fmt.Errorf("%w: server rejected request", fserrors.ErrProtocolError)
	case server.ErrCodeInvalidSig:
		return fserrors.ErrPeerAuthFailed
	}
	switch {
	case resp.StatusCode >= 500:
		return fmt.Errorf("%w: server returned HTTP %d", fserrors.ErrServerUnreachable, resp.StatusCode)
	case resp.StatusCode == http.StatusNotFound:
		return fserrors.ErrCodeNotFound
	case resp.StatusCode == http.StatusConflict:
		return fserrors.ErrCodeAlreadyClaimed
	case resp.StatusCode == http.StatusGone:
		return fserrors.ErrServerRetired
	case resp.StatusCode == http.StatusUpgradeRequired:
		return fserrors.ErrClientTooOld
	case resp.StatusCode == http.StatusTooManyRequests:
		return fserrors.ErrRateLimited
	case resp.StatusCode == http.StatusUnauthorized:
		return fserrors.ErrServerAuthRequired
	case resp.StatusCode == http.StatusForbidden:
		return fserrors.ErrPeerAuthFailed
	case resp.StatusCode == http.StatusBadRequest:
		return fmt.Errorf("%w: server rejected request", fserrors.ErrProtocolError)
	}
	return fmt.Errorf("signaling: status %d: %s", resp.StatusCode, bytes.TrimSpace(body))
}

// NetError carries why the server was unreachable.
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
	if errors.Is(err, context.Canceled) {
		return err
	}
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

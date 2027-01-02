// Package server implements fsend v5's signed slot rendezvous and relay
// allocation HTTP endpoints served by `fsend server`. All endpoints are
// under /v1/...
package server

import (
	"time"

	"github.com/polius/fsend/internal/relay"
)

// CreateSessionRequest is the body of POST /v1/session. The sender proves
// possession of the code-derived ML-DSA-87 private key by signing the Create
// input; the server checks that Slot is the hash of SenderPublicKey and stores
// the public key for verifying later Join and signaling signatures.
type CreateSessionRequest struct {
	ClientVersion   string `json:"client_version"`
	Slot            string `json:"slot"`
	SenderPublicKey string `json:"sender_public_key"`
	SenderNonce     string `json:"sender_nonce"`
	SenderSignaling string `json:"sender_signaling"`
	Signature       string `json:"signature"`
}

// CreateSessionResponse is the success body of POST /v1/session.
type CreateSessionResponse struct {
	SessionID               string `json:"session_id"`
	SenderToken             string `json:"sender_token"`
	TTLSeconds              int    `json:"ttl_seconds"`
	ServerVersion           string `json:"server_version"`
	RelayAddr               string `json:"relay_addr,omitempty"`
	RelayForwardingDisabled bool   `json:"relay_forwarding_disabled,omitempty"`
}

// JoinChallengeRequest is the body of POST /v1/session/join/challenge.
type JoinChallengeRequest struct {
	ClientVersion string `json:"client_version"`
	Slot          string `json:"slot"`
}

// JoinChallengeResponse is returned only while a waiting session exists for
// the slot. Challenge is fresh for each epoch.
type JoinChallengeResponse struct {
	SessionID string `json:"session_id"`
	Challenge string `json:"challenge"`
	Epoch     uint64 `json:"epoch"`
}

// SenderBlob is the signed sender Create payload stored by the server and
// returned to the receiver in the Join response.
type SenderBlob struct {
	Slot            string `json:"slot"`
	SenderNonce     string `json:"sender_nonce"`
	SenderSignaling string `json:"sender_signaling"`
	Signature       string `json:"signature"`
}

// ReceiverBlob is the signed receiver Join payload stored by the server and
// returned to the sender in the Wait response.
type ReceiverBlob struct {
	Slot              string `json:"slot"`
	SessionID         string `json:"session_id"`
	Epoch             uint64 `json:"epoch"`
	Challenge         string `json:"challenge"`
	ReceiverNonce     string `json:"receiver_nonce"`
	ReceiverSignaling string `json:"receiver_signaling"`
	Signature         string `json:"signature"`
}

// JoinSessionRequest is the body of POST /v1/session/join.
type JoinSessionRequest struct {
	ClientVersion     string `json:"client_version"`
	Slot              string `json:"slot"`
	SessionID         string `json:"session_id"`
	Epoch             uint64 `json:"epoch"`
	Challenge         string `json:"challenge"`
	ReceiverNonce     string `json:"receiver_nonce"`
	ReceiverSignaling string `json:"receiver_signaling"`
	Signature         string `json:"signature"`
}

// JoinSessionResponse is the success body of POST /v1/session/join.
type JoinSessionResponse struct {
	SessionID               string     `json:"session_id"`
	Epoch                   uint64     `json:"epoch"`
	Challenge               string     `json:"challenge"`
	SenderBlob              SenderBlob `json:"sender_blob"`
	ReceiverToken           string     `json:"receiver_token"`
	RelayAddr               string     `json:"relay_addr,omitempty"`
	RelayForwardingDisabled bool       `json:"relay_forwarding_disabled,omitempty"`
}

// WaitRequest is the body of POST /v1/session/{id}/wait.
type WaitRequest struct{}

// WaitResponse is the sender's long-poll result. State is "waiting" or
// "paired"; ReceiverBlob is present only when paired.
type WaitResponse struct {
	State        string        `json:"state"`
	Epoch        uint64        `json:"epoch,omitempty"`
	Challenge    string        `json:"challenge,omitempty"`
	ReceiverBlob *ReceiverBlob `json:"receiver_blob,omitempty"`
}

// ConfirmRequest is the body of POST /v1/session/{id}/confirm.
type ConfirmRequest struct {
	Epoch uint64 `json:"epoch"`
}

// ReleaseRequest is the body of POST /v1/session/{id}/release.
type ReleaseRequest struct {
	Epoch uint64 `json:"epoch"`
}

// SignalEnvelope is a signed end-to-end signaling message. Role is the
// sender's role ("sender" or "receiver"); Kind is an application-defined
// string such as "candidate" or "control"; Body is base64url over the raw
// bytes signed.
type SignalEnvelope struct {
	Slot      string `json:"slot"`
	SessionID string `json:"session_id"`
	Epoch     uint64 `json:"epoch"`
	Role      string `json:"role"`
	Seq       uint64 `json:"seq"`
	Kind      string `json:"kind"`
	Body      string `json:"body"`
	Signature string `json:"signature"`
}

// SignalPullResponse is the body of GET /v1/session/{id}/signal.
type SignalPullResponse struct {
	Envelopes []SignalEnvelope `json:"envelopes"`
}

// RelayAllocateRequest is the body of POST /v1/relay/allocate.
type RelayAllocateRequest struct {
	SessionID string `json:"session_id"`
}

// RelayAllocateResponse is the body returned on relay allocation.
type RelayAllocateResponse struct {
	RelayAddr          string `json:"relay_addr"`
	SessionToken       string `json:"session_token"` // Crockford-base32 encoded 16 bytes
	TTLSeconds         int    `json:"ttl_seconds"`
	ForwardingDisabled bool   `json:"forwarding_disabled,omitempty"`
	BudgetExhausted    bool   `json:"budget_exhausted,omitempty"`
	TCPFallback        bool   `json:"tcp_fallback,omitempty"`
}

// RelayAddrHeader carries the relay's UDP address on the response to the
// unauthenticated /v1/relay/ws probe, so `fsend doctor` can test UDP to it.
const RelayAddrHeader = "X-Fsend-Relay-Addr"

// HealthResponse is the body of GET /health.
type HealthResponse struct {
	Status string `json:"status"`
}

// RelayStatusResponse is the body of GET /v1/relay/status.
type RelayStatusResponse struct {
	State      string `json:"state"`
	Reason     string `json:"reason,omitempty"`
	LimitBytes uint64 `json:"limit_bytes,omitempty"`
}

// ErrorResponse is the body of any 4xx/5xx response. Code is a stable,
// machine-readable reason so clients do not have to infer meaning from the
// HTTP status alone.
type ErrorResponse struct {
	Error string `json:"error"`
	Code  string `json:"code,omitempty"`
}

// Stable error codes carried in ErrorResponse.Code.
const (
	ErrCodeServerPassword  = "server_password_required"
	ErrCodeClientTooOld    = "client_too_old"
	ErrCodeRateLimited     = "rate_limited"
	ErrCodeSlotTaken       = "slot_taken"
	ErrCodeCodeNotFound    = "code_not_found"
	ErrCodeSessionNotFound = "session_not_found"
	ErrCodeNotJoinable     = "not_joinable"
	ErrCodeNotConfirmable  = "not_confirmable"
	ErrCodeNotReleasable   = "not_releasable"
	ErrCodeSignalConflict  = "signal_conflict"
	ErrCodeInvalidToken    = "invalid_role_token"
	ErrCodeRoleForbidden   = "role_forbidden"
	ErrCodeInvalidSig      = "invalid_signature"
	ErrCodeBodyTooLarge    = "body_too_large"
	ErrCodeBadRequest      = "bad_request"
)

// IceCreds is the inner sender_signaling / receiver_signaling payload.
type IceCreds struct {
	Ufrag string `json:"ufrag"`
	Pwd   string `json:"pwd"`
}

// CandidatesPushRequest is the inner signed "candidate" signal body.
type CandidatesPushRequest struct {
	Candidates []string `json:"candidates"`
}

// ControlMessage is the inner signed "control" signal body.
type ControlMessage struct {
	Control string `json:"control"`
}

// session lives in the server's in-memory table. Only public keys,
// signatures, signaling blobs, and hashed bearer tokens are stored.
type session struct {
	ID                string
	Slot              string // 64 lowercase hex SHA-256 hash of PublicKey
	PublicKey         []byte // raw ML-DSA-87 public key
	SenderRateKey     string
	ReceiverRateKey   string
	SenderBlob        SenderBlob
	senderTokenHash   [32]byte
	ReceiverBlob      *ReceiverBlob
	receiverTokenHash [32]byte
	receiverTokenSet  bool
	State             string // "waiting" | "paired_unconfirmed" | "confirmed"
	Epoch             uint64
	Challenge         string // 64 lowercase hex
	CreatedAt         time.Time
	LastSeen          time.Time
	PairedAt          time.Time
	ConfirmedAt       time.Time
	signals           map[string][]SignalEnvelope
	maxSeq            map[string]uint64
	relayToken        relay.Token
	relayTokenSet     bool
	waiters           chan struct{}
}

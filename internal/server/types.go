// Package server implements the pairing + relay-allocation HTTP
// signaling endpoints served by `fsend server`. All endpoints are
// under /v1/...
package server

import (
	"time"

	"github.com/polius/fsend/internal/relay"
)

// CreateSessionRequest is the body of POST /v1/session.
//
// RoomID is required: an opaque 128-bit ID derived client-side from the
// first four letters of the share code (see code.RoomID). The literal room
// and the remaining six PAKE-secret letters never reach the server. The ID
// is log/prefix hygiene, not secrecy: the 18-bit room space is enumerable.
// Multiple senders may wait in one room ID; the receiver gets the candidate
// list and tries its secret against each.
type CreateSessionRequest struct {
	ClientVersion string `json:"client_version"`
	RoomID        string `json:"room_id"`
}

// CreateSessionResponse is the success body of POST /v1/session.
//
// There is no code (or room) field: the client generated the code and
// owns it; the server has nothing to add.
//
// RoleToken is an opaque bearer credential the sender includes on
// subsequent /wait, /release and /candidates calls so the server can
// authenticate the caller without relying on source IP.
type CreateSessionResponse struct {
	SessionID      string   `json:"session_id"`
	IceCredentials IceCreds `json:"ice_credentials"`
	TTLSeconds     int      `json:"ttl_seconds"`
	ServerVersion  string   `json:"server_version"`
	RoleToken      string   `json:"role_token"`
	// RelayAddr is the server-wide STUN/relay address, so the client can
	// gather srflx candidates without allocating a relay slot. Empty if no relay.
	RelayAddr string `json:"relay_addr,omitempty"`
	// RelayForwardingDisabled: relay answers STUN but won't carry data, so a
	// client whose ICE fails fails fast instead of a doomed alloc. omitempty:
	// absent/false both mean "try the relay" (matches old servers).
	RelayForwardingDisabled bool `json:"relay_forwarding_disabled,omitempty"`
}

// JoinRoomRequest is the body of POST /v1/session/join. It asks for the
// waiting candidates in a room ID without pairing with any of them. Carrying
// the room ID in the body keeps it out of URL paths and proxy access logs.
type JoinRoomRequest struct {
	ClientVersion string `json:"client_version"`
	RoomID        string `json:"room_id"`
}

// Candidate is one waiting sender in a room. The receiver gets the sender's
// session ID and ICE credentials, pairs with one candidate at a time, and
// runs the PAKE with its secret; a mismatch releases the candidate without
// killing the sender.
type Candidate struct {
	SessionID      string   `json:"session_id"`
	IceCredentials IceCreds `json:"ice_credentials"`
}

// JoinRoomResponse is the success body of POST /v1/session/join.
type JoinRoomResponse struct {
	Candidates []Candidate `json:"candidates"`
	// RelayAddr / RelayForwardingDisabled: see CreateSessionResponse.
	RelayAddr               string `json:"relay_addr,omitempty"`
	RelayForwardingDisabled bool   `json:"relay_forwarding_disabled,omitempty"`
}

// JoinSessionRequest is the body of POST /v1/session/<id>/pair.
type JoinSessionRequest struct {
	ClientVersion string `json:"client_version"`
	// Nonce, when set, makes the pair idempotent: a retry carrying the
	// same nonce after a lost response gets the same answer again instead
	// of 409 "already paired". Random, at most MaxJoinNonceLen chars.
	Nonce string `json:"nonce,omitempty"`
}

// MaxJoinNonceLen bounds JoinSessionRequest.Nonce.
const MaxJoinNonceLen = 64

// JoinSessionResponse is the success body of POST /v1/session/<id>/pair.
type JoinSessionResponse struct {
	SessionID          string   `json:"session_id"`
	PeerIceCredentials IceCreds `json:"peer_ice_credentials"`
	YourIceCredentials IceCreds `json:"your_ice_credentials"`
	RoleToken          string   `json:"role_token"`
	// RelayAddr / RelayForwardingDisabled: see CreateSessionResponse.
	RelayAddr               string `json:"relay_addr,omitempty"`
	RelayForwardingDisabled bool   `json:"relay_forwarding_disabled,omitempty"`
}

// WaitRequest is the body of POST /v1/session/<id>/wait. It carries no
// fields — the session in the path and the sender's role token (bearer)
// are the only inputs.
type WaitRequest struct{}

// WaitResponse is the body the sender sees once a receiver pairs.
type WaitResponse struct {
	PeerIceCredentials IceCreds `json:"peer_ice_credentials"`
	// PairID fences the tentative pairing: the sender confirms with it after
	// PAKE succeeds and passes it on a conditional release, so a stale
	// release cannot tear down a newer receiver's pairing.
	PairID string `json:"pair_id,omitempty"`
}

// SessionStateResponse is the body of GET /v1/session/<id>/state, used by
// the sender's disconnect watcher while it is accepting a receiver's QUIC
// connection. State is "waiting" or "paired"; PairID identifies the current
// pairing so the sender can tell its expected pairing from a newer
// candidate that paired after a release.
type SessionStateResponse struct {
	State  string `json:"state"`
	PairID string `json:"pair_id,omitempty"`
}

// ReleaseRequest is the body of POST /v1/session/<id>/release.
// A sender uses it after a failed PAKE to return its session to the room;
// a receiver uses it when a candidate trial fails before the sender does.
type ReleaseRequest struct {
	// PairID, when set by the sender, makes the release conditional: only
	// the pairing with this ID is released. A late sender reacting to a
	// stale candidate must not tear down a newer receiver that paired the
	// same session in the meantime.
	PairID string `json:"pair_id,omitempty"`
	// Nonce is the receiver's Pair request nonce. It lets a receiver clean
	// up a tentative pairing whose Pair response was lost or canceled before
	// the receiver learned its role token.
	Nonce string `json:"nonce,omitempty"`
}

// ConfirmRequest is the body of POST /v1/session/<id>/confirm. The sender
// confirms the pairing only after PAKE succeeds; until then the server can
// expire it back into the room.
type ConfirmRequest struct {
	PairID string `json:"pair_id"`
}

// CandidatesPushRequest is the body of POST /v1/session/<id>/candidates.
type CandidatesPushRequest struct {
	Candidates []string `json:"candidates"`
}

// CandidatesPullResponse is the body of GET /v1/session/<id>/candidates.
type CandidatesPullResponse struct {
	Candidates []string `json:"candidates"`
	NextSince  int      `json:"next_since"`
}

// RelayAllocateRequest is the body of POST /v1/relay/allocate.
type RelayAllocateRequest struct {
	SessionID string `json:"session_id"`
}

// RelayAllocateResponse is the body returned on relay allocation.
//
// ForwardingDisabled is set when the server does pairing + STUN only and
// won't carry data. RelayAddr is still returned (it's the STUN server);
// the client uses it for srflx gathering but skips the relay fallback.
// omitempty so older servers round-trip as false (forwarding capable).
//
// BudgetExhausted is set when the relay's daily byte budget is already
// spent. Like ForwardingDisabled it lets the client fail fast with a
// specific reason instead of dialing a slot that can't forward.
//
// TCPFallback is set when the relay also accepts peers over a WebSocket at
// GET /v1/relay/ws, for networks that block UDP. Older servers omit it.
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

// HealthResponse is the body of GET /health. Deliberately minimal: a
// pure liveness signal (plus the 200/503 status code) with no version or
// uptime, so an unauthenticated caller learns nothing about the build.
// Version and uptime live on the gated /metrics for operators who need them.
type HealthResponse struct {
	Status string `json:"status"`
}

// RelayStatusResponse is the body of GET /v1/relay/status.
//
// State is one of:
//
//	active   – allocation is live, forwarding traffic
//	evicted  – allocation was torn down (see Reason)
//	unknown  – no allocation for this session_id
//
// Reason is set only when State == "evicted"; valid values are
// relay.ReasonCapHit and relay.ReasonIdle.
//
// LimitBytes is populated when Reason == ReasonCapHit. It is omitempty
// so older servers that don't set it round-trip as zero and the CLI
// falls back to the generic message instead of saying "0 MiB".
type RelayStatusResponse struct {
	State      string `json:"state"`
	Reason     string `json:"reason,omitempty"`
	LimitBytes uint64 `json:"limit_bytes,omitempty"`
}

// ErrorResponse is the body of any 4xx/5xx response.
type ErrorResponse struct {
	Error string `json:"error"`
}

// IceCreds is a tiny ICE-credentials triple used during candidate exchange.
type IceCreds struct {
	Ufrag string `json:"ufrag"`
	Pwd   string `json:"pwd"`
}

// internal: a session lives in the server's in-memory table.
//
// RoomID is the opaque client-derived room identifier (code.RoomID). Neither
// the literal 4-letter room nor the 6-letter PAKE secret reaches the server;
// the ID itself is low-entropy (18-bit room space), not secret.
//
// SenderRateKey / ReceiverRateKey are the rate-limit identities (raw v4, /64 for v6) — they're what
// indexes ipCounts and ipBucket, and they're stored separately so the
// decrement on session teardown lands on the same map key the
// increment used.
type session struct {
	ID              string
	RoomID          string
	SenderRateKey   string
	SenderICE       IceCreds
	SenderToken     string
	ReceiverRateKey string
	ReceiverICE     IceCreds
	ReceiverToken   string
	ReceiverNonce   string // JoinSessionRequest.Nonce of the receiver that paired
	PairID          string // explicit pairing generation token (empty while waiting)
	Confirmed       bool   // sender confirmed PAKE success
	State           string // "waiting" | "paired"
	CreatedAt       time.Time
	PairedAt        time.Time
	// LastSeen is touched by the sender's /wait long-poll (recurs every
	// LongPollTimeout while the client is alive). Sessions whose client
	// stopped polling are reclaimed after AbandonedTTL instead of
	// holding a per-IP slot for the full UnpairedTTL.
	LastSeen           time.Time
	SenderCandidates   []string
	ReceiverCandidates []string
	// relayToken is the shared relay token for the current pairing,
	// allocated lazily on the first AllocateRelay call and reused for
	// the other peer in that pairing — both peers MUST end up with the
	// same token for the relay's source-addr de-mux to pair them. It is
	// cleared when a tentative pairing is released so an abandoned
	// receiver cannot hold one of the token's two relay peer slots.
	relayToken    relay.Token
	relayTokenSet bool
	waiters       chan struct{}
}

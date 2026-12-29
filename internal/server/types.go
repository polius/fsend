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
// Slot is required: the argon2id-stretched lookup key the client derives
// from its locally-generated code (internal/code.Slot). The raw code
// never reaches the server — it is the PAKE secret, and a server that
// knew it could MITM the transfer. The server only matches the two
// peers that derived the same slot.
type CreateSessionRequest struct {
	ClientVersion string `json:"client_version"`
	Slot          string `json:"slot"`
	// Browser marks a browser client (which uses WebRTC DataChannel
	// transport instead of raw UDP ICE).
	Browser bool `json:"browser,omitempty"`
}

// CreateSessionResponse is the success body of POST /v1/session.
//
// There is no code (or slot) field: the client generated the code and
// owns it; the server has nothing to add.
//
// RoleToken is an opaque bearer credential the sender includes on
// subsequent /candidates calls so the server can route candidate batches
// to the right side without relying on source IP. Without this, two
// peers behind the same NAT can't disambiguate.
type CreateSessionResponse struct {
	SessionID      string   `json:"session_id"`
	IceCredentials IceCreds `json:"ice_credentials"`
	TTLSeconds     int      `json:"ttl_seconds"`
	ServerVersion  string   `json:"server_version"`
	RoleToken      string   `json:"role_token"`
	// RelayAddr is the server-wide STUN/relay address, so the client can
	// gather srflx candidates without allocating a slot. Empty if no relay.
	RelayAddr string `json:"relay_addr,omitempty"`
	// RelayForwardingDisabled: relay answers STUN but won't carry data, so a
	// client whose ICE fails fails fast instead of a doomed alloc. omitempty:
	// absent/false both mean "try the relay" (matches old servers).
	RelayForwardingDisabled bool `json:"relay_forwarding_disabled,omitempty"`
}

// JoinSessionRequest is the body of POST /v1/session/<slot>/join.
type JoinSessionRequest struct {
	ClientVersion string `json:"client_version"`
	// Browser marks a browser client (WebRTC DataChannel transport).
	Browser bool `json:"browser,omitempty"`
	// Nonce, when set, makes the join idempotent: a retry carrying the
	// same nonce after a lost response gets the same answer again instead
	// of 409 "already paired". Random, at most MaxJoinNonceLen chars.
	Nonce string `json:"nonce,omitempty"`
}

// MaxJoinNonceLen bounds JoinSessionRequest.Nonce.
const MaxJoinNonceLen = 64

// JoinSessionResponse is the success body of POST /v1/session/<slot>/join.
type JoinSessionResponse struct {
	SessionID          string   `json:"session_id"`
	PeerIceCredentials IceCreds `json:"peer_ice_credentials"`
	YourIceCredentials IceCreds `json:"your_ice_credentials"`
	RoleToken          string   `json:"role_token"`
	// RelayAddr / RelayForwardingDisabled: see CreateSessionResponse.
	RelayAddr               string `json:"relay_addr,omitempty"`
	RelayForwardingDisabled bool   `json:"relay_forwarding_disabled,omitempty"`
	// PeerBrowser is true when the sender that created the session is a browser.
	PeerBrowser bool `json:"peer_browser,omitempty"`
}

// WaitRequest is the body of POST /v1/session/<slot>/wait. It carries no
// fields today — the slot in the path and the sender's role token (bearer)
// are the only inputs — but is kept as a named type so the wire shape has
// somewhere to grow.
type WaitRequest struct{}

// WaitResponse is the body the sender sees once a receiver pairs.
type WaitResponse struct {
	PeerIceCredentials IceCreds `json:"peer_ice_credentials"`
	// PeerBrowser is true when the joined receiver is a browser client.
	PeerBrowser bool `json:"peer_browser,omitempty"`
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

// SignalPushRequest is the body of POST /v1/session/<id>/signal.
//
// Payload is an opaque, bounded signaling message (WebRTC SDP or ICE
// candidate JSON). The server stores and relays it without interpreting it.
type SignalPushRequest struct {
	Payload string `json:"payload"`
}

// SignalPullResponse is the body of GET /v1/session/<id>/signal.
type SignalPullResponse struct {
	Messages  []string `json:"messages"`
	NextSince int      `json:"next_since"`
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
	// WSTicket is a single-use, short-lived credential for browser clients
	// that cannot attach HTTP auth headers to a WebSocket upgrade. They
	// offer it through Sec-WebSocket-Protocol instead.
	WSTicket string `json:"ws_ticket,omitempty"`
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
// SenderRateKey / ReceiverRateKey are the rate-limit identities (raw v4, /64 for v6) — they're what
// indexes ipCounts and ipBucket, and they're stored separately so the
// decrement on session teardown lands on the same map key the
// increment used.
type session struct {
	ID              string
	Slot            string // argon2id stretch of the code — the server never holds the code itself
	SenderRateKey   string
	SenderICE       IceCreds
	SenderToken     string
	ReceiverRateKey string
	ReceiverICE     IceCreds
	ReceiverToken   string
	ReceiverNonce   string // JoinSessionRequest.Nonce of the receiver that paired
	State           string // "waiting" | "paired" | "complete"
	CreatedAt       time.Time
	PairedAt        time.Time
	// LastSeen is touched by the sender's /wait long-poll (recurs every
	// LongPollTimeout while the client is alive). Sessions whose client
	// stopped polling are reclaimed after AbandonedTTL instead of
	// holding a per-IP slot for the full UnpairedTTL.
	LastSeen           time.Time
	SenderBrowser      bool
	ReceiverBrowser    bool
	SenderCandidates   []string
	ReceiverCandidates []string
	// relayToken is the shared relay session token, allocated lazily on
	// the first AllocateRelay call and reused for any subsequent calls
	// in the same session — both peers MUST end up with the same token
	// for the relay's source-addr de-mux to pair them.
	relayToken    relay.Token
	relayTokenSet bool
	waiters       chan struct{}
	// senderSignals and receiverSignals are opaque peer-to-peer signaling
	// messages (WebRTC SDP/ICE) exchanged through push/pullSignal.
	senderSignals   []string
	receiverSignals []string
	// wsTickets are browser WebSocket auth tickets minted alongside the
	// relay allocation. Guarded by Server.mu like the rest of the session.
	wsTickets []wsTicketEntry
}

type wsTicketEntry struct {
	ticket  string
	expires time.Time
}

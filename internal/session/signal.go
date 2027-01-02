package session

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/protocol"
	"github.com/polius/fsend/internal/server"
	"github.com/polius/fsend/internal/signaling"
)

// Inner signal kinds. Bodies are the JSON encodings of server.IceCreds /
// CandidatesPushRequest / ControlMessage, signed as raw bytes.
const (
	SignalKindCandidate = "candidate"
	SignalKindControl   = "control"
)

// SignalChannel signs outbound signaling envelopes and verifies inbound
// envelopes for one session epoch and role. It keeps the sequence counters
// and rejects stale or unauthenticated data before callers parse it.
type SignalChannel struct {
	client    *signaling.Client
	sessionID string
	token     string
	epoch     uint64
	role      string
	id        *code.Identity

	mu       sync.Mutex
	sendMu   sync.Mutex // serializes seq assignment + upload so the server sees strictly increasing seq
	nextSeq  uint64
	lastSeen map[string]uint64
}

// NewSignalChannel creates a channel for role ("sender" or "receiver") in
// one session epoch.
func NewSignalChannel(client *signaling.Client, sessionID, token string, epoch uint64, role string, id *code.Identity) *SignalChannel {
	return &SignalChannel{
		client:    client,
		sessionID: sessionID,
		token:     token,
		epoch:     epoch,
		role:      role,
		id:        id,
		lastSeen:  map[string]uint64{},
	}
}

// Signal is one verified inbound signaling envelope.
type Signal struct {
	Seq  uint64
	Kind string
	Body []byte
}

// Send signs body under kind with the next sequence number and uploads it.
// Sends are serialized: the server rejects any envelope whose seq is not
// above the highest already accepted for the role/epoch, so letting two
// concurrent uploads race would silently drop the lower-seq one.
func (c *SignalChannel) Send(ctx context.Context, kind string, body []byte) error {
	if len(body) > protocol.MaxSignalingBlobBytes {
		return fmt.Errorf("signaling body too large: %d bytes", len(body))
	}
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	c.mu.Lock()
	c.nextSeq++
	seq := c.nextSeq
	c.mu.Unlock()
	input, err := protocol.SignalInput(c.id.SlotBytes, c.sessionID, c.epoch, c.role, seq, kind, body)
	if err != nil {
		return err
	}
	sig, err := protocol.Sign(c.id.Private, input)
	if err != nil {
		return err
	}
	env := server.SignalEnvelope{
		Slot:      c.id.Slot,
		SessionID: c.sessionID,
		Epoch:     c.epoch,
		Role:      c.role,
		Seq:       seq,
		Kind:      kind,
		Body:      protocol.EncodeBlob(body),
		Signature: protocol.Hex(sig),
	}
	return c.client.PushSignal(ctx, c.sessionID, c.token, env)
}

// Pull fetches, verifies and returns the other role's envelopes with
// sequence numbers above the last seen value.
func (c *SignalChannel) Pull(ctx context.Context) ([]Signal, error) {
	other := "receiver"
	if c.role == "receiver" {
		other = "sender"
	}
	c.mu.Lock()
	after := c.lastSeen[other]
	c.mu.Unlock()
	envelopes, err := c.client.PullSignals(ctx, c.sessionID, c.token, after)
	if err != nil {
		return nil, err
	}
	var out []Signal
	last := after
	for _, env := range envelopes {
		if env.SessionID != c.sessionID || env.Epoch != c.epoch || env.Role != other ||
			len(env.Kind) == 0 || len(env.Kind) > 64 {
			return nil, fmt.Errorf("%w: signaling envelope state mismatch", fserrors.ErrPeerAuthFailed)
		}
		if env.Seq <= last {
			return nil, fmt.Errorf("%w: stale or duplicate signaling sequence", fserrors.ErrPeerAuthFailed)
		}
		slot, err := protocol.ParseSlot(env.Slot)
		if err != nil || !bytes.Equal(slot, c.id.SlotBytes) {
			return nil, fmt.Errorf("%w: signaling slot mismatch", fserrors.ErrPeerAuthFailed)
		}
		body, err := protocol.DecodeBlob(env.Body)
		if err != nil || len(body) > protocol.MaxSignalingBlobBytes {
			return nil, fmt.Errorf("%w: malformed signaling body", fserrors.ErrPeerAuthFailed)
		}
		sig, err := protocol.ParseSignature(env.Signature)
		if err != nil {
			return nil, fmt.Errorf("%w: malformed signaling signature", fserrors.ErrPeerAuthFailed)
		}
		input, err := protocol.SignalInput(slot, c.sessionID, c.epoch, env.Role, env.Seq, env.Kind, body)
		if err != nil {
			return nil, fmt.Errorf("%w: malformed signaling input", fserrors.ErrPeerAuthFailed)
		}
		if !protocol.Verify(c.id.Public, input, sig) {
			return nil, fmt.Errorf("%w: invalid signaling signature", fserrors.ErrPeerAuthFailed)
		}
		last = env.Seq
		out = append(out, Signal{Seq: env.Seq, Kind: env.Kind, Body: body})
	}
	if last != after {
		c.mu.Lock()
		c.lastSeen[other] = last
		c.mu.Unlock()
	}
	return out, nil
}

// SendCandidates publishes one batch of local ICE candidates.
func (c *SignalChannel) SendCandidates(ctx context.Context, candidates []string) error {
	body, err := json.Marshal(server.CandidatesPushRequest{Candidates: candidates})
	if err != nil {
		return err
	}
	return c.Send(ctx, SignalKindCandidate, body)
}

// SendControl publishes one path-control message.
func (c *SignalChannel) SendControl(ctx context.Context, control string) error {
	body, err := json.Marshal(server.ControlMessage{Control: control})
	if err != nil {
		return err
	}
	return c.Send(ctx, SignalKindControl, body)
}

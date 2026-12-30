// Package session holds the shared pairing, transport and retry primitives
// used by both the CLI and embedded clients so their connection rules cannot
// drift apart.
package session

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/quicconn"
)

// MaxPairAuthFailures is the hard per-code budget for failed PAKEs on the
// sender. Three wrong codes end the pairing round: the listener is closed,
// the code is dead, and the user must start a new transfer. It is not a rate
// limit and a reconnect cannot reset it.
//
// Ten was the old LAN cap (maxLANAuthFailures). It never ended the send, so
// an attacker got ten guesses per round and a fresh ten after every
// re-announce. Three is the online bound the security notes assume; the code
// has ~45.2 bits, so three guesses leave ~43.6 effective bits. Five would be
// defensible if typo lockout proves painful in practice.
const MaxPairAuthFailures = 3

// Budget counts failed PAKEs against the code that opened the pairing round.
// It lives on the sender session, so it survives listener re-creation,
// re-announcements, and a receiver that reconnects within the same round. It
// is keyed by the code itself: the full-strength resume secret used after a
// successful pairing is ignored, and a new code (a new process) starts a new
// budget.
//
// Only the sender sees direct-path PAKE failures, so only the sender can
// enforce this. Relay-path probes of unknown slots never reach the sender
// (the server returns 404), so those stay bounded by the server's
// per-network rate limit.
type Budget struct {
	mu    sync.Mutex
	code  string
	fails int
}

// NewBudget returns the PAKE failure budget for code.
func NewBudget(code string) *Budget { return &Budget{code: code} }

// Fail charges one failed PAKE to the code and reports whether that failure
// exhausted the budget. key is the secret the listener was opened with, not
// the peer's guess: a listener running on the resume key is full-strength,
// so its failures are not charged to the code.
func (b *Budget) Fail(key string) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if key != b.code {
		return false
	}
	b.fails++
	return b.fails >= MaxPairAuthFailures
}

// FailPassword charges a failed password attempt to the code itself. The
// password gate runs after a successful PAKE has switched the session to its
// resume key, so Fail(key) would never charge it.
func (b *Budget) FailPassword() bool {
	if b == nil {
		return false
	}
	return b.Fail(b.code)
}

// Failures reports the charged failures so far (tests and UX).
func (b *Budget) Failures() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fails
}

// Accepter is the part of quicconn.Listener AcceptCounting uses.
type Accepter interface {
	Accept(ctx context.Context) (*quicconn.AcceptResult, error)
}

// AcceptCounting accepts the next authenticated connection, absorbing failed
// handshakes. A failed PAKE is charged to the code's budget; the
// MaxPairAuthFailures-th one ends the code with ErrTooManyPairingFailures.
// Nothing else is charged: a version or group mismatch, a malformed frame
// that never reached the PAKE, and a transport error before the peer
// committed to a guess are not code guesses, and charging them would let an
// attacker burn the budget without guessing.
//
// A nil budget keeps the old re-Accept behaviour: absorb failures and keep
// accepting until the context ends. Mid-transfer re-Accepts use that (the
// code is already spent; the resume key is full-strength).
func AcceptCounting(ctx context.Context, ln Accepter, key string, budget *Budget) (*quicconn.AcceptResult, error) {
	for {
		res, err := ln.Accept(ctx)
		if err == nil {
			return res, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !errors.Is(err, quicconn.ErrHandshakeFailed) {
			return nil, err
		}
		if errors.Is(err, quicconn.ErrMalformedPake) {
			continue
		}
		if errors.Is(err, fserrors.ErrPeerAuthFailed) && budget.Fail(key) {
			return nil, fmt.Errorf("%w: %v", fserrors.ErrTooManyPairingFailures, err)
		}
	}
}

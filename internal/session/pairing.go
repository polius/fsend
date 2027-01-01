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
// sender and candidate PAKE handshakes on the receiver. A code survives
// candidate collisions and typos until this cap; then the listener is closed,
// the code is dead, and the user must start a new transfer. It is not a rate
// limit and a reconnect cannot reset it.
//
// Both sides enforce the cap against attempts before evaluating/starting
// them, so concurrent handshakes cannot overshoot it. With a six-letter PAKE
// secret (23^6 ≈ 1.48×10^8, ~27.1 bits), 20 guesses leave the worst-case
// per-code guess probability at 20 / 23^6 ≈ 1.35×10^-7. Twenty is also just
// above the 15 other waiters a default room (cap 16) can hold, and far above
// benign collisions: at 1,000,000 concurrent senders the average is ~1.8
// failed attempts and the probability of reaching 20 is under 1e-14.
const MaxPairAuthFailures = 20

// PairWarningThreshold is the failed-attempt count at which the sender
// starts warning the user that someone (or a room collision) is trying
// wrong codes, while still keeping the code alive until the hard cap.
// Eight is chosen from the collision rate: at 1,000,000 concurrent senders
// a sender sees ~1.8 wrong-candidate attempts on average, and a threshold
// of 8 keeps benign warnings under ~0.1%, while still warning long before
// the hard cap.
const PairWarningThreshold = 8

// Budget counts failed PAKEs against the secret that opened the pairing
// round. It lives on the sender session, so it survives listener
// re-creation, re-announcements, room collisions, and a receiver that
// reconnects within the same round. It is keyed by the code's PAKE secret:
// the full-strength resume secret used after a successful pairing is
// ignored, and a new code (a new process) starts a new budget.
//
// Only the sender sees direct-path PAKE failures, so only the sender can
// enforce this. Server-side room lookups never reach a sender unless a
// receiver pairs a candidate, and that candidate's trial charges the
// budget the same way.
type Budget struct {
	mu       sync.Mutex
	key      string
	fails    int
	attempts int
	warned   bool
	warnFn   func(int)
}

// NewBudget returns the PAKE failure budget for secret.
func NewBudget(secret string) *Budget { return &Budget{key: secret} }

// SetWarn installs a callback fired once when the failure count reaches
// PairWarningThreshold. The callback runs without the budget lock held.
func (b *Budget) SetWarn(fn func(int)) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.warnFn = fn
	b.mu.Unlock()
}

// AllowAttempt reserves one sender-side PAKE confirmation check for key. It
// is called immediately before the sender evaluates a well-formed peer PAKE
// message, so stalled or early-closing connections do not spend the budget
// and concurrent in-flight handshakes cannot exceed MaxPairAuthFailures. A
// listener running on the full-strength resume secret is uncapped.
func (b *Budget) AllowAttempt(key string) bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if key != b.key {
		return true
	}
	if b.attempts >= MaxPairAuthFailures {
		return false
	}
	b.attempts++
	return true
}

// ChargeResult describes one charged PAKE failure.
type ChargeResult struct {
	Count     int  // failures charged so far
	Warn      bool // this failure crossed PairWarningThreshold
	Exhausted bool // this failure reached MaxPairAuthFailures
}

// Charge records one failed PAKE against key and returns the resulting
// budget state. A listener running on the resume key is full-strength, so
// its failures are not charged to the short code.
func (b *Budget) Charge(key string) ChargeResult {
	return b.charge(key, true)
}

// charge records a failure. allowWarn is false for password-gate failures so
// they consume the code's guess budget without emitting the PAKE-collision
// warning.
func (b *Budget) charge(key string, allowWarn bool) ChargeResult {
	if b == nil {
		return ChargeResult{}
	}
	b.mu.Lock()
	if key != b.key {
		count := b.fails
		b.mu.Unlock()
		return ChargeResult{Count: count}
	}
	b.fails++
	res := ChargeResult{
		Count:     b.fails,
		Exhausted: b.fails >= MaxPairAuthFailures,
	}
	if allowWarn && !b.warned && b.fails >= PairWarningThreshold {
		b.warned = true
		res.Warn = true
	}
	hook := b.warnFn
	b.mu.Unlock()
	if res.Warn && hook != nil {
		hook(res.Count)
	}
	return res
}

// Fail charges one failed PAKE and reports whether that failure exhausted
// the budget.
func (b *Budget) Fail(key string) bool { return b.Charge(key).Exhausted }

// FailPassword charges a failed password attempt to the code itself. The
// password gate runs after a successful PAKE has switched the session to its
// resume key, so Fail(key) would never charge it.
func (b *Budget) FailPassword() bool {
	if b == nil {
		return false
	}
	return b.charge(b.key, false).Exhausted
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

// AcceptOptions controls AcceptCountingWith.
type AcceptOptions struct {
	// StopOnAuthFailure returns the failed-PAKE error to the caller instead
	// of absorbing it and continuing to accept. The sender's server path
	// uses this so it can release the tentative pairing and re-wait for the
	// next candidate receiver; the LAN path absorbs failures and keeps
	// listening on the same socket.
	StopOnAuthFailure bool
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
	return AcceptCountingWith(ctx, ln, key, budget, AcceptOptions{})
}

// AcceptCountingWith is AcceptCounting with per-path options.
func AcceptCountingWith(ctx context.Context, ln Accepter, key string, budget *Budget, opts AcceptOptions) (*quicconn.AcceptResult, error) {
	for {
		res, err := ln.Accept(ctx)
		if err == nil {
			return res, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, fserrors.ErrTooManyPairingFailures) {
			return nil, err
		}
		if !errors.Is(err, quicconn.ErrHandshakeFailed) {
			return nil, err
		}
		if errors.Is(err, quicconn.ErrMalformedPake) {
			continue
		}
		if errors.Is(err, fserrors.ErrPeerAuthFailed) {
			charged := budget.Charge(key)
			if charged.Exhausted {
				return nil, fmt.Errorf("%w: %v", fserrors.ErrTooManyPairingFailures, err)
			}
			if opts.StopOnAuthFailure && key == budgetKey(budget) {
				return nil, fmt.Errorf("%w: %v", fserrors.ErrPeerAuthFailed, err)
			}
		}
	}
}

// budgetKey returns the key a budget charges, or "" for nil. Used only to
// tell whether StopOnAuthFailure applies to this listener (a resume-key
// listener is not charged and not a candidate collision).
func budgetKey(b *Budget) string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.key
}

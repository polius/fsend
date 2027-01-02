// Package session holds the shared pairing, transport and retry primitives
// used by both the CLI and embedded clients so their connection rules cannot
// drift apart.
package session

import (
	"context"
	"errors"
	"sync"

	"github.com/polius/fsend/internal/quicconn"
)

// MaxPasswordFailures caps wrong-password attempts across reconnect rounds.
// It is deliberately separate from PAKE failures: a wrong code merely
// fails a handshake and is bounded by timeouts/requeues, while password
// guesses are capped and backed off here.
const MaxPasswordFailures = 3

// PasswordBudget counts failed password attempts across the sender's
// reconnection rounds.
type PasswordBudget struct {
	mu    sync.Mutex
	fails int
}

// NewPasswordBudget creates an empty password-failure budget.
func NewPasswordBudget() *PasswordBudget { return &PasswordBudget{} }

// Fail charges one failed password attempt and reports whether the budget
// is exhausted.
func (b *PasswordBudget) Fail() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.fails++
	return b.fails >= MaxPasswordFailures
}

// Failures reports charged password failures.
func (b *PasswordBudget) Failures() int {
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

// AcceptCounting accepts the next authenticated connection, absorbing
// failed handshakes until the context ends. There is no per-code PAKE kill
// switch: callers bound the wait with their accept timeout and requeue on
// failure.
func AcceptCounting(ctx context.Context, ln Accepter) (*quicconn.AcceptResult, error) {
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
	}
}

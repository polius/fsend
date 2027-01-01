package session

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/quicconn"
)

type fakeAccepter struct{ errs []error }

func (f *fakeAccepter) Accept(context.Context) (*quicconn.AcceptResult, error) {
	if len(f.errs) == 0 {
		return &quicconn.AcceptResult{}, nil
	}
	err := f.errs[0]
	f.errs = f.errs[1:]
	return nil, err
}

func authFailure() error {
	return fmt.Errorf("%w: %w", quicconn.ErrHandshakeFailed, fserrors.ErrPeerAuthFailed)
}

func TestBudget_WarnsAtThresholdAndCaps(t *testing.T) {
	const secret = "efgjkm"
	b := NewBudget(secret)
	if MaxPairAuthFailures != 20 {
		t.Fatalf("MaxPairAuthFailures = %d, want 20", MaxPairAuthFailures)
	}
	var warns []int
	b.SetWarn(func(n int) { warns = append(warns, n) })
	for i := 1; i < MaxPairAuthFailures; i++ {
		res := b.Charge(secret)
		if res.Exhausted {
			t.Fatalf("failure %d exhausted a budget of %d", i, MaxPairAuthFailures)
		}
		if res.Warn != (i == PairWarningThreshold) {
			t.Fatalf("failure %d: warn = %v, want %v", i, res.Warn, i == PairWarningThreshold)
		}
	}
	if len(warns) != 1 || warns[0] != PairWarningThreshold {
		t.Fatalf("warnings = %v, want one at %d", warns, PairWarningThreshold)
	}
	res := b.Charge(secret)
	if !res.Exhausted {
		t.Fatalf("failure %d did not exhaust the budget", MaxPairAuthFailures)
	}
	if got := b.Failures(); got != MaxPairAuthFailures {
		t.Fatalf("failures = %d, want %d", got, MaxPairAuthFailures)
	}
}

// A resume secret is full-strength and must not spend the short secret's
// guesses (it also must not reset them).
func TestBudget_ResumeSecretNotCharged(t *testing.T) {
	b := NewBudget("efgjkm")
	if b.Fail("resume-secret") {
		t.Fatal("a resume-key failure exhausted the code budget")
	}
	if got := b.Failures(); got != 0 {
		t.Fatalf("failures = %d, want 0", got)
	}
}

// The password gate runs after pairing switched the session to its resume
// key; its failures still charge the code budget.
// Concurrent handshakes cannot overshoot the sender's attempt budget.
func TestBudget_AllowAttemptStrictlyCapsConcurrent(t *testing.T) {
	const secret = "efgjkm"
	b := NewBudget(secret)
	var allowed atomic.Int32
	var wg sync.WaitGroup
	for range 100 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if b.AllowAttempt(secret) {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := allowed.Load(); got != MaxPairAuthFailures {
		t.Fatalf("allowed %d attempts, want exactly %d", got, MaxPairAuthFailures)
	}
	if b.AllowAttempt(secret) {
		t.Fatal("allowed an attempt past the cap")
	}
	if !b.AllowAttempt("resume-secret") {
		t.Fatal("a resume-secret handshake was capped by the short code budget")
	}
}

// The attempt limiter rejecting a handshake is terminal for the sender, not
// a failed guess to absorb.
func TestAcceptCounting_TerminalAttemptLimit(t *testing.T) {
	const secret = "efgjkm"
	err := fmt.Errorf("%w: %w", quicconn.ErrHandshakeFailed, fserrors.ErrTooManyPairingFailures)
	_, got := AcceptCountingWith(context.Background(), &fakeAccepter{errs: []error{err}}, secret, NewBudget(secret), AcceptOptions{})
	if !errors.Is(got, fserrors.ErrTooManyPairingFailures) {
		t.Fatalf("AcceptCountingWith = %v, want ErrTooManyPairingFailures", got)
	}
}

func TestBudget_FailPasswordCharges(t *testing.T) {
	b := NewBudget("efgjkm")
	for i := 1; i <= MaxPairAuthFailures; i++ {
		if got, want := b.FailPassword(), i == MaxPairAuthFailures; got != want {
			t.Fatalf("failPassword %d = %v, want %v", i, got, want)
		}
	}
	if got := b.Failures(); got != MaxPairAuthFailures {
		t.Fatalf("failures = %d, want %d", got, MaxPairAuthFailures)
	}
}

func TestAcceptCounting_CodeBudget(t *testing.T) {
	const secret = "efgjkm"
	gaveUp := fmt.Errorf("%w: timeout", quicconn.ErrHandshakeFailed)
	notAGuess := fmt.Errorf("%w: %w", quicconn.ErrHandshakeFailed, fserrors.ErrIncompatibleVersion)
	malformed := fmt.Errorf("%w: %w: %w", quicconn.ErrHandshakeFailed, fserrors.ErrPeerAuthFailed, quicconn.ErrMalformedPake)

	b := NewBudget(secret)
	mixed := &fakeAccepter{errs: []error{authFailure(), gaveUp, malformed, notAGuess, authFailure()}}
	if _, err := AcceptCounting(context.Background(), mixed, secret, b); err != nil {
		t.Fatalf("two guesses ended the code early: %v", err)
	}
	if got := b.Failures(); got != 2 {
		t.Fatalf("charged %d failures, want 2", got)
	}

	// Fill up to one short of the cap, then the next failure ends it.
	for b.Failures() < MaxPairAuthFailures-1 {
		b.Charge(secret)
	}
	if _, err := AcceptCounting(context.Background(), &fakeAccepter{errs: []error{authFailure()}}, secret, b); !errors.Is(err, fserrors.ErrTooManyPairingFailures) {
		t.Fatalf("cap-th guess = %v, want ErrTooManyPairingFailures", err)
	}

	b2 := NewBudget(secret)
	b2.Charge(secret)
	if _, err := AcceptCounting(context.Background(), &fakeAccepter{errs: []error{authFailure()}}, secret, b2); err != nil {
		t.Fatalf("listener restart charged again/ended early: %v", err)
	}
	if b2.Failures() != 2 {
		t.Fatalf("budget did not persist across listener: %d", b2.Failures())
	}

	b3 := NewBudget(secret)
	if _, err := AcceptCounting(context.Background(), &fakeAccepter{errs: []error{authFailure(), authFailure(), authFailure()}}, "resume-secret", b3); err != nil {
		t.Fatalf("resume-key failures ended the code: %v", err)
	}
	if got := b3.Failures(); got != 0 {
		t.Fatalf("charged %d resume-key failures to the code, want 0", got)
	}

	if _, err := AcceptCounting(context.Background(), &fakeAccepter{errs: []error{errors.New("listener closed")}}, secret, b3); err == nil {
		t.Fatal("a failed listener was retried")
	}
}

// The server path stops after one wrong candidate so it can release the
// tentative pairing and re-wait for the true receiver; the LAN path
// absorbs the failure and keeps listening.
func TestAcceptCounting_StopOnAuthFailure(t *testing.T) {
	const secret = "efgjkm"
	b := NewBudget(secret)
	ln := &fakeAccepter{errs: []error{authFailure()}}
	_, err := AcceptCountingWith(context.Background(), ln, secret, b, AcceptOptions{StopOnAuthFailure: true})
	if !errors.Is(err, fserrors.ErrPeerAuthFailed) {
		t.Fatalf("stop-on-auth err = %v, want ErrPeerAuthFailed", err)
	}
	if b.Failures() != 1 {
		t.Fatalf("failure was not charged: %d", b.Failures())
	}
	// Resume-key listeners are not candidate trials and must keep accepting.
	b2 := NewBudget(secret)
	if _, err := AcceptCountingWith(context.Background(), &fakeAccepter{errs: []error{authFailure()}}, "resume", b2, AcceptOptions{StopOnAuthFailure: true}); err != nil {
		t.Fatalf("resume listener stopped or errored: %v", err)
	}
}

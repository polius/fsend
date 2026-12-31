package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/quicconn"
	"github.com/polius/fsend/internal/session"
)

func TestPairBudget_WarnsAtThresholdAndCaps(t *testing.T) {
	const secret = "efgjkm"
	b := session.NewBudget(secret)
	var warns int
	b.SetWarn(func(int) { warns++ })
	for i := 1; i < session.MaxPairAuthFailures; i++ {
		res := b.Charge(secret)
		if res.Exhausted {
			t.Fatalf("failure %d exhausted a budget of %d", i, session.MaxPairAuthFailures)
		}
		if res.Warn != (i == session.PairWarningThreshold) {
			t.Fatalf("failure %d warn=%v, want %v", i, res.Warn, i == session.PairWarningThreshold)
		}
	}
	if warns != 1 {
		t.Fatalf("warnings = %d, want 1", warns)
	}
	if !b.Fail(secret) {
		t.Fatalf("failure %d did not exhaust the budget", session.MaxPairAuthFailures)
	}
	if got := b.Failures(); got != session.MaxPairAuthFailures {
		t.Fatalf("failures = %d, want %d", got, session.MaxPairAuthFailures)
	}
}

// A resume secret is full-strength and must not spend the code's guesses
// (it also must not reset them).
func TestPairBudget_ResumeSecretNotCharged(t *testing.T) {
	b := session.NewBudget("efgjkm")
	if b.Fail("resume") {
		t.Fatal("a resume-key failure exhausted the code budget")
	}
	if got := b.Failures(); got != 0 {
		t.Fatalf("failures = %d, want 0", got)
	}
}

// The password gate runs after pairing switched the session to its
// resume key; its failures still charge the code.
func TestPairBudget_FailPasswordCharges(t *testing.T) {
	b := session.NewBudget("efgjkm")
	for i := 1; i <= session.MaxPairAuthFailures; i++ {
		if got, want := b.FailPassword(), i == session.MaxPairAuthFailures; got != want {
			t.Fatalf("failPassword %d = %v, want %v", i, got, want)
		}
	}
	if got := b.Failures(); got != session.MaxPairAuthFailures {
		t.Fatalf("failures = %d, want %d", got, session.MaxPairAuthFailures)
	}
}

// TestPairBudget_KillsCodeOverQUIC is the transport-level guarantee:
// MaxPairAuthFailures wrong secrets on fresh connections kill the
// listener's code, a later connection is refused, and the budget is the
// sender's, not the peer's.
func TestPairBudget_KillsCodeOverQUIC(t *testing.T) {
	const secret = "efgjkm"
	ln, err := quicconn.ListenAddr("127.0.0.1:0", secret)
	if err != nil {
		t.Fatalf("ListenAddr: %v", err)
	}
	addr := ln.Addr().String()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	budget := session.NewBudget(secret)
	// Pre-charge to just short of the cap so the transport-level test can
	// exercise the final few handshakes without waiting through the
	// listener's exponential failed-handshake penalty MaxPairAuthFailures times.
	for i := 0; i < session.MaxPairAuthFailures-3; i++ {
		budget.Charge(secret)
	}
	type outcome struct {
		res *quicconn.AcceptResult
		err error
	}
	ch := make(chan outcome, 1)
	go func() {
		res, err := session.AcceptCounting(ctx, ln, secret, budget)
		_ = ln.Close()
		ch <- outcome{res, err}
	}()

	for i := 0; i < 3; i++ {
		dctx, dcancel := context.WithTimeout(ctx, 10*time.Second)
		_, derr := quicconn.Dial(dctx, addr, "wrong-secret-"+string(rune('a'+i)))
		dcancel()
		if derr == nil {
			t.Fatalf("wrong secret %d authenticated", i)
		}
	}

	got := <-ch
	if !errors.Is(got.err, fserrors.ErrTooManyPairingFailures) {
		t.Fatalf("acceptCounting = %v, want ErrTooManyPairingFailures", got.err)
	}
	if got.res != nil {
		t.Fatal("acceptCounting returned a result after the budget was spent")
	}
	if budget.Failures() != session.MaxPairAuthFailures {
		t.Fatalf("failures = %d, want %d", budget.Failures(), session.MaxPairAuthFailures)
	}

	dctx, dcancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer dcancel()
	if _, derr := quicconn.Dial(dctx, addr, secret); derr == nil {
		t.Fatal("the code still authenticated after the budget was spent")
	}
}

// TestPairBudget_CorrectCodeAfterFailures is the usability half of the
// bound: candidate collisions and typos leave the code alive.
func TestPairBudget_CorrectCodeAfterFailures(t *testing.T) {
	const secret = "efgjkm"
	ln, err := quicconn.ListenAddr("127.0.0.1:0", secret)
	if err != nil {
		t.Fatalf("ListenAddr: %v", err)
	}
	defer ln.Close()
	addr := ln.Addr().String()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	budget := session.NewBudget(secret)
	type outcome struct {
		res *quicconn.AcceptResult
		err error
	}
	ch := make(chan outcome, 1)
	go func() {
		res, err := session.AcceptCounting(ctx, ln, secret, budget)
		ch <- outcome{res, err}
	}()

	const failures = 3 // well below PairWarningThreshold, no listener penalty storm
	for i := 0; i < failures; i++ {
		dctx, dcancel := context.WithTimeout(ctx, 10*time.Second)
		_, _ = quicconn.Dial(dctx, addr, "wrong-secret-"+string(rune('a'+i)))
		dcancel()
	}

	dctx, dcancel := context.WithTimeout(ctx, 10*time.Second)
	res, err := quicconn.Dial(dctx, addr, secret)
	dcancel()
	if err != nil {
		t.Fatalf("correct secret after %d failures: %v", failures, err)
	}
	defer res.Close()

	got := <-ch
	if got.err != nil {
		t.Fatalf("acceptCounting = %v, want success", got.err)
	}
	if got.res == nil {
		t.Fatal("acceptCounting returned no result")
	}
	if budget.Failures() != failures {
		t.Fatalf("failures = %d, want %d", budget.Failures(), failures)
	}
}

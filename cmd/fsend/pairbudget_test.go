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

func TestPairBudget_ThreeFailures(t *testing.T) {
	const code = "abc-defg-jkm"
	b := session.NewBudget(code)
	for i := 1; i < session.MaxPairAuthFailures; i++ {
		if b.Fail(code) {
			t.Fatalf("failure %d exhausted a budget of %d", i, session.MaxPairAuthFailures)
		}
	}
	if !b.Fail(code) {
		t.Fatalf("failure %d did not exhaust the budget", session.MaxPairAuthFailures)
	}
	if got := b.Failures(); got != session.MaxPairAuthFailures {
		t.Fatalf("failures = %d, want %d", got, session.MaxPairAuthFailures)
	}
}

// A resume secret is full-strength and must not spend the code's guesses
// (it also must not reset them).
func TestPairBudget_ResumeSecretNotCharged(t *testing.T) {
	b := session.NewBudget("abc-defg-jkm")
	if b.Fail("resume") {
		t.Fatal("a resume-key failure exhausted the code budget")
	}
	if got := b.Failures(); got != 0 {
		t.Fatalf("failures = %d, want 0", got)
	}
}

// The password gate runs after pairing switched the session to its
// resume key; its failures still charge the code.
func TestPairBudget_FailCodeChargesAfterResume(t *testing.T) {
	b := session.NewBudget("abc-defg-jkm")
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
// three wrong codes on fresh connections kill the listener's code, a
// fourth is refused, and the budget is the sender's, not the peer's.
func TestPairBudget_KillsCodeOverQUIC(t *testing.T) {
	const code = "abc-defg-jkm"
	ln, err := quicconn.ListenAddr("127.0.0.1:0", code)
	if err != nil {
		t.Fatalf("ListenAddr: %v", err)
	}
	addr := ln.Addr().String()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	budget := session.NewBudget(code)
	type outcome struct {
		res *quicconn.AcceptResult
		err error
	}
	ch := make(chan outcome, 1)
	go func() {
		res, err := session.AcceptCounting(ctx, ln, code, budget)
		// pairOverLAN closes the listener when the budget is spent; do the
		// same so the fourth dial sees a dead port, not a silent peer.
		_ = ln.Close()
		ch <- outcome{res, err}
	}()

	for i := 0; i < session.MaxPairAuthFailures; i++ {
		dctx, dcancel := context.WithTimeout(ctx, 10*time.Second)
		_, derr := quicconn.Dial(dctx, addr, "wrong-code-"+string(rune('a'+i)))
		dcancel()
		if derr == nil {
			t.Fatalf("wrong code %d authenticated", i)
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

	// A fresh connection after the kill is refused.
	dctx, dcancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer dcancel()
	if _, derr := quicconn.Dial(dctx, addr, code); derr == nil {
		t.Fatal("the code still authenticated after the budget was spent")
	}
}

// TestPairBudget_CorrectCodeAfterTwoFailures is the usability half of
// the bound: two typos leave the code alive.
func TestPairBudget_CorrectCodeAfterTwoFailures(t *testing.T) {
	const code = "abc-defg-jkm"
	ln, err := quicconn.ListenAddr("127.0.0.1:0", code)
	if err != nil {
		t.Fatalf("ListenAddr: %v", err)
	}
	defer ln.Close()
	addr := ln.Addr().String()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	budget := session.NewBudget(code)
	type outcome struct {
		res *quicconn.AcceptResult
		err error
	}
	ch := make(chan outcome, 1)
	go func() {
		res, err := session.AcceptCounting(ctx, ln, code, budget)
		ch <- outcome{res, err}
	}()

	for i := 0; i < session.MaxPairAuthFailures-1; i++ {
		dctx, dcancel := context.WithTimeout(ctx, 10*time.Second)
		_, _ = quicconn.Dial(dctx, addr, "wrong-code-"+string(rune('a'+i)))
		dcancel()
	}

	dctx, dcancel := context.WithTimeout(ctx, 10*time.Second)
	res, err := quicconn.Dial(dctx, addr, code)
	dcancel()
	if err != nil {
		t.Fatalf("correct code after %d failures: %v", session.MaxPairAuthFailures-1, err)
	}
	defer res.Close()

	got := <-ch
	if got.err != nil {
		t.Fatalf("acceptCounting = %v, want success", got.err)
	}
	if got.res == nil {
		t.Fatal("acceptCounting returned no result")
	}
	if budget.Failures() != session.MaxPairAuthFailures-1 {
		t.Fatalf("failures = %d, want %d", budget.Failures(), session.MaxPairAuthFailures-1)
	}
}

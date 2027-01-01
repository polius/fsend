package main

import (
	"context"
	"testing"
	"time"

	"github.com/polius/fsend/internal/quicconn"
	"github.com/polius/fsend/internal/session"
)

func TestPasswordBudget_Cap(t *testing.T) {
	b := session.NewPasswordBudget()
	for i := 1; i < session.MaxPasswordFailures; i++ {
		if b.Fail() {
			t.Fatalf("failure %d exhausted a budget of %d", i, session.MaxPasswordFailures)
		}
	}
	if !b.Fail() {
		t.Fatalf("failure %d did not exhaust the budget", session.MaxPasswordFailures)
	}
	if got := b.Failures(); got != session.MaxPasswordFailures {
		t.Fatalf("failures = %d, want %d", got, session.MaxPasswordFailures)
	}
}

// Failed PAKE guesses must not kill the code; the listener keeps accepting
// until a legitimate peer succeeds or the caller's timeout ends.
func TestAcceptCounting_WrongPAKEDoesNotKillCode(t *testing.T) {
	const secret = "7K3M9Q2X4V8BR5TZ"
	ln, err := quicconn.ListenAddr("127.0.0.1:0", secret)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	addr := ln.Addr().String()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	type outcome struct {
		res *quicconn.AcceptResult
		err error
	}
	ch := make(chan outcome, 1)
	go func() {
		res, err := session.AcceptCounting(ctx, ln)
		ch <- outcome{res, err}
	}()
	for _, wrong := range []string{"wrong-secret-1", "wrong-secret-2", "wrong-secret-3"} {
		dctx, dcancel := context.WithTimeout(ctx, 10*time.Second)
		_, derr := quicconn.Dial(dctx, addr, wrong)
		dcancel()
		if derr == nil {
			t.Fatalf("wrong secret %q authenticated", wrong)
		}
	}
	dctx, dcancel := context.WithTimeout(ctx, 10*time.Second)
	res, err := quicconn.Dial(dctx, addr, secret)
	dcancel()
	if err != nil {
		t.Fatalf("correct secret after wrong attempts: %v", err)
	}
	defer res.Close()
	got := <-ch
	if got.err != nil || got.res == nil {
		t.Fatalf("AcceptCounting = %v, %v; want success", got.res, got.err)
	}
}

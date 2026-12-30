package session

import (
	"context"
	"errors"
	"fmt"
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

func TestAcceptCounting_CodeBudget(t *testing.T) {
	const code = "abc-defg-jkm"
	authErr := fmt.Errorf("%w: %w", quicconn.ErrHandshakeFailed, fserrors.ErrPeerAuthFailed)
	gaveUp := fmt.Errorf("%w: timeout", quicconn.ErrHandshakeFailed)
	notAGuess := fmt.Errorf("%w: %w", quicconn.ErrHandshakeFailed, fserrors.ErrIncompatibleVersion)
	malformed := fmt.Errorf("%w: %w: %w", quicconn.ErrHandshakeFailed, fserrors.ErrPeerAuthFailed, quicconn.ErrMalformedPake)

	b := NewBudget(code)
	mixed := &fakeAccepter{errs: []error{authErr, gaveUp, malformed, notAGuess, authErr}}
	if _, err := AcceptCounting(context.Background(), mixed, code, b); err != nil {
		t.Fatalf("two guesses ended the code early: %v", err)
	}
	if got := b.Failures(); got != 2 {
		t.Fatalf("charged %d failures, want 2", got)
	}

	if _, err := AcceptCounting(context.Background(), &fakeAccepter{errs: []error{authErr}}, code, b); !errors.Is(err, fserrors.ErrTooManyPairingFailures) {
		t.Fatalf("third guess = %v, want ErrTooManyPairingFailures", err)
	}

	b2 := NewBudget(code)
	if _, err := AcceptCounting(context.Background(), &fakeAccepter{errs: []error{authErr, authErr}}, code, b2); err != nil {
		t.Fatalf("two guesses: %v", err)
	}
	if _, err := AcceptCounting(context.Background(), &fakeAccepter{errs: []error{authErr}}, code, b2); !errors.Is(err, fserrors.ErrTooManyPairingFailures) {
		t.Fatalf("after a listener restart = %v, want ErrTooManyPairingFailures", err)
	}

	b3 := NewBudget(code)
	if _, err := AcceptCounting(context.Background(), &fakeAccepter{errs: []error{authErr, authErr, authErr}}, "resume-secret", b3); err != nil {
		t.Fatalf("resume-key failures ended the code: %v", err)
	}
	if got := b3.Failures(); got != 0 {
		t.Fatalf("charged %d resume-key failures to the code, want 0", got)
	}

	if _, err := AcceptCounting(context.Background(), &fakeAccepter{errs: []error{errors.New("listener closed")}}, code, b3); err == nil {
		t.Fatal("a failed listener was retried")
	}
}

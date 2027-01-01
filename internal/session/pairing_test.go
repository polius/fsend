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

func TestAcceptCounting_AbsorbsFailedHandshakes(t *testing.T) {
	authErr := fmt.Errorf("%w: %w", quicconn.ErrHandshakeFailed, fserrors.ErrPeerAuthFailed)
	malformed := fmt.Errorf("%w: %w: %w", quicconn.ErrHandshakeFailed, fserrors.ErrPeerAuthFailed, quicconn.ErrMalformedPake)
	notAGuess := fmt.Errorf("%w: %w", quicconn.ErrHandshakeFailed, fserrors.ErrIncompatibleVersion)

	var errs []error
	for range 25 {
		errs = append(errs, authErr)
	}
	errs = append(errs, malformed, notAGuess)
	ln := &fakeAccepter{errs: errs}
	res, err := AcceptCounting(context.Background(), ln)
	if err != nil || res == nil {
		t.Fatalf("AcceptCounting = %v, %v; want success after absorbed failures", res, err)
	}

	if _, err := AcceptCounting(context.Background(), &fakeAccepter{errs: []error{errors.New("listener closed")}}); err == nil {
		t.Fatal("a non-handshake listener error was swallowed")
	}
}

func TestAcceptCounting_StopsOnContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	authErr := fmt.Errorf("%w: %w", quicconn.ErrHandshakeFailed, fserrors.ErrPeerAuthFailed)
	ln := &fakeAccepter{errs: []error{authErr, authErr}}
	if _, err := AcceptCounting(ctx, ln); !errors.Is(err, context.Canceled) {
		t.Fatalf("AcceptCounting cancelled = %v, want context.Canceled", err)
	}
}

func TestPasswordBudget_SeparateFromPAKE(t *testing.T) {
	b := NewPasswordBudget()
	for i := 1; i < MaxPasswordFailures; i++ {
		if b.Fail() {
			t.Fatalf("failure %d exhausted budget of %d", i, MaxPasswordFailures)
		}
	}
	if !b.Fail() {
		t.Fatal("final password failure did not exhaust budget")
	}
	if got := b.Failures(); got != MaxPasswordFailures {
		t.Fatalf("Failures = %d, want %d", got, MaxPasswordFailures)
	}
	var nilBudget *PasswordBudget
	if nilBudget.Fail() || nilBudget.Failures() != 0 {
		t.Fatal("nil budget must be safe and charge nothing")
	}
}

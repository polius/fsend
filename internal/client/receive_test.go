package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/polius/fsend/internal/connpath"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/quicconn"
	"github.com/polius/fsend/internal/resume"
	"github.com/polius/fsend/internal/session"
)

func TestTCPAnswerIsFinal(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"no TCP route", errors.New("quicconn: tcp dial: connection refused"), false},
		{"wrong code", fmt.Errorf("%w: auth", fserrors.ErrPeerAuthFailed), true},
		{"other version", fmt.Errorf("%w: v2", fserrors.ErrIncompatibleVersion), true},
		{"data connection after a good PAKE", fmt.Errorf("%w: %w", quicconn.ErrTCPData, fserrors.ErrPeerAuthFailed), false},
		{"tag unanswered", fmt.Errorf("%w: %w", quicconn.ErrUnconfirmed, io.EOF), true},
	}
	for _, c := range cases {
		if got := tcpAnswerIsFinal(c.err); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

type errTimeoutForTest struct{}

func (errTimeoutForTest) Error() string   { return "i/o timeout" }
func (errTimeoutForTest) Timeout() bool   { return true }
func (errTimeoutForTest) Temporary() bool { return true }

func TestReceiveOver_FailedRedialRediscovers(t *testing.T) {
	timeout := &net.OpError{Op: "read", Err: errTimeoutForTest{}}
	for _, tc := range []struct {
		canRediscover bool
		wantDials     int32
	}{{true, 1}, {false, 2}} {
		var dials int32
		link := &Link{Dial: func(context.Context, string) (*quicconn.AcceptResult, error) {
			dials++
			return nil, timeout
		}}
		req := ReceiveRequest{}
		rs := &recvSessionState{code: "abc-defg-hjk", key: resume.CodeKey("abc-defg-hjk"), resumed: true, req: req}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		err := receiveOver(ctx, req, rs, link, tc.canRediscover)
		cancel()
		if !errors.Is(err, fserrors.ErrTransientFailure) {
			t.Errorf("canRediscover=%v: got %v, want ErrTransientFailure (which re-discovers)", tc.canRediscover, err)
		}
		if got := dials; tc.canRediscover && got != tc.wantDials || !tc.canRediscover && got < tc.wantDials {
			t.Errorf("canRediscover=%v: %d dials, want %d", tc.canRediscover, got, tc.wantDials)
		}
	}
}

func TestReceiveOver_UnconfirmedNotRetried(t *testing.T) {
	var dials int32
	unconfirmed := fmt.Errorf("%w: %w", quicconn.ErrUnconfirmed, io.EOF)
	link := &Link{Dial: func(context.Context, string) (*quicconn.AcceptResult, error) {
		dials++
		return nil, unconfirmed
	}}
	req := ReceiveRequest{}
	rs := &recvSessionState{code: "abc-defg-hjk", key: resume.CodeKey("abc-defg-hjk"), req: req}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := receiveOver(ctx, req, rs, link, false)
	if !errors.Is(err, quicconn.ErrUnconfirmed) {
		t.Fatalf("err = %v, want ErrUnconfirmed", err)
	}
	if dials != 1 {
		t.Fatalf("dialed %d times, want exactly 1 (no second code guess)", dials)
	}
}

// PhaseChecking drives the receiver's "Checking existing files" spinner, so
// it must only fire once a connection to the sender is actually up. A failed
// dial stays in the connecting phase and reports the retry/error instead.
func TestReceiveOver_PhaseCheckingOnlyAfterDial(t *testing.T) {
	const c = "abc-defg-jkm"
	newState := func(req ReceiveRequest) *recvSessionState {
		return &recvSessionState{code: c, key: resume.CodeKey(c), req: req}
	}

	var phases []ReceivePhase
	req := ReceiveRequest{Hooks: ReceiveHooks{
		OnPhase: func(p ReceivePhase) { phases = append(phases, p) },
		RunReceive: func(context.Context, *quicconn.AcceptResult, connpath.Info, int) error {
			return nil
		},
	}}

	link := &Link{Dial: func(context.Context, string) (*quicconn.AcceptResult, error) {
		return nil, fserrors.ErrPeerAuthFailed
	}}
	err := receiveOver(context.Background(), req, newState(req), link, false)
	if !errors.Is(err, fserrors.ErrPeerAuthFailed) {
		t.Fatalf("failed dial: err = %v, want ErrPeerAuthFailed", err)
	}
	if len(phases) != 0 {
		t.Fatalf("failed dial emitted phases %v, want none", phases)
	}

	phases = nil
	link = &Link{First: &quicconn.AcceptResult{}}
	if err := receiveOver(context.Background(), req, newState(req), link, false); err != nil {
		t.Fatalf("linked receive: %v", err)
	}
	if len(phases) != 1 || phases[0] != PhaseChecking {
		t.Fatalf("linked receive emitted phases %v, want [PhaseChecking]", phases)
	}
}

func TestSessions_SwitchToResumeKeyOnce(t *testing.T) {
	const c = "abc-defg-jkm"
	s := &senderSession{key: resume.CodeKey(c), budget: session.NewBudget(c)}
	r := &recvSessionState{code: c, key: resume.CodeKey(c), req: ReceiveRequest{}}
	first := []byte("first-binding")
	if s.paired(first) != resume.FromBinding(first) {
		t.Fatal("sender did not switch to the binding-derived key")
	}
	r.paired(first)
	if k, _ := s.current(); k != r.key {
		t.Fatal("sender and receiver derived different resume keys")
	}
	s.paired([]byte("second-binding"))
	r.paired([]byte("second-binding"))
	if k, _ := s.current(); k != resume.FromBinding(first) || r.key != resume.FromBinding(first) {
		t.Fatal("a later pairing changed the resume key")
	}
}

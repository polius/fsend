package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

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
		{"data after PAKE", fmt.Errorf("%w: %w", quicconn.ErrTCPData, fserrors.ErrPeerAuthFailed), false},
		{"unconfirmed", fmt.Errorf("%w: %w", quicconn.ErrUnconfirmed, io.EOF), true},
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
		rs := &recvSessionState{code: testCode, key: resume.CodeKey(testCode), resumed: true, req: req}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		err := receiveOver(ctx, req, rs, link, tc.canRediscover)
		cancel()
		if !errors.Is(err, fserrors.ErrTransientFailure) {
			t.Errorf("canRediscover=%v: got %v, want ErrTransientFailure", tc.canRediscover, err)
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
	rs := &recvSessionState{code: testCode, key: resume.CodeKey(testCode), req: req}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := receiveOver(ctx, req, rs, link, false)
	if !errors.Is(err, quicconn.ErrUnconfirmed) {
		t.Fatalf("err = %v, want ErrUnconfirmed", err)
	}
	if dials != 1 {
		t.Fatalf("dialed %d times, want 1", dials)
	}
}

func TestSessions_SwitchToResumeKeyOnce(t *testing.T) {
	s := &senderSession{key: resume.CodeKey(testCode), budget: session.NewPasswordBudget()}
	r := &recvSessionState{code: testCode, key: resume.CodeKey(testCode), req: ReceiveRequest{}}
	first := []byte("first-binding")
	if s.paired(first) != resume.FromBinding(first) {
		t.Fatal("sender did not switch to binding key")
	}
	r.paired(first)
	if k, _ := s.current(); k != r.key {
		t.Fatal("sender and receiver derived different resume keys")
	}
	s.paired([]byte("second-binding"))
	r.paired([]byte("second-binding"))
	if k, _ := s.current(); k != resume.FromBinding(first) || r.key != resume.FromBinding(first) {
		t.Fatal("later pairing changed resume key")
	}
}

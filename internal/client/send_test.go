package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/polius/fsend/internal/connpath"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/quicconn"
	"github.com/polius/fsend/internal/relay"
	"github.com/polius/fsend/internal/resume"
	"github.com/polius/fsend/internal/server"
	"github.com/polius/fsend/internal/session"
	"github.com/polius/fsend/internal/signaling"
)

func timeAfter500ms() <-chan time.Time { return time.After(500 * time.Millisecond) }

func TestPickFinalSendError(t *testing.T) {
	cases := []struct {
		name      string
		lanErr    error
		serverErr error
		want      error
	}{
		{
			name:      "server-down wins over LAN error",
			lanErr:    errors.New("LAN listener: port in use"),
			serverErr: fmt.Errorf("dialing: %w", fserrors.ErrServerUnreachable),
			want:      fserrors.ErrServerUnreachable,
		},
		{
			name:      "LAN error returned when server returned non-unreachable error",
			lanErr:    errors.New("LAN listener: port in use"),
			serverErr: errors.New("some other server error"),
			want:      errors.New("LAN listener: port in use"),
		},
		{
			name:      "server-only failure",
			lanErr:    nil,
			serverErr: fserrors.ErrServerUnreachable,
			want:      fserrors.ErrServerUnreachable,
		},
		{
			name:      "LAN-only failure",
			lanErr:    errors.New("mDNS announce failed"),
			serverErr: nil,
			want:      errors.New("mDNS announce failed"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := pickFinalSendError(tc.lanErr, tc.serverErr)
			if errors.Is(tc.want, fserrors.ErrServerUnreachable) {
				if !errors.Is(got, fserrors.ErrServerUnreachable) {
					t.Errorf("got %v, want errors.Is(ErrServerUnreachable)", got)
				}
				return
			}
			if (got == nil) != (tc.want == nil) || (got != nil && got.Error() != tc.want.Error()) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsServerDown(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"server unreachable wrapped", fmt.Errorf("dialing: %w", fserrors.ErrServerUnreachable), true},
		{"server unreachable plain", fserrors.ErrServerUnreachable, true},
		{"code not found", fserrors.ErrCodeNotFound, false},
		{"random error", errors.New("boom"), false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isServerDown(tc.err); got != tc.want {
				t.Errorf("isServerDown(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestDrainBoth_RunsCleanupOnAnyLeftoverPairing(t *testing.T) {
	var lanCleaned, serverCleaned bool
	lanPair := &lanPairing{cleanup: func() { lanCleaned = true }}
	serverPair := &internetPairing{cleanup: func() { serverCleaned = true }}

	lanCh := make(chan pairOutcome, 1)
	serverCh := make(chan pairOutcome, 1)
	lanCh <- pairOutcome{lan: lanPair}
	serverCh <- pairOutcome{server: serverPair}

	drainBoth(lanCh, serverCh, false, false)

	if !lanCleaned {
		t.Error("LAN cleanup was not called")
	}
	if !serverCleaned {
		t.Error("server cleanup was not called")
	}
}

func TestDrainBoth_SkipsAlreadyConsumedChannel(t *testing.T) {
	var lanCleaned bool
	lanCh := make(chan pairOutcome, 1)
	serverCh := make(chan pairOutcome, 1)
	lanCh <- pairOutcome{lan: &lanPairing{cleanup: func() { lanCleaned = true }}}

	done := make(chan struct{})
	go func() {
		drainBoth(lanCh, serverCh, false, true)
		close(done)
	}()
	select {
	case <-done:
	case <-timeAfter500ms():
		t.Fatal("drainBoth deadlocked when serverDone=true")
	}
	if !lanCleaned {
		t.Error("LAN cleanup was not called")
	}
}

func TestDrainBoth_NoLeftoverPairings(t *testing.T) {
	lanCh := make(chan pairOutcome, 1)
	serverCh := make(chan pairOutcome, 1)
	lanCh <- pairOutcome{err: errors.New("lan failed")}
	serverCh <- pairOutcome{err: errors.New("server failed")}

	drainBoth(lanCh, serverCh, false, false)
}

func TestDrainLoser_CleansLoserPairing(t *testing.T) {
	t.Run("server lost", func(t *testing.T) {
		var serverCleaned bool
		loser := &internetPairing{cleanup: func() { serverCleaned = true }}
		lanCh := make(chan pairOutcome, 1)
		serverCh := make(chan pairOutcome, 1)
		serverCh <- pairOutcome{server: loser}

		winner := pairOutcome{lan: &lanPairing{cleanup: func() {}}}
		drainLoser(lanCh, serverCh, winner, true, false)
		if !serverCleaned {
			t.Error("loser (server) cleanup was not called")
		}
	})
	t.Run("lan lost", func(t *testing.T) {
		var lanCleaned bool
		loser := &lanPairing{cleanup: func() { lanCleaned = true }}
		lanCh := make(chan pairOutcome, 1)
		serverCh := make(chan pairOutcome, 1)
		lanCh <- pairOutcome{lan: loser}

		winner := pairOutcome{server: &internetPairing{cleanup: func() {}}}
		drainLoser(lanCh, serverCh, winner, false, true)
		if !lanCleaned {
			t.Error("loser (LAN) cleanup was not called")
		}
	})
}

func TestDrainLoser_SkipsAlreadyConsumedChannel(t *testing.T) {
	lanCh := make(chan pairOutcome, 1)
	serverCh := make(chan pairOutcome, 1)
	winner := pairOutcome{lan: &lanPairing{cleanup: func() {}}}

	done := make(chan struct{})
	go func() {
		drainLoser(lanCh, serverCh, winner, true, true)
		close(done)
	}()
	select {
	case <-done:
	case <-timeAfter500ms():
		t.Fatal("drainLoser deadlocked when serverDone=true")
	}
}

func TestDrainLoser_LoserErrored(t *testing.T) {
	t.Run("server errored", func(t *testing.T) {
		lanCh := make(chan pairOutcome, 1)
		serverCh := make(chan pairOutcome, 1)
		serverCh <- pairOutcome{err: errors.New("cancelled")}

		winner := pairOutcome{lan: &lanPairing{cleanup: func() {}}}
		drainLoser(lanCh, serverCh, winner, true, false)
	})
	t.Run("lan errored", func(t *testing.T) {
		lanCh := make(chan pairOutcome, 1)
		serverCh := make(chan pairOutcome, 1)
		lanCh <- pairOutcome{err: errors.New("cancelled")}

		winner := pairOutcome{server: &internetPairing{cleanup: func() {}}}
		drainLoser(lanCh, serverCh, winner, false, true)
	})
}

func TestIsReceiverClose(t *testing.T) {
	remote := &quic.ApplicationError{Remote: true}
	local := &quic.ApplicationError{Remote: false}

	if !isReceiverClose(remote) {
		t.Error("remote application close should classify as receiver close")
	}
	if !isReceiverClose(fmt.Errorf("send: chunk: %w", remote)) {
		t.Error("wrapped remote close should classify as receiver close")
	}
	if isReceiverClose(local) {
		t.Error("local close must not classify as receiver close")
	}
	if isReceiverClose(&quic.IdleTimeoutError{}) {
		t.Error("idle timeout must not classify as receiver close")
	}
	if isReceiverClose(nil) {
		t.Error("nil must not classify as receiver close")
	}

	remoteStream := &quic.StreamError{StreamID: 3, ErrorCode: 0, Remote: true}
	if !isReceiverClose(fmt.Errorf("wire: writing chunk payload: %w", remoteStream)) {
		t.Error("remote stream cancel should classify as receiver close")
	}
	if isReceiverClose(&quic.StreamError{StreamID: 3, ErrorCode: 0, Remote: false}) {
		t.Error("local stream cancel must not classify as receiver close")
	}
}

func TestPairOverInternet_RecreatesLostSession(t *testing.T) {
	t.Run("persistent", func(t *testing.T) { testRecreatesLostSession(t, func(error) {}) })
	t.Run("server only", func(t *testing.T) { testRecreatesLostSession(t, nil) })
}

func testRecreatesLostSession(t *testing.T, onDown func(error)) {
	_, baseURL := newSignalingTestServer(t)
	var creates, waits int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/session":
			atomic.AddInt32(&creates, 1)
		case strings.HasSuffix(r.URL.Path, "/wait") && atomic.AddInt32(&waits, 1) == 1:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		proxyTo(t, baseURL, w, r)
	}))
	defer ts.Close()

	req := sendRequestFor(ts.URL, func(r *SendRequest) {
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := pairInternet(ctx, req, &senderRound{key: resume.CodeKey("abc-defg-jkm")}, nil, onDown, nil)
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for atomic.LoadInt32(&creates) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if got := atomic.LoadInt32(&creates); got < 2 {
		t.Fatalf("Create called %d times, want a re-create after the lost session", got)
	}
}

// A wrong candidate must not kill the sender: after one failed PAKE the
// sender re-waits on the same session and its true receiver can still pair.
func TestPairOverInternet_WrongCandidateKeepsSenderWaiting(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)
	var creates int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/session" {
			atomic.AddInt32(&creates, 1)
		}
		proxyTo(t, baseURL, w, r)
	}))
	defer ts.Close()

	const code = "abc-defg-jkm"
	key := resume.CodeKey(code)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	req := sendRequestFor(ts.URL, func(r *SendRequest) {})
	budget := session.NewBudget(key.Secret)
	var warns int32
	budget.SetWarn(func(int) { atomic.AddInt32(&warns, 1) })
	type result struct {
		p   *internetPairing
		err error
	}
	done := make(chan result, 1)
	go func() {
		p, err := pairInternet(ctx, req, &senderRound{key: key}, budget, func(error) {}, nil)
		done <- result{p, err}
	}()
	defer func() {
		select {
		case r := <-done:
			if r.err == nil {
				r.p.cleanup()
			}
		default:
		}
	}()

	rc := signaling.New(ts.URL, "test")
	recvReq := ReceiveRequest{PathMode: PathAuto}
	joined := joinUntil(ctx, t, rc, code)
	link, err := linkViaInternet(ctx, recvReq, rc, joined)
	if err != nil {
		t.Fatalf("wrong candidate link: %v", err)
	}
	_, derr := link.Dial(ctx, "wrong-secret")
	link.Close()
	if !errors.Is(derr, fserrors.ErrPeerAuthFailed) {
		t.Fatalf("wrong secret dial = %v, want ErrPeerAuthFailed", derr)
	}
	_ = rc.Release(ctx, joined.SessionID, joined.RoleToken)
	// The receiver can observe the failed PAKE slightly before the sender's
	// accept loop finishes charging it, especially on loaded CI machines.
	deadline := time.Now().Add(5 * time.Second)
	for budget.Failures() != 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := budget.Failures(); got != 1 {
		t.Fatalf("budget failures = %d, want 1", got)
	}

	// Pair the same session again with the right secret; the sender must
	// still be alive and accept it.
	res := retrySecondReceiver(t, ctx, rc, recvReq, code, joined.SessionID, key.Secret)
	defer res.Close()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("sender did not pair after a wrong candidate: %v", r.err)
		}
		r.p.cleanup()
	case <-ctx.Done():
		t.Fatal("sender never accepted the true receiver")
	}
	if got := atomic.LoadInt32(&warns); got != 0 {
		t.Errorf("warning fired at 1 failure, want threshold %d", session.PairWarningThreshold)
	}
	if got := atomic.LoadInt32(&creates); got != 1 {
		t.Errorf("Create called %d times, want 1", got)
	}
}

// The hard cap ends the round even after candidate collisions; the budget
// is shared and never reset by re-waiting on the same code.
func TestPairOverInternet_BudgetExhaustionEndsRound(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)
	var creates int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/session" {
			atomic.AddInt32(&creates, 1)
		}
		proxyTo(t, baseURL, w, r)
	}))
	defer ts.Close()

	const code = "abc-defg-jkm"
	key := resume.CodeKey(code)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req := sendRequestFor(ts.URL, func(r *SendRequest) {})
	budget := session.NewBudget(key.Secret)
	var warns int32
	budget.SetWarn(func(int) { atomic.AddInt32(&warns, 1) })
	// Pre-charge to one short of the cap so the test exercises the hard
	// stop without MaxPairAuthFailures full network handshakes.
	for i := 0; i < session.MaxPairAuthFailures-1; i++ {
		budget.Charge(key.Secret)
	}
	done := make(chan error, 1)
	go func() {
		_, err := pairInternet(ctx, req, &senderRound{key: key}, budget, func(error) {}, nil)
		done <- err
	}()

	rc := signaling.New(ts.URL, "test")
	recvReq := ReceiveRequest{PathMode: PathAuto}
	joined := joinUntil(ctx, t, rc, code)
	link, err := linkViaInternet(ctx, recvReq, rc, joined)
	if err != nil {
		t.Fatalf("link: %v", err)
	}
	_, derr := link.Dial(ctx, "wrong-secret")
	link.Close()
	if !errors.Is(derr, fserrors.ErrPeerAuthFailed) {
		t.Fatalf("wrong secret dial = %v, want ErrPeerAuthFailed", derr)
	}
	_ = rc.Release(ctx, joined.SessionID, joined.RoleToken)

	select {
	case err := <-done:
		if !errors.Is(err, fserrors.ErrTooManyPairingFailures) {
			t.Fatalf("cap-th wrong secret = %v, want ErrTooManyPairingFailures", err)
		}
	case <-ctx.Done():
		t.Fatal("sender kept waiting after the cap")
	}
	if got := budget.Failures(); got != session.MaxPairAuthFailures {
		t.Errorf("budget failures = %d, want %d", got, session.MaxPairAuthFailures)
	}
	if got := atomic.LoadInt32(&warns); got != 1 {
		t.Errorf("warnings = %d, want 1", got)
	}
	if got := atomic.LoadInt32(&creates); got != 1 {
		t.Errorf("Create called %d times, want 1", got)
	}
}

// retrySecondReceiver pairs sessionID with the right secret, retrying the
// data-path race while the sender tears down a stale candidate path.
func retrySecondReceiver(t *testing.T, ctx context.Context, rc *signaling.Client, recvReq ReceiveRequest, code, sessionID, secret string) *quicconn.AcceptResult {
	t.Helper()
	var lastErr error
	for attempt := 0; attempt < 15; attempt++ {
		joined, err := rc.Pair(ctx, sessionID)
		if err != nil {
			if ctx.Err() != nil {
				t.Fatalf("pair: %v", err)
			}
			time.Sleep(50 * time.Millisecond)
			continue
		}
		link, err := linkViaInternet(ctx, recvReq, rc, joined)
		if err == nil {
			res, derr := link.Dial(ctx, secret)
			if derr == nil {
				return res
			}
			lastErr = derr
			link.Close()
		} else {
			lastErr = err
		}
		_ = rc.Release(ctx, joined.SessionID, joined.RoleToken)
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("second receiver never connected: %v", lastErr)
	return nil
}

func TestPairOverInternet_ReceiverThatLeavesFreesTheCode(t *testing.T) {
	for _, stage := range []string{"right after the pair", "with its data path up"} {
		t.Run(stage, func(t *testing.T) {
			_, baseURL := newSignalingTestServer(t)
			const code = "abc-defg-jkm"
			key := resume.CodeKey(code)
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
			defer cancel()
			var vanished int32
			type result struct {
				p   *internetPairing
				err error
			}
			req := sendRequestFor(baseURL, func(r *SendRequest) {})
			done := make(chan result, 1)
			go func() {
				p, err := pairInternet(ctx, req, &senderRound{key: key}, nil,
					func(error) {}, func() { atomic.AddInt32(&vanished, 1) })
				done <- result{p, err}
			}()

			first := signaling.New(baseURL, "test")
			joined := joinUntil(ctx, t, first, code)
			recvReq := ReceiveRequest{PathMode: PathAuto}
			var firstLink *Link
			if stage == "with its data path up" {
				var err error
				firstLink, err = linkViaInternet(ctx, recvReq, first, joined)
				if err != nil {
					t.Fatalf("first receiver's link: %v", err)
				}
			}
			if err := first.Release(ctx, joined.SessionID, joined.RoleToken); err != nil {
				t.Fatalf("release first pairing: %v", err)
			}
			if firstLink != nil {
				firstLink.Close()
			}

			second := signaling.New(baseURL, "test")
			joined2 := joinUntil(ctx, t, second, code)
			if joined2.SessionID != joined.SessionID {
				t.Fatal("releasing a candidate killed the sender's session; it must re-wait in place")
			}
			_ = second.Release(ctx, joined2.SessionID, joined2.RoleToken)

			res := retrySecondReceiver(t, ctx, second, recvReq, code, joined2.SessionID, key.Secret)
			defer res.Close()
			select {
			case r := <-done:
				if r.err != nil {
					t.Fatalf("the sender did not pair with the second receiver: %v", r.err)
				}
				r.p.cleanup()
			case <-ctx.Done():
				t.Fatal("the sender never paired with the second receiver")
			}
			if got := atomic.LoadInt32(&vanished); got > 1 {
				t.Errorf("the sender went back to waiting %d times, want at most 1", got)
			}
		})
	}
}

func TestPairOverInternet_SessionGoneGraceLetsTheReceiverFinish(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)
	var creates, polls, told int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/session" {
			atomic.AddInt32(&creates, 1)
		}
		watch := r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/state")
		if watch {
			atomic.AddInt32(&polls, 1)
		}
		rec := &statusWriter{ResponseWriter: w}
		proxyTo(t, baseURL, rec, r)
		if watch && rec.status == http.StatusNotFound {
			atomic.AddInt32(&told, 1)
		}
	}))
	defer ts.Close()

	const code = "abc-defg-jkm"
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	req := sendRequestFor(ts.URL, func(r *SendRequest) {
		r.Timing.SessionWatchEvery = 20 * time.Millisecond
		r.Timing.SessionGoneGrace = 45 * time.Second
	})
	type paired struct {
		p   *internetPairing
		err error
	}
	done := make(chan paired, 1)
	go func() {
		p, err := pairInternet(ctx, req, &senderRound{key: resume.CodeKey(code)}, nil, func(error) {}, nil)
		done <- paired{p, err}
	}()
	var sender *paired
	defer func() {
		if sender == nil {
			r := <-done
			sender = &r
		}
		if sender.err == nil {
			sender.p.cleanup()
		}
	}()

	rc := signaling.New(ts.URL, "test")
	joined := joinUntil(ctx, t, rc, code)
	recvReq := ReceiveRequest{PathMode: PathAuto}
	link, err := linkViaInternet(ctx, recvReq, rc, joined)
	if err != nil {
		t.Fatalf("link: %v", err)
	}
	defer link.Close()
	for atomic.LoadInt32(&polls) < 1 && ctx.Err() == nil {
		time.Sleep(10 * time.Millisecond)
	}
	if err := rc.Delete(ctx, joined.SessionID, joined.RoleToken); err != nil {
		t.Fatal(err)
	}
	for atomic.LoadInt32(&told) < 1 && ctx.Err() == nil {
		time.Sleep(10 * time.Millisecond)
	}
	res, err := link.Dial(ctx, resume.CodeKey(code).Secret)
	if err != nil {
		state := "still waiting"
		select {
		case r := <-done:
			sender = &r
			state = fmt.Sprintf("returned %v", r.err)
		default:
		}
		t.Fatalf("handshake inside the grace period: %v (sender %s; %d session(s) created, %d watch polls, %d answered 404)",
			err, state, atomic.LoadInt32(&creates), atomic.LoadInt32(&polls), atomic.LoadInt32(&told))
	}
	defer res.Close()
	r := <-done
	sender = &r
	if r.err != nil {
		t.Fatalf("the sender gave up on a receiver that was still coming: %v", r.err)
	}
	if got := atomic.LoadInt32(&creates); got != 1 {
		t.Errorf("Create called %d times, want 1", got)
	}
}

func TestWatchSessionGone_IgnoresAnUnreachableServer(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusInternalServerError)
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(int(status.Load()))
	}))
	defer ts.Close()

	req := SendRequest{Timing: SendTiming{SessionWatchEvery: 10 * time.Millisecond, SessionGoneGrace: 10 * time.Millisecond}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelled := make(chan struct{})
	go watchSessionGone(ctx, signaling.New(ts.URL, "test"), &signaling.CreateResult{SessionID: "s", RoleToken: "t"}, "ufrag",
		func() { close(cancelled) }, req)

	for hits.Load() < 3 {
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case <-cancelled:
		t.Fatal("a failing server ended the wait for the receiver")
	default:
	}
	status.Store(http.StatusNotFound)
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("a deleted session did not end the wait")
	}
}

func TestInternetPath_RelaySoonerWithoutDirectPath(t *testing.T) {
	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	blackhole, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	rs := relay.NewServer(udp, relay.ServerConfig{Logger: logger})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = rs.Run(ctx); close(done) }()
	inner := server.New(server.Config{Logger: logger}).WithRelay(rs, blackhole.LocalAddr().(*net.UDPAddr).Port).Handler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/candidates") {
			var req server.CandidatesPushRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			var keep []string
			for _, c := range req.Candidates {
				if strings.HasPrefix(c, session.PathChoicePrefix) {
					keep = append(keep, c)
				}
			}
			b, _ := json.Marshal(server.CandidatesPushRequest{Candidates: keep})
			r.Body = io.NopCloser(bytes.NewReader(b))
			r.ContentLength = int64(len(b))
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		ts.Close()
		cancel()
		_ = udp.Close()
		_ = blackhole.Close()
		<-done
	})

	sc, rc := signaling.New(ts.URL, "test"), signaling.New(ts.URL, "test")
	created, err := sc.Create(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	room, err := rc.JoinRoom(ctx, created.Code)
	if err != nil || len(room.Candidates) != 1 {
		t.Fatalf("JoinRoom: %v, %+v", err, room)
	}
	joined, err := rc.Pair(ctx, room.Candidates[0].SessionID)
	if err != nil {
		t.Fatal(err)
	}
	waited, err := sc.Wait(ctx, created.SessionID, created.RoleToken)
	if err != nil || waited == nil {
		t.Fatalf("Wait: %v, %v", waited, err)
	}

	start := time.Now()
	var wg sync.WaitGroup
	var senderPath, receiverPath connpath.Info
	var senderErr, receiverErr error
	wg.Add(2)
	sendReq := SendRequest{PathMode: PathAuto}
	recvReq := ReceiveRequest{PathMode: PathAuto}
	go func() {
		defer wg.Done()
		var pc net.PacketConn
		pc, senderPath, senderErr = establishInternetDataPath(ctx, sendReq, sc, created, waited)
		if pc != nil {
			_ = pc.Close()
		}
	}()
	go func() {
		defer wg.Done()
		var link *Link
		link, receiverErr = linkViaInternet(ctx, recvReq, rc, joined)
		if link != nil {
			receiverPath = link.Path
			link.Close()
		}
	}()
	wg.Wait()
	elapsed := time.Since(start)
	if senderErr != nil || receiverErr != nil {
		t.Fatalf("sender: %v; receiver: %v", senderErr, receiverErr)
	}
	for side, p := range map[string]connpath.Info{"sender": senderPath, "receiver": receiverPath} {
		if p.Kind != connpath.KindRelay || !strings.HasSuffix(p.RelayAddr, "over TCP") {
			t.Errorf("%s path = %+v, want the relay's TCP fallback", side, p)
		}
	}
	if elapsed > 4*time.Second {
		t.Errorf("reaching the relay took %v, want about 2 s (the ICE budget alone is %v)", elapsed, session.ICEBudget)
	}
}

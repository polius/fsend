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
		r.RelayOptions = session.DefaultRelayOptions()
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

func TestPairOverInternet_FailedPAKEsEndTheRound(t *testing.T) {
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
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req := sendRequestFor(ts.URL, func(r *SendRequest) {
		r.RelayOptions = session.DefaultRelayOptions()
	})
	done := make(chan error, 1)
	go func() {
		_, err := pairInternet(ctx, req, &senderRound{key: resume.CodeKey(code)}, session.NewBudget(code), func(error) {}, nil)
		done <- err
	}()

	rc := signaling.New(ts.URL, "test")
	var joined *server.JoinSessionResponse
	for {
		var err error
		if joined, err = rc.Join(ctx, code); err == nil {
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("join: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	recvReq := ReceiveRequest{PathMode: PathAuto, RelayOptions: session.DefaultRelayOptions()}
	link, err := linkViaInternet(ctx, recvReq, rc, joined)
	if err != nil {
		t.Fatalf("link: %v", err)
	}
	defer link.Close()
	if _, err := link.Dial(ctx, "xyz-pqrs-tuv"); !errors.Is(err, fserrors.ErrPeerAuthFailed) {
		t.Fatalf("a wrong code: dial = %v, want ErrPeerAuthFailed", err)
	}
	select {
	case err := <-done:
		t.Fatalf("the sender ended the round after one wrong code: %v", err)
	default:
	}
	for i := 1; i < session.MaxPairAuthFailures; i++ {
		if _, err := link.Dial(ctx, "xyz-pqrs-tuv"); err == nil {
			t.Fatalf("wrong code %d authenticated", i)
		}
	}

	select {
	case err := <-done:
		if !errors.Is(err, fserrors.ErrTooManyPairingFailures) {
			t.Fatalf("after %d wrong codes = %v, want ErrTooManyPairingFailures", session.MaxPairAuthFailures, err)
		}
	case <-ctx.Done():
		t.Fatalf("the sender kept waiting after %d wrong codes", session.MaxPairAuthFailures)
	}
	if got := atomic.LoadInt32(&creates); got != 1 {
		t.Errorf("Create called %d times, want 1: a failed PAKE must not re-open the code", got)
	}
}

func TestPairOverInternet_ReceiverThatLeavesFreesTheCode(t *testing.T) {
	for _, stage := range []string{"right after the join", "with its data path up"} {
		t.Run(stage, func(t *testing.T) {
			_, baseURL := newSignalingTestServer(t)
			const code = "abc-defg-jkm"
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			var vanished int32
			type result struct {
				p   *internetPairing
				err error
			}
			req := sendRequestFor(baseURL, func(r *SendRequest) {
				r.RelayOptions = session.DefaultRelayOptions()
			})
			done := make(chan result, 1)
			go func() {
				p, err := pairInternet(ctx, req, &senderRound{key: resume.CodeKey(code)}, nil,
					func(error) {}, func() { atomic.AddInt32(&vanished, 1) })
				done <- result{p, err}
			}()

			first := signaling.New(baseURL, "test")
			joined := joinUntil(ctx, t, first, code)
			recvReq := ReceiveRequest{PathMode: PathAuto, RelayOptions: session.DefaultRelayOptions()}
			if stage == "with its data path up" {
				link, err := linkViaInternet(ctx, recvReq, first, joined)
				if err != nil {
					t.Fatalf("first receiver's link: %v", err)
				}
				defer link.Close()
			}
			leaveSession(first, joined, recvReq)
			left := time.Now()

			second := signaling.New(baseURL, "test")
			joined2 := joinUntil(ctx, t, second, code)
			reopened := time.Since(left)
			if joined2.SessionID == joined.SessionID {
				t.Fatal("the second receiver joined the session the first one left")
			}
			if reopened > 12*time.Second {
				t.Errorf("the code took %v to open again", reopened)
			}
			t.Logf("code open again %v after the first receiver left", reopened.Round(10*time.Millisecond))

			link2, err := linkViaInternet(ctx, recvReq, second, joined2)
			if err != nil {
				t.Fatalf("second receiver's link: %v", err)
			}
			defer link2.Close()
			res, err := link2.Dial(ctx, code)
			if err != nil {
				t.Fatalf("second receiver's handshake: %v", err)
			}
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
			got := atomic.LoadInt32(&vanished)
			if stage == "with its data path up" && got != 1 {
				t.Errorf("the sender went back to waiting %d times, want 1", got)
			}
			if got > 1 {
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
		watch := r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/candidates") && strings.Contains(r.URL.RawQuery, "since=1073741824")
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
		r.SessionWatchEvery = 20 * time.Millisecond
		r.SessionGoneGrace = 45 * time.Second
		r.RelayOptions = session.DefaultRelayOptions()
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
	recvReq := ReceiveRequest{PathMode: PathAuto, RelayOptions: session.DefaultRelayOptions()}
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
	res, err := link.Dial(ctx, code)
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

	req := SendRequest{SessionWatchEvery: 10 * time.Millisecond, SessionGoneGrace: 10 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelled := make(chan struct{})
	go watchSessionGone(ctx, signaling.New(ts.URL, "test"), &signaling.CreateResult{SessionID: "s", RoleToken: "t"},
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
	joined, err := rc.Join(ctx, created.Code)
	if err != nil {
		t.Fatal(err)
	}
	waited, err := sc.Wait(ctx, created.Code)
	if err != nil || waited == nil {
		t.Fatalf("Wait: %v, %v", waited, err)
	}

	start := time.Now()
	var wg sync.WaitGroup
	var senderPath, receiverPath connpath.Info
	var senderErr, receiverErr error
	wg.Add(2)
	sendReq := SendRequest{PathMode: PathAuto, RelayOptions: session.DefaultRelayOptions()}
	recvReq := ReceiveRequest{PathMode: PathAuto, RelayOptions: session.DefaultRelayOptions()}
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

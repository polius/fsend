package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/resume"
	"github.com/polius/fsend/internal/server"
	"github.com/polius/fsend/internal/signaling"
)

func timeAfter500ms() <-chan time.Time { return time.After(500 * time.Millisecond) }

func TestPickFinalSendError(t *testing.T) {
	lanErr := errors.New("LAN listener: port in use")
	cases := []struct {
		name      string
		lanErr    error
		serverErr error
		want      string
		wantDown  bool
	}{
		{"server down wins", lanErr, fmt.Errorf("dialing: %w", fserrors.ErrServerUnreachable), "", true},
		{"LAN error wins", lanErr, errors.New("other"), "LAN listener: port in use", false},
		{"server only", nil, fserrors.ErrServerUnreachable, "", true},
		{"LAN only", lanErr, nil, "LAN listener: port in use", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := pickFinalSendError(tc.lanErr, tc.serverErr)
			if tc.wantDown {
				if !errors.Is(got, fserrors.ErrServerUnreachable) {
					t.Errorf("got %v, want ErrServerUnreachable", got)
				}
				return
			}
			if got == nil || got.Error() != tc.want {
				t.Errorf("got %v, want %q", got, tc.want)
			}
		})
	}
}

func TestIsServerDown(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{fmt.Errorf("x: %w", fserrors.ErrServerUnreachable), true},
		{fserrors.ErrCodeNotFound, false},
		{nil, false},
	} {
		if got := isServerDown(tc.err); got != tc.want {
			t.Errorf("isServerDown(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestIsReceiverClose(t *testing.T) {
	remote := &quic.ApplicationError{Remote: true}
	local := &quic.ApplicationError{Remote: false}
	if !isReceiverClose(remote) || !isReceiverClose(fmt.Errorf("x: %w", remote)) {
		t.Error("remote close must classify as receiver close")
	}
	if isReceiverClose(local) || isReceiverClose(nil) {
		t.Error("local/nil close misclassified")
	}
	rs := &quic.StreamError{Remote: true}
	if !isReceiverClose(rs) {
		t.Error("remote stream close misclassified")
	}
}

func TestDrainHelpers(t *testing.T) {
	var lanCleaned, serverCleaned bool
	lanCh := make(chan pairOutcome, 1)
	serverCh := make(chan pairOutcome, 1)
	lanCh <- pairOutcome{lan: &lanPairing{cleanup: func() { lanCleaned = true }}}
	serverCh <- pairOutcome{server: &internetPairing{cleanup: func() { serverCleaned = true }}}
	drainBoth(lanCh, serverCh, false, false)
	if !lanCleaned || !serverCleaned {
		t.Fatal("drainBoth missed cleanup")
	}

	lanCh = make(chan pairOutcome, 1)
	lanCh <- pairOutcome{lan: &lanPairing{cleanup: func() {}}}
	serverCh = make(chan pairOutcome, 1)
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

	var loserCleaned bool
	serverCh = make(chan pairOutcome, 1)
	serverCh <- pairOutcome{server: &internetPairing{cleanup: func() { loserCleaned = true }}}
	drainLoser(make(chan pairOutcome, 1), serverCh, pairOutcome{lan: &lanPairing{cleanup: func() {}}}, true, false)
	if !loserCleaned {
		t.Error("drainLoser missed server cleanup")
	}
}

// OnCode must not fire before the server Create returns 2xx.
func TestSend_CodeNotPublishedBeforeCreate2xx(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)
	release := make(chan struct{})
	hit := make(chan struct{}, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/session" {
			select {
			case hit <- struct{}{}:
			default:
			}
			<-release
		}
		proxyTo(t, baseURL, w, r)
	}))
	defer ts.Close()

	codeCh := make(chan string, 1)
	req := sendRequestFor(ts.URL, func(r *SendRequest) {
		r.PathMode = PathDirect
		r.Hooks = SendHooks{OnCode: func(c string) {
			select {
			case codeCh <- c:
			default:
			}
		}}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := Send(ctx, req)
		done <- err
	}()
	select {
	case <-hit:
	case <-time.After(2 * time.Second):
		t.Fatal("Create request never reached server")
	}
	select {
	case c := <-codeCh:
		t.Fatalf("OnCode fired before Create 2xx: %q", c)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case c := <-codeCh:
		if n, ok := code.Normalize(c); !ok || len(n) != code.Length16 {
			t.Fatalf("OnCode = %q, want valid 16-char code", c)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnCode never fired after Create 2xx")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Send did not stop after cancel")
	}
}

// A Create 409 regenerates a fresh code of the selected length and retries.
func TestSend_FreshCodeRetryPreservesLength(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)
	var creates int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/session" && atomic.AddInt32(&creates, 1) == 1 {
			w.Header().Set("X-Fsend-Protocol", "5")
			w.WriteHeader(http.StatusConflict)
			return
		}
		proxyTo(t, baseURL, w, r)
	}))
	defer ts.Close()

	codeCh := make(chan string, 1)
	req := sendRequestFor(ts.URL, func(r *SendRequest) {
		r.PathMode = PathDirect
		r.CodeLength = code.Length32
		r.Hooks = SendHooks{OnCode: func(c string) {
			select {
			case codeCh <- c:
			default:
			}
		}}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := Send(ctx, req)
		done <- err
	}()
	select {
	case c := <-codeCh:
		n, ok := code.Normalize(c)
		if !ok || len(n) != code.Length32 {
			t.Fatalf("code after conflict = %q, want 32-char canonical", c)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("OnCode never fired after retry")
	}
	if got := atomic.LoadInt32(&creates); got != 2 {
		t.Errorf("Create attempts = %d, want 2", got)
	}
	cancel()
	<-done
}

func TestSend_FreshCodeConflictGivesUpAfterThreeAttempts(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)
	var creates int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/session" {
			atomic.AddInt32(&creates, 1)
			w.Header().Set("X-Fsend-Protocol", "5")
			w.WriteHeader(http.StatusConflict)
			return
		}
		proxyTo(t, baseURL, w, r)
	}))
	defer ts.Close()
	req := sendRequestFor(ts.URL, func(r *SendRequest) { r.PathMode = PathDirect })
	_, err := Send(context.Background(), req)
	if !errors.Is(err, fserrors.ErrCodeAlreadyClaimed) {
		t.Fatalf("Send after persistent conflicts = %v, want ErrCodeAlreadyClaimed", err)
	}
	if got := atomic.LoadInt32(&creates); got != 3 {
		t.Errorf("Create attempts = %d, want 3", got)
	}
}

// A wrong PAKE attempt is absorbed and the sender waits for another receiver
// instead of killing the code.
func TestPairInternet_AbsorbsWrongPAKE(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req := sendRequestFor(baseURL, func(r *SendRequest) {
		r.Timing.WaitRetryStep = 10 * time.Millisecond
		r.Timing.ServerRetryMax = 50 * time.Millisecond
	})
	type pairResult struct {
		p   *internetPairing
		err error
	}
	done := make(chan pairResult, 1)
	go func() {
		p, err := pairInternet(ctx, req, &senderRound{key: resume.CodeKey(testCode)}, &codeGate{code: testCode}, func(error) {}, nil)
		done <- pairResult{p, err}
	}()

	rc := signaling.New(baseURL, "test")
	joined := joinUntil(ctx, t, rc, testCode)
	link, err := linkViaInternet(ctx, ReceiveRequest{PathMode: PathAuto}, rc, joined)
	if err != nil {
		t.Fatalf("link: %v", err)
	}
	defer link.Close()

	if _, err := link.Dial(ctx, "wrong-pake-secret"); err == nil {
		t.Fatal("wrong PAKE authenticated")
	}
	// The sender must still be accepting: a correct PAKE now succeeds.
	res, err := link.Dial(ctx, resume.CodeKey(testCode).PAKEString())
	if err != nil {
		t.Fatalf("correct PAKE after wrong attempt: %v", err)
	}
	defer res.Close()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("sender returned %v", r.err)
		}
		r.p.cleanup()
	case <-ctx.Done():
		t.Fatal("sender never paired")
	}
}

func TestPairInternet_RecreatesExpiredSession(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)
	// Let the first waiting session expire.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Create via pairInternet; then force session expiry by deleting from server map
	// after first failed wait through a proxy returning 404 once.
	var waits int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/wait") && atomic.AddInt32(&waits, 1) == 1 {
			w.Header().Set("X-Fsend-Protocol", "5")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		proxyTo(t, baseURL, w, r)
	}))
	defer ts.Close()
	var creates int32
	// count creates through proxy too
	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/session" {
			atomic.AddInt32(&creates, 1)
		}
		proxyTo(t, ts.URL, w, r)
	}))
	defer ts2.Close()
	req := sendRequestFor(ts2.URL, func(r *SendRequest) { r.PathMode = PathDirect })
	done := make(chan error, 1)
	go func() {
		_, err := pairInternet(ctx, req, &senderRound{key: resume.CodeKey(testCode)}, &codeGate{code: testCode}, func(error) {}, nil)
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for atomic.LoadInt32(&creates) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if got := atomic.LoadInt32(&creates); got < 2 {
		t.Fatalf("Create called %d times, want recreate after expired session", got)
	}
}

func TestWatchSessionGone_IgnoresUnreachableThenCancels(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusInternalServerError)
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Fsend-Protocol", "5")
		hits.Add(1)
		w.WriteHeader(int(status.Load()))
	}))
	defer ts.Close()
	req := SendRequest{Timing: SendTiming{SessionWatchEvery: 10 * time.Millisecond, SessionGoneGrace: 10 * time.Millisecond}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelled := make(chan struct{})
	created := &signaling.CreateResult{}
	created.SessionID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	created.SenderToken = "tok"
	go watchSessionGone(ctx, signaling.New(ts.URL, "test"), created, func() { close(cancelled) }, req)
	for hits.Load() < 3 {
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case <-cancelled:
		t.Fatal("failing server ended watch")
	default:
	}
	status.Store(http.StatusNotFound)
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("deleted session did not cancel watch")
	}
}

func TestSenderTimingFitsTentativeWindow(t *testing.T) {
	// Server default TentativeTTL is 45s; path setup + accept + confirm must
	// finish before the server auto-requeues the epoch.
	if defaultFirstAcceptTimeout >= defaultTentativeConfirmBudget {
		t.Fatalf("accept timeout %v must be below confirm budget %v", defaultFirstAcceptTimeout, defaultTentativeConfirmBudget)
	}
	if defaultTentativeConfirmBudget+defaultSessionDeleteTimeout >= 45*time.Second {
		t.Fatalf("confirm budget %v + final confirm timeout %v must stay below 45s TentativeTTL",
			defaultTentativeConfirmBudget, defaultSessionDeleteTimeout)
	}
}

func TestCodeGate_PublishesWhenLANWinsOrServerUnavailable(t *testing.T) {
	var got []string
	cb := func(c string) { got = append(got, c) }

	// Server still pending (Create not 2xx): LAN becoming ready alone does
	// not publish.
	g := newCodeGate(testCode, cb, false)
	g.markLANReady()
	if len(got) != 0 {
		t.Fatalf("published before server 2xx/LAN winner: %v", got)
	}
	// runSendRound calls publish() once LAN pairing wins.
	g.publish()
	if len(got) != 1 || got[0] != testCode {
		t.Fatalf("LAN winner publish = %v, want [%s]", got, testCode)
	}
	g.serverReady()
	g.publish()
	if len(got) != 1 {
		t.Fatalf("OnCode fired more than once: %v", got)
	}

	// Server disabled/unavailable + LAN ready publishes immediately.
	got = nil
	g2 := newCodeGate(testCode, cb, true)
	g2.markLANReady()
	if len(got) != 1 {
		t.Fatalf("local/unavailable publish = %v, want one", got)
	}
}

// A Confirm rejected because the server requeued the epoch must not kill or
// replace the send; the sender waits for the next Join and confirms that one.
func TestPairInternet_RecoversFromConfirmConflict(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	confirmHit := make(chan struct{})
	var once atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/confirm") && once.CompareAndSwap(false, true) {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			var req server.ConfirmRequest
			_ = json.Unmarshal(body, &req)
			relURL := baseURL + strings.TrimSuffix(r.URL.Path, "/confirm") + "/release"
			relBody, _ := json.Marshal(server.ReleaseRequest(req))
			relReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, relURL, bytes.NewReader(relBody))
			relReq.Header.Set("Content-Type", "application/json")
			relReq.Header.Set(server.ProtocolHeader, "5")
			relReq.Header.Set("Authorization", r.Header.Get("Authorization"))
			resp, err := http.DefaultClient.Do(relReq)
			if err == nil {
				resp.Body.Close()
			}
			w.Header().Set(server.ProtocolHeader, "5")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":"session is not confirmable at this epoch","code":"not_confirmable"}`)
			close(confirmHit)
			return
		}
		proxyTo(t, baseURL, w, r)
	}))
	defer ts.Close()

	req := sendRequestFor(ts.URL, func(r *SendRequest) {
		r.PathMode = PathDirect
		r.Timing.WaitRetryStep = 10 * time.Millisecond
		r.Timing.ServerRetryMax = 50 * time.Millisecond
	})
	gate := newCodeGate(testCode, nil, false)
	type pairResult struct {
		p   *internetPairing
		err error
	}
	done := make(chan pairResult, 1)
	go func() {
		p, err := pairInternet(ctx, req, &senderRound{key: resume.CodeKey(testCode)}, gate, func(error) {}, nil)
		done <- pairResult{p, err}
	}()

	// First receiver joins epoch 1 and connects; the proxy turns Confirm
	// into a requeue + 409 not_confirmable.
	r1 := signaling.New(baseURL, "test")
	j1 := joinUntil(ctx, t, r1, testCode)
	link1, err := linkViaInternet(ctx, ReceiveRequest{PathMode: PathDirect}, r1, j1)
	if err != nil {
		t.Fatalf("link1: %v", err)
	}
	defer link1.Close()
	if res1, err := link1.Dial(ctx, resume.CodeKey(testCode).PAKEString()); err == nil {
		defer res1.Close()
	}
	select {
	case <-confirmHit:
	case <-time.After(10 * time.Second):
		t.Fatal("sender never reached Confirm")
	}

	// Second receiver joins the requeued epoch 2; Confirm now succeeds.
	r2 := signaling.New(baseURL, "test")
	j2 := joinUntil(ctx, t, r2, testCode)
	link2, err := linkViaInternet(ctx, ReceiveRequest{PathMode: PathDirect}, r2, j2)
	if err != nil {
		t.Fatalf("link2: %v", err)
	}
	defer link2.Close()
	res2, err := link2.Dial(ctx, resume.CodeKey(testCode).PAKEString())
	if err != nil {
		t.Fatalf("second Dial: %v", err)
	}
	defer res2.Close()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("pairInternet after confirm conflict: %v", r.err)
		}
		r.p.cleanup()
	case <-ctx.Done():
		t.Fatal("sender never paired after confirm conflict")
	}
}

// A Create request whose response is lost must discard the unpublished code
// and retry with a fresh code of the same length, even in direct mode.
func TestSend_LostCreateResponseRetriesFreshCode(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)
	var mu sync.Mutex
	var slots []string
	var creates int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/session" {
			if atomic.AddInt32(&creates, 1) == 1 {
				var req server.CreateSessionRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				mu.Lock()
				slots = append(slots, req.Slot)
				mu.Unlock()
				conn, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					_ = conn.Close()
				}
				return
			}
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			var req server.CreateSessionRequest
			_ = json.Unmarshal(body, &req)
			mu.Lock()
			slots = append(slots, req.Slot)
			mu.Unlock()
		}
		proxyTo(t, baseURL, w, r)
	}))
	defer ts.Close()

	codeCh := make(chan string, 1)
	req := sendRequestFor(ts.URL, func(r *SendRequest) {
		r.PathMode = PathDirect
		r.CodeLength = code.Length32
		r.Hooks = SendHooks{OnCode: func(c string) { codeCh <- c }}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := Send(ctx, req)
		done <- err
	}()
	select {
	case c := <-codeCh:
		n, ok := code.Normalize(c)
		if !ok || len(n) != code.Length32 {
			t.Fatalf("code after lost Create = %q, want 32-char code", c)
		}
	case <-ctx.Done():
		t.Fatal("OnCode never fired after lost Create response")
	}
	mu.Lock()
	gotSlots := append([]string(nil), slots...)
	mu.Unlock()
	if len(gotSlots) != 2 || gotSlots[0] == gotSlots[1] {
		t.Fatalf("Create slots = %v, want two distinct fresh slots", gotSlots)
	}
	cancel()
	<-done
}

// Exhausting fresh-code retries after uncertain Create responses keeps the
// underlying network error instead of misreporting E003 code-claimed.
func TestSend_LostCreateExhaustedKeepsNetworkError(t *testing.T) {
	var creates int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/session" {
			atomic.AddInt32(&creates, 1)
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()
	req := sendRequestFor(ts.URL, func(r *SendRequest) { r.PathMode = PathDirect })
	_, err := Send(context.Background(), req)
	if errors.Is(err, fserrors.ErrCodeAlreadyClaimed) {
		t.Fatalf("lost Create exhausted misreported as E003: %v", err)
	}
	if !errors.Is(err, fserrors.ErrServerUnreachable) {
		t.Fatalf("lost Create exhausted = %v, want ErrServerUnreachable", err)
	}
	if got := atomic.LoadInt32(&creates); got != 3 {
		t.Errorf("Create attempts = %d, want 3", got)
	}
}

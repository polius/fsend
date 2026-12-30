package session

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/landisc"
	"github.com/polius/fsend/internal/server"
	"github.com/polius/fsend/internal/signaling"
)

func newSignalingTestServer(t *testing.T) (*server.Server, string) {
	t.Helper()
	s := server.New(server.Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          5 * time.Second,
		PairedTTL:            5 * time.Second,
		LongPollTimeout:      500 * time.Millisecond,
		MaxSessionsPerIP:     10,
		MaxNewSessionsPerMin: 100,
	})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return s, ts.URL
}

// JoinWithRetry must succeed when the sender Creates after the receiver
// has already started polling — this is the race the retry exists to
// paper over.
func TestJoinWithRetry_SucceedsWhenSenderArrivesLate(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)

	senderClient := signaling.New(baseURL, "test")
	receiverClient := signaling.New(baseURL, "test")
	code := "abc-defg-jkm"

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	var joinErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, joinErr = JoinWithRetry(ctx, receiverClient, code, JoinOptions{Budget: 5 * time.Second})
	}()

	time.Sleep(500 * time.Millisecond)
	if _, err := senderClient.Create(ctx, code); err != nil {
		t.Fatalf("Create: %v", err)
	}

	wg.Wait()
	if joinErr != nil {
		t.Errorf("JoinWithRetry should have succeeded once sender Created, got %v", joinErr)
	}
}

func TestJoinWithRetry_GivesUpAfterBudget(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)
	client := signaling.New(baseURL, "test")

	start := time.Now()
	_, err := JoinWithRetry(context.Background(), client, "abc-defg-jkm", JoinOptions{Budget: 500 * time.Millisecond})
	elapsed := time.Since(start)

	if !errors.Is(err, fserrors.ErrCodeNotFound) {
		t.Errorf("expected ErrCodeNotFound after budget, got %v", err)
	}
	if elapsed < 400*time.Millisecond {
		t.Errorf("gave up too early: %v (expected to retry through the full budget)", elapsed)
	}
}

func TestJoinWithRetry_NonRetriableErrorPropagatesImmediately(t *testing.T) {
	client := signaling.New("http://127.0.0.1:1", "test")
	start := time.Now()
	_, err := JoinWithRetry(context.Background(), client, "abc-defg-jkm", JoinOptions{Budget: 6 * time.Second})
	elapsed := time.Since(start)

	if !errors.Is(err, fserrors.ErrServerUnreachable) {
		t.Errorf("expected ErrServerUnreachable to propagate, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Errorf("retried a non-retriable error: %v elapsed", elapsed)
	}
}

func TestJoinWithRetry_RateLimitAfterNotFoundReportsNotFound(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&calls, 1) <= 2 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer ts.Close()
	client := signaling.New(ts.URL, "test")

	start := time.Now()
	_, err := JoinWithRetry(context.Background(), client, "abc-defg-jkm", JoinOptions{Budget: 30 * time.Second})

	if !errors.Is(err, fserrors.ErrCodeNotFound) {
		t.Errorf("expected ErrCodeNotFound when rate-limited after 404s, got %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Errorf("expected to stop on the first 429 (3 calls), got %d", got)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("kept retrying after the 429: %v elapsed", elapsed)
	}
}

func TestJoinWithRetry_ImmediateRateLimitPropagates(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer ts.Close()

	_, err := JoinWithRetry(context.Background(), signaling.New(ts.URL, "test"), "abc-defg-jkm", JoinOptions{Budget: 6 * time.Second})
	if !errors.Is(err, fserrors.ErrRateLimited) {
		t.Errorf("expected ErrRateLimited on first-attempt 429, got %v", err)
	}
}

func TestJoinRace_ResumeRetriesWhenStaleSessionReplaced(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)
	senderClient := signaling.New(baseURL, "test")
	deadReceiver := signaling.New(baseURL, "test")
	receiverClient := signaling.New(baseURL, "test")
	code := "abc-defg-jkm"

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	created, err := senderClient.Create(ctx, code)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := deadReceiver.Join(ctx, code); err != nil {
		t.Fatalf("first Join: %v", err)
	}

	var wg sync.WaitGroup
	var joinErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, joinErr = JoinWithRetry(ctx, receiverClient, code, JoinOptions{
			Budget:       5 * time.Second,
			RetryClaimed: true,
		})
	}()

	time.Sleep(500 * time.Millisecond)
	if err := senderClient.Delete(ctx, created.SessionID, created.RoleToken); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := senderClient.Create(ctx, code); err != nil {
		t.Fatalf("re-Create: %v", err)
	}

	wg.Wait()
	if joinErr != nil {
		t.Errorf("JoinWithRetry should have joined the replacement session, got %v", joinErr)
	}
}

func TestJoinWithRetry_ClaimedCodeFailsFast(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)
	senderClient := signaling.New(baseURL, "test")
	firstReceiver := signaling.New(baseURL, "test")
	code := "abc-defg-jkm"

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := senderClient.Create(ctx, code); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := firstReceiver.Join(ctx, code); err != nil {
		t.Fatalf("first Join: %v", err)
	}

	start := time.Now()
	_, err := JoinWithRetry(ctx, signaling.New(baseURL, "test"), code, JoinOptions{Budget: 6 * time.Second})
	if !errors.Is(err, fserrors.ErrCodeAlreadyClaimed) {
		t.Errorf("expected ErrCodeAlreadyClaimed, got %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("claimed code took %v to fail, want immediate", d)
	}
}

func TestJoinRace_LANAnswerWins(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)
	lan := make(chan LANResult, 1)
	hit := &landisc.QueryResult{IP: net.IPv4(127, 0, 0, 1), Port: 50001}
	go func() {
		time.Sleep(300 * time.Millisecond)
		lan <- LANResult{Query: hit}
	}()
	joined, q, err := JoinRace(context.Background(), signaling.New(baseURL, "test"), "abc-defg-jkm",
		JoinOptions{Budget: 5 * time.Second, LAN: lan})
	if err != nil || joined != nil || q != hit {
		t.Fatalf("got joined=%v q=%v err=%v, want the LAN hit", joined, q, err)
	}
}

func TestJoinRace_UnreachableServerWaitsForLAN(t *testing.T) {
	lan := make(chan LANResult, 1)
	hit := &landisc.QueryResult{IP: net.IPv4(127, 0, 0, 1), Port: 50001}
	go func() {
		time.Sleep(200 * time.Millisecond)
		lan <- LANResult{Query: hit}
	}()
	_, q, err := JoinRace(context.Background(), signaling.New("http://127.0.0.1:1", "test"), "abc-defg-jkm",
		JoinOptions{Budget: 5 * time.Second, LAN: lan})
	if err != nil || q != hit {
		t.Fatalf("got q=%v err=%v, want the LAN hit", q, err)
	}
}

func TestJoinWithRetry_NotifiesWaitAndJoined(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)
	senderClient := signaling.New(baseURL, "test")
	receiverClient := signaling.New(baseURL, "test")
	code := "abc-defg-jkm"

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var waits, joined int32
	done := make(chan error, 1)
	go func() {
		_, err := JoinWithRetry(ctx, receiverClient, code, JoinOptions{
			Budget:   5 * time.Second,
			OnWait:   func() { atomic.AddInt32(&waits, 1) },
			OnJoined: func() { atomic.AddInt32(&joined, 1) },
		})
		done <- err
	}()
	time.Sleep(700 * time.Millisecond)
	if _, err := senderClient.Create(ctx, code); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("JoinWithRetry: %v", err)
	}
	if got := atomic.LoadInt32(&waits); got != 1 {
		t.Errorf("OnWait called %d times, want 1", got)
	}
	if got := atomic.LoadInt32(&joined); got != 1 {
		t.Errorf("OnJoined called %d times, want 1", got)
	}
}

func TestWaitForReceiver_RetriesTransientFailures(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch atomic.AddInt32(&calls, 1) {
		case 1, 2:
			w.WriteHeader(http.StatusBadGateway)
		case 3:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer ts.Close()

	resp, err := WaitForReceiver(context.Background(), signaling.New(ts.URL, "test"), "abc-defg-jkm",
		WaitOptions{RetryStep: 2 * time.Millisecond, MaxDelay: 5 * time.Millisecond, MaxConsecFails: 6})
	if err != nil || resp == nil {
		t.Fatalf("expected pairing to survive transient failures, got resp=%v err=%v", resp, err)
	}
	if got := atomic.LoadInt32(&calls); got != 4 {
		t.Errorf("expected 4 Wait calls (2 fail, 1 tick, 1 paired), got %d", got)
	}
}

func TestWaitForReceiver_GivesUpAfterConsecutiveFailures(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer ts.Close()

	const maxFails = 6
	_, err := WaitForReceiver(context.Background(), signaling.New(ts.URL, "test"), "abc-defg-jkm",
		WaitOptions{RetryStep: 2 * time.Millisecond, MaxDelay: 5 * time.Millisecond, MaxConsecFails: maxFails})
	if err == nil {
		t.Fatal("expected an error from a persistently failing server")
	}
	if got := atomic.LoadInt32(&calls); got != maxFails {
		t.Errorf("expected exactly %d Wait calls, got %d", maxFails, got)
	}
}

func TestWaitForReceiver_SessionReapedSurfacesExpired(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()

	_, err := WaitForReceiver(context.Background(), signaling.New(ts.URL, "test"), "abc-defg-jkm", WaitOptions{})
	if !errors.Is(err, fserrors.ErrSessionExpired) {
		t.Errorf("expected ErrSessionExpired for a reaped session, got %v", err)
	}
}

func TestWaitForReceiver_PersistentKeepsPolling(t *testing.T) {
	const maxFails = 6
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&calls, 1) <= maxFails+3 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	var downs int32
	resp, err := WaitForReceiver(context.Background(), signaling.New(ts.URL, "test"), "abc-defg-jkm",
		WaitOptions{
			RetryStep:      2 * time.Millisecond,
			MaxDelay:       5 * time.Millisecond,
			MaxConsecFails: maxFails,
			OnDown:         func(error) { atomic.AddInt32(&downs, 1) },
		})
	if err != nil || resp == nil {
		t.Fatalf("got resp=%v err=%v, want the pairing after the outage", resp, err)
	}
	if atomic.LoadInt32(&downs) == 0 {
		t.Error("the outage was never reported")
	}
}

func TestCreateWithRetry_RecoversAfterOutage(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&calls, 1) <= 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"session_id":"s1","role_token":"t"}`))
	}))
	defer ts.Close()

	var downs int32
	created, err := CreateWithRetry(context.Background(), signaling.New(ts.URL, "test"), "abc-defg-jkm",
		CreateOptions{
			RetryTransient: true,
			MaxDelay:       5 * time.Millisecond,
			OnDown:         func(error) { atomic.AddInt32(&downs, 1) },
		})
	if err != nil || created.SessionID != "s1" {
		t.Fatalf("got %v, %v; want the session once the server is back", created, err)
	}
	if atomic.LoadInt32(&downs) == 0 {
		t.Error("the outage was never reported")
	}
}

func TestCreateWithRetry_FailsFastWhenNotPersistent(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer ts.Close()
	client := signaling.New(ts.URL, "test")
	if _, err := CreateWithRetry(context.Background(), client, "abc-defg-jkm", CreateOptions{}); !errors.Is(err, fserrors.ErrServerAuthRequired) {
		t.Fatalf("got %v, want ErrServerAuthRequired", err)
	}
	if _, err := CreateWithRetry(context.Background(), client, "abc-defg-jkm", CreateOptions{
		RetryTransient: true,
		OnDown:         func(error) {},
	}); !errors.Is(err, fserrors.ErrServerAuthRequired) {
		t.Fatalf("persistent mode retried an auth error: %v", err)
	}
}

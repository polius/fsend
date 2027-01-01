package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/landisc"
	"github.com/polius/fsend/internal/server"
	"github.com/polius/fsend/internal/signaling"
	"github.com/polius/fsend/internal/wire"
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

func matchTrue(context.Context, server.Candidate) (CandidateOutcome, error) {
	return CandidateOutcome{Matched: true}, nil
}

// JoinWithRetry must succeed when the sender Creates after the receiver
// has already started polling — the race the retry exists to paper over.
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
		joinErr = JoinWithRetry(ctx, receiverClient, code, JoinOptions{Budget: 5 * time.Second, Try: matchTrue})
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
	err := JoinWithRetry(context.Background(), client, "abc-defg-jkm", JoinOptions{Budget: 500 * time.Millisecond, Try: matchTrue})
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
	err := JoinWithRetry(context.Background(), client, "abc-defg-jkm", JoinOptions{Budget: 6 * time.Second, Try: matchTrue})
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
		w.Header().Set(server.ProtocolHeader, strconv.Itoa(int(wire.ProtocolVersion)))
		if atomic.AddInt32(&calls, 1) <= 2 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer ts.Close()
	client := signaling.New(ts.URL, "test")

	start := time.Now()
	err := JoinWithRetry(context.Background(), client, "abc-defg-jkm", JoinOptions{Budget: 30 * time.Second, Try: matchTrue})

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

	err := JoinWithRetry(context.Background(), signaling.New(ts.URL, "test"), "abc-defg-jkm", JoinOptions{Budget: 6 * time.Second, Try: matchTrue})
	if !errors.Is(err, fserrors.ErrRateLimited) {
		t.Errorf("expected ErrRateLimited on first-attempt 429, got %v", err)
	}
}

// A room with a colliding sender whose PAKE does not match returns false
// from Try; JoinRace polls for a new candidate within its budget but never
// re-pairs the same failed session (which would burn its budget).
func TestJoinWithRetry_WrongCandidateTriedOnceThenNotFound(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)
	sender := signaling.New(baseURL, "test")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := sender.Create(ctx, "abc-defg-jkm"); err != nil {
		t.Fatal(err)
	}
	var tries int32
	err := JoinWithRetry(ctx, signaling.New(baseURL, "test"), "abc-defg-jkm", JoinOptions{
		Budget: 400 * time.Millisecond,
		Try: func(context.Context, server.Candidate) (CandidateOutcome, error) {
			atomic.AddInt32(&tries, 1)
			return CandidateOutcome{AuthFailed: true}, nil
		},
	})
	if !errors.Is(err, fserrors.ErrCodeNotFound) {
		t.Fatalf("err = %v, want ErrCodeNotFound", err)
	}
	if got := atomic.LoadInt32(&tries); got != 1 {
		t.Errorf("candidate tried %d times, want exactly 1 (no re-pairing on retry)", got)
	}
}

// A sender that registers after a wrong candidate in the same room gets
// tried normally (its session ID is new), while the failed one is skipped.
func TestJoinWithRetry_TriesNewCandidateAfterFailedOne(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	senderA := signaling.New(baseURL, "test")
	createdA, err := senderA.Create(ctx, "abc-defg-jkm")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	var firstID string
	go func() {
		done <- JoinWithRetry(ctx, signaling.New(baseURL, "test"), "abc-defg-jkm", JoinOptions{
			Budget: 4 * time.Second,
			Try: func(_ context.Context, c server.Candidate) (CandidateOutcome, error) {
				if firstID == "" {
					firstID = c.SessionID
				}
				if c.SessionID == createdA.SessionID {
					return CandidateOutcome{AuthFailed: true}, nil
				}
				return CandidateOutcome{Matched: true}, nil
			},
		})
	}()
	time.Sleep(300 * time.Millisecond)
	if _, err := signaling.New(baseURL, "test").Create(ctx, "abc-defg-jkm"); err != nil {
		t.Fatalf("second sender Create: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("JoinWithRetry did not try the new candidate: %v", err)
	}
}

// A stalled/dead candidate must not hold the receiver until its full path
// timeout when the true sender is later in the shuffled list: hedging starts
// the next candidate after HedgeDelay, cancels it on success, and fast PAKE
// failures still advance immediately.
func TestJoinRace_HedgesSlowCandidate(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(server.JoinRoomResponse{
			Candidates: []server.Candidate{
				{SessionID: "slow"},
				{SessionID: "true"},
			},
		})
	}))
	defer ts.Close()
	firstCanceled := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	err := JoinWithRetry(ctx, signaling.New(ts.URL, "test"), "abc-defg-jkm", JoinOptions{
		Budget:     2 * time.Second,
		HedgeDelay: 20 * time.Millisecond,
		Try: func(ctx context.Context, cand server.Candidate) (CandidateOutcome, error) {
			if cand.SessionID == "slow" {
				<-ctx.Done()
				close(firstCanceled)
				return CandidateOutcome{}, ctx.Err()
			}
			return CandidateOutcome{Matched: true}, nil
		},
	})
	if err != nil {
		t.Fatalf("JoinWithRetry: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("hedged join took %v, want fast match", time.Since(start))
	}
	select {
	case <-firstCanceled:
	case <-time.After(time.Second):
		t.Fatal("slow candidate was not canceled after the true candidate matched")
	}
}

// A transient path failure must not blacklist the candidate for the rest of
// the join: a later room lookup retries the same session ID.
func TestJoinRace_TransientFailureRetriesSameCandidate(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := signaling.New(baseURL, "test").Create(ctx, "abc-defg-jkm"); err != nil {
		t.Fatal(err)
	}
	var tries int32
	err := JoinWithRetry(ctx, signaling.New(baseURL, "test"), "abc-defg-jkm", JoinOptions{
		Budget: 3 * time.Second,
		Try: func(context.Context, server.Candidate) (CandidateOutcome, error) {
			if atomic.AddInt32(&tries, 1) == 1 {
				return CandidateOutcome{}, nil // transient path failure
			}
			return CandidateOutcome{Matched: true}, nil
		},
	})
	if err != nil {
		t.Fatalf("JoinWithRetry: %v", err)
	}
	if got := atomic.LoadInt32(&tries); got < 2 {
		t.Fatalf("candidate tried %d times, want at least 2 (retry after transient failure)", got)
	}
}

// A candidate trial pass must stop at TrialBudget even when Try blocks and
// the room-wait budget is much longer.
func TestJoinRace_TrialBudgetBoundsBlockedCandidates(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/join") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(server.JoinRoomResponse{
				Candidates: []server.Candidate{{SessionID: "a"}, {SessionID: "b"}, {SessionID: "c"}, {SessionID: "d"}},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()
	start := time.Now()
	err := JoinWithRetry(context.Background(), signaling.New(ts.URL, "test"), "abc-defg-jkm", JoinOptions{
		Budget:      5 * time.Second,
		TrialBudget: 80 * time.Millisecond,
		Try: func(ctx context.Context, _ server.Candidate) (CandidateOutcome, error) {
			<-ctx.Done()
			return CandidateOutcome{}, ctx.Err()
		},
	})
	if !errors.Is(err, fserrors.ErrCodeNotFound) {
		t.Fatalf("err = %v, want ErrCodeNotFound", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("trial budget not enforced: took %v", elapsed)
	}
}

// One server response cannot fan out into an unbounded number of candidate
// trials.
func TestJoinRace_CapsCandidatesPerLookup(t *testing.T) {
	cands := make([]server.Candidate, maxCandidatesPerLookup+10)
	for i := range cands {
		cands[i].SessionID = fmt.Sprintf("s%d", i)
	}
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/join") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(server.JoinRoomResponse{Candidates: cands})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()
	err := JoinWithRetry(context.Background(), signaling.New(ts.URL, "test"), "abc-defg-jkm", JoinOptions{
		Budget: 100 * time.Millisecond,
		Try: func(context.Context, server.Candidate) (CandidateOutcome, error) {
			atomic.AddInt32(&calls, 1)
			return CandidateOutcome{AuthFailed: true}, nil
		},
	})
	if !errors.Is(err, fserrors.ErrCodeNotFound) {
		t.Fatalf("err = %v, want ErrCodeNotFound", err)
	}
	if got := atomic.LoadInt32(&calls); got != maxCandidatesPerLookup {
		t.Fatalf("tried %d candidates, want cap %d", got, maxCandidatesPerLookup)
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
	got, err := JoinRace(context.Background(), signaling.New(baseURL, "test"), "abc-defg-jkm",
		JoinOptions{Budget: 5 * time.Second, LAN: lan, Try: matchTrue})
	if err != nil || got == nil || !got.IP.Equal(hit.IP) || got.Port != hit.Port {
		t.Fatalf("got result=%v err=%v, want the LAN hit", got, err)
	}
}

// A LAN hit during a slow candidate trial must cancel that trial and win
// immediately, not wait for the trial/path timeout.
func TestJoinRace_LANWinsDuringSlowCandidateTrial(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/join") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(server.JoinRoomResponse{
				Candidates: []server.Candidate{{SessionID: "slow"}},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()
	lan := make(chan LANResult, 1)
	hit := &landisc.QueryResult{IP: net.IPv4(127, 0, 0, 1), Port: 50002}
	go func() {
		time.Sleep(30 * time.Millisecond)
		lan <- LANResult{Query: hit}
	}()
	canceled := make(chan struct{})
	start := time.Now()
	got, err := JoinRace(context.Background(), signaling.New(ts.URL, "test"), "abc-defg-jkm", JoinOptions{
		Budget: 5 * time.Second,
		LAN:    lan,
		Try: func(ctx context.Context, _ server.Candidate) (CandidateOutcome, error) {
			<-ctx.Done()
			close(canceled)
			return CandidateOutcome{}, ctx.Err()
		},
	})
	if err != nil || got == nil || !got.IP.Equal(hit.IP) {
		t.Fatalf("JoinRace = %v, %v; want LAN hit", got, err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("LAN hit waited %v for the candidate trial", elapsed)
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("slow candidate trial was not canceled by the LAN hit")
	}
}

// A terminal server error with a silent LAN channel must still return
// within the join budget, not block until the caller's context ends.
func TestJoinRace_TerminalErrorDoesNotWaitForeverForLAN(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer ts.Close()
	lan := make(chan LANResult) // never delivers
	start := time.Now()
	_, err := JoinRace(context.Background(), signaling.New(ts.URL, "test"), "abc-defg-jkm", JoinOptions{
		Budget: 150 * time.Millisecond,
		LAN:    lan,
		Try:    matchTrue,
	})
	if !errors.Is(err, fserrors.ErrRateLimited) {
		t.Fatalf("JoinRace = %v, want ErrRateLimited", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("JoinRace took %v with a silent LAN channel", elapsed)
	}
}

// A full default room of 16 stalled candidates must still reach the true
// sender: the scan runs up to eight trials concurrently, so two waves fit
// in the phase budget instead of four. This pins the concurrency floor
// needed for a 16-slot room; four concurrent trials cannot get past the
// first eight stalled candidates in the same window.
func TestJoinRace_ScansSixteenStalledCandidates(t *testing.T) {
	const candidates = 16
	const needConcurrent = 8
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/join") {
			w.Header().Set("Content-Type", "application/json")
			list := make([]server.Candidate, candidates)
			for i := range list {
				list[i].SessionID = fmt.Sprintf("c%d", i)
			}
			_ = json.NewEncoder(w).Encode(server.JoinRoomResponse{Candidates: list})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()
	gate := make(chan struct{})
	reached := make(chan struct{}, 1)
	var started atomic.Int32
	done := make(chan error, 1)
	go func() {
		done <- JoinWithRetry(context.Background(), signaling.New(ts.URL, "test"), "abc-defg-jkm", JoinOptions{
			Budget:      2 * time.Second,
			TrialBudget: 2 * time.Second,
			HedgeDelay:  2 * time.Millisecond,
			Try: func(ctx context.Context, c server.Candidate) (CandidateOutcome, error) {
				n := started.Add(1)
				if n == needConcurrent {
					select {
					case reached <- struct{}{}:
					default:
					}
				}
				if c.SessionID == fmt.Sprintf("c%d", candidates-1) {
					return CandidateOutcome{Matched: true}, nil
				}
				select {
				case <-gate:
					return CandidateOutcome{AuthFailed: true}, nil
				case <-ctx.Done():
					return CandidateOutcome{}, ctx.Err()
				}
			},
		})
	}()
	select {
	case <-reached:
		close(gate)
	case <-time.After(time.Second):
		t.Fatalf("only %d candidates started; need %d concurrent for a 16-slot room",
			started.Load(), needConcurrent)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("JoinWithRetry: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("scan did not reach the last candidate in a 16-slot room")
	}
	if got := started.Load(); got != candidates {
		t.Fatalf("started %d candidates, want %d", got, candidates)
	}
}

// A malicious or buggy server can repeat a session ID. It must be tried
// once, not fanned out into duplicate Pair attempts.
func TestJoinRace_DuplicatesOneCandidate(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/join") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(server.JoinRoomResponse{
				Candidates: []server.Candidate{{SessionID: "same"}, {SessionID: "same"}, {SessionID: "same"}},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()
	var tries atomic.Int32
	_, err := JoinRace(context.Background(), signaling.New(ts.URL, "test"), "abc-defg-jkm", JoinOptions{
		Budget:     2 * time.Second,
		HedgeDelay: 5 * time.Millisecond,
		Try: func(ctx context.Context, _ server.Candidate) (CandidateOutcome, error) {
			tries.Add(1)
			time.Sleep(30 * time.Millisecond)
			return CandidateOutcome{Matched: true}, nil
		},
	})
	if err != nil {
		t.Fatalf("JoinRace: %v", err)
	}
	if got := tries.Load(); got != 1 {
		t.Fatalf("candidate tried %d times, want 1", got)
	}
}

func TestJoinRace_UnreachableServerWaitsForLAN(t *testing.T) {
	lan := make(chan LANResult, 1)
	hit := &landisc.QueryResult{IP: net.IPv4(127, 0, 0, 1), Port: 50001}
	go func() {
		time.Sleep(200 * time.Millisecond)
		lan <- LANResult{Query: hit}
	}()
	got, err := JoinRace(context.Background(), signaling.New("http://127.0.0.1:1", "test"), "abc-defg-jkm",
		JoinOptions{Budget: 5 * time.Second, LAN: lan, Try: matchTrue})
	if err != nil || got == nil || !got.IP.Equal(hit.IP) || got.Port != hit.Port {
		t.Fatalf("got result=%v err=%v, want the LAN hit", got, err)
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
		err := JoinWithRetry(ctx, receiverClient, code, JoinOptions{
			Budget:   5 * time.Second,
			Try:      matchTrue,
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

	resp, err := WaitForReceiver(context.Background(), signaling.New(ts.URL, "test"), "s1", "tok",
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
	_, err := WaitForReceiver(context.Background(), signaling.New(ts.URL, "test"), "s1", "tok",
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

	_, err := WaitForReceiver(context.Background(), signaling.New(ts.URL, "test"), "s1", "tok", WaitOptions{})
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
	resp, err := WaitForReceiver(context.Background(), signaling.New(ts.URL, "test"), "s1", "tok",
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
			w.WriteHeader(http.StatusBadGateway)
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

package session

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/landisc"
	"github.com/polius/fsend/internal/protocol"
	"github.com/polius/fsend/internal/resume"
	"github.com/polius/fsend/internal/server"
	"github.com/polius/fsend/internal/signaling"
	"github.com/polius/fsend/internal/wire"
)

const testCode = "7K3M9Q2X4V8BR5TZ"

func newSignalingTestServer(t *testing.T) (*server.Server, string) {
	t.Helper()
	s := server.New(server.Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          5 * time.Second,
		PairedTTL:            5 * time.Second,
		LongPollTimeout:      100 * time.Millisecond,
		MaxSessionsPerIP:     10,
		MaxNewSessionsPerMin: 100,
	})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return s, ts.URL
}

func TestJoinWithRetry_SucceedsWhenSenderArrivesLate(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)
	senderClient := signaling.New(baseURL, "test")
	receiverClient := signaling.New(baseURL, "test")
	key := resume.CodeKey(testCode)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	var joinErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, joinErr = JoinWithRetry(ctx, receiverClient, key, JoinOptions{Budget: 5 * time.Second})
	}()
	time.Sleep(300 * time.Millisecond)
	if _, err := senderClient.Create(ctx, testCode, 0); err != nil {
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
	_, err := JoinWithRetry(context.Background(), client, resume.CodeKey(testCode), JoinOptions{Budget: 300 * time.Millisecond})
	if !errors.Is(err, fserrors.ErrCodeNotFound) {
		t.Errorf("expected ErrCodeNotFound after budget, got %v", err)
	}
	if elapsed := time.Since(start); elapsed < 200*time.Millisecond {
		t.Errorf("gave up too early: %v", elapsed)
	}
}

func TestJoinWithRetry_NonRetriableErrorPropagates(t *testing.T) {
	client := signaling.New("http://127.0.0.1:1", "test")
	start := time.Now()
	_, err := JoinWithRetry(context.Background(), client, resume.CodeKey(testCode), JoinOptions{Budget: 6 * time.Second})
	if !errors.Is(err, fserrors.ErrServerUnreachable) {
		t.Errorf("expected ErrServerUnreachable, got %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Error("retried a non-retriable error")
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
	start := time.Now()
	_, err := JoinWithRetry(context.Background(), signaling.New(ts.URL, "test"), resume.CodeKey(testCode), JoinOptions{Budget: 30 * time.Second})
	if !errors.Is(err, fserrors.ErrCodeNotFound) {
		t.Errorf("expected ErrCodeNotFound when rate-limited after 404s, got %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Errorf("expected 3 calls, got %d", got)
	}
	if time.Since(start) > 5*time.Second {
		t.Error("kept retrying after 429")
	}
}

func TestJoinWithRetry_ImmediateRateLimitPropagates(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(server.ProtocolHeader, strconv.Itoa(int(wire.ProtocolVersion)))
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer ts.Close()
	_, err := JoinWithRetry(context.Background(), signaling.New(ts.URL, "test"), resume.CodeKey(testCode), JoinOptions{Budget: 6 * time.Second})
	if !errors.Is(err, fserrors.ErrRateLimited) {
		t.Errorf("expected ErrRateLimited, got %v", err)
	}
}

func TestJoinRace_LANAnswerWins(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)
	lan := make(chan LANResult, 1)
	hit := &landisc.QueryResult{IP: net.IPv4(127, 0, 0, 1), Port: 50001}
	go func() {
		time.Sleep(200 * time.Millisecond)
		lan <- LANResult{Query: hit}
	}()
	joined, q, err := JoinRace(context.Background(), signaling.New(baseURL, "test"), resume.CodeKey(testCode),
		JoinOptions{Budget: 5 * time.Second, LAN: lan})
	if err != nil || joined != nil || q != hit {
		t.Fatalf("got joined=%v q=%v err=%v, want LAN hit", joined, q, err)
	}
}

func TestJoinWithRetry_NotifiesWaitAndJoined(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)
	senderClient := signaling.New(baseURL, "test")
	receiverClient := signaling.New(baseURL, "test")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var waits, joined int32
	done := make(chan error, 1)
	go func() {
		_, err := JoinWithRetry(ctx, receiverClient, resume.CodeKey(testCode), JoinOptions{
			Budget:   5 * time.Second,
			OnWait:   func() { atomic.AddInt32(&waits, 1) },
			OnJoined: func() { atomic.AddInt32(&joined, 1) },
		})
		done <- err
	}()
	time.Sleep(300 * time.Millisecond)
	if _, err := senderClient.Create(ctx, testCode, 0); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("JoinWithRetry: %v", err)
	}
	if atomic.LoadInt32(&waits) != 1 || atomic.LoadInt32(&joined) != 1 {
		t.Errorf("wait=%d joined=%d, want 1/1", waits, joined)
	}
}

func waitResponseFor(t *testing.T, identity *code.Identity, sessionID string) server.WaitResponse {
	t.Helper()
	challenge, _ := protocol.Random32()
	challengeHex := protocol.Hex(challenge)
	nonce, _ := protocol.Random32()
	nonceHex := protocol.Hex(nonce)
	signalingBytes := []byte(`{"ufrag":"u","pwd":"p"}`)
	input, err := protocol.JoinInput(identity.SlotBytes, sessionID, 1, challenge, nonce, signalingBytes)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := protocol.Sign(identity.Private, input)
	if err != nil {
		t.Fatal(err)
	}
	blob := server.ReceiverBlob{
		Slot: identity.Slot, SessionID: sessionID, Epoch: 1, Challenge: challengeHex,
		ReceiverNonce: nonceHex, ReceiverSignaling: protocol.EncodeBlob(signalingBytes),
		Signature: protocol.Hex(sig),
	}
	return server.WaitResponse{State: "paired", Epoch: 1, Challenge: challengeHex, ReceiverBlob: &blob}
}

func fakeWaitServer(t *testing.T, identity *code.Identity, sessionID string) *httptest.Server {
	t.Helper()
	wait := waitResponseFor(t, identity, sessionID)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(server.ProtocolHeader, strconv.Itoa(int(wire.ProtocolVersion)))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(wait)
	}))
}

func TestWaitForReceiver_ReturnsVerifiedPaired(t *testing.T) {
	identity, err := code.Derive(testCode)
	if err != nil {
		t.Fatal(err)
	}
	const sid = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	ts := fakeWaitServer(t, identity, sid)
	defer ts.Close()
	resp, err := WaitForReceiver(context.Background(), signaling.New(ts.URL, "test"), sid, "tok", identity, WaitOptions{})
	if err != nil || resp.State != "paired" || resp.PeerICE.Ufrag != "u" {
		t.Fatalf("WaitForReceiver = %+v, %v", resp, err)
	}
}

func TestWaitForReceiver_RetriesTransientAndToleratesWaiting(t *testing.T) {
	identity, err := code.Derive(testCode)
	if err != nil {
		t.Fatal(err)
	}
	const sid = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	paired := waitResponseFor(t, identity, sid)
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(server.ProtocolHeader, strconv.Itoa(int(wire.ProtocolVersion)))
		switch atomic.AddInt32(&calls, 1) {
		case 1, 2:
			w.WriteHeader(http.StatusBadGateway)
		case 3:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"state":"waiting"}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(paired)
		}
	}))
	defer ts.Close()
	resp, err := WaitForReceiver(context.Background(), signaling.New(ts.URL, "test"), sid, "tok", identity,
		WaitOptions{RetryStep: 2 * time.Millisecond, MaxDelay: 5 * time.Millisecond, MaxConsecFails: 6})
	if err != nil || resp.State != "paired" {
		t.Fatalf("WaitForReceiver = %+v, %v", resp, err)
	}
	if got := atomic.LoadInt32(&calls); got != 4 {
		t.Errorf("calls = %d, want 4", got)
	}
}

func TestWaitForReceiver_GivesUpAndReapedExpired(t *testing.T) {
	identity, err := code.Derive(testCode)
	if err != nil {
		t.Fatal(err)
	}
	const sid = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(server.ProtocolHeader, strconv.Itoa(int(wire.ProtocolVersion)))
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer ts.Close()
	_, err = WaitForReceiver(context.Background(), signaling.New(ts.URL, "test"), sid, "tok", identity,
		WaitOptions{RetryStep: 2 * time.Millisecond, MaxDelay: 5 * time.Millisecond, MaxConsecFails: 6})
	if err == nil || calls != 6 {
		t.Fatalf("err=%v calls=%d, want error after 6", err, calls)
	}
	ts404 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(server.ProtocolHeader, strconv.Itoa(int(wire.ProtocolVersion)))
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts404.Close()
	if _, err := WaitForReceiver(context.Background(), signaling.New(ts404.URL, "test"), sid, "tok", identity, WaitOptions{}); !errors.Is(err, fserrors.ErrSessionExpired) {
		t.Errorf("reaped session error = %v, want ErrSessionExpired", err)
	}
}

func TestCreateWithRetry_RecoversAfterOutage(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(server.ProtocolHeader, strconv.Itoa(int(wire.ProtocolVersion)))
		if atomic.AddInt32(&calls, 1) <= 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"session_id":"01ARZ3NDEKTSV4RRFFQ69G5FAV","sender_token":"` + strings.Repeat("a", 64) + `","ttl_seconds":60}`))
	}))
	defer ts.Close()
	var downs int32
	created, err := CreateWithRetry(context.Background(), signaling.New(ts.URL, "test"), resume.CodeKey(testCode),
		CreateOptions{RetryTransient: true, MaxDelay: 5 * time.Millisecond, OnDown: func(error) { atomic.AddInt32(&downs, 1) }})
	if err != nil || created.SessionID != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Fatalf("got %v, %v", created, err)
	}
	if atomic.LoadInt32(&downs) == 0 {
		t.Error("outage not reported")
	}
}

func TestCreateWithRetry_FailsFastWhenNotPersistent(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(server.ProtocolHeader, strconv.Itoa(int(wire.ProtocolVersion)))
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer ts.Close()
	client := signaling.New(ts.URL, "test")
	if _, err := CreateWithRetry(context.Background(), client, resume.CodeKey(testCode), CreateOptions{}); !errors.Is(err, fserrors.ErrServerAuthRequired) {
		t.Fatalf("got %v, want ErrServerAuthRequired", err)
	}
	if _, err := CreateWithRetry(context.Background(), client, resume.CodeKey(testCode), CreateOptions{
		RetryTransient: true, OnDown: func(error) {},
	}); !errors.Is(err, fserrors.ErrServerAuthRequired) {
		t.Fatalf("persistent mode retried auth error: %v", err)
	}
}

func TestCreateWithRetry_StopsOnServerTooOld(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
		// Old server: 4xx JSON error without X-Fsend-Protocol.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"missing or malformed slot"}`))
	}))
	defer ts.Close()
	var downs int32
	_, err := CreateWithRetry(context.Background(), signaling.New(ts.URL, "test"), resume.CodeKey(testCode),
		CreateOptions{RetryTransient: true, MaxDelay: 5 * time.Millisecond, OnDown: func(error) { atomic.AddInt32(&downs, 1) }})
	if !errors.Is(err, fserrors.ErrServerTooOld) {
		t.Fatalf("CreateWithRetry = %v, want ErrServerTooOld", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("calls = %d, want 1 (no retries on old server)", got)
	}
	if got := atomic.LoadInt32(&downs); got != 0 {
		t.Errorf("OnDown called %d times, want 0", got)
	}
}

func TestWaitForReceiver_StopsOnPermanentErrorWithOnDown(t *testing.T) {
	identity, err := code.Derive(testCode)
	if err != nil {
		t.Fatal(err)
	}
	const sid = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(server.ProtocolHeader, strconv.Itoa(int(wire.ProtocolVersion)))
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"server password required","code":"server_password_required"}`))
	}))
	defer ts.Close()
	var downs int32
	_, err = WaitForReceiver(context.Background(), signaling.New(ts.URL, "test"), sid, "tok", identity,
		WaitOptions{RetryStep: time.Millisecond, MaxDelay: 5 * time.Millisecond, OnDown: func(error) { atomic.AddInt32(&downs, 1) }})
	if !errors.Is(err, fserrors.ErrServerAuthRequired) {
		t.Fatalf("WaitForReceiver permanent error = %v, want ErrServerAuthRequired", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("calls = %d, want 1 (no retries on permanent error)", got)
	}
	if got := atomic.LoadInt32(&downs); got != 0 {
		t.Errorf("OnDown called %d times, want 0", got)
	}
}

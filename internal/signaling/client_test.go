package signaling

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/server"
)

func setupServer(t *testing.T) (string, *server.Server) {
	t.Helper()
	s := server.New(server.Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          2 * time.Second,
		LongPollTimeout:      500 * time.Millisecond,
		MaxSessionsPerIP:     10,
		MaxNewSessionsPerMin: 100,
	})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts.URL, s
}

func TestClient_CreateAndJoin_Roundtrip(t *testing.T) {
	url, _ := setupServer(t)
	sender := New(url, "test")
	receiver := New(url, "test")

	ctx := context.Background()

	created, err := sender.Create(ctx, "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.Code == "" || created.SessionID == "" {
		t.Fatal("missing fields in CreateResult")
	}
	if err := code.Validate(created.Code); err != nil {
		t.Fatalf("client-generated code %q is not canonical: %v", created.Code, err)
	}

	room, err := receiver.JoinRoom(ctx, created.Code)
	if err != nil {
		t.Fatalf("JoinRoom: %v", err)
	}
	if len(room.Candidates) != 1 || room.Candidates[0].SessionID != created.SessionID {
		t.Fatalf("candidates = %+v, want created session %q", room.Candidates, created.SessionID)
	}
	joined, err := receiver.Pair(ctx, created.SessionID)
	if err != nil {
		t.Fatalf("Pair: %v", err)
	}
	if joined.SessionID != created.SessionID {
		t.Errorf("session id mismatch: %q vs %q", joined.SessionID, created.SessionID)
	}
}

// Only the opaque room ID may cross the wire: neither the literal 4-letter
// room nor the 6-letter PAKE secret may appear in a URL, header, or body.
// The ID is log/prefix hygiene, not secrecy (its 18-bit space is
// enumerable), but the literal code prefix should never reach the server.
func TestClient_RawCodeNeverSentToServer(t *testing.T) {
	s := server.New(server.Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          2 * time.Second,
		LongPollTimeout:      100 * time.Millisecond,
		MaxSessionsPerIP:     10,
		MaxNewSessionsPerMin: 100,
	})
	inner := s.Handler()
	var mu sync.Mutex
	var wire []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var hdrs strings.Builder
		_ = r.Header.Write(&hdrs)
		mu.Lock()
		wire = append(wire, r.Method+" "+r.URL.String()+"\n"+hdrs.String()+"\n"+string(body))
		mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)

	const theCode = "abc-defg-jkm"
	const room = "abcd"
	roomID, err := code.RoomID(room)
	if err != nil {
		t.Fatal(err)
	}
	secret := strings.ReplaceAll(theCode, "-", "")[4:] // "efgjkm"
	ctx := context.Background()
	sender := New(ts.URL, "test")
	receiver := New(ts.URL, "test")

	created, err := sender.Create(ctx, theCode)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := sender.Wait(ctx, created.SessionID, created.RoleToken); err != nil { // 204 tick → (nil, nil)
		t.Fatalf("Wait: %v", err)
	}
	roomResp, err := receiver.JoinRoom(ctx, theCode)
	if err != nil {
		t.Fatalf("JoinRoom: %v", err)
	}
	if len(roomResp.Candidates) != 1 {
		t.Fatalf("candidates = %+v", roomResp.Candidates)
	}
	joined, err := receiver.Pair(ctx, roomResp.Candidates[0].SessionID)
	if err != nil {
		t.Fatalf("Pair: %v", err)
	}
	_ = receiver.Release(ctx, joined.SessionID, joined.RoleToken)
	if err := sender.Delete(ctx, created.SessionID, created.RoleToken); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(wire) < 5 {
		t.Fatalf("captured only %d requests", len(wire))
	}
	sawRoomID := false
	for _, req := range wire {
		if strings.Contains(req, secret) {
			t.Fatalf("6-letter PAKE secret leaked to the server:\n%s", req)
		}
		if strings.Contains(req, theCode) {
			t.Fatalf("full code leaked to the server:\n%s", req)
		}
		if strings.Contains(req, "/"+room+"/") || strings.Contains(req, "/v1/session/"+room) {
			t.Fatalf("literal room appeared in a URL path:\n%s", req)
		}
		if strings.Contains(req, `"room":"`+room+`"`) {
			t.Fatalf("literal room appeared in a JSON body:\n%s", req)
		}
		if strings.Contains(req, roomID) {
			sawRoomID = true
		}
	}
	if !sawRoomID {
		t.Fatal("the opaque room ID was never sent; the server could not rendezvous")
	}
}

// When Create generated the code itself, a busy/full room (503) means
// "regenerate and retry" — bounded, invisible to the caller, who reads the
// final code off the result.
func TestClient_Create_RetriesFreshCodeOnBusy(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"room full"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"session_id":"01TEST","role_token":"tok"}`))
	}))
	t.Cleanup(ts.Close)

	created, err := New(ts.URL, "test").Create(context.Background(), "")
	if err != nil {
		t.Fatalf("Create should have retried past the 503: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Errorf("expected 2 Create attempts, got %d", got)
	}
	if created.Code == "" || code.Validate(created.Code) != nil {
		t.Errorf("result must carry a usable code, got %q", created.Code)
	}
}

// A persistent 503 must not loop forever: bounded attempts, then the
// error surfaces.
func TestClient_Create_GivesUpAfterBoundedRetries(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"server busy"}`))
	}))
	t.Cleanup(ts.Close)

	_, err := New(ts.URL, "test").Create(context.Background(), "")
	if !errors.Is(err, fserrors.ErrServerBusy) {
		t.Fatalf("expected ErrServerBusy after exhausting retries, got %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != createAttempts {
		t.Errorf("expected %d attempts, got %d", createAttempts, got)
	}
}

// When the caller supplied the code (it's already on the user's screen),
// Create must NOT silently switch to a fresh one — the receiver would be
// typing a code whose room is no longer used. The 503 surfaces.
func TestClient_Create_CallerCodeBusySurfaces(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"room full"}`))
	}))
	t.Cleanup(ts.Close)

	_, err := New(ts.URL, "test").Create(context.Background(), "abc-defg-jkm")
	if !errors.Is(err, fserrors.ErrServerBusy) {
		t.Fatalf("expected ErrServerBusy, got %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("caller-supplied code must not be retried, got %d attempts", got)
	}
}

// A server that refuses this client as too old (426) surfaces E060, not E099.
func TestClient_TooOldMapsToFserror(t *testing.T) {
	s := server.New(server.Config{MinClientVersion: "999.0.0"})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	_, err := New(ts.URL, "1.0.0").Create(context.Background(), "")
	if !errors.Is(err, fserrors.ErrClientTooOld) {
		t.Errorf("expected ErrClientTooOld, got %v", err)
	}
}

// A new client talking to an old slot-based server gets a 400 "missing or
// malformed slot"; it must surface as a clean version mismatch (E064).
func TestClient_OldServerMapsToServerTooOld(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"missing or malformed slot"}`))
	}))
	t.Cleanup(ts.Close)
	_, err := New(ts.URL, "test").Create(context.Background(), "")
	if !errors.Is(err, fserrors.ErrServerTooOld) {
		t.Errorf("expected ErrServerTooOld, got %v", err)
	}
}

// An old slot-based server has no new /join handler and returns an ordinary
// 404 without the protocol response header; a receiver must see E064, not E002.
func TestClient_OldServerJoinMapsToServerTooOld(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"code not found"}`))
	}))
	t.Cleanup(ts.Close)
	_, err := New(ts.URL, "test").JoinRoom(context.Background(), "abc-defg-jkm")
	if !errors.Is(err, fserrors.ErrServerTooOld) {
		t.Errorf("expected ErrServerTooOld, got %v", err)
	}
}

func TestClient_JoinNonexistent_MapsToFserror(t *testing.T) {
	url, _ := setupServer(t)
	c := New(url, "test")
	_, err := c.JoinRoom(context.Background(), "aaa-bbbb-ccc")
	if !errors.Is(err, fserrors.ErrCodeNotFound) {
		t.Errorf("expected ErrCodeNotFound, got %v", err)
	}
}

// A second receiver pairing an already-paired candidate surfaces
// fserrors.ErrCodeAlreadyClaimed (catalog E003), not a raw HTTP 409.
func TestClient_DoubleJoin_MapsToCodeAlreadyClaimed(t *testing.T) {
	url, _ := setupServer(t)
	sender := New(url, "test")
	receiver1 := New(url, "test")
	receiver2 := New(url, "test")
	ctx := context.Background()

	created, err := sender.Create(ctx, "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := receiver1.Pair(ctx, created.SessionID); err != nil {
		t.Fatalf("Pair (first receiver): %v", err)
	}
	_, err = receiver2.Pair(ctx, created.SessionID)
	if !errors.Is(err, fserrors.ErrCodeAlreadyClaimed) {
		t.Errorf("expected ErrCodeAlreadyClaimed for late receiver, got %v", err)
	}
}

func TestClient_WaitPairs(t *testing.T) {
	url, _ := setupServer(t)
	sender := New(url, "test")
	receiver := New(url, "test")
	ctx := context.Background()

	created, err := sender.Create(ctx, "")
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	var waitResp string
	var waitErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		r, err := sender.Wait(ctx, created.SessionID, created.RoleToken)
		waitErr = err
		if r != nil {
			waitResp = r.PeerIceCredentials.Ufrag
		}
	}()

	time.Sleep(50 * time.Millisecond) // ensure wait is parked
	if _, err := receiver.Pair(ctx, created.SessionID); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if waitErr != nil {
		t.Errorf("wait error: %v", waitErr)
	}
	if waitResp == "" {
		t.Error("expected the receiver's ICE credentials after pair")
	}
}

func TestClient_WaitTimesOut(t *testing.T) {
	url, _ := setupServer(t)
	c := New(url, "test")
	created, _ := c.Create(context.Background(), "")
	resp, err := c.Wait(context.Background(), created.SessionID, created.RoleToken)
	if err != nil {
		t.Errorf("wait timeout should be (nil, nil), got err: %v", err)
	}
	if resp != nil {
		t.Errorf("wait timeout should be (nil, nil), got resp: %+v", resp)
	}
}

func TestClient_Delete(t *testing.T) {
	url, _ := setupServer(t)
	c := New(url, "test")
	ctx := context.Background()

	created, _ := c.Create(ctx, "")
	if err := c.Delete(ctx, created.SessionID, created.RoleToken); err != nil {
		t.Errorf("Delete: %v", err)
	}
}

// Delete without the session's role token must be rejected, so a third
// party who learns a session ID can't tear down someone else's session.
func TestClient_Delete_RejectsWrongToken(t *testing.T) {
	url, _ := setupServer(t)
	c := New(url, "test")
	ctx := context.Background()

	created, _ := c.Create(ctx, "")
	if err := c.Delete(ctx, created.SessionID, "not-the-token"); err == nil {
		t.Error("Delete with a bogus role token should fail")
	}
}

func TestClient_UnreachableServer_MapsToFserror(t *testing.T) {
	c := New("http://127.0.0.1:1", "test") // intentionally bogus port
	_, err := c.RelayStatus(context.Background(), "sess", "")
	if !errors.Is(err, fserrors.ErrServerUnreachable) {
		t.Errorf("expected ErrServerUnreachable, got %v", err)
	}
}

func TestClient_ServerPassword_HappyPath(t *testing.T) {
	s := server.New(server.Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          2 * time.Second,
		LongPollTimeout:      500 * time.Millisecond,
		MaxSessionsPerIP:     10,
		MaxNewSessionsPerMin: 100,
		ServerPassword:       "swordfish",
	})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)

	c := New(ts.URL, "test").WithPassword("swordfish")
	if _, err := c.Create(context.Background(), ""); err != nil {
		t.Fatalf("Create with correct password: %v", err)
	}
}

func TestClient_ServerPassword_MissingOrWrong(t *testing.T) {
	s := server.New(server.Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          2 * time.Second,
		LongPollTimeout:      500 * time.Millisecond,
		MaxSessionsPerIP:     10,
		MaxNewSessionsPerMin: 100,
		ServerPassword:       "swordfish",
	})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)

	for _, tc := range []struct {
		name string
		pw   string
	}{
		{"no password", ""},
		{"wrong password", "guess"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := New(ts.URL, "test")
			if tc.pw != "" {
				c = c.WithPassword(tc.pw)
			}
			_, err := c.Create(context.Background(), "")
			if !errors.Is(err, fserrors.ErrServerAuthRequired) {
				t.Errorf("got %v, want ErrServerAuthRequired", err)
			}
		})
	}
}

func TestClient_TimeoutMapsToServerUnreachable(t *testing.T) {
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(hang.Close)

	c := New(hang.URL, "test")
	c.hc.Timeout = 50 * time.Millisecond

	_, err := c.RelayStatus(context.Background(), "sess", "")
	if !errors.Is(err, fserrors.ErrServerUnreachable) {
		t.Errorf("expected ErrServerUnreachable, got %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = c.RelayStatus(ctx, "sess", "")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled ctx should yield context.Canceled, got %v", err)
	}
}

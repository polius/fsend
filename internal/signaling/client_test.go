package signaling

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"github.com/polius/fsend/internal/protocol"
	"github.com/polius/fsend/internal/server"
	"github.com/polius/fsend/internal/wire"
)

func setupServer(t *testing.T) (string, *server.Server) {
	t.Helper()
	s := server.New(server.Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          2 * time.Second,
		PairedTTL:            5 * time.Second,
		LongPollTimeout:      100 * time.Millisecond,
		MaxSessionsPerIP:     10,
		MaxNewSessionsPerMin: 100,
	})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts.URL, s
}

func TestClient_CreateJoinWaitConfirmRoundtrip(t *testing.T) {
	url, _ := setupServer(t)
	sender := New(url, "test")
	receiver := New(url, "test")
	ctx := context.Background()

	created, err := sender.Create(ctx, "", 0)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.Code == "" || created.SessionID == "" || created.SenderToken == "" {
		t.Fatal("missing fields in CreateResult")
	}
	if len(created.Code) != code.Length16 || code.Validate(created.Code) != nil {
		t.Fatalf("generated code %q is not canonical 16-char", created.Code)
	}
	waiting, err := sender.Wait(ctx, created.SessionID, created.SenderToken, created.Identity)
	if err != nil {
		t.Fatalf("Wait waiting: %v", err)
	}
	if waiting.State != "waiting" {
		t.Fatalf("wait state = %q, want waiting", waiting.State)
	}

	joined, err := receiver.Join(ctx, created.Code)
	if err != nil {
		t.Fatalf("Join: %v", err)
	}
	if joined.SessionID != created.SessionID {
		t.Errorf("session id mismatch: %q vs %q", joined.SessionID, created.SessionID)
	}
	if joined.ReceiverToken == "" || joined.PeerICE.Ufrag == "" || joined.LocalICE.Ufrag == "" {
		t.Fatal("missing receiver token or ICE credentials")
	}
	if joined.PeerICE != created.LocalICE {
		t.Errorf("receiver peer ICE = %+v, want sender's %+v", joined.PeerICE, created.LocalICE)
	}

	paired, err := sender.Wait(ctx, created.SessionID, created.SenderToken, created.Identity)
	if err != nil {
		t.Fatalf("Wait paired: %v", err)
	}
	if paired.State != "paired" || paired.Epoch != 1 || paired.ReceiverBlob == nil {
		t.Fatalf("wait paired = %+v", paired)
	}
	if paired.PeerICE != joined.LocalICE {
		t.Errorf("sender peer ICE = %+v, want receiver's %+v", paired.PeerICE, joined.LocalICE)
	}

	if err := sender.Confirm(ctx, created.SessionID, created.SenderToken, paired.Epoch); err != nil {
		t.Fatalf("Confirm: %v", err)
	}
	if err := sender.Delete(ctx, created.SessionID, created.SenderToken); err != nil {
		t.Fatalf("Delete: %v", err)
	}
}

func TestClient_Create32Length(t *testing.T) {
	url, _ := setupServer(t)
	created, err := New(url, "test").Create(context.Background(), "", code.Length32)
	if err != nil {
		t.Fatalf("Create 32: %v", err)
	}
	if len(created.Code) != code.Length32 {
		t.Fatalf("generated code length = %d, want 32", len(created.Code))
	}
	if _, err := New(url, "test").Create(context.Background(), "", 10); !errors.Is(err, code.ErrInvalidLength) {
		t.Fatalf("Create length 10 = %v, want ErrInvalidLength", err)
	}
}

// The raw code must never cross the wire to the pairing server.
func TestClient_RawCodeNeverSentToServer(t *testing.T) {
	s := server.New(server.Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          2 * time.Second,
		PairedTTL:            5 * time.Second,
		LongPollTimeout:      100 * time.Millisecond,
		MaxSessionsPerIP:     10,
		MaxNewSessionsPerMin: 100,
	})
	inner := s.Handler()
	var mu sync.Mutex
	var requests []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var hdrs strings.Builder
		_ = r.Header.Write(&hdrs)
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.String()+"\n"+hdrs.String()+"\n"+string(body))
		mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)

	const theCode = "7K3M9Q2X4V8BR5TZ"
	ctx := context.Background()
	sender := New(ts.URL, "test")
	receiver := New(ts.URL, "test")
	created, err := sender.Create(ctx, theCode, 0)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := receiver.Join(ctx, theCode); err != nil {
		t.Fatalf("Join: %v", err)
	}
	paired, err := sender.Wait(ctx, created.SessionID, created.SenderToken, created.Identity)
	if err != nil || paired.State != "paired" {
		t.Fatalf("Wait: %+v, %v", paired, err)
	}
	if err := sender.Delete(ctx, created.SessionID, created.SenderToken); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) < 4 {
		t.Fatalf("captured only %d requests", len(requests))
	}
	for _, req := range requests {
		if strings.Contains(req, theCode) {
			t.Fatalf("raw code leaked to the server:\n%s", req)
		}
		if strings.Contains(req, "7K3M-9Q2X-4V8B-R5TZ") {
			t.Fatalf("formatted code leaked to the server:\n%s", req)
		}
	}
}

func TestClient_Create_RetriesFreshCodeOn409(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(server.ProtocolHeader, strconv.Itoa(int(wire.ProtocolVersion)))
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusConflict)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"session_id":"01ARZ3NDEKTSV4RRFFQ69G5FAV","sender_token":"` + strings.Repeat("a", 64) + `","ttl_seconds":60}`))
	}))
	t.Cleanup(ts.Close)

	created, err := New(ts.URL, "test").Create(context.Background(), "", 0)
	if err != nil {
		t.Fatalf("Create should have retried past the 409: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Errorf("expected 2 Create attempts, got %d", got)
	}
	if len(created.Code) != code.Length16 || code.Validate(created.Code) != nil {
		t.Errorf("result must carry a usable code, got %q", created.Code)
	}
}

func TestClient_Create_GivesUpAfterBoundedRetries(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(server.ProtocolHeader, strconv.Itoa(int(wire.ProtocolVersion)))
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusConflict)
	}))
	t.Cleanup(ts.Close)

	_, err := New(ts.URL, "test").Create(context.Background(), "", 0)
	if !errors.Is(err, fserrors.ErrCodeAlreadyClaimed) {
		t.Fatalf("expected ErrCodeAlreadyClaimed after exhausting retries, got %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != createAttempts {
		t.Errorf("expected %d attempts, got %d", createAttempts, got)
	}
}

func TestClient_Create_CallerCodeConflictSurfaces(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(server.ProtocolHeader, strconv.Itoa(int(wire.ProtocolVersion)))
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusConflict)
	}))
	t.Cleanup(ts.Close)

	_, err := New(ts.URL, "test").Create(context.Background(), "7K3M9Q2X4V8BR5TZ", 0)
	if !errors.Is(err, fserrors.ErrCodeAlreadyClaimed) {
		t.Fatalf("expected ErrCodeAlreadyClaimed, got %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("caller-supplied code must not be retried, got %d attempts", got)
	}
}

func TestClient_RejectsOldCodeFormat(t *testing.T) {
	url, _ := setupServer(t)
	_, err := New(url, "test").Join(context.Background(), "abc-defg-jkm")
	if !errors.Is(err, fserrors.ErrInvalidCodeFormat) {
		t.Fatalf("old code format = %v, want ErrInvalidCodeFormat", err)
	}
}

func TestClient_TooOldMapsToFserror(t *testing.T) {
	s := server.New(server.Config{MinClientVersion: "999.0.0"})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	_, err := New(ts.URL, "1.0.0").Create(context.Background(), "", 0)
	if !errors.Is(err, fserrors.ErrClientTooOld) {
		t.Errorf("expected ErrClientTooOld, got %v", err)
	}
}

func TestClient_JoinNonexistent_MapsToFserror(t *testing.T) {
	url, _ := setupServer(t)
	_, err := New(url, "test").Join(context.Background(), "7K3M9Q2X4V8BR5TZ")
	if !errors.Is(err, fserrors.ErrCodeNotFound) {
		t.Errorf("expected ErrCodeNotFound, got %v", err)
	}
}

func TestClient_SecondReceiverGetsNotFound(t *testing.T) {
	url, _ := setupServer(t)
	sender := New(url, "test")
	receiver1 := New(url, "test")
	receiver2 := New(url, "test")
	ctx := context.Background()

	created, err := sender.Create(ctx, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := receiver1.Join(ctx, created.Code); err != nil {
		t.Fatalf("first Join: %v", err)
	}
	if _, err := receiver2.Join(ctx, created.Code); !errors.Is(err, fserrors.ErrCodeNotFound) {
		t.Errorf("second Join = %v, want ErrCodeNotFound (paired epoch hides challenge)", err)
	}
}

func TestClient_WaitTimeoutReturnsWaiting(t *testing.T) {
	url, _ := setupServer(t)
	c := New(url, "test")
	created, err := c.Create(context.Background(), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Wait(context.Background(), created.SessionID, created.SenderToken, created.Identity)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if resp.State != "waiting" {
		t.Fatalf("state = %q, want waiting", resp.State)
	}
}

func TestClient_DeleteRejectsWrongToken(t *testing.T) {
	url, _ := setupServer(t)
	ctx := context.Background()
	created, _ := New(url, "test").Create(ctx, "", 0)
	if err := New(url, "test").Delete(ctx, created.SessionID, "not-the-token"); err == nil {
		t.Error("Delete with a bogus role token should fail")
	}
}

func TestClient_ServerPassword(t *testing.T) {
	s := server.New(server.Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          2 * time.Second,
		LongPollTimeout:      100 * time.Millisecond,
		MaxSessionsPerIP:     10,
		MaxNewSessionsPerMin: 100,
		ServerPassword:       "swordfish",
	})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)

	if _, err := New(ts.URL, "test").WithPassword("swordfish").Create(context.Background(), "", 0); err != nil {
		t.Fatalf("Create with correct password: %v", err)
	}
	for _, pw := range []string{"", "guess"} {
		c := New(ts.URL, "test")
		if pw != "" {
			c = c.WithPassword(pw)
		}
		if _, err := c.Create(context.Background(), "", 0); !errors.Is(err, fserrors.ErrServerAuthRequired) {
			t.Errorf("password %q: got %v, want ErrServerAuthRequired", pw, err)
		}
	}
}

func TestClient_OldServerMapsToErrServerTooOld(t *testing.T) {
	// An old server never sends X-Fsend-Protocol.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"code not found"}`))
	}))
	t.Cleanup(ts.Close)
	_, err := New(ts.URL, "test").Join(context.Background(), "7K3M9Q2X4V8BR5TZ")
	if !errors.Is(err, fserrors.ErrServerTooOld) {
		t.Fatalf("old server Join = %v, want ErrServerTooOld", err)
	}
}

func TestClient_UnreachableAndTimeoutErrors(t *testing.T) {
	c := New("http://127.0.0.1:1", "test")
	_, err := c.RelayStatus(context.Background(), "sess", "")
	if !errors.Is(err, fserrors.ErrServerUnreachable) {
		t.Errorf("expected ErrServerUnreachable, got %v", err)
	}
	var ne *NetError
	if !errors.As(err, &ne) || ne.Reason != "connection refused" {
		t.Errorf("reason = %v, want connection refused", err)
	}

	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(hang.Close)
	c2 := New(hang.URL, "test")
	c2.hc.Timeout = 50 * time.Millisecond
	_, err = c2.RelayStatus(context.Background(), "sess", "")
	if !errors.Is(err, fserrors.ErrServerUnreachable) {
		t.Errorf("expected ErrServerUnreachable, got %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.RelayStatus(ctx, "sess", ""); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled ctx should yield context.Canceled, got %v", err)
	}

	ts := httptest.NewTLSServer(http.NotFoundHandler())
	defer ts.Close()
	if _, err := New(ts.URL, "test").Join(context.Background(), "7K3M9Q2X4V8BR5TZ"); !errors.Is(err, fserrors.ErrServerCertUntrusted) {
		t.Fatalf("got %v, want ErrServerCertUntrusted", err)
	}
}

func TestProtocolHeaderIsV5(t *testing.T) {
	var got string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get(server.ProtocolHeader)
		w.Header().Set(server.ProtocolHeader, strconv.Itoa(int(wire.ProtocolVersion)))
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(ts.Close)
	_, _ = New(ts.URL, "test").Join(context.Background(), "7K3M9Q2X4V8BR5TZ")
	if got != strconv.Itoa(int(wire.ProtocolVersion)) || got != "5" {
		t.Fatalf("X-Fsend-Protocol = %q, want 5", got)
	}
}

func TestStatusToFsendErr_UsesServerCode(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"server_password", 401, `{"error":"server password required","code":"server_password_required"}`, fserrors.ErrServerAuthRequired},
		{"invalid_role_token", 401, `{"error":"missing or invalid role token","code":"invalid_role_token"}`, fserrors.ErrSessionConflict},
		{"not_joinable", 409, `{"error":"session is not joinable","code":"not_joinable"}`, fserrors.ErrSessionConflict},
		{"not_confirmable", 409, `{"error":"session is not confirmable at this epoch","code":"not_confirmable"}`, fserrors.ErrSessionConflict},
		{"slot_taken", 409, `{"error":"slot already in use","code":"slot_taken"}`, fserrors.ErrCodeAlreadyClaimed},
		{"session_not_found", 404, `{"error":"session not found","code":"session_not_found"}`, fserrors.ErrSessionExpired},
		{"code_not_found", 404, `{"error":"code not found","code":"code_not_found"}`, fserrors.ErrCodeNotFound},
		{"body_too_large", 413, `{"error":"signal body too large","code":"body_too_large"}`, fserrors.ErrProtocolError},
		{"invalid_signature", 403, `{"error":"invalid signature","code":"invalid_signature"}`, fserrors.ErrPeerAuthFailed},
		{"legacy_401_fallback", 401, `{"error":"server password required"}`, fserrors.ErrServerAuthRequired},
		{"legacy_409_fallback", 409, `{"error":"slot already in use"}`, fserrors.ErrCodeAlreadyClaimed},
		{"proxy_502", 502, `<html>bad gateway</html>`, fserrors.ErrServerUnreachable},
		{"bad_request", 400, `{"error":"malformed"`, fserrors.ErrProtocolError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}
			err := statusToFsendErr(resp)
			if !errors.Is(err, tc.want) {
				t.Fatalf("status %d body %q -> %v, want %v", tc.status, tc.body, err, tc.want)
			}
		})
	}
}

func TestClient_StrippedProtocolHeaderStillWorks(t *testing.T) {
	// A proxy may strip response headers. Current server successes and
	// coded errors must still work unchanged.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/session":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"session_id":"01ARZ3NDEKTSV4RRFFQ69G5FAV","sender_token":"` + strings.Repeat("a", 64) + `","ttl_seconds":60}`))
		case "/v1/session/join/challenge":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"code not found","code":"code_not_found"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	c := New(ts.URL, "test")
	if _, err := c.Create(context.Background(), "", 0); err != nil {
		t.Fatalf("Create with stripped response header: %v", err)
	}
	if _, err := c.Join(context.Background(), "7K3M9Q2X4V8BR5TZ"); !errors.Is(err, fserrors.ErrCodeNotFound) {
		t.Fatalf("Join coded error with stripped header = %v, want ErrCodeNotFound", err)
	}
}

func TestClient_ProxyErrorWithoutProtocolHeaderIsNotOldServer(t *testing.T) {
	cases := []struct {
		status int
		ctype  string
		body   string
		want   error
	}{
		{http.StatusBadGateway, "text/plain", "bad gateway", fserrors.ErrServerUnreachable},
		{http.StatusNotFound, "text/html", "<html>not found</html>", fserrors.ErrServerUnreachable},
		{http.StatusUnauthorized, "text/html", "<html>proxy auth</html>", fserrors.ErrServerUnreachable},
		{http.StatusTooManyRequests, "text/html", "<html>slow down</html>", fserrors.ErrRateLimited},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("status_%d", tc.status), func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.ctype)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(ts.Close)
			_, err := New(ts.URL, "test").Join(context.Background(), "7K3M9Q2X4V8BR5TZ")
			if errors.Is(err, fserrors.ErrServerTooOld) {
				t.Fatalf("proxy error misclassified as old server: %v", err)
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("proxy error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestClient_OldServerDetection(t *testing.T) {
	t.Run("plain mux 404", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.NotFound(w, nil)
		}))
		t.Cleanup(ts.Close)
		_, err := New(ts.URL, "test").Join(context.Background(), "7K3M9Q2X4V8BR5TZ")
		if !errors.Is(err, fserrors.ErrServerTooOld) {
			t.Fatalf("old server plain 404 = %v, want ErrServerTooOld", err)
		}
	})
	t.Run("json error", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"missing or malformed slot"}`))
		}))
		t.Cleanup(ts.Close)
		_, err := New(ts.URL, "test").Create(context.Background(), "", 0)
		if !errors.Is(err, fserrors.ErrServerTooOld) {
			t.Fatalf("old server JSON error = %v, want ErrServerTooOld", err)
		}
	})
}

func TestClient_DecodesLargeSignalPullResponse(t *testing.T) {
	big := strings.Repeat("x", 1<<20) // pushes the JSON past the old 1 MiB decode cap
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(server.ProtocolHeader, "5")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(server.SignalPullResponse{Envelopes: []server.SignalEnvelope{{
			Slot: strings.Repeat("a", 64), SessionID: "01ARZ3NDEKTSV4RRFFQ69G5FAV",
			Epoch: 1, Role: "receiver", Seq: 1, Kind: "candidate", Body: big,
		}}})
	}))
	t.Cleanup(ts.Close)
	envs, err := New(ts.URL, "test").PullSignals(context.Background(), "01ARZ3NDEKTSV4RRFFQ69G5FAV", "tok", 0)
	if err != nil {
		t.Fatalf("PullSignals large response: %v", err)
	}
	if len(envs) != 1 || envs[0].Body != big {
		t.Fatalf("PullSignals returned %d envelopes, body len %d", len(envs), len(envs[0].Body))
	}
}

func TestClient_RejectsOversizedServerSessionID(t *testing.T) {
	bigID := strings.Repeat("A", protocol.MaxFieldBytes+100)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(server.ProtocolHeader, strconv.Itoa(int(wire.ProtocolVersion)))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(server.CreateSessionResponse{
			SessionID:   bigID,
			SenderToken: strings.Repeat("a", 64),
			TTLSeconds:  60,
		})
	}))
	t.Cleanup(ts.Close)
	_, err := New(ts.URL, "test").Create(context.Background(), "", 0)
	if !errors.Is(err, fserrors.ErrProtocolError) {
		t.Fatalf("Create with oversized server session_id = %v, want ErrProtocolError", err)
	}
}

func TestClient_WaitRejectsHugeSessionIDBeforeSigningInput(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("Wait should reject the malformed session_id before making a request")
		w.Header().Set(server.ProtocolHeader, strconv.Itoa(int(wire.ProtocolVersion)))
	}))
	t.Cleanup(ts.Close)
	id, err := code.Derive("7K3M9Q2X4V8BR5TZ")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(ts.URL, "test").Wait(context.Background(), strings.Repeat("A", protocol.MaxFieldBytes+1), strings.Repeat("a", 64), id); !errors.Is(err, fserrors.ErrProtocolError) {
		t.Fatalf("Wait with huge session id = %v, want ErrProtocolError", err)
	}
}

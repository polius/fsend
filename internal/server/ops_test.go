package server

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/polius/fsend/internal/protocol"
	"github.com/polius/fsend/internal/wire"
)

// Logs carry route pattern and status only; never IP, slot, token, body,
// signature, or Authorization.
func TestAccessLog_NoSecrets(t *testing.T) {
	for _, level := range []slog.Level{slog.LevelInfo, slog.LevelDebug} {
		var buf bytes.Buffer
		s := New(Config{
			LongPollTimeout: 50 * time.Millisecond,
			Logger:          slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: level})),
		})
		srv := httptest.NewServer(s.Handler())
		created := createSessionKey(t, srv.URL, testKey)
		joined := joinSessionKey(t, srv.URL, testKey, created)
		bad := postJSON(t, srv.URL+"/v1/session", CreateSessionRequest{})
		bad.Body.Close()
		srv.Close()

		out := buf.String()
		if !strings.Contains(out, "/v1/session") {
			t.Errorf("level %v: route pattern missing from log:\n%s", level, out)
		}
		secrets := []string{
			"7K3M9Q2X4V8BR5TZ", testSlot, created.SessionID, created.SenderToken, joined.ReceiverToken,
			"127.0.0.1", "Authorization", "Bearer", "sender-password",
			protocol.EncodeBlob([]byte(testSenderSignaling)),
			protocol.EncodeBlob([]byte(testReceiverSignaling)),
		}
		for _, secret := range secrets {
			if secret != "" && strings.Contains(out, secret) {
				t.Errorf("level %v: log leaked %q:\n%s", level, secret, out)
			}
		}
	}
}

// createRequest helper for gate tests; keep separate keys cheap.
func TestClientGate(t *testing.T) {
	s := New(Config{MinClientVersion: "1.5.0"})
	h := s.Handler()
	current := strconv.Itoa(int(wire.MinProtocolVersion))
	for i, tc := range []struct {
		proto, ua string
		want      int
	}{
		{"", "fsend/1.6.0", 426},
		{"2", "fsend/1.6.0", 426},
		{"x", "fsend/1.6.0", 426},
		{"3", "fsend/1.4.9", 426},
		{current, "fsend/1.5.0", 200},
		{current, "fsend/dev", 200},
		{current, "fsend/2.0.0", 200},
	} {
		priv := newTestKey(t)
		body := mustJSON(t, createRequest(t, priv, testSenderSignaling))
		req := httptest.NewRequest(http.MethodPost, "/v1/session", bytes.NewReader(body))
		if tc.proto != "" {
			req.Header.Set(ProtocolHeader, tc.proto)
		}
		req.Header.Set("User-Agent", tc.ua)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("case %d proto=%q ua=%q: status %d, want %d", i, tc.proto, tc.ua, rec.Code, tc.want)
		}
	}
}

func TestWait_RequiresSenderToken(t *testing.T) {
	srv := newTestServer(t)
	created := createSession(t, srv.URL, testSlot)
	joined := joinSessionKey(t, srv.URL, testKey, created)
	for _, tc := range []struct {
		name, tok string
		want      int
	}{
		{"none", "", 401},
		{"receiver", joined.ReceiverToken, 403},
		{"bogus", "AAAA", 401},
		{"sender", created.SenderToken, 200},
	} {
		resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/wait", WaitRequest{}, tc.tok)
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("%s token: status %d, want %d", tc.name, resp.StatusCode, tc.want)
		}
	}
}

func TestWait_ExpiryIs404(t *testing.T) {
	s := New(Config{LongPollTimeout: 5 * time.Second, UnpairedTTL: time.Millisecond})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	created := createSession(t, srv.URL, testSlot)
	done := make(chan int, 1)
	go func() {
		resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/wait", WaitRequest{}, created.SenderToken)
		resp.Body.Close()
		done <- resp.StatusCode
	}()
	time.Sleep(50 * time.Millisecond)
	s.evict(time.Now())
	if got := <-done; got != http.StatusNotFound {
		t.Errorf("status %d, want 404", got)
	}
}

func TestRateLimit_V6SiteBudget(t *testing.T) {
	const limit = 2
	s := New(Config{MaxNewSessionsPerMin: limit})
	h := s.Handler()
	ok := 0
	for i := range 20 {
		remote := fmt.Sprintf("[2001:db8:abcd:%x::1]:443", i+1)
		if postCreateDirect(t, h, remote, newTestKey(t)) == http.StatusOK {
			ok++
		}
	}
	if ok != limit*v6SiteFactor {
		t.Errorf("ok = %d, want %d", ok, limit*v6SiteFactor)
	}
	if got := postCreateDirect(t, h, "[2001:db8:ffff::1]:443", newTestKey(t)); got != http.StatusOK {
		t.Errorf("other /48: status %d, want 200", got)
	}
}

func TestRelayPublicAddr(t *testing.T) {
	s := New(Config{RelayPublicAddr: "relay.example.com:3478"})
	s.WithRelay(&fakeRelay{}, 9999)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	if got := createSessionKey(t, ts.URL, testKey).RelayAddr; got != "relay.example.com:3478" {
		t.Errorf("relay_addr = %q, want configured public address", got)
	}
}

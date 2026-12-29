package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/polius/fsend/internal/relay"
)

// newRelayWSServer wires a real relay (for its WebSocket side) into a
// signaling server and returns a paired session's two role tokens.
func newRelayWSServer(t *testing.T, password string) (ts *httptest.Server, sessionID, senderTok, receiverTok string) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := New(Config{Logger: logger, ServerPassword: password})
	s.WithRelay(relay.NewServer(nil, relay.ServerConfig{Logger: logger}), 4433)
	ts = httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	if password != "" {
		return ts, "", "", ""
	}
	cr := createSession(t, ts.URL, testSlot)
	jresp := postJSON(t, ts.URL+"/v1/session/"+testSlot+"/join", JoinSessionRequest{})
	defer jresp.Body.Close()
	var jr JoinSessionResponse
	if err := json.NewDecoder(jresp.Body).Decode(&jr); err != nil {
		t.Fatal(err)
	}
	return ts, cr.SessionID, cr.RoleToken, jr.RoleToken
}

func TestRelayAllocate_AdvertisesTCPFallback(t *testing.T) {
	ts, sid, stok, _ := newRelayWSServer(t, "")
	status, body := postRelayAllocate(t, ts.URL, sid, stok)
	if status != http.StatusOK || !body.TCPFallback {
		t.Fatalf("allocate: status %d, tcp_fallback %v; want 200, true", status, body.TCPFallback)
	}
	if body.WSTicket == "" {
		t.Error("allocate with a WebSocket relay did not mint a ws_ticket")
	}

	// A relay without a WebSocket side (an old allocator) doesn't advertise it.
	s := New(metricsConfig())
	s.WithRelay(&fakeRelay{tok: relay.Token{1}}, 443)
	ts2 := httptest.NewServer(s.Handler())
	defer ts2.Close()
	cr := createSession(t, ts2.URL, testSlot)
	if _, body := postRelayAllocate(t, ts2.URL, cr.SessionID, cr.RoleToken); body.TCPFallback || body.WSTicket != "" {
		t.Errorf("relay without a WebSocket side advertised tcp_fallback=%v ws_ticket=%q", body.TCPFallback, body.WSTicket)
	}
}

func TestRelayWS_Auth(t *testing.T) {
	ts, sid, stok, rtok := newRelayWSServer(t, "")
	var tok relay.Token
	dial := func(roleToken string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		h := http.Header{}
		h.Set("Authorization", "Bearer "+roleToken)
		c, err := relay.DialWS(ctx, ts.URL+"/v1/relay/ws?session_id="+sid, h, tok, relay.PeerIDFor(roleToken))
		if err == nil {
			_ = c.Close()
		}
		return err
	}
	var se *relay.HTTPStatusError
	if err := dial(stok); !errors.As(err, &se) || se.Code != http.StatusNotFound {
		t.Fatalf("before allocate: %v, want HTTP 404", err)
	}
	_, body := postRelayAllocate(t, ts.URL, sid, stok)
	tok, _ = relay.ParseToken(body.SessionToken)
	if err := dial("bogus"); !errors.As(err, &se) || se.Code != http.StatusUnauthorized {
		t.Fatalf("bad role token: %v, want HTTP 401", err)
	}
	if err := dial(rtok); err != nil {
		t.Fatalf("authorized peer: %v", err)
	}
}

// A relay link outlives http.Server's ReadTimeout (15 s in `fsend server`):
// the deadline set before the hijack must not cut a long transfer.
func TestRelayWS_OutlivesReadTimeout(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := New(Config{Logger: logger})
	s.WithRelay(relay.NewServer(nil, relay.ServerConfig{Logger: logger}), 4433)
	ts := httptest.NewUnstartedServer(s.Handler())
	ts.Config.ReadTimeout = 200 * time.Millisecond
	ts.Start()
	defer ts.Close()

	cr := createSession(t, ts.URL, testSlot)
	jresp := postJSON(t, ts.URL+"/v1/session/"+testSlot+"/join", JoinSessionRequest{})
	var jr JoinSessionResponse
	_ = json.NewDecoder(jresp.Body).Decode(&jr)
	jresp.Body.Close()
	_, body := postRelayAllocate(t, ts.URL, cr.SessionID, cr.RoleToken)
	tok, _ := relay.ParseToken(body.SessionToken)

	dial := func(roleToken string) *relay.Conn {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		h := http.Header{}
		h.Set("Authorization", "Bearer "+roleToken)
		c, err := relay.DialWS(ctx, ts.URL+"/v1/relay/ws?session_id="+cr.SessionID, h, tok, relay.PeerIDFor(roleToken))
		if err != nil {
			t.Fatalf("DialWS: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	a, b := dial(cr.RoleToken), dial(jr.RoleToken)
	time.Sleep(600 * time.Millisecond) // three ReadTimeouts of silence
	if _, err := a.WriteTo([]byte("still here"), nil); err != nil {
		t.Fatal(err)
	}
	_ = b.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 64)
	n, _, err := b.ReadFrom(buf)
	if err != nil || string(buf[:n]) != "still here" {
		t.Fatalf("after idle: %q, %v", buf[:n], err)
	}
}

func TestRelayWS_ProbeNamesRelayAddr(t *testing.T) {
	ts, _, _, _ := newRelayWSServer(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	h, err := relay.ProbeWS(ctx, ts.URL+"/v1/relay/ws", nil)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if got := h.Get(RelayAddrHeader); got != "127.0.0.1:4433" {
		t.Errorf("%s = %q, want 127.0.0.1:4433", RelayAddrHeader, got)
	}
}

func TestWSTicketSingleUseAndExpiry(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	var sess session
	ticket, err := sess.mintWSTicket(now)
	if err != nil {
		t.Fatal(err)
	}
	if len(ticket) != wsTicketBytes*2 {
		t.Fatalf("ticket length = %d", len(ticket))
	}
	if !sess.consumeWSTicket(ticket, now.Add(time.Second)) {
		t.Fatal("fresh ticket was not accepted")
	}
	if sess.consumeWSTicket(ticket, now.Add(time.Second)) {
		t.Fatal("ticket was accepted twice")
	}
	expired, err := sess.mintWSTicket(now)
	if err != nil {
		t.Fatal(err)
	}
	if sess.consumeWSTicket(expired, now.Add(wsTicketTTL+time.Second)) {
		t.Fatal("expired ticket was accepted")
	}
}

func TestRelayWS_TicketAuth(t *testing.T) {
	const serverPw = "s3cret-server-password"
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := New(Config{Logger: logger, ServerPassword: serverPw})
	s.WithRelay(relay.NewServer(nil, relay.ServerConfig{Logger: logger}), 4433)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	req, err := http.NewRequest(http.MethodPost, ts.URL+"/v1/session",
		bytes.NewReader(mustJSON(t, CreateSessionRequest{ClientVersion: "test", Slot: testSlot})))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	setClientHeaders(req)
	req.Header.Set(AuthHeader, serverPw)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create with server password: status %d", resp.StatusCode)
	}
	var cr CreateSessionResponse
	if err := json.NewDecoder(resp.Body).Decode(&cr); err != nil {
		t.Fatal(err)
	}

	allocReq, err := http.NewRequest(http.MethodPost, ts.URL+"/v1/relay/allocate",
		bytes.NewReader(mustJSON(t, RelayAllocateRequest{SessionID: cr.SessionID})))
	if err != nil {
		t.Fatal(err)
	}
	allocReq.Header.Set("Content-Type", "application/json")
	allocReq.Header.Set("Authorization", "Bearer "+cr.RoleToken)
	allocReq.Header.Set(AuthHeader, serverPw)
	allocResp, err := http.DefaultClient.Do(allocReq)
	if err != nil {
		t.Fatal(err)
	}
	defer allocResp.Body.Close()
	if allocResp.StatusCode != http.StatusOK {
		t.Fatalf("allocate: status %d", allocResp.StatusCode)
	}
	var alloc RelayAllocateResponse
	if err := json.NewDecoder(allocResp.Body).Decode(&alloc); err != nil {
		t.Fatal(err)
	}
	if alloc.WSTicket == "" {
		t.Fatal("allocate did not mint a WebSocket ticket")
	}
	tok, err := relay.ParseToken(alloc.SessionToken)
	if err != nil {
		t.Fatal(err)
	}
	wsURL := ts.URL + "/v1/relay/ws?session_id=" + cr.SessionID
	subprotos := []string{relay.WSSubprotocol, relay.WSTicketSubprotocolPrefix + alloc.WSTicket}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c, err := relay.DialWS(ctx, wsURL, nil, tok, relay.PeerIDFor(cr.RoleToken), subprotos...)
	if err != nil {
		t.Fatalf("DialWS with ticket: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	// Single use: presenting the same ticket again fails.
	var se *relay.HTTPStatusError
	if _, err := relay.DialWS(ctx, wsURL, nil, tok, relay.PeerIDFor(cr.RoleToken), subprotos...); !errors.As(err, &se) || se.Code != http.StatusUnauthorized {
		t.Fatalf("replayed ticket: %v, want HTTP 401", err)
	}
	// A bogus ticket is refused without a role token header.
	bogus := []string{relay.WSSubprotocol, relay.WSTicketSubprotocolPrefix + strings.Repeat("0", wsTicketBytes*2)}
	if _, err := relay.DialWS(ctx, wsURL, nil, tok, relay.PeerIDFor(cr.RoleToken), bogus...); !errors.As(err, &se) || se.Code != http.StatusUnauthorized {
		t.Fatalf("bogus ticket: %v, want HTTP 401", err)
	}
}

// The WebSocket endpoint sits behind the server password like every other.
func TestRelayWS_ServerPasswordGate(t *testing.T) {
	ts, _, _, _ := newRelayWSServer(t, "s3cret")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var se *relay.HTTPStatusError
	if _, err := relay.ProbeWS(ctx, ts.URL+"/v1/relay/ws", nil); !errors.As(err, &se) || se.Code != http.StatusUnauthorized {
		t.Fatalf("probe without password: %v, want HTTP 401", err)
	}
	h := http.Header{}
	h.Set(AuthHeader, "s3cret")
	if _, err := relay.ProbeWS(ctx, ts.URL+"/v1/relay/ws", h); err != nil {
		t.Fatalf("probe with password: %v", err)
	}
}

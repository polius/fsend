package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/polius/fsend/internal/wire"
)

func prefixes(t *testing.T, ss ...string) []netip.Prefix {
	t.Helper()
	var out []netip.Prefix
	for _, s := range ss {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}

func TestClientIP_TrustedProxies(t *testing.T) {
	s := New(Config{TrustedProxies: prefixes(t, "10.0.0.0/8", "::1/128")})
	for _, tc := range []struct {
		name, remote string
		xff          []string
		want         string
	}{
		{"untrusted peer: header ignored", "198.51.100.7:4000", []string{"203.0.113.1"}, "198.51.100.7"},
		{"trusted peer, no header", "10.1.2.3:4000", nil, "10.1.2.3"},
		{"trusted peer forwards a client", "10.1.2.3:4000", []string{"203.0.113.1"}, "203.0.113.1"},
		{"client-written entries are skipped", "10.1.2.3:4000", []string{"6.6.6.6, 203.0.113.1"}, "203.0.113.1"},
		{"trusted hops are walked past", "10.1.2.3:4000", []string{"203.0.113.1, 10.9.9.9"}, "203.0.113.1"},
		{"repeated headers join", "10.1.2.3:4000", []string{"6.6.6.6", "203.0.113.1"}, "203.0.113.1"},
		{"ports and IPv6", "[::1]:4000", []string{"[2001:db8::5]:1234"}, "2001:db8::5"},
		{"garbled header keeps the proxy's key", "10.1.2.3:4000", []string{"203.0.113.1, nonsense"}, "10.1.2.3"},
		{"all hops trusted", "10.1.2.3:4000", []string{"10.4.4.4"}, "10.1.2.3"},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = tc.remote
		for _, v := range tc.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		if got := s.clientIP(r); got != tc.want {
			t.Errorf("%s: clientIP = %q, want %q", tc.name, got, tc.want)
		}
	}
	plain := New(Config{})
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "127.0.0.1:4000"
	r.Header.Set("X-Forwarded-For", "203.0.113.1")
	if got := plain.clientIP(r); got != "127.0.0.1" {
		t.Errorf("no trusted proxies: clientIP = %q, want direct peer", got)
	}
}

func TestRateLimit_BehindProxy(t *testing.T) {
	run := func(trusted []netip.Prefix) []int {
		s := New(Config{ServerVersion: "0.0.0-test", MaxNewSessionsPerMin: 3, TrustedProxies: trusted})
		srv := httptest.NewServer(s.Handler())
		defer srv.Close()
		var out []int
		for i := 1; i <= 5; i++ {
			body := mustJSON(t, createRequest(t, newTestKey(t), testSenderSignaling))
			req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/session", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(ProtocolHeader, protocolHeader())
			req.Header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d", i))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			out = append(out, resp.StatusCode)
		}
		return out
	}
	if got := run(nil); fmt.Sprint(got) != "[200 200 200 429 429]" {
		t.Errorf("untrusted proxy: got %v, want shared allowance", got)
	}
	if got := run(prefixes(t, "127.0.0.1/32")); fmt.Sprint(got) != "[200 200 200 200 200]" {
		t.Errorf("trusted proxy: got %v, want each client own allowance", got)
	}
}

func protocolHeader() string { return fmt.Sprintf("%d", wire.MinProtocolVersion) }

// A sender's own /wait polls are not rate-limited; an unauthenticated wait
// gets 401 and never leaks session state.
func TestWait_SenderPollsAreFree(t *testing.T) {
	s := New(Config{ServerVersion: "0.0.0-test", MaxNewSessionsPerMin: 2, LongPollTimeout: 10 * time.Millisecond})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	created := createSession(t, srv.URL, testSlot)
	for i := range 5 {
		resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/wait", WaitRequest{}, created.SenderToken)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("sender poll %d: status %d, want 200", i+1, resp.StatusCode)
		}
	}
	created2 := createSession(t, srv.URL, testSlot2)
	_ = created2
	resp := postJSONAuth(t, srv.URL+"/v1/session/"+created.SessionID+"/wait", WaitRequest{}, "not-the-token")
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated wait: status %d, want 401", resp.StatusCode)
	}
}

var _ = json.Marshal

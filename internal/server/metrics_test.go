package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func metricsConfig() Config {
	return Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          2 * time.Second,
		PairedTTL:            2 * time.Second,
		LongPollTimeout:      500 * time.Millisecond,
		MaxSessionsPerIP:     10,
		MaxNewSessionsPerMin: 100,
	}
}

func getJSON(t *testing.T, url string, v any) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status %d", url, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		t.Fatal(err)
	}
}

// TestMetrics_Shape is the privacy guardrail: every emitted field must be in
// the allowlist, so a future edit can't sneak in per-IP/per-session data.
func TestMetrics_Shape(t *testing.T) {
	s := New(metricsConfig())
	s.WithRelay(&fakeRelay{}, 443)
	srv := httptest.NewServer(s.MetricsHandler())
	t.Cleanup(srv.Close)

	var raw map[string]any
	getJSON(t, srv.URL+"/metrics.json", &raw)

	top := map[string]bool{
		"version": true, "uptime_seconds": true, "sessions_active": true, "rooms_active": true,
		"sessions_created_total": true, "sessions_paired_total": true,
		"sessions_rejected_total": true, "relay": true,
	}
	for k := range raw {
		if !top[k] {
			t.Errorf("unexpected top-level field %q — metrics must stay aggregate-only", k)
		}
	}
	for k := range top {
		if _, ok := raw[k]; !ok {
			t.Errorf("missing field %q", k)
		}
	}
	assertKeys(t, raw["sessions_rejected_total"], "sessions_rejected_total",
		"rate_limit", "concurrency_limit", "room_limit", "capacity_limit", "unauthorized")
	assertKeys(t, raw["relay"], "relay",
		"forwarding", "healthy", "transfers_active", "transfers_total",
		"transfers_capped_total", "bytes_forwarded_total", "peak_transfer_bytes",
		"budget_bytes_today", "datagrams_oversize_total", "tcp_fallback_total")
}

func assertKeys(t *testing.T, v any, name string, want ...string) {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s is not an object", name)
	}
	for _, k := range want {
		if _, ok := m[k]; !ok {
			t.Errorf("%s missing %q", name, k)
		}
	}
	if len(m) != len(want) {
		t.Errorf("%s has %d keys, want %d (no extra fields)", name, len(m), len(want))
	}
}

func TestMetrics_Counters(t *testing.T) {
	cfg := metricsConfig()
	cfg.MaxNewSessionsPerMin = 1 // so a second create from the same IP is rate-limited
	s := New(cfg)
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	createSession(t, srv.URL, testRoom)
	resp := postJSON(t, srv.URL+"/v1/session", CreateSessionRequest{ClientVersion: "test", Room: testRoom})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second create status = %d, want 429", resp.StatusCode)
	}

	ms := httptest.NewServer(s.MetricsHandler())
	t.Cleanup(ms.Close)
	var m MetricsResponse
	getJSON(t, ms.URL+"/metrics.json", &m)
	if m.SessionsCreatedTotal != 1 {
		t.Errorf("sessions_created_total = %d, want 1", m.SessionsCreatedTotal)
	}
	if m.SessionsActive != 1 {
		t.Errorf("sessions_active = %d, want 1", m.SessionsActive)
	}
	if m.SessionsRejectedTotal.RateLimit != 1 {
		t.Errorf("sessions_rejected_total.rate_limit = %d, want 1", m.SessionsRejectedTotal.RateLimit)
	}
}

// Metrics live only on the separate metrics listener: the public handler
// must not serve them, even on an open server.
func TestMetrics_NotOnPublicHandler(t *testing.T) {
	srv := httptest.NewServer(New(metricsConfig()).Handler())
	t.Cleanup(srv.Close)
	for _, path := range []string{"/metrics", "/metrics.json"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("public %s = %d, want 404", path, resp.StatusCode)
		}
	}
}

// The Prometheus exposition carries every counter, including auth failures.
func TestMetrics_Prometheus(t *testing.T) {
	cfg := metricsConfig()
	cfg.ServerPassword = "secret"
	s := New(cfg)
	s.WithRelay(&fakeRelay{}, 443)
	pub := httptest.NewServer(s.Handler())
	t.Cleanup(pub.Close)
	resp := postJSON(t, pub.URL+"/v1/session", CreateSessionRequest{Room: testRoom})
	_ = resp.Body.Close()

	ms := httptest.NewServer(s.MetricsHandler())
	t.Cleanup(ms.Close)
	resp, err := http.Get(ms.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain; version=0.0.4") {
		t.Errorf("content-type = %q", ct)
	}
	body, _ := io.ReadAll(resp.Body)
	for _, want := range []string{
		"# TYPE fsend_sessions_created_total counter\n",
		`fsend_build_info{version="0.0.0-test"} 1` + "\n",
		`fsend_sessions_rejected_total{reason="unauthorized"} 1` + "\n",
		"fsend_relay_healthy 1\n",
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
}

func TestMetrics_OmitsRelayWhenAbsent(t *testing.T) {
	s := New(metricsConfig())
	srv := httptest.NewServer(s.MetricsHandler())
	t.Cleanup(srv.Close)

	var raw map[string]any
	getJSON(t, srv.URL+"/metrics.json", &raw)
	if _, ok := raw["relay"]; ok {
		t.Error("relay block must be omitted when no relay is wired")
	}
}

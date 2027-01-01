package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/polius/fsend/internal/fserrors"
)

const srvMB = 1000 * 1000

func srvFreePortTCP(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

func srvFreePortUDP(t *testing.T) int {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	port := pc.LocalAddr().(*net.UDPAddr).Port
	_ = pc.Close()
	return port
}

func TestServerEnvOr(t *testing.T) {
	const k = "FSEND_TEST_ENV_OR"
	os.Unsetenv(k)
	if got := envOr(k, "default"); got != "default" {
		t.Errorf("unset: got %q, want default", got)
	}
	t.Setenv(k, "value")
	if got := envOr(k, "default"); got != "value" {
		t.Errorf("set: got %q, want value", got)
	}
	t.Setenv(k, "")
	if got := envOr(k, "default"); got != "default" {
		t.Errorf("empty: got %q, want default", got)
	}
}

func TestServerEnvInt(t *testing.T) {
	const k = "FSEND_TEST_ENV_INT"
	os.Unsetenv(k)
	if got, err := envInt(k, 42); err != nil || got != 42 {
		t.Errorf("unset: got %d, %v; want 42", got, err)
	}
	t.Setenv(k, "7")
	if got, err := envInt(k, 42); err != nil || got != 7 {
		t.Errorf("set: got %d, %v; want 7", got, err)
	}
	for _, bad := range []string{"not-a-number", "-1", "1.5"} {
		t.Setenv(k, bad)
		if _, err := envInt(k, 42); err == nil {
			t.Errorf("%q: want error, got nil", bad)
		}
	}
}

func TestServerEnvBool(t *testing.T) {
	const k = "FSEND_TEST_ENV_BOOL"
	os.Unsetenv(k)
	if got, err := envBool(k, true); err != nil || !got {
		t.Errorf("unset: got %v, %v; want true", got, err)
	}
	t.Setenv(k, "false")
	if got, err := envBool(k, true); err != nil || got {
		t.Errorf("set false: got %v, %v; want false", got, err)
	}
	t.Setenv(k, "maybe")
	if _, err := envBool(k, true); err == nil {
		t.Error("typo: want error, got nil")
	}
}

func TestServerEnvBytes(t *testing.T) {
	const k = "FSEND_TEST_ENV_BYTES"
	const def uint64 = 100
	cases := []struct {
		in      string
		want    uint64
		wantErr bool
	}{
		{in: "", want: def},
		{in: "500", want: 500},
		{in: "500b", want: 500},
		{in: "500B", want: 500},
		{in: "1kb", want: 1000},
		{in: "1KB", want: 1000},
		{in: "1MB", want: 1000 * 1000},
		{in: "100mb", want: 100 * srvMB},
		{in: "1GB", want: 1000 * 1000 * 1000},
		{in: "1TB", want: 1000 * 1000 * 1000 * 1000},
		{in: "  10MB  ", want: 10 * srvMB},
		{in: "1.5MB", want: uint64(1.5 * float64(srvMB))},
		{in: "0", want: 0},
		// Binary and single-letter suffixes are rejected, not guessed at:
		// fsend displays decimal units everywhere, and a silent fallback
		// would hide the misconfiguration.
		{in: "1KiB", wantErr: true},
		{in: "100MiB", wantErr: true},
		{in: "1GiB", wantErr: true},
		{in: "500m", wantErr: true},
		{in: "1k", wantErr: true},
		{in: "1g", wantErr: true},
		{in: "-1", wantErr: true},
		{in: "not-a-number", wantErr: true},
		{in: "100ZZ", wantErr: true},
		{in: "M", wantErr: true},
		{in: "MB", wantErr: true},
		{in: "20000000TB", wantErr: true}, // 2e19 > MaxUint64: refuse, don't wrap
		{in: "18446744073709551616", wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.in, func(t *testing.T) {
			if c.in == "" {
				os.Unsetenv(k)
			} else {
				t.Setenv(k, c.in)
			}
			got, err := envBytes(k, def)
			if c.wantErr {
				if err == nil {
					t.Fatalf("envBytes(%q): want error, got %d", c.in, got)
				}
				return
			}
			if err != nil || got != c.want {
				t.Errorf("envBytes(%q): got %d, %v; want %d", c.in, got, err, c.want)
			}
		})
	}
}

// clearServerEnv unsets every FSEND_* var loadServerConfig consults, so
// individual tests get a clean baseline regardless of host shell state.
func clearServerEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"FSEND_SERVER_ADDR",
		"FSEND_RELAY_ADDR",
		"FSEND_LOG_LEVEL",
		"FSEND_SERVER_MAX_SESSIONS_PER_IP",
		"FSEND_SERVER_MAX_SESSIONS_PER_IP_PER_MINUTE",
		"FSEND_SERVER_MAX_JOINS_PER_IP_PER_MINUTE",
		"FSEND_SERVER_MAX_JOINS_PER_MINUTE",
		"FSEND_SERVER_MAX_WAITING_SESSIONS",
		"FSEND_RELAY_MAX_BYTES_PER_SESSION",
		"FSEND_RELAY_MAX_BYTES_PER_DAY",
		"FSEND_MIN_CLIENT_VERSION",
		"FSEND_RELAY_PUBLIC_ADDR",
		"FSEND_METRICS_ADDR",
		"FSEND_LOG_FORMAT",
		"FSEND_STATE_FILE",
		"FSEND_SERVER_PASSWORD",
		"FSEND_SERVER_PASSWORD_FILE",
		"FSEND_SERVER_REQUIRE_PASSWORD",
	} {
		os.Unsetenv(k)
	}
}

// A typo'd FSEND_* name is reported by name (never value).
func TestUnknownServerEnv(t *testing.T) {
	got := unknownServerEnv([]string{
		"FSEND_SERVER_MAX_SESSION_PER_IP=10", // typo: SESSION
		"FSEND_LOG_LEVEL=debug",
		"FSEND_SERVER_PASSWORD_FILE=/run/secrets/pw",
		"FSEND_SERVER_REQUIRE_PASSWORD=true",
		"PATH=/bin",
	})
	if len(got) != 1 || got[0] != "FSEND_SERVER_MAX_SESSION_PER_IP" {
		t.Errorf("unknownServerEnv = %v, want only the typo", got)
	}
}

func TestServerRequirePasswordPolicy(t *testing.T) {
	t.Run("default allows missing password", func(t *testing.T) {
		clearServerEnv(t)
		cfg, err := loadServerConfig(false)
		if err != nil || cfg.requirePassword {
			t.Fatalf("loadServerConfig(false) = %+v, err=%v; want default open", cfg, err)
		}
	})

	t.Run("env false allows missing password", func(t *testing.T) {
		clearServerEnv(t)
		t.Setenv("FSEND_SERVER_REQUIRE_PASSWORD", "false")
		if _, err := loadServerConfig(false); err != nil {
			t.Fatalf("loadServerConfig(false): %v", err)
		}
	})

	t.Run("missing password rejected via env", func(t *testing.T) {
		clearServerEnv(t)
		t.Setenv("FSEND_SERVER_REQUIRE_PASSWORD", "true")
		_, err := loadServerConfig(false)
		if err == nil || !strings.Contains(err.Error(), "server password required") {
			t.Fatalf("loadServerConfig(false) error = %v, want missing-password error", err)
		}
	})

	t.Run("short password rejected via env", func(t *testing.T) {
		clearServerEnv(t)
		t.Setenv("FSEND_SERVER_REQUIRE_PASSWORD", "true")
		t.Setenv("FSEND_SERVER_PASSWORD", "too-short-15chr")
		_, err := loadServerConfig(false)
		if err == nil || !strings.Contains(err.Error(), "at least 16 bytes") {
			t.Fatalf("loadServerConfig(false) error = %v, want minimum-length error", err)
		}
	})

	t.Run("password file accepted", func(t *testing.T) {
		clearServerEnv(t)
		pwFile := filepath.Join(t.TempDir(), "password")
		if err := os.WriteFile(pwFile, []byte("0123456789abcdef\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("FSEND_SERVER_REQUIRE_PASSWORD", "true")
		t.Setenv("FSEND_SERVER_PASSWORD_FILE", pwFile)
		cfg, err := loadServerConfig(false)
		if err != nil {
			t.Fatalf("loadServerConfig(false): %v", err)
		}
		if !cfg.requirePassword || cfg.serverPassword != "0123456789abcdef" {
			t.Fatalf("unexpected config: requirePassword=%v password=%q", cfg.requirePassword, cfg.serverPassword)
		}
	})

	t.Run("invalid boolean rejected", func(t *testing.T) {
		clearServerEnv(t)
		t.Setenv("FSEND_SERVER_REQUIRE_PASSWORD", "sometimes")
		if _, err := loadServerConfig(false); err == nil {
			t.Fatal("loadServerConfig(false) accepted invalid boolean")
		}
	})

	t.Run("cli flag rejects missing password", func(t *testing.T) {
		clearServerEnv(t)
		cmd := serverCmd()
		cmd.SetArgs([]string{"--require-password"})
		err := cmd.Execute()
		if !errors.Is(err, fserrors.ErrServerStartup) {
			t.Fatalf("--require-password error = %v, want ErrServerStartup", err)
		}
		if !strings.Contains(err.Error(), "server password required") {
			t.Fatalf("--require-password error = %v, want missing-password detail", err)
		}
	})

	t.Run("cli flag accepts valid password and overrides env false", func(t *testing.T) {
		clearServerEnv(t)
		t.Setenv("FSEND_SERVER_REQUIRE_PASSWORD", "false")
		t.Setenv("FSEND_SERVER_PASSWORD", "0123456789abcdef")
		cfg, err := loadServerConfig(true)
		if err != nil {
			t.Fatalf("loadServerConfig(true): %v", err)
		}
		if !cfg.requirePassword || cfg.serverPassword != "0123456789abcdef" {
			t.Fatalf("unexpected config: requirePassword=%v", cfg.requirePassword)
		}
	})
}

func TestServerLoadConfigDefaults(t *testing.T) {
	clearServerEnv(t)
	cfg, err := loadServerConfig(false)
	if err != nil {
		t.Fatalf("loadServerConfig: %v", err)
	}
	if cfg.httpAddr != ":8080" {
		t.Errorf("httpAddr: got %q, want :8080", cfg.httpAddr)
	}
	if cfg.udpAddr != ":443" {
		t.Errorf("udpAddr: got %q, want :443", cfg.udpAddr)
	}
	if cfg.maxSessionsPerIP != 30 || defaultMaxSessionsPerIP != 30 {
		t.Errorf("maxSessionsPerIP: got %d (default %d), want 30", cfg.maxSessionsPerIP, defaultMaxSessionsPerIP)
	}
	if cfg.maxNewSessionsPerMin != 60 || defaultMaxNewSessionsPerMin != 60 {
		t.Errorf("maxNewSessionsPerMin: got %d (default %d), want 60", cfg.maxNewSessionsPerMin, defaultMaxNewSessionsPerMin)
	}
	if cfg.maxJoinsPerIPPerMin != 240 || cfg.maxJoinsPerMin != 100000 || cfg.maxWaitingSessions != 100000 {
		t.Errorf("join/waiting defaults: got %d/%d/%d",
			cfg.maxJoinsPerIPPerMin, cfg.maxJoinsPerMin, cfg.maxWaitingSessions)
	}
	if cfg.maxBytesPerSession != 0 {
		t.Errorf("maxBytesPerSession: got %d, want 0 (unlimited)", cfg.maxBytesPerSession)
	}
	if cfg.maxBytesPerDay != 0 {
		t.Errorf("maxBytesPerDay: got %d, want 0 (unlimited)", cfg.maxBytesPerDay)
	}
	if cfg.logLevel != slog.LevelInfo {
		t.Errorf("logLevel: got %v, want info", cfg.logLevel)
	}
}

func TestServerLoadConfigOverrides(t *testing.T) {
	clearServerEnv(t)
	t.Setenv("FSEND_SERVER_ADDR", ":19999")
	t.Setenv("FSEND_RELAY_ADDR", ":29999")
	t.Setenv("FSEND_SERVER_MAX_SESSIONS_PER_IP", "12")
	t.Setenv("FSEND_SERVER_MAX_SESSIONS_PER_IP_PER_MINUTE", "120")
	t.Setenv("FSEND_SERVER_MAX_JOINS_PER_IP_PER_MINUTE", "240")
	t.Setenv("FSEND_SERVER_MAX_JOINS_PER_MINUTE", "1000")
	t.Setenv("FSEND_SERVER_MAX_WAITING_SESSIONS", "500")
	t.Setenv("FSEND_RELAY_MAX_BYTES_PER_SESSION", "2MB")
	t.Setenv("FSEND_RELAY_MAX_BYTES_PER_DAY", "10MB")
	cfg, err := loadServerConfig(false)
	if err != nil {
		t.Fatalf("loadServerConfig: %v", err)
	}
	if cfg.httpAddr != ":19999" {
		t.Errorf("httpAddr: got %q", cfg.httpAddr)
	}
	if cfg.udpAddr != ":29999" {
		t.Errorf("udpAddr: got %q", cfg.udpAddr)
	}
	if cfg.maxSessionsPerIP != 12 {
		t.Errorf("maxSessionsPerIP: got %d", cfg.maxSessionsPerIP)
	}
	if cfg.maxNewSessionsPerMin != 120 {
		t.Errorf("maxNewSessionsPerMin: got %d", cfg.maxNewSessionsPerMin)
	}
	if cfg.maxJoinsPerIPPerMin != 240 || cfg.maxJoinsPerMin != 1000 || cfg.maxWaitingSessions != 500 {
		t.Errorf("join/waiting caps: got %d/%d/%d, want 240/1000/500",
			cfg.maxJoinsPerIPPerMin, cfg.maxJoinsPerMin, cfg.maxWaitingSessions)
	}
	if cfg.maxBytesPerSession != 2*srvMB {
		t.Errorf("maxBytesPerSession: got %d", cfg.maxBytesPerSession)
	}
	if cfg.maxBytesPerDay != 10*srvMB {
		t.Errorf("maxBytesPerDay: got %d", cfg.maxBytesPerDay)
	}
}

func TestServerLoadConfigRejectsBadValues(t *testing.T) {
	// A typo'd limit must stop the server, not silently run the default.
	cases := map[string]string{
		"FSEND_RELAY_MAX_BYTES_PER_SESSION":           "1GiB",
		"FSEND_SERVER_MAX_SESSIONS_PER_IP":            "many",
		"FSEND_SERVER_MAX_SESSIONS_PER_IP_PER_MINUTE": "-1",
		"FSEND_LOG_LEVEL":                             "verbose",
		"FSEND_LOG_FORMAT":                            "yaml",
		"FSEND_MIN_CLIENT_VERSION":                    "1.2",
		"FSEND_RELAY_PUBLIC_ADDR":                     "relay.example.com",
	}
	for k, v := range cases {
		t.Run(k+"="+v, func(t *testing.T) {
			clearServerEnv(t)
			t.Setenv(k, v)
			if _, err := loadServerConfig(false); err == nil {
				t.Fatalf("%s=%q: want error, got nil", k, v)
			}
		})
	}
}

func TestServerLoadConfigLogLevels(t *testing.T) {
	cases := map[string]slog.Level{
		"debug": slog.LevelDebug,
		"DEBUG": slog.LevelDebug,
		"warn":  slog.LevelWarn,
		"WARN":  slog.LevelWarn,
		"error": slog.LevelError,
		"info":  slog.LevelInfo,
		"INFO":  slog.LevelInfo,
		"":      slog.LevelInfo,
	}
	for input, want := range cases {
		t.Run(input, func(t *testing.T) {
			clearServerEnv(t)
			if input != "" {
				t.Setenv("FSEND_LOG_LEVEL", input)
			}
			cfg, err := loadServerConfig(false)
			if err != nil {
				t.Fatalf("loadServerConfig: %v", err)
			}
			if cfg.logLevel != want {
				t.Errorf("FSEND_LOG_LEVEL=%q: got %v, want %v", input, cfg.logLevel, want)
			}
		})
	}
}

func defaultServerConfig() serverRuntimeConfig {
	return serverRuntimeConfig{
		httpAddr:             defaultServerAddr,
		udpAddr:              defaultRelayAddr,
		logLevel:             slog.LevelInfo,
		maxSessionsPerIP:     defaultMaxSessionsPerIP,
		maxNewSessionsPerMin: defaultMaxNewSessionsPerMin,
		maxJoinsPerIPPerMin:  defaultMaxJoinsPerIPPerMin,
		maxJoinsPerMin:       defaultMaxJoinsPerMin,
		maxWaitingSessions:   defaultMaxWaitingSessions,
		maxBytesPerSession:   defaultMaxBytesPerSession,
		enableRelay:          defaultRelayEnabled,
	}
}

// captureLogs returns a text logger at INFO so tests can inspect what the
// startup helpers emit, the same format the default server uses.
func captureLogs(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

func TestLogServerOverrides_AllDefaults(t *testing.T) {
	var buf bytes.Buffer
	logServerOverrides(defaultServerConfig(), captureLogs(&buf))
	if buf.Len() != 0 {
		t.Errorf("all-default config must log nothing:\n%s", buf.String())
	}
}

func TestLogServerOverrides_Changed(t *testing.T) {
	cfg := defaultServerConfig()
	cfg.serverPassword = "hunter2-do-not-leak"
	cfg.maxSessionsPerIP = 10 // a finite cap differs from the unlimited default
	cfg.enableRelay = false

	var buf bytes.Buffer
	logServerOverrides(cfg, captureLogs(&buf))
	out := buf.String()

	// The password value must never appear — only that one is set.
	if strings.Contains(out, "hunter2-do-not-leak") {
		t.Fatalf("password value leaked into logs:\n%s", out)
	}
	for _, want := range []string{
		`msg="config override"`,
		"FSEND_SERVER_PASSWORD",
		"value=(set)",
		envMaxSessionsPerIP,
		"value=10",
		envRelayEnabled,
		"value=false",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	// Unchanged settings are omitted, not logged as defaults.
	if strings.Contains(out, envServerAddr) {
		t.Errorf("unchanged %s must be omitted:\n%s", envServerAddr, out)
	}
	if strings.Contains(out, "0 (unlimited)") {
		t.Errorf("default caps must be omitted:\n%s", out)
	}
}

// The server help page must state the real default caps, matching the
// startup defaults and self-hosting docs.
func TestServerHelpDefaultsMatchCode(t *testing.T) {
	for _, want := range []string{
		fmt.Sprintf("Default %d;", defaultMaxSessionsPerIP),
		fmt.Sprintf("Default %d;", defaultMaxNewSessionsPerMin),
		fmt.Sprintf("Default %d; 0 = unlimited.", defaultMaxJoinsPerMin),
		fmt.Sprintf("Default %d; 0 = unlimited.", defaultMaxWaitingSessions),
	} {
		if !strings.Contains(serverHelpTemplate, want) {
			t.Errorf("server help missing %q", want)
		}
	}
}

func TestLogServerReady(t *testing.T) {
	var buf bytes.Buffer
	logServerReady("1.20.0", ":8080", "[::]:443", captureLogs(&buf))
	out := buf.String()
	for _, want := range []string{
		`msg="fsend server ready"`,
		"version=1.20.0",
		`pairing="TCP 443"`,
		`pairing_listen=:8080`,
		`relay="UDP 443"`,
		`command="fsend doctor --server <host>"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"ENDPOINT", "LISTEN", "local ok", "STATUS"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("must not contain %q:\n%s", unwanted, out)
		}
	}
}

func TestLogServerReady_CustomRelayPort(t *testing.T) {
	var buf bytes.Buffer
	logServerReady("dev", ":8080", "0.0.0.0:51820", captureLogs(&buf))
	if !strings.Contains(buf.String(), `relay="UDP 51820"`) {
		t.Errorf("relay must use the bound UDP port:\n%s", buf.String())
	}
}

func TestIsLoopbackListenAddr(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"127.0.0.1:9090", true},
		{"[::1]:9090", true},
		{":9090", false},
		{"0.0.0.0:9090", false},
		{"[::]:9090", false},
		{"192.0.2.1:9090", false},
		{"localhost:9090", false},
		{"nonsense", false},
	} {
		if got := isLoopbackListenAddr(tc.in); got != tc.want {
			t.Errorf("isLoopbackListenAddr(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestProbeAddr(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{":8080", "127.0.0.1:8080"},
		{"0.0.0.0:8080", "127.0.0.1:8080"},
		{"[::]:9090", "[::1]:9090"},
		{"127.0.0.1:8080", "127.0.0.1:8080"},
		{"192.0.2.1:443", "192.0.2.1:443"},
	} {
		if got := probeAddr(tc.in); got != tc.want {
			t.Errorf("probeAddr(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestProbeHTTPReady(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	if err := probeHTTPReady(addr, "/healthz"); err != nil {
		t.Fatalf("healthy path: %v", err)
	}
	if err := probeHTTPReady(addr, "/missing"); err == nil {
		t.Fatal("404 path: want an error, got nil")
	}
}

func TestServerHealthCheckUnreachable(t *testing.T) {
	// Bind+close to take a known-free port, then probe it (nothing listens).
	port := srvFreePortTCP(t)
	t.Setenv("FSEND_SERVER_ADDR", fmt.Sprintf("127.0.0.1:%d", port))
	if err := healthCheck(); err == nil {
		t.Fatal("expected error against closed port")
	}
}

func TestServerHealthCheckBadStatus(t *testing.T) {
	addr := startStubHealth(t, http.StatusInternalServerError, nil)
	t.Setenv("FSEND_SERVER_ADDR", addr)
	err := healthCheck()
	if err == nil {
		t.Fatal("expected error for 500 response")
	}
}

func TestServerHealthCheckOK(t *testing.T) {
	addr := startStubHealth(t, http.StatusOK, []byte(`{"ok":true}`))
	t.Setenv("FSEND_SERVER_ADDR", addr)
	if err := healthCheck(); err != nil {
		t.Errorf("healthCheck: %v", err)
	}
}

// startStubHealth boots a minimal HTTP server that answers /health with
// the given status + body, and shuts it down when the test ends. Returns
// the host:port the test should set as FSEND_SERVER_ADDR.
func startStubHealth(t *testing.T, status int, body []byte) string {
	t.Helper()
	port := srvFreePortTCP(t)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		if len(body) > 0 {
			_, _ = w.Write(body)
		}
	})
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 2 * time.Second}
	done := make(chan struct{})
	go func() {
		_ = srv.ListenAndServe()
		close(done)
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		<-done
	})
	srvWaitForPort(t, addr, 2*time.Second)
	return addr
}

func srvWaitForPort(t *testing.T, addr string, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("port %s did not accept connections within %v", addr, within)
}

func TestParseTrustedProxies(t *testing.T) {
	got, err := parseTrustedProxies(" 10.0.0.5, 172.16.9.0/12 ,::1,,")
	if err != nil {
		t.Fatal(err)
	}
	if s := formatPrefixes(got); s != "10.0.0.5/32, 172.16.0.0/12, ::1/128" {
		t.Errorf("parsed %q", s)
	}
	if _, err := parseTrustedProxies("10.0.0.5,caddy"); err == nil || !strings.Contains(err.Error(), "FSEND_SERVER_TRUSTED_PROXIES") {
		t.Errorf("a hostname: got %v, want an error naming the variable", err)
	}
	// An IPv4-mapped range is stored unmapped, the form peers are matched in.
	if got, err := parseTrustedProxies("::ffff:172.16.0.0/108"); err != nil || formatPrefixes(got) != "172.16.0.0/12" {
		t.Errorf("mapped range: got %v, %v", formatPrefixes(got), err)
	}
	if got, err := parseTrustedProxies(""); err != nil || formatPrefixes(got) != "(none)" {
		t.Errorf("empty: got %v, %v", got, err)
	}
}

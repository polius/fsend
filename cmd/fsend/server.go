package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/polius/fsend/internal/conv"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/iceconn"
	"github.com/polius/fsend/internal/relay"
	"github.com/polius/fsend/internal/server"
	"github.com/polius/fsend/internal/update"
	"github.com/polius/fsend/internal/uxlog"
	"github.com/polius/fsend/internal/version"
)

// serverCmd is the pairing + relay-fallback service that fsend
// clients use when peers are not on the same LAN. Invoked as
// `fsend server`.
//
// Configuration is primarily env-var driven (see internal/server for the
// supported variables and their defaults). Flags cover --health-check
// (used by Docker HEALTHCHECK) and --require-password (fail-closed startup
// guard for hardened deployments).
func serverCmd() *cobra.Command {
	var healthCheckFlag bool
	var requirePasswordFlag bool

	c := &cobra.Command{
		Use:   "server",
		Short: "Run the fsend pairing + relay server",
		// Map a stray positional to E024 rather than cobra's default error,
		// which would fall through to the E099 "file an issue" catchall.
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) > 0 {
				return fmt.Errorf("%w: server takes no positional arguments (got %q)", fserrors.ErrUsage, args[0])
			}
			return nil
		},
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(_ *cobra.Command, _ []string) error {
			if healthCheckFlag {
				// Used as a Docker HEALTHCHECK probe — see deploy/compose/.
				// An unreachable server is the routine result a probe exists
				// to detect, not an fsend bug: one line, exit 1 as documented
				// — never the E099 "file an issue" catchall (exit 99).
				if err := healthCheck(); err != nil {
					uxlog.Status(uxlog.Cross(), err.Error())
					uxlog.RestoreFlowControl()
					os.Exit(1)
				}
				return nil
			}
			return runServerWithOptions(requirePasswordFlag)
		},
	}

	c.Flags().BoolVar(&healthCheckFlag, "health-check", false,
		"probe /health and exit 0 if healthy (for Docker)")
	c.Flags().BoolVar(&requirePasswordFlag, "require-password", false,
		"refuse to start unless a server password (>= 16 bytes) is set")

	sht := boldHelpHeaders(uxlog.PlainText(serverHelpTemplate))
	c.SetHelpTemplate(sht)
	c.SetUsageTemplate(sht)

	return c
}

func validateServerPasswordPolicy(cfg serverRuntimeConfig) error {
	if !cfg.requirePassword {
		return nil
	}
	if cfg.serverPassword == "" {
		return fmt.Errorf("server password required (--require-password / %s), but neither FSEND_SERVER_PASSWORD nor FSEND_SERVER_PASSWORD_FILE is set", envRequirePassword)
	}
	if len(cfg.serverPassword) < minServerPasswordLen {
		return fmt.Errorf("server password must be at least %d bytes when required (got %d)", minServerPasswordLen, len(cfg.serverPassword))
	}
	return nil
}

// runServer wires up the HTTP signaling listener and UDP relay listener
// from environment-driven config, traps SIGINT/SIGTERM, and blocks until
// shutdown.
func runServer() error {
	return runServerWithOptions(false)
}

func runServerWithOptions(requirePasswordFlag bool) error {
	cfg, err := loadServerConfig(requirePasswordFlag)
	if err != nil {
		return fmt.Errorf("%w: %v", fserrors.ErrServerStartup, err)
	}
	logOpts := &slog.HandlerOptions{Level: cfg.logLevel}
	var logHandler slog.Handler = slog.NewTextHandler(os.Stdout, logOpts)
	if cfg.logJSON {
		logHandler = slog.NewJSONHandler(os.Stdout, logOpts)
	}
	logger := slog.New(logHandler)
	slog.SetDefault(logger)

	// Log any overrides first so an operator can confirm their FSEND_*
	// values took effect before the listener lines scroll past.
	logServerOverrides(cfg, logger)
	if len(cfg.trustedProxies) == 0 &&
		(cfg.maxSessionsPerIP > 0 || cfg.maxNewSessionsPerMin > 0) {
		logger.Info("per-IP limits key on the direct peer; behind a reverse proxy set "+envTrustedProxies,
			"max_sessions_per_ip", cfg.maxSessionsPerIP,
			"max_new_sessions_per_min", cfg.maxNewSessionsPerMin)
	}
	for _, name := range unknownServerEnv(os.Environ()) {
		logger.Warn("ignoring unknown variable (typo?)", "name", name)
	}
	if n := len(cfg.serverPassword); n > 0 && n < minServerPasswordLen {
		// Guesses aren't throttled per client (behind a proxy every client
		// shares one IP, so a per-IP lockout would lock out everyone):
		// length is the defense.
		logger.Warn("FSEND_SERVER_PASSWORD is short and can be guessed online; use a random one",
			"min_length", minServerPasswordLen, "example", "openssl rand -base64 24")
	}
	if cfg.serverPassword == "" && !isLoopbackListenAddr(cfg.httpAddr) {
		// The documented default is an open server; flag it without blocking.
		logger.Warn("no FSEND_SERVER_PASSWORD set: anyone who can reach the server can use it",
			"hint", "set a long random one to restrict access")
	}

	s := server.New(server.Config{
		ServerVersion:        version.Version,
		MaxSessionsPerIP:     cfg.maxSessionsPerIP,
		MaxNewSessionsPerMin: cfg.maxNewSessionsPerMin,
		MaxWaitersPerRoom:    cfg.maxWaitersPerRoom,
		MaxWaitingSessions:   cfg.maxWaitingSessions,
		MaxRoomJoinsPerMin:   cfg.maxRoomJoinsPerMin,
		MaxJoinsPerMin:       cfg.maxJoinsPerMin,
		Logger:               logger,
		ServerPassword:       cfg.serverPassword,
		MinClientVersion:     cfg.minClientVersion,
		RelayPublicAddr:      cfg.relayPublicAddr,
		TrustedProxies:       cfg.trustedProxies,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.StartJanitor(ctx)

	udpListener, err := net.ListenPacket("udp", cfg.udpAddr)
	if err != nil {
		return fmt.Errorf("%w: relay UDP listen on %s: %v", fserrors.ErrServerStartup, cfg.udpAddr, err)
	}
	defer func() { _ = udpListener.Close() }()
	// Every relayed byte crosses this one socket twice; the OS default
	// (208 KiB on Linux) drops bursts long before the link is full.
	iceconn.SizeBuffers(udpListener)
	relaySrv := relay.NewServer(udpListener, relay.ServerConfig{
		MaxBytesPerSession: cfg.maxBytesPerSession,
		MaxBytesPerDay:     cfg.maxBytesPerDay,
		Logger:             logger,
		DisableForwarding:  !cfg.enableRelay,
	})
	udpPort, err := udpPortFromAddr(cfg.udpAddr)
	if err != nil {
		return fmt.Errorf("%w: FSEND_RELAY_ADDR %q: %v", fserrors.ErrServerStartup, cfg.udpAddr, err)
	}
	s.WithRelay(relaySrv, udpPort)
	if cfg.legacyStateFile {
		logger.Warn(envStateFile + " is no longer used and is ignored: pending codes don't survive a restart (their senders re-create them), and the relay's daily byte count starts again")
	}
	relayCtx, relayCancel := context.WithCancel(ctx)
	defer relayCancel()
	relayErr := make(chan error, 1)
	logger.Info("relay UDP listener up", "addr", udpListener.LocalAddr().String(), "udp_port", udpPort)
	if !cfg.enableRelay {
		logger.Info("relay forwarding disabled (FSEND_RELAY_ENABLED=false); STUN/hole-punching still active")
	}
	go func() {
		if err := relaySrv.Run(relayCtx); err != nil {
			relayErr <- err
		}
	}()

	httpSrv := &http.Server{
		Addr:              cfg.httpAddr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		// ReadTimeout also caps handler body reads — wanted: bodies are
		// ≤16 KiB, and without it a client trickling a declared body one
		// byte at a time parks a goroutine indefinitely (the rate limiter
		// only runs after decode). It does not affect response writes, so
		// /wait long-polls (25s before first byte) are untouched —
		// WriteTimeout stays zero for them, and IdleTimeout has to clear
		// the same bar comfortably.
		ReadTimeout:    15 * time.Second,
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: server.MaxHeaderBytes,
	}

	// Bind before serving so the startup summary reports the real addresses
	// and a busy port fails here, not after the banner says the server is up.
	httpLn, err := net.Listen("tcp", cfg.httpAddr)
	if err != nil {
		return fmt.Errorf("%w: pairing TCP listen on %s: %v", fserrors.ErrServerStartup, cfg.httpAddr, err)
	}
	defer func() { _ = httpLn.Close() }()

	var metricsSrv *http.Server
	var metricsLn net.Listener
	if cfg.metricsAddr != "" {
		// Its own listener so metrics never ride the public signaling port.
		metricsSrv = &http.Server{
			Addr:              cfg.metricsAddr,
			Handler:           s.MetricsHandler(),
			ReadHeaderTimeout: 5 * time.Second,
		}
		metricsLn, err = net.Listen("tcp", cfg.metricsAddr)
		if err != nil {
			return fmt.Errorf("%w: metrics TCP listen on %s: %v", fserrors.ErrServerStartup, cfg.metricsAddr, err)
		}
		defer func() { _ = metricsSrv.Close() }()
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	errCh := make(chan error, 2)
	logger.Info("fsend server starting", "http", httpLn.Addr().String(), "version", version.Version)
	go func() {
		errCh <- httpSrv.Serve(httpLn)
	}()
	if metricsSrv != nil {
		mAddr := metricsLn.Addr().String()
		private := isLoopbackListenAddr(mAddr)
		logger.Info("metrics listener up", "addr", mAddr, "path", "/metrics.json", "private", private)
		if !private {
			logger.Warn("metrics listener is not loopback-bound; keep the port off the public internet",
				"addr", mAddr, "hint", "bind FSEND_METRICS_ADDR to 127.0.0.1:9090 unless a private scraper needs another address")
		}
		go func() {
			if err := metricsSrv.Serve(metricsLn); !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("metrics: %w", err)
			}
		}()
	}

	httpAddr, udpAddr := httpLn.Addr().String(), udpListener.LocalAddr().String()
	metricsAddr := ""
	if metricsLn != nil {
		metricsAddr = metricsLn.Addr().String()
	}
	probeServerListeners(httpAddr, udpAddr, metricsAddr, logger)
	logServerReady(version.Version, httpAddr, udpAddr, logger)

	var exitErr error
	select {
	case <-sigCh:
		logger.Info("shutdown requested")
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("%w: listen: %v", fserrors.ErrServerStartup, err)
		}
	case err := <-relayErr:
		// A dead relay socket: exit non-zero so the restart policy applies,
		// rather than serving pairings for a relay that forwards nothing.
		logger.Error("relay loop ended; shutting down", "err", err)
		exitErr = fmt.Errorf("%w: %v", fserrors.ErrRelayFailed, err)
	}

	// A second signal skips whatever drain is left.
	force, forceNow := context.WithCancel(context.Background())
	defer forceNow()
	go func() {
		select {
		case <-sigCh:
			logger.Warn("second signal: skipping the drain")
			forceNow()
		case <-force.Done():
		}
	}()

	// Graceful shutdown, in order:
	//  1. Refuse new relay allocations and let in-flight relay transfers
	//     finish (≤ relayDrainGrace). Signaling keeps serving meanwhile, so
	//     pending codes stay reachable and long-polls stay parked.
	//  2. Stop signaling (≤ httpDrainGrace): parked /wait polls are released
	//     at once and their senders re-poll the next process.
	// The deployment's stop_grace_period must exceed both graces.
	relaySrv.Drain()
	drainCtx, cancelRelayDrain := context.WithTimeout(force, relayDrainGrace)
	drainRelay(drainCtx, relaySrv, logger)
	cancelRelayDrain()

	httpSrv.RegisterOnShutdown(s.ReleaseWaiters)
	httpCtx, cancelHTTP := context.WithTimeout(force, httpDrainGrace)
	_ = httpSrv.Shutdown(httpCtx)
	cancelHTTP()
	cancel()
	// Marks a clean drain: absent from the logs when SIGKILL (e.g. a too-low
	// stop_grace_period) cut the shutdown short.
	logger.Info("shutdown complete")
	return exitErr
}

// serverProbeTimeout bounds each startup self-check. A listener on this
// machine answers in milliseconds; the limit only matters when one is wedged.
const serverProbeTimeout = time.Second

// serverProbeClient is for the startup self-check only. It ignores proxy
// environment variables so a developer's HTTP_PROXY can't send a loopback
// probe somewhere else.
var serverProbeClient = &http.Client{
	Timeout:   serverProbeTimeout,
	Transport: &http.Transport{Proxy: nil},
}

// serverProbe is one listener's self-check result, named for the log line.
type serverProbe struct {
	name string
	err  error
}

// probeServerListeners checks that every bound listener answers a local
// request. It proves the process is serving, not that the firewall, NAT,
// cloud security group or reverse proxy lets a real client through — those
// are outside the process, so a failure is only logged, never presented as
// a reachability verdict. The checks run together so a broken one doesn't
// delay the others.
func probeServerListeners(httpAddr, udpAddr, metricsAddr string, logger *slog.Logger) {
	results := make(chan serverProbe, 3)
	go func() { results <- serverProbe{"pairing", probeHTTPReady(httpAddr, "/healthz")} }()
	go func() { results <- serverProbe{"relay", probeRelayReady(udpAddr)} }()
	n := 2
	if metricsAddr != "" {
		n++
		go func() { results <- serverProbe{"metrics", probeHTTPReady(metricsAddr, "/metrics.json")} }()
	}
	for range n {
		if r := <-results; r.err != nil {
			logger.Warn("startup probe failed", "endpoint", r.name, "err", r.err)
		}
	}
}

// probeHTTPReady asks a listener for one path and expects 200.
func probeHTTPReady(addr, path string) error {
	ctx, cancel := context.WithTimeout(context.Background(), serverProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+probeAddr(addr)+path, nil)
	if err != nil {
		return err
	}
	resp, err := serverProbeClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: status %d", path, resp.StatusCode)
	}
	return nil
}

// probeRelayReady sends a STUN binding request to the relay socket. A reply
// proves the UDP listener is reading; no reply is what a blocked UDP path
// looks like, but on loopback it usually means the relay loop is not running.
func probeRelayReady(addr string) error {
	ctx, cancel := context.WithTimeout(context.Background(), serverProbeTimeout)
	defer cancel()
	_, err := relay.ProbeSTUN(ctx, probeAddr(addr))
	return err
}

// probeAddr rewrites a listen address to a loopback address this process can
// dial: ":8080" and "0.0.0.0:8080" become "127.0.0.1:8080", and "[::]:8080"
// becomes "[::1]:8080". A specific host is kept as it is.
func probeAddr(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	ip := net.ParseIP(host)
	if host == "" || (ip != nil && ip.IsUnspecified()) {
		if ip != nil && ip.To4() == nil {
			return net.JoinHostPort("::1", port)
		}
		return net.JoinHostPort("127.0.0.1", port)
	}
	return net.JoinHostPort(host, port)
}

// logServerReady reports the one deployment fact the operator needs: the
// public ports to expose. It assumes the recommended TLS-proxy deployment,
// so pairing is always TCP 443 and only the relay's UDP port is exposed
// directly. It makes no reachability claim — the proxy, firewall and cloud
// rules are outside this process — so the footer points at doctor for an
// end-to-end check.
func logServerReady(version, httpAddr, udpAddr string, logger *slog.Logger) {
	logger.Info("fsend server ready",
		"version", version,
		"pairing", "TCP 443",
		"pairing_listen", httpAddr,
		"relay", "UDP "+portOf(udpAddr))
	logger.Info("to check the server from another device, run",
		"command", "fsend doctor --server <host>")
}

// portOf returns the port half of a listen address.
func portOf(addr string) string {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return port
}

// isLoopbackListenAddr reports whether addr binds only the loopback
// interface. An unspecified host (":9090", "0.0.0.0:9090", "[::]:9090")
// listens on every interface, so it is not loopback; a host that is not a
// literal IP (a hostname) is treated conservatively as not loopback.
func isLoopbackListenAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// minServerPasswordLen is the minimum required by --require-password and the
// length below which startup warns.
const minServerPasswordLen = 16

// Shutdown bounds: relayDrainGrace for in-flight relay transfers, then
// httpDrainGrace for signaling requests. The deployment's stop_grace_period
// must exceed their sum (compose sets 40s).
const (
	relayDrainGrace = 30 * time.Second
	httpDrainGrace  = 5 * time.Second
)

// drainRelay blocks until no relay transfer has moved bytes recently (so the
// socket can close without cutting an in-flight transfer) or ctx expires. It
// returns immediately when the relay is idle, so a quiet server still restarts
// fast.
func drainRelay(ctx context.Context, r *relay.Server, logger *slog.Logger) {
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	for {
		if n := r.ActiveAllocations(); n == 0 {
			return
		} else if ctx.Err() != nil {
			logger.Warn("relay drain deadline reached; dropping active sessions", "active", n)
			return
		}
		select {
		case <-ctx.Done():
		case <-t.C:
		}
	}
}

// Server env-var names and their built-in defaults. Shared by the config
// loader and the startup summary so the two can't drift on a rename or a
// changed default.
const (
	envServerAddr           = "FSEND_SERVER_ADDR"
	envRelayAddr            = "FSEND_RELAY_ADDR"
	envMaxSessionsPerIP     = "FSEND_SERVER_MAX_SESSIONS_PER_IP"
	envMaxNewSessionsPerMin = "FSEND_SERVER_MAX_SESSIONS_PER_IP_PER_MINUTE"
	envMaxWaitersPerRoom    = "FSEND_SERVER_MAX_WAITERS_PER_ROOM"
	envMaxWaitingSessions   = "FSEND_SERVER_MAX_WAITING_SESSIONS"
	envMaxRoomJoinsPerMin   = "FSEND_SERVER_MAX_ROOM_JOINS_PER_MINUTE"
	envMaxJoinsPerMin       = "FSEND_SERVER_MAX_JOINS_PER_MINUTE"
	envMaxBytesPerSession   = "FSEND_RELAY_MAX_BYTES_PER_SESSION"
	envMaxBytesPerDay       = "FSEND_RELAY_MAX_BYTES_PER_DAY"
	envRelayEnabled         = "FSEND_RELAY_ENABLED"
	envLogLevel             = "FSEND_LOG_LEVEL"
	envMinClientVersion     = "FSEND_MIN_CLIENT_VERSION"
	envRelayPublicAddr      = "FSEND_RELAY_PUBLIC_ADDR"
	envMetricsAddr          = "FSEND_METRICS_ADDR"
	envLogFormat            = "FSEND_LOG_FORMAT"
	envStateFile            = "FSEND_STATE_FILE"
	envTrustedProxies       = "FSEND_SERVER_TRUSTED_PROXIES"
	envRequirePassword      = "FSEND_SERVER_REQUIRE_PASSWORD" //nolint:gosec // G101: environment variable name, not a credential

	defaultServerAddr = ":8080"
	defaultRelayAddr  = ":443"
	// Signaling protection is on by default for self-hosted servers too:
	// per-IP caps, bounded rooms/candidates, per-room and global join
	// limits, and a global waiting-session cap. Setting any to 0 disables
	// that cap (the old opt-in unlimited behaviour). Relay byte caps still
	// default to unlimited; set them to bound bandwidth.
	defaultMaxSessionsPerIP     = 30
	defaultMaxNewSessionsPerMin = 60
	defaultMaxWaitersPerRoom    = 16
	defaultMaxWaitingSessions   = 100000
	defaultMaxRoomJoinsPerMin   = 240
	defaultMaxJoinsPerMin       = 100000
	defaultMaxBytesPerSession   = 0
	defaultMaxBytesPerDay       = 0
	defaultRelayEnabled         = true
)

// knownServerEnv lists every FSEND_* variable `fsend server` reads, so a
// typo'd name is reported instead of silently ignored.
var knownServerEnv = []string{
	envServerAddr, envRelayAddr, envMaxSessionsPerIP, envMaxNewSessionsPerMin,
	envMaxWaitersPerRoom, envMaxWaitingSessions, envMaxRoomJoinsPerMin, envMaxJoinsPerMin,
	envMaxBytesPerSession, envMaxBytesPerDay, envRelayEnabled, envLogLevel,
	envMinClientVersion, envRelayPublicAddr, envMetricsAddr, envLogFormat, envStateFile,
	envTrustedProxies, envRequirePassword,
	"FSEND_SERVER_PASSWORD", "FSEND_SERVER_PASSWORD_FILE",
}

// clientEnv lists the FSEND_* variables the client and the install scripts
// read. A shell that runs both sets them legitimately, so the server must
// not call them typos.
var clientEnv = []string{
	"FSEND_CODE", "FSEND_PASSWORD", "FSEND_PASSWORD_FILE", "FSEND_SERVER",
	"FSEND_THEME", "FSEND_PLAIN", "FSEND_NO_NOTIFY", "FSEND_NO_CLIPBOARD", "FSEND_NO_UPDATE_CHECK",
	"FSEND_DEBUG", "FSEND_RELAY_TRANSPORT",
	"FSEND_QUIC_IDLE_TIMEOUT", "FSEND_VERSION", "FSEND_PREFIX",
}

// unknownServerEnv returns the FSEND_* names in environ the server doesn't
// read. Names only: values may be secrets.
func unknownServerEnv(environ []string) []string {
	var out []string
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "FSEND_") && !slices.Contains(knownServerEnv, name) &&
			!slices.Contains(clientEnv, name) {
			out = append(out, name)
		}
	}
	return out
}

// serverRuntimeConfig is the parsed environment for `fsend server`.
type serverRuntimeConfig struct {
	httpAddr             string
	udpAddr              string
	logLevel             slog.Level
	maxSessionsPerIP     int
	maxNewSessionsPerMin int
	maxWaitersPerRoom    int
	maxWaitingSessions   int
	maxRoomJoinsPerMin   int
	maxJoinsPerMin       int
	maxBytesPerSession   uint64
	maxBytesPerDay       uint64
	serverPassword       string
	requirePassword      bool
	enableRelay          bool
	minClientVersion     string
	relayPublicAddr      string
	metricsAddr          string
	logJSON              bool
	legacyStateFile      bool // FSEND_STATE_FILE is set: warn that it is ignored
	trustedProxies       []netip.Prefix
}

func loadServerConfig(requirePasswordFlag bool) (serverRuntimeConfig, error) {
	cfg := serverRuntimeConfig{
		httpAddr: envOr(envServerAddr, defaultServerAddr),
		udpAddr:  envOr(envRelayAddr, defaultRelayAddr),
	}
	// FSEND_SERVER_PASSWORD, or FSEND_SERVER_PASSWORD_FILE for a mounted
	// secret (Docker secrets / systemd credentials) so the password need
	// not sit in the process environment.
	pw, err := passwordFromEnv("FSEND_SERVER_PASSWORD")
	if err != nil {
		return cfg, err
	}
	cfg.serverPassword = pw
	requirePasswordEnv, err := envBool(envRequirePassword, false)
	if err != nil {
		return cfg, err
	}
	cfg.requirePassword = requirePasswordFlag || requirePasswordEnv
	if err := validateServerPasswordPolicy(cfg); err != nil {
		return cfg, err
	}
	if cfg.maxSessionsPerIP, err = envInt(envMaxSessionsPerIP, defaultMaxSessionsPerIP); err != nil {
		return cfg, err
	}
	if cfg.maxNewSessionsPerMin, err = envInt(envMaxNewSessionsPerMin, defaultMaxNewSessionsPerMin); err != nil {
		return cfg, err
	}
	if cfg.maxWaitersPerRoom, err = envInt(envMaxWaitersPerRoom, defaultMaxWaitersPerRoom); err != nil {
		return cfg, err
	}
	if cfg.maxWaitingSessions, err = envInt(envMaxWaitingSessions, defaultMaxWaitingSessions); err != nil {
		return cfg, err
	}
	if cfg.maxRoomJoinsPerMin, err = envInt(envMaxRoomJoinsPerMin, defaultMaxRoomJoinsPerMin); err != nil {
		return cfg, err
	}
	if cfg.maxJoinsPerMin, err = envInt(envMaxJoinsPerMin, defaultMaxJoinsPerMin); err != nil {
		return cfg, err
	}
	if cfg.maxBytesPerSession, err = envBytes(envMaxBytesPerSession, defaultMaxBytesPerSession); err != nil {
		return cfg, err
	}
	if cfg.maxBytesPerDay, err = envBytes(envMaxBytesPerDay, defaultMaxBytesPerDay); err != nil {
		return cfg, err
	}
	if cfg.enableRelay, err = envBool(envRelayEnabled, defaultRelayEnabled); err != nil {
		return cfg, err
	}
	if v := strings.TrimPrefix(strings.TrimSpace(os.Getenv(envMinClientVersion)), "v"); v != "" {
		if !update.Newer(v, "0.0.0") {
			return cfg, fmt.Errorf("%s=%q: not a release version (use MAJOR.MINOR.PATCH)", envMinClientVersion, v)
		}
		cfg.minClientVersion = v
	}
	if v := strings.TrimSpace(os.Getenv(envRelayPublicAddr)); v != "" {
		host, _, err := net.SplitHostPort(v)
		if _, perr := udpPortFromAddr(v); err != nil || perr != nil || host == "" {
			return cfg, fmt.Errorf("%s=%q: want host:port, e.g. relay.example.com:443", envRelayPublicAddr, v)
		}
		cfg.relayPublicAddr = v
	}
	if cfg.trustedProxies, err = parseTrustedProxies(os.Getenv(envTrustedProxies)); err != nil {
		return cfg, err
	}
	cfg.metricsAddr = strings.TrimSpace(os.Getenv(envMetricsAddr))
	cfg.legacyStateFile = strings.TrimSpace(os.Getenv(envStateFile)) != ""
	switch v := strings.TrimSpace(os.Getenv(envLogFormat)); strings.ToLower(v) {
	case "", "text":
	case "json":
		cfg.logJSON = true
	default:
		return cfg, fmt.Errorf("%s=%q: not a log format (use text or json)", envLogFormat, v)
	}
	// A typo'd level fails loudly like every other FSEND_* var — silently
	// running at info would hide the debug logs the operator asked for.
	switch v := strings.TrimSpace(os.Getenv(envLogLevel)); strings.ToLower(v) {
	case "", "info":
		cfg.logLevel = slog.LevelInfo
	case "debug":
		cfg.logLevel = slog.LevelDebug
	case "warn":
		cfg.logLevel = slog.LevelWarn
	case "error":
		cfg.logLevel = slog.LevelError
	default:
		return cfg, fmt.Errorf("%s=%q: not a log level (use debug, info, warn, or error)", envLogLevel, v)
	}
	return cfg, nil
}

// parseTrustedProxies parses a comma-separated list of IPs and CIDR
// ranges, e.g. "10.0.0.5, 172.16.0.0/12".
func parseTrustedProxies(v string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, f := range strings.Split(v, ",") {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		if p, err := netip.ParsePrefix(f); err == nil {
			// Peers are matched unmapped, so a range written IPv4-mapped
			// (::ffff:172.16.0.0/108) must be too, or it never matches.
			if p.Addr().Is4In6() && p.Bits() >= 96 {
				p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
			}
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(f)
		if err != nil {
			return nil, fmt.Errorf("%s: %q is not an IP address or CIDR range", envTrustedProxies, f)
		}
		a = a.Unmap()
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	return out, nil
}

// formatPrefixes renders trusted proxies for the startup summary.
func formatPrefixes(ps []netip.Prefix) string {
	if len(ps) == 0 {
		return "(none)"
	}
	parts := make([]string, len(ps))
	for i, p := range ps {
		parts[i] = p.String()
	}
	return strings.Join(parts, ", ")
}

// serverSetting is one row of the effective configuration.
type serverSetting struct {
	name     string
	value    string
	modified bool
}

// serverSettings lists every server setting with its rendered value and
// whether it differs from the built-in default. The startup override log
// uses this list so a renamed variable or changed default can't drift.
func serverSettings(cfg serverRuntimeConfig) []serverSetting {
	return []serverSetting{
		// Grouped: server-wide (log), then the pairing control plane (its
		// listener + session limits), then the relay data plane (its
		// listener + byte limits). The password is deliberately absent:
		// see logServerOverrides.
		{envLogLevel, logLevelName(cfg.logLevel), cfg.logLevel != slog.LevelInfo},
		{envLogFormat, map[bool]string{false: "text", true: "json"}[cfg.logJSON], cfg.logJSON},
		{envMetricsAddr, orNone(cfg.metricsAddr), cfg.metricsAddr != ""},
		{envServerAddr, cfg.httpAddr, cfg.httpAddr != defaultServerAddr},
		{envTrustedProxies, formatPrefixes(cfg.trustedProxies), len(cfg.trustedProxies) > 0},
		{envRequirePassword, "true", cfg.requirePassword},
		{envMaxSessionsPerIP, capCount(cfg.maxSessionsPerIP), cfg.maxSessionsPerIP != defaultMaxSessionsPerIP},
		{envMaxNewSessionsPerMin, capCount(cfg.maxNewSessionsPerMin), cfg.maxNewSessionsPerMin != defaultMaxNewSessionsPerMin},
		{envMaxWaitersPerRoom, capCount(cfg.maxWaitersPerRoom), cfg.maxWaitersPerRoom != defaultMaxWaitersPerRoom},
		{envMaxWaitingSessions, capCount(cfg.maxWaitingSessions), cfg.maxWaitingSessions != defaultMaxWaitingSessions},
		{envMaxRoomJoinsPerMin, capCount(cfg.maxRoomJoinsPerMin), cfg.maxRoomJoinsPerMin != defaultMaxRoomJoinsPerMin},
		{envMaxJoinsPerMin, capCount(cfg.maxJoinsPerMin), cfg.maxJoinsPerMin != defaultMaxJoinsPerMin},
		{envMinClientVersion, orNone(cfg.minClientVersion), cfg.minClientVersion != ""},
		{envRelayEnabled, strconv.FormatBool(cfg.enableRelay), !cfg.enableRelay},
		{envRelayAddr, cfg.udpAddr, cfg.udpAddr != defaultRelayAddr},
		{envRelayPublicAddr, orNone(cfg.relayPublicAddr), cfg.relayPublicAddr != ""},
		{envMaxBytesPerSession, capBytes(cfg.maxBytesPerSession), cfg.maxBytesPerSession != defaultMaxBytesPerSession},
		{envMaxBytesPerDay, capBytes(cfg.maxBytesPerDay), cfg.maxBytesPerDay != defaultMaxBytesPerDay},
	}
}

// logServerOverrides logs one INFO line per setting that differs from its
// built-in default, so an operator can confirm their FSEND_* overrides were
// picked up without reading a table of defaults. Unchanged settings are
// omitted; the password value is never printed — only that one is set.
func logServerOverrides(cfg serverRuntimeConfig, logger *slog.Logger) {
	for _, s := range serverSettings(cfg) {
		if s.modified {
			logger.Info("config override", "name", s.name, "value", s.value)
		}
	}
	// The password is logged separately, and only its presence: keeping it
	// out of serverSettings guarantees no value derived from the secret is
	// in that table. The env-var name is inlined (not a shared const) so
	// gosec G101 doesn't mistake it for a hardcoded credential.
	if cfg.serverPassword != "" {
		logger.Info("config override", "name", "FSEND_SERVER_PASSWORD", "value", "(set)")
	}
}

// orNone renders an optional setting, showing "" as "(none)".
func orNone(v string) string {
	if v == "" {
		return "(none)"
	}
	return v
}

// capCount renders a session cap, showing 0 as "0 (unlimited)".
func capCount(n int) string {
	if n == 0 {
		return "0 (unlimited)"
	}
	return strconv.Itoa(n)
}

// capBytes renders the per-session byte cap, showing 0 as "0 (unlimited)".
func capBytes(n uint64) string {
	if n == 0 {
		return "0 (unlimited)"
	}
	return uxlog.HumanBytes(conv.Int64(n))
}

// logLevelName maps the parsed level back to the lowercase form operators
// set in FSEND_LOG_LEVEL (slog's own String() is uppercase).
func logLevelName(l slog.Level) string {
	switch l {
	case slog.LevelDebug:
		return "debug"
	case slog.LevelWarn:
		return "warn"
	case slog.LevelError:
		return "error"
	default:
		return "info"
	}
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// udpPortFromAddr extracts the port from a listen-style address like
// ":443" or "0.0.0.0:18443". The host half is irrelevant — we only
// care about the port the relay listens on.
func udpPortFromAddr(addr string) (int, error) {
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return 0, err
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("port out of range")
	}
	return p, nil
}

// envBool reads a boolean (strconv.ParseBool: 1/t/true, 0/f/false…) from
// name. Unset/blank → def; anything unparseable is an error rather than a
// silent default, so a typo'd toggle fails loudly instead of misbehaving.
func envBool(name string, def bool) (bool, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s=%q: not a boolean (use true/false)", name, v)
	}
	return b, nil
}

func envInt(name string, def int) (int, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s=%q: not a non-negative integer", name, v)
	}
	return n, nil
}

// envBytes reads a byte count with optional decimal unit suffix
// ("500MB", "1.5gb", "104857600") from name. Suffixes are
// case-insensitive and decimal (KB = 1000) to match the units fsend
// displays everywhere; binary forms ("MiB", "1ki") are rejected rather
// than guessed at. Unset/blank → def; anything else unparseable is an
// error — silently running with the default would hide an operator's
// typo'd cap.
func envBytes(name string, def uint64) (uint64, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def, nil
	}
	i := 0
	for i < len(v) && (v[i] == '.' || (v[i] >= '0' && v[i] <= '9')) {
		i++
	}
	num, suf := v[:i], strings.ToLower(strings.TrimSpace(v[i:]))
	var mul float64
	switch suf {
	case "", "b":
		mul = 1
	case "kb":
		mul = 1000
	case "mb":
		mul = 1000 * 1000
	case "gb":
		mul = 1000 * 1000 * 1000
	case "tb":
		mul = 1000 * 1000 * 1000 * 1000
	default:
		return 0, fmt.Errorf("%s=%q: unknown unit %q (use B, KB, MB, GB, TB, or a plain byte count)", name, v, suf)
	}
	n, err := strconv.ParseFloat(num, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s=%q: not a byte count (use B, KB, MB, GB, TB, or a plain byte count)", name, v)
	}
	// uint64(f) is implementation-defined past 2^64; refuse rather than wrap.
	if n*mul >= math.Exp2(64) {
		return 0, fmt.Errorf("%s=%q: too large", name, v)
	}
	return uint64(n * mul), nil
}

// healthCheck pings the local server's /health on the configured
// HTTP address. Returns an error when unhealthy; the caller reports it
// and exits 1 (the Docker HEALTHCHECK contract).
func healthCheck() error {
	addr := envOr(envServerAddr, defaultServerAddr)
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	// Bounded client: http.Get has no timeout, so a hung server (accepts
	// the connection, never replies) would stall the Docker HEALTHCHECK
	// until the container's own timeout fires. 3s is well under Docker's.
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Get("http://" + addr + "/health")
	if err != nil {
		return fmt.Errorf("health: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health: status %d", resp.StatusCode)
	}
	return nil
}

// serverHelpTemplate is the hand-written help for `fsend server`. Same
// shape as the root help: examples-first, env vars called out, no cobra
// auto-flag-wall.
const serverHelpTemplate = `fsend server — pairing + relay server for fsend

USAGE
  fsend server                     Run the server (config via env vars)
  fsend server --require-password  Fail startup unless password >= 16 B
  fsend server --health-check      Probe /health and exit 0 if healthy
  fsend server --help              Show this help

EXAMPLE
  Local test (no TLS — keep the plaintext pairing port on loopback):
    docker run -p 443:443/udp -p 127.0.0.1:8080:8080/tcp poliuscorp/fsend server

  Internet-exposed: put a TLS-terminating reverse proxy in front of :8080.
  File data over UDP/443 is already end-to-end encrypted, but the HTTP
  pairing channel carries opaque room IDs, bearer tokens, and the
  FSEND_SERVER_PASSWORD header in plaintext.
  Per-IP session caps key on the direct connection peer unless that peer
  is listed in FSEND_SERVER_TRUSTED_PROXIES; behind an unlisted proxy they
  apply server-wide (every client shares the proxy's address).
  See deploy/compose/docker-compose.yml for a Caddy + Let's Encrypt setup.

CONFIGURATION (environment variables — all optional)

  Server-wide:
    FSEND_LOG_LEVEL                   Default info (debug/info/warn/error).
                                      Only debug logs client IPs and room IDs.
    FSEND_LOG_FORMAT                  Default text; json for log shippers.
    FSEND_METRICS_ADDR                Optional. Serve /metrics (Prometheus)
                                      and /metrics.json on this extra
                                      listener, e.g. 127.0.0.1:9090. Default
                                      off. Keep it off the public internet.
    FSEND_SERVER_PASSWORD             Optional shared secret. When set, all
                                      endpoints except /health, /healthz,
                                      /readyz, and / require the X-Fsend-Auth
                                      header. Connect with
                                      fsend --connect <host:port>,<password>
                                      or the same env var client-side.
    FSEND_SERVER_PASSWORD_FILE        Read the password from this file instead
                                      (Docker secrets / systemd credentials);
                                      used only when FSEND_SERVER_PASSWORD is
                                      unset.
    FSEND_SERVER_REQUIRE_PASSWORD     Default false. true = refuse to start
                                      unless a password of at least 16 bytes
                                      is configured (same as
                                      --require-password).

  Pairing (TCP signaling/control plane):
    FSEND_SERVER_ADDR                 Default :8080 (TCP).
    FSEND_SERVER_TRUSTED_PROXIES      Reverse proxies (IPs or CIDR ranges,
                                      comma-separated) whose X-Forwarded-For
                                      is believed, so each client behind
                                      them gets its own per-IP limits.
                                      List only addresses that nothing but
                                      your proxy can connect from. Default
                                      none: forwarded headers are ignored.
    FSEND_SERVER_MAX_SESSIONS_PER_IP  How many sessions one IP may have
                                      alive at once (concurrency cap; gates
                                      relay access too). Default 30 = cap;
                                      0 = unlimited.
    FSEND_SERVER_MAX_SESSIONS_PER_IP_PER_MINUTE
                                      How many new sessions, join lookups, and
                                      pair attempts one IP may make per minute
                                      (rate cap). Default 60 = cap (IPv6 /64;
                                      /48 gets 4x); 0 = unlimited.
    FSEND_SERVER_MAX_WAITERS_PER_ROOM Max waiting senders in one 4-letter
                                      room (candidate list bound). Default
                                      16 = cap; 0 = unlimited. Keep <= 20:
                                      receivers cap 20 candidate PAKE
                                      handshakes and 64 candidates/lookup.
    FSEND_SERVER_MAX_WAITING_SESSIONS Global active session cap. Default
                                      100000 = cap; 0 = unlimited.
    FSEND_SERVER_MAX_ROOM_JOINS_PER_MINUTE
                                      Joins + pair attempts per room per
                                      minute. Default 240 = cap; 0 = unlimited.
    FSEND_SERVER_MAX_JOINS_PER_MINUTE Global join lookups + pair attempts
                                      per minute. Default 100000 = cap; 0 =
                                      unlimited.
    FSEND_MIN_CLIENT_VERSION          Refuse fsend releases below this
                                      version (e.g. 1.15.0) with E060.
                                      Clients on an older wire protocol are
                                      always refused.

  Relay (UDP data plane — also answers STUN):
    FSEND_RELAY_ENABLED               Default true. false = pairing + STUN
                                      only: peers still hole-punch, but the
                                      server carries no file data.
    FSEND_RELAY_ADDR                  Default :443 (UDP). Also the STUN
                                      endpoint, so it stays in use even
                                      when forwarding is disabled.
    FSEND_RELAY_PUBLIC_ADDR           host:port clients dial for STUN and
                                      the relay. Default: the signaling
                                      request's host + FSEND_RELAY_ADDR's
                                      port. Set it when signaling sits
                                      behind a CDN or another hostname.
    FSEND_RELAY_MAX_BYTES_PER_SESSION Per-session wire bytes after
                                      compression. Accepts B, KB, MB, GB,
                                      TB, or a plain byte count. Default 0 =
                                      unlimited; set a value to cap.
    FSEND_RELAY_MAX_BYTES_PER_DAY     Server-wide outbound bytes forwarded
                                      per UTC day — the egress/cost ceiling.
                                      Each byte counts once (a 1 MB relayed
                                      file ≈ 1 MB). Same units. Default 0 =
                                      unlimited; once hit, the relay stops
                                      forwarding until 00:00 UTC.

LEARN MORE
  https://github.com/polius/fsend
`

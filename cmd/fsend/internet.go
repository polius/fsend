package main

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/polius/fsend/internal/client"
	"github.com/polius/fsend/internal/config"
	"github.com/polius/fsend/internal/connpath"
	"github.com/polius/fsend/internal/quicconn"
	"github.com/polius/fsend/internal/retry"
	"github.com/polius/fsend/internal/session"
	"github.com/polius/fsend/internal/signaling"
	"github.com/polius/fsend/internal/uxlog"
	"github.com/polius/fsend/internal/version"
)

// ICE timing knobs remain package variables so existing tests can shrink
// them; the handshake itself is shared in internal/session.
const (
	iceBudget        = session.ICEBudget
	pathDecisionWait = session.PathDecisionWait
)

var noSrflxCutoff = session.DefaultNoSrflxCutoff

func signalingClient(cfg *config.Config) (*signaling.Client, string, error) {
	addr := cfg.EffectiveServer()
	pw, err := effectiveServerPassword(cfg)
	if err != nil {
		return nil, "", err
	}
	return signaling.New(serverBaseURL(addr), version.Version).WithPassword(pw), addr, nil
}

func effectiveServerPassword(cfg *config.Config) (string, error) {
	if cfg.ServerPassword != "" {
		return cfg.ServerPassword, nil
	}
	if isDefaultServerHost(cfg.EffectiveServer()) {
		return "", nil
	}
	return passwordFromEnv("FSEND_SERVER_PASSWORD")
}

func isDefaultServerHost(addr string) bool {
	return strings.EqualFold(serverHostname(addr), serverHostname(config.DefaultServer))
}

func serverHostname(addr string) string {
	if u, err := url.Parse(serverBaseURL(addr)); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return addr
}

func serverBaseURL(addr string) string {
	if !strings.HasPrefix(addr, "http://") && !strings.HasPrefix(addr, "https://") {
		if isLocalAddr(addr) {
			return "http://" + addr
		}
		return "https://" + addr
	}
	return addr
}

func isLocalAddr(addr string) bool {
	h, _, err := net.SplitHostPort(addr)
	if err != nil {
		h = addr
	}
	return h == "" || h == "localhost" || h == "127.0.0.1" || h == "::1"
}

var joinRetryBudget = 6 * time.Second
var resumeJoinBudget = 90 * time.Second

func relayOptions() session.RelayOptions {
	opts := session.DefaultRelayOptions()
	opts.UDPWait = relayUDPWait
	opts.TCPHeadStart = relayTCPHeadStart
	return opts
}

var (
	relayUDPWait      = session.DefaultRelayUDPWait
	relayTCPHeadStart = session.DefaultRelayTCPHeadStart
)

func validateRelayAddr(relayAddr, serverHost string) error {
	return session.ValidateRelayAddr(relayAddr, serverHost)
}

func listenLANWithRetry(ctx context.Context, port int, secret string) (*quicconn.Listener, error) {
	return client.ListenLANWithRetry(ctx, port, secret)
}

func clientPathMode(f *flags) client.PathMode {
	switch f.mode {
	case modeLocal:
		return client.PathLocal
	case modeDirect:
		return client.PathDirect
	case modeRelay:
		return client.PathRelay
	default:
		return client.PathAuto
	}
}

// retryNoticeFor returns an OnRetry callback that prints the standard
// "retrying" notice to stderr.
func retryNoticeFor(f *flags) func(attempt int, wait time.Duration, lastErr error) {
	if f.quiet {
		return nil
	}
	return func(attempt int, wait time.Duration, lastErr error) {
		in := uxlog.HumanDuration(wait.Round(100 * time.Millisecond))
		if f.debug {
			uxlog.Status(uxlog.Retry(), fmt.Sprintf("Connection interrupted (%s) — retrying in %s (attempt %d/%d)",
				shortErr(lastErr), in, attempt, retry.DefaultAttempts))
			return
		}
		uxlog.Status(uxlog.Retry(), fmt.Sprintf("Connection interrupted — retrying in %s (attempt %d/%d)",
			in, attempt, retry.DefaultAttempts))
	}
}

func shortErr(err error) string {
	s := err.Error()
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return uxlog.Clip(s, 60)
}

func hostnameOrDefault(s string) string {
	if s != "" {
		return s
	}
	h, _ := os.Hostname()
	return h
}

func printPath(f *flags, info connpath.Info) {
	if f.quiet || !f.debug {
		return
	}
	uxlog.Status(uxlog.Check(), info.Headline())
	if d := info.Detail(); d != "" {
		uxlog.Debug("ICE candidate pair: " + d)
	}
}

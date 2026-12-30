package main

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/polius/fsend/internal/config"
	"github.com/polius/fsend/internal/connpath"
	"github.com/polius/fsend/internal/conv"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/iceconn"
	"github.com/polius/fsend/internal/landisc"
	"github.com/polius/fsend/internal/quicconn"
	"github.com/polius/fsend/internal/relay"
	"github.com/polius/fsend/internal/retry"
	"github.com/polius/fsend/internal/server"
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
	pathChoicePrefix = session.PathChoicePrefix
	pathChoiceICE    = session.PathChoiceICE
	pathChoiceRelay  = session.PathChoiceRelay
)

var noSrflxCutoff = session.DefaultNoSrflxCutoff

// signalingClient builds a client pointed at the configured server.
//
// HTTPS is the default for non-local addresses; HTTP for localhost so dev
// loops work without a cert. If the user has configured a per-server
// password (via `fsend --connect <host:port>,<password>` or the
// FSEND_SERVER_PASSWORD env), the client carries it through; the server
// matches against FSEND_SERVER_PASSWORD.
func signalingClient(cfg *config.Config) (*signaling.Client, string, error) {
	addr := cfg.EffectiveServer()
	pw, err := effectiveServerPassword(cfg)
	if err != nil {
		return nil, "", err
	}
	return signaling.New(serverBaseURL(addr), version.Version).WithPassword(pw), addr, nil
}

// effectiveServerPassword prefers the --connect value (kept in the config
// file); FSEND_SERVER_PASSWORD is the non-argv fallback for scripts, the
// client-side mirror of the server's env of the same name, with
// FSEND_SERVER_PASSWORD_FILE as the mounted-file alternative.
//
// The environment's password is for a self-hosted server, so it is never
// sent to the public default: a shell that exports it for one server
// would otherwise hand it to fsend.alzina.dev whenever the config points
// there.
func effectiveServerPassword(cfg *config.Config) (string, error) {
	if cfg.ServerPassword != "" {
		return cfg.ServerPassword, nil
	}
	if isDefaultServerHost(cfg.EffectiveServer()) {
		return "", nil
	}
	return passwordFromEnv("FSEND_SERVER_PASSWORD")
}

// isDefaultServerHost reports whether addr (host, host:port or URL) names
// the compiled-in public server's host.
func isDefaultServerHost(addr string) bool {
	return strings.EqualFold(serverHostname(addr), serverHostname(config.DefaultServer))
}

// serverHostname extracts the host from a server address or URL.
func serverHostname(addr string) string {
	if u, err := url.Parse(serverBaseURL(addr)); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return addr
}

// serverBaseURL maps a configured server address to an http(s) base URL.
// serverBaseURL maps a configured server address to an http(s) base URL:
// HTTPS for non-local addresses, HTTP for localhost so dev loops work
// without a cert. A user-supplied URL is preserved as-is.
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

// joinRetryBudget caps how long the receiver waits for the sender to
// register a fresh code on the pairing server. The sender Creates its
// session the moment it starts, so the code is normally registered long
// before a human can type it; the budget only covers a receiver beating a
// slow Create. A mistyped code — the common case — must fail fast.
//
// Var (not const) so tests can shrink it.
var joinRetryBudget = 6 * time.Second

// resumeJoinBudget is the wait when re-pairing on a resume key: the sender
// may still be detecting the drop (QUIC idle timeout plus its re-accept
// retries) before it re-creates the session.
var resumeJoinBudget = 90 * time.Second

// classifyRelayDrop probes the relay-status endpoint when a relay-path
// transfer ends in a transient-looking error. If the relay tells us
// the allocation was evicted for a known reason, we promote the error
// to the corresponding non-transient sentinel so the user sees what
// actually happened instead of a "retrying…" loop.
func classifyRelayDrop(ctx context.Context, client *signaling.Client, sessionID, roleToken string, runErr error) error {
	if runErr == nil {
		return nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	status, err := client.RelayStatus(probeCtx, sessionID, roleToken)
	if err != nil || status == nil || status.State != "evicted" {
		return runErr
	}
	switch status.Reason {
	case relay.ReasonCapHit:
		if status.LimitBytes > 0 {
			return fmt.Errorf("%w: Server limit: %s on the wire (after compression)",
				fserrors.ErrRelayCapHit, uxlog.HumanBytes(conv.Int64(status.LimitBytes)))
		}
		return fserrors.ErrRelayCapHit
	case relay.ReasonBudgetHit:
		return fserrors.ErrRelayBudgetExhausted
	case relay.ReasonIdle:
		return fserrors.ErrRelayIdleTimeout
	}
	return runErr
}

// joinOpts tunes joinRace.
type joinOpts struct {
	budget time.Duration
	// retryClaimed keeps retrying 409: a resume slot may still hold the
	// session of the connection that just dropped until the sender
	// recycles it. A fresh code's 409 is final (E003).
	retryClaimed bool
	// lan, when set, races an in-flight mDNS query: an answer before the
	// join succeeds wins.
	lan <-chan session.LANResult
}

// joinWithRetry joins a fresh code: joinRace with the default budget and
// no LAN race.
func joinWithRetry(ctx context.Context, client *signaling.Client, code string, f *flags, existing *uxlog.Spinner) (*server.JoinSessionResponse, error) {
	joined, _, err := joinRace(ctx, client, code, f, existing, joinOpts{budget: joinRetryBudget})
	return joined, err
}

// joinRace joins while the optional mDNS query races it, then restores the
// caller's spinner and shows the retry notice while waiting.
func joinRace(ctx context.Context, client *signaling.Client, rendezvous string, f *flags, existing *uxlog.Spinner, opts joinOpts) (*server.JoinSessionResponse, *landisc.QueryResult, error) {
	waitMsg := "No sender on this code yet — waiting"
	if opts.retryClaimed {
		wait := quicconn.QuicConfig().MaxIdleTimeout +
			time.Duration(retry.DefaultAttempts-1)*reacceptTimeout
		waitMsg = fmt.Sprintf("Waiting for the sender to reconnect (about %s if the transfer just dropped)", uxlog.HumanDuration(wait))
	}
	var spin *uxlog.Spinner
	retitled := false
	defer func() { spin.Stop() }()
	joined, hit, err := session.JoinRace(ctx, client, rendezvous, session.JoinOptions{
		Budget:       opts.budget,
		RetryClaimed: opts.retryClaimed,
		LAN:          opts.lan,
		OnWait: func() {
			if f.quiet || retitled {
				return
			}
			if existing != nil {
				existing.SetMessage(waitMsg)
			} else if spin == nil {
				spin = uxlog.StartSpinner(waitMsg, uxlog.HintCancel)
			}
			retitled = existing != nil
		},
		OnJoined: func() {
			if retitled {
				existing.SetMessage("Connecting")
			}
		},
	})
	return joined, hit, err
}

// publishPathChoice tells the receiver which path the sender committed to.
func publishPathChoice(ctx context.Context, sig *signaling.Client, sessionID, roleToken, choice string) {
	session.PublishPathChoice(ctx, sig, sessionID, roleToken, choice)
}

// iceEstablish runs the shared ICE handshake with CLI debug logging.
func iceEstablish(parent context.Context, sig *signaling.Client, sessionID, roleToken string, opts iceconn.Options, controlling bool, debug bool) (net.PacketConn, connpath.Info, error) {
	var debugf func(string, ...any)
	if debug {
		debugf = func(format string, args ...any) {
			uxlog.Debug(fmt.Sprintf(format, args...))
		}
	}
	return session.ICE(parent, sig, sessionID, roleToken, session.ICEOptions{
		Connection:       opts,
		Controlling:      controlling,
		Debugf:           debugf,
		Budget:           iceBudget,
		NoSrflxCutoff:    noSrflxCutoff,
		PathDecisionWait: pathDecisionWait,
	})
}

// relay timing knobs remain package variables so existing tests can shrink
// them; the dial implementation itself is shared in internal/session.
var (
	relayUDPWait      = session.DefaultRelayUDPWait
	relayTCPHeadStart = session.DefaultRelayTCPHeadStart
)

func relayOptions() session.RelayOptions {
	opts := session.DefaultRelayOptions()
	opts.UDPWait = relayUDPWait
	opts.TCPHeadStart = relayTCPHeadStart
	return opts
}

// dialRelay connects to the relay for alloc and registers this side.
func dialRelay(ctx context.Context, client *signaling.Client, alloc *server.RelayAllocateResponse, sessionID, roleToken string) (net.PacketConn, connpath.Info, error) {
	return session.DialRelay(ctx, client, alloc, sessionID, roleToken, relayOptions())
}

func validateRelayAddr(relayAddr, serverHost string) error {
	return session.ValidateRelayAddr(relayAddr, serverHost)
}

// linkViaInternet turns a successful join into a recvLink: ICE direct
// first (receiver = controlled, following the sender's choice), relay on
// failure. The relay is prepared while ICE runs (see prepareRelay). The
// link dials QUIC over the established PacketConn.
func linkViaInternet(ctx context.Context, f *flags, client *signaling.Client, joined *server.JoinSessionResponse) (*recvLink, error) {
	// STUN address rides on the join response.
	stunAddr := stunAddrForICE(ctx, client, joined.RelayAddr, joined.SessionID, joined.RoleToken)
	var prep *relayPrep
	if !joined.RelayForwardingDisabled && f.mode != modeDirect {
		prep = prepareRelay(ctx, client, joined.SessionID, joined.RoleToken)
	}
	pc, path, iceErr := iceEstablish(ctx, client, joined.SessionID, joined.RoleToken, iceconn.Options{
		LocalUfrag:  joined.YourIceCredentials.Ufrag,
		LocalPwd:    joined.YourIceCredentials.Pwd,
		RemoteUfrag: joined.PeerIceCredentials.Ufrag,
		RemotePwd:   joined.PeerIceCredentials.Pwd,
		STUNAddr:    stunAddr,
	}, false /* controlled */, f.debug && !f.quiet)
	var probe *relayProbe
	if iceErr == nil {
		prep.discard()
	} else {
		if f.debug && !f.quiet {
			uxlog.Debug(fmt.Sprintf("ICE failed: %v", iceErr))
		}
		if ctx.Err() != nil {
			prep.discard()
			return nil, ctx.Err()
		}
		if joined.RelayForwardingDisabled {
			return nil, fmt.Errorf("%w: direct connection failed and this server has relay forwarding disabled", fserrors.ErrConnectFailed)
		}
		var err error
		if prep != nil {
			pc, path, err = prep.wait()
		} else {
			pc, path, err = allocAndDialRelay(ctx, client, joined.SessionID, joined.RoleToken)
		}
		if err != nil {
			return nil, err
		}
		probe = &relayProbe{client: client, sessionID: joined.SessionID, roleToken: joined.RoleToken}
	}
	tr := quicconn.NewTransport(pc)
	return &recvLink{
		path:  path,
		relay: probe,
		dial: func(ctx context.Context, secret string) (*quicconn.AcceptResult, error) {
			return session.DialQUICReceiver(ctx, tr, secret)
		},
		close: func() {
			_ = tr.Close()
			_ = pc.Close()
		},
	}, nil
}

// leaveSession ends the server session this receiver joined but never
// authenticated on (it was cancelled, or found no working path). The
// sender notices and opens the code again at once (see watchSessionGone);
// without this the session stays claimed until the sender's own timeout,
// and a rerun of the same command in that minute is told the code belongs
// to another receiver. Best effort, bounded, on a fresh context: ours is
// usually the one that was just cancelled.
func leaveSession(client *signaling.Client, joined *server.JoinSessionResponse) {
	ctx, cancel := context.WithTimeout(context.Background(), sessionDeleteTimeout)
	defer cancel()
	_ = client.Delete(ctx, joined.SessionID, joined.RoleToken)
}

// relayPrep is a relay allocation and dial running in the background while
// ICE tries for a direct path. Waiting for ICE to fail before even asking
// for the relay cost the worst networks most: the allocation, and on a
// network that blocks UDP the UDP probe before the TCP fallback, came on
// top of the full ICE budget.
type relayPrep struct {
	done   chan struct{}
	cancel context.CancelFunc
	pc     net.PacketConn
	path   connpath.Info
	err    error
}

// prepareRelay starts allocating and dialing the relay for this side.
func prepareRelay(ctx context.Context, client *signaling.Client, sessionID, roleToken string) *relayPrep {
	rctx, cancel := context.WithCancel(ctx)
	p := &relayPrep{done: make(chan struct{}), cancel: cancel}
	go func() {
		defer close(p.done)
		p.pc, p.path, p.err = allocAndDialRelay(rctx, client, sessionID, roleToken)
	}()
	return p
}

// wait returns the relay connection once it is ready (or failed).
func (p *relayPrep) wait() (net.PacketConn, connpath.Info, error) {
	<-p.done
	p.cancel()
	return p.pc, p.path, p.err
}

// discard abandons the relay: ICE won. Nil-safe.
func (p *relayPrep) discard() {
	if p == nil {
		return
	}
	p.cancel()
	go func() {
		<-p.done
		if p.pc != nil {
			_ = p.pc.Close()
		}
	}()
}

// relayProbe identifies a relay allocation for classifyRelayDrop.
type relayProbe struct {
	client    *signaling.Client
	sessionID string
	roleToken string
}

// retryNoticeFor returns an OnRetry callback that prints the standard
// "retrying" notice to stderr. Returns nil when --quiet is set so we
// don't break pipeline-mode output.
//
// The default rendering keeps the technical cause out of the user's
// face — most "idle timeout"/"connection reset" strings are noise to
// anyone not debugging. Pass --debug to surface the underlying error
// in parentheses for bug reports.
func retryNoticeFor(f *flags) func(attempt int, wait time.Duration, lastErr error) {
	if f.quiet {
		return nil
	}
	// uxlog.Status coordinates with a live progress bar so the notice
	// prints above it instead of colliding with the in-place redraw.
	return func(attempt int, wait time.Duration, lastErr error) {
		// The raw jittered duration ("618.167744ms") is debugging noise
		// on a user-facing line: round it, then render it like every
		// other duration on screen ("600 ms", "2.8 s").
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

// shortErr produces a one-line summary of an error for the retry
// notice. Long QUIC error strings break the layout; we truncate.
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

// printPath renders the --debug path trace: the standalone headline
// plus the selected ICE candidate types. The user-facing path display
// lives inline on the "Receiver connected" line (sender) and the
// "Incoming from" line (receiver), so non-debug runs print nothing
// extra here — a standalone headline would repeat the inline chip.
func printPath(f *flags, info connpath.Info) {
	if f.quiet || !f.debug {
		return
	}
	uxlog.Status(uxlog.Check(), info.Headline())
	if d := info.Detail(); d != "" {
		uxlog.Debug("ICE candidate pair: " + d)
	}
}

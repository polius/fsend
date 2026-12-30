package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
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

// iceBudget caps the total time we'll spend trying to establish a direct
// path before falling back to the relay. With srflx candidates (STUN via
// the relay socket), a viable direct path completes within ~2s worldwide:
// gather, one signaling poll (200 ms), and connectivity checks are all
// RTT-scale. This bounds the *unviable* cases (symmetric NAT, filtered
// UDP) — paths that need the relay regardless — so generosity here only
// delays the inevitable fallback.
const iceBudget = 5 * time.Second

// noSrflxCutoff ends ICE early on the controlling side when, by then,
// neither side has gathered a server-reflexive candidate: without one a
// direct path exists only between hosts on one network, and those connect
// well inside this time. A network that blocks UDP, or a server without
// STUN, then reaches the relay in 1.5 s instead of the whole iceBudget.
// Var so tests can shrink it.
var noSrflxCutoff = 1500 * time.Millisecond

// pathDecisionWait is how long past iceBudget the receiver waits for the
// sender's path decision before trusting its own ICE outcome.
const pathDecisionWait = 5 * time.Second

// The sender (ICE controlling side) publishes which path it chose as a
// pseudo-candidate on the signaling channel, so both sides agree even when
// ICE completes right at the budget edge on one clock and not the other.
// The constants live in signaling because browser clients speak the same
// protocol.
const (
	pathChoicePrefix = signaling.PathChoicePrefix
	pathChoiceICE    = signaling.PathChoiceICE
	pathChoiceRelay  = signaling.PathChoiceRelay
)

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
func serverBaseURL(addr string) string {
	return signaling.BaseURL(addr)
}

func isLocalAddr(addr string) bool {
	return signaling.IsLocalAddr(addr)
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
// Best effort: without it the receiver falls back to its own ICE outcome.
func publishPathChoice(ctx context.Context, sig *signaling.Client, sessionID, roleToken, choice string) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_ = sig.PushCandidates(ctx, sessionID, roleToken, []string{choice})
}

// iceEstablish runs the full ICE handshake: starts an agent, pumps local
// candidates out via signaling, pulls remote candidates in via signaling,
// and drives Dial/Accept under a single iceBudget timeout.
//
// Returns a net.PacketConn ready for quic.Transport, plus a classified
// connpath.Info derived from the selected candidate pair, on success. On
// failure, the agent is closed and the caller falls back to relay.
//
// controlling=true → sender role: calls Dial, then publishes its path
// choice. controlling=false → receiver role: calls Accept, and follows the
// sender's published choice, so the two never split between ICE and the
// relay when ICE completes right at the budget edge.
//
// debug enables candidate-level stderr logging — the data needed to
// diagnose "why did this pair of networks relay?" reports.
func iceEstablish(parent context.Context, sig *signaling.Client, sessionID, roleToken string, opts iceconn.Options, controlling bool, debug bool) (net.PacketConn, connpath.Info, error) {
	debugf := func(format string, args ...any) {
		if debug {
			uxlog.Debug(fmt.Sprintf(format, args...))
		}
	}
	budget := iceBudget
	if !controlling {
		budget += pathDecisionWait
	}
	ctx, cancel := context.WithTimeout(parent, budget)
	defer cancel()

	agent, err := iceconn.New(opts)
	if err != nil {
		if controlling {
			publishPathChoice(parent, sig, sessionID, roleToken, pathChoiceRelay)
		}
		return nil, connpath.Info{}, fmt.Errorf("agent: %w", err)
	}

	// Pump local candidates out and remote candidates in. The signaling
	// server's push/pull endpoints route candidates between peers; see
	// internal/server.{pushCandidates,pullCandidates}.
	pumpCtx, pumpCancel := context.WithCancel(ctx)
	defer pumpCancel()
	var wg sync.WaitGroup
	decision := make(chan string, 1)
	// srflx is set once either side has a server-reflexive candidate.
	var srflx atomic.Bool
	isSrflx := func(c string) bool { return strings.Contains(c, " typ srflx") }

	wg.Add(1)
	go func() {
		defer wg.Done()
		// The select on pumpCtx is load-bearing: if ICE times out before
		// pion finishes gathering, agent.LocalCandidates never closes — a
		// bare `for range` would block here, wg.Wait() would hang waiting
		// for it, and the deferred agent.Close() (which closes the channel)
		// would never run.
		for {
			var batch []string
			select {
			case <-pumpCtx.Done():
				return
			case cstr, ok := <-agent.LocalCandidates():
				if !ok {
					return
				}
				batch = append(batch, cstr)
			}
			// Batch whatever else is already gathered into one request, so
			// a host with many interfaces doesn't queue its srflx candidate
			// behind a POST per host candidate.
		drain:
			for {
				select {
				case cstr, ok := <-agent.LocalCandidates():
					if !ok {
						break drain
					}
					batch = append(batch, cstr)
				default:
					break drain
				}
			}
			sort.SliceStable(batch, func(i, j int) bool {
				return isSrflx(batch[i]) && !isSrflx(batch[j])
			})
			for _, c := range batch {
				debugf("ICE local candidate: %s", c)
				if isSrflx(c) {
					srflx.Store(true)
				}
			}
			if err := sig.PushCandidates(pumpCtx, sessionID, roleToken, batch); err != nil {
				// Best-effort: pion's ICE will keep going with whatever
				// candidates have already crossed.
				debugf("ICE push candidates failed: %v", err)
			}
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		since := 0
		// Poll every 200ms; the server's GET is 204 when there's nothing
		// new, so this is cheap.
		t := time.NewTicker(200 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-pumpCtx.Done():
				return
			case <-t.C:
			}
			resp, err := sig.PullCandidates(pumpCtx, sessionID, roleToken, since)
			if err != nil || resp == nil {
				continue
			}
			for _, cstr := range resp.Candidates {
				if strings.HasPrefix(cstr, pathChoicePrefix) {
					select {
					case decision <- cstr:
					default:
					}
					continue
				}
				debugf("ICE remote candidate: %s", cstr)
				if isSrflx(cstr) {
					srflx.Store(true)
				}
				if err := agent.AddRemoteCandidate(cstr); err != nil {
					debugf("ICE remote candidate rejected: %v", err)
				}
			}
			since = resp.NextSince
		}
	}()

	var (
		conn    net.PacketConn
		dialErr error
	)
	if controlling {
		dctx, dcancel := context.WithTimeout(ctx, iceBudget)
		// A peer that cannot do ICE (a browser, or a relay-only client)
		// publishes the relay choice up front; stop waiting for a direct
		// path as soon as it arrives.
		stopDecisionWatch := make(chan struct{})
		go func() {
			select {
			case c := <-decision:
				if c == pathChoiceRelay {
					debugf("ICE: remote peer requested relay; skipping direct wait")
					dcancel()
				}
			case <-stopDecisionWatch:
			}
		}()
		cutoff := time.AfterFunc(noSrflxCutoff, func() {
			if !srflx.Load() {
				debugf("ICE: no server-reflexive candidate on either side after %s; using the relay", uxlog.HumanDuration(noSrflxCutoff))
				dcancel()
			}
		})
		conn, dialErr = agent.Dial(dctx)
		close(stopDecisionWatch)
		cutoff.Stop()
		dcancel()
		if dialErr == nil {
			if _, _, ok := agent.SelectedPair(); !ok {
				dialErr = errors.New("ice: no selected candidate pair")
			}
		}
		choice := pathChoiceICE
		if dialErr != nil {
			choice = pathChoiceRelay
		}
		publishPathChoice(parent, sig, sessionID, roleToken, choice)
	} else {
		conn, dialErr = acceptFollowingSender(ctx, agent, decision)
	}

	pumpCancel()
	wg.Wait()

	if dialErr != nil {
		_ = agent.Close()
		return nil, connpath.Info{}, dialErr
	}
	// Classify the path from the selected candidate pair. If pion didn't
	// surface a pair (shouldn't happen post Dial/Accept, but guard anyway),
	// treat ICE as failed and let the caller fall through to relay — we
	// won't fabricate a "direct" badge we can't verify.
	localCT, remoteCT, ok := agent.SelectedPair()
	if !ok {
		_ = agent.Close()
		return nil, connpath.Info{}, fmt.Errorf("ice: no selected candidate pair")
	}
	return &iceOwningConn{PacketConn: conn, agent: agent}, connpath.FromICE(localCT, remoteCT), nil
}

// errSenderChoseRelay is the receiver dropping ICE on the sender's word.
var errSenderChoseRelay = errors.New("ice: sender chose the relay")

// acceptFollowingSender runs the controlled side's Accept and reconciles
// it with the sender's published choice. ctx bounds the whole wait
// (iceBudget + pathDecisionWait). No choice by then: trust our own result.
func acceptFollowingSender(ctx context.Context, agent *iceconn.Agent, decision <-chan string) (net.PacketConn, error) {
	type result struct {
		conn net.PacketConn
		err  error
	}
	acceptCtx, cancelAccept := context.WithCancel(ctx)
	defer cancelAccept()
	accepted := make(chan result, 1)
	go func() {
		c, err := agent.Accept(acceptCtx)
		accepted <- result{c, err}
	}()

	var got *result
	choice := ""
	for {
		select {
		case r := <-accepted:
			got = &r
			accepted = nil
		case choice = <-decision:
			decision = nil
		case <-ctx.Done():
			if got == nil {
				cancelAccept()
				r := <-accepted
				got = &r
			}
			return got.conn, got.err
		}
		switch {
		case choice == pathChoiceRelay:
			if got == nil {
				cancelAccept()
				r := <-accepted
				got = &r
			}
			// The sender went with the relay: don't leak an ICE conn that
			// completed in the meantime.
			if got.conn != nil {
				_ = got.conn.Close()
			}
			return nil, errSenderChoseRelay
		case got != nil && (choice == pathChoiceICE || got.err != nil):
			return got.conn, got.err
		}
	}
}

// iceOwningConn keeps the ICE Agent alive for the lifetime of the
// net.PacketConn (so the agent's gather sockets aren't reaped while QUIC
// is still using them) and closes the agent when the conn is closed.
type iceOwningConn struct {
	net.PacketConn
	agent *iceconn.Agent
}

func (c *iceOwningConn) Close() error {
	err := c.PacketConn.Close()
	if aerr := c.agent.Close(); err == nil {
		err = aerr
	}
	return err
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
	if joined.PeerBrowser {
		pc, path, _, werr := session.WebRTCOrRelay(ctx, client, joined.SessionID, joined.RoleToken, joined.RelayAddr, session.DirectOptions{
			Offer:              true,
			ForwardingDisabled: joined.RelayForwardingDisabled,
			Relay:              relayOptions(),
			OnWebRTCError: func(err error) {
				if f.debug && !f.quiet {
					uxlog.Debug(fmt.Sprintf("WebRTC failed: %v", err))
				}
			},
		})
		if werr != nil {
			return nil, werr
		}
		tr := quicconn.NewTransport(pc)
		var probe *relayProbe
		if path.Kind == connpath.KindRelay {
			probe = &relayProbe{client: client, sessionID: joined.SessionID, roleToken: joined.RoleToken}
		}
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

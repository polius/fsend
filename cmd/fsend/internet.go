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

	"github.com/quic-go/quic-go"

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
	"github.com/polius/fsend/internal/signaling"
	"github.com/polius/fsend/internal/uxlog"
	"github.com/polius/fsend/internal/version"
	"github.com/polius/fsend/internal/webrtc"
)

// webrtcConnectTimeout bounds the WebRTC DataChannel handshake with a
// browser peer. Direct ICE normally opens in well under a second; the
// timeout only covers a stalled/blocked path before falling back to relay.
const webrtcConnectTimeout = 4 * time.Second

func webrtcOptions(relayAddr string) webrtc.Options {
	if u := webrtc.STUNURL(relayAddr); u != "" {
		return webrtc.Options{ICEServers: []string{u}}
	}
	return webrtc.Options{}
}

func tryWebRTCAnswer(parent context.Context, client *signaling.Client, relayAddr, sessionID, roleToken string) (net.PacketConn, error) {
	ctx, cancel := context.WithTimeout(parent, webrtcConnectTimeout)
	defer cancel()
	ex := webrtc.NewSignalingExchange(client, sessionID, roleToken)
	pc, err := webrtc.Answer(ctx, webrtcOptions(relayAddr), ex)
	if err != nil {
		return nil, err
	}
	return &lingerConn{PacketConn: pc}, nil
}

func tryWebRTCOffer(parent context.Context, client *signaling.Client, relayAddr, sessionID, roleToken string) (net.PacketConn, error) {
	ctx, cancel := context.WithTimeout(parent, webrtcConnectTimeout)
	defer cancel()
	ex := webrtc.NewSignalingExchange(client, sessionID, roleToken)
	pc, err := webrtc.Offer(ctx, webrtcOptions(relayAddr), ex)
	if err != nil {
		return nil, err
	}
	return &lingerConn{PacketConn: pc}, nil
}

// lingerConn keeps the WebRTC transport alive briefly on Close so the peer
// can finish its final QUIC close/ack before the channel disappears.
type lingerConn struct {
	net.PacketConn
	once sync.Once
	err  error
}

func (c *lingerConn) Close() error {
	c.once.Do(func() {
		time.Sleep(200 * time.Millisecond)
		c.err = c.PacketConn.Close()
	})
	return c.err
}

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

// joinOpts tunes joinRace.
type joinOpts struct {
	budget time.Duration
	// retryClaimed keeps retrying 409: a resume slot may still hold the
	// session of the connection that just dropped until the sender
	// recycles it. A fresh code's 409 is final (E003).
	retryClaimed bool
	// lan, when set, races an in-flight mDNS query: an answer before the
	// join succeeds wins.
	lan <-chan lanResult
}

// lanResult is a finished mDNS query.
type lanResult struct {
	q   *landisc.QueryResult
	err error
}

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

// joinWithRetry joins a fresh code: joinRace with the default budget and
// no LAN race.
func joinWithRetry(ctx context.Context, client *signaling.Client, code string, f *flags, existing *uxlog.Spinner) (*server.JoinSessionResponse, error) {
	joined, _, err := joinRace(ctx, client, code, f, existing, joinOpts{budget: joinRetryBudget})
	return joined, err
}

// joinRace calls Join, retrying ErrCodeNotFound (and, with
// opts.retryClaimed, ErrCodeAlreadyClaimed) within opts.budget.
// Not-found covers the receiver winning the race against the sender's
// Create (or, on a resume key, the sender still detecting the drop).
//
// Other errors propagate immediately: server-unreachable, ctx-cancelled,
// etc., are not transient and the caller should hear about them on the
// first try — unless an mDNS query is still running, which then decides.
// A LAN answer arriving first returns (nil, hit, nil).
//
// Every join — including a 404 — counts against the server's per-IP
// new-session budget (that's what stops code-space probing), so the
// schedule is deliberately sparse rather than a tight poll. And if the
// server starts throttling us mid-loop after retryable answers, the honest
// error is the last retryable one (E002/E003), not E017 — a mistyped code
// must not surface as "too many attempts".
func joinRace(ctx context.Context, client *signaling.Client, rendezvous string, f *flags, existing *uxlog.Spinner, opts joinOpts) (*server.JoinSessionResponse, *landisc.QueryResult, error) {
	// Say what we're actually doing — waiting for a sender that isn't on
	// this code (yet) — rather than a reassuring "Connecting".
	waitMsg := "No sender on this code yet — waiting"
	if opts.retryClaimed {
		// The dominant wait is the sender noticing the drop: QUIC's idle
		// timeout plus the bounded re-accepts before it re-pairs. Derive
		// the bound from the constants so it can't go stale (the idle
		// timeout is env-tunable in tests).
		wait := quicconn.QuicConfig().MaxIdleTimeout +
			time.Duration(retry.DefaultAttempts-1)*reacceptTimeout
		waitMsg = fmt.Sprintf("Waiting for the sender to reconnect (about %s if the transfer just dropped)", uxlog.HumanDuration(wait))
	}

	deadline := time.Now().Add(opts.budget)
	delay := 500 * time.Millisecond
	var lastRetryable error
	var spin *uxlog.Spinner
	retitled := false
	// Close over the variable so a spinner started inside the loop is
	// still Stopped on return — a plain `defer spin.Stop()` would only
	// stop the nil pointer captured at defer-time.
	defer func() { spin.Stop() }()
	lan := opts.lan
	// lanHit drains a finished query without blocking; a miss disarms it.
	lanHit := func() *landisc.QueryResult {
		select {
		case r := <-lan:
			lan = nil
			if r.err == nil {
				return r.q
			}
		default:
		}
		return nil
	}
	for {
		if q := lanHit(); q != nil {
			return nil, q, nil
		}
		joined, err := client.Join(ctx, rendezvous)
		if err == nil {
			if retitled {
				// The caller's spinner keeps running through ICE/relay setup;
				// hand it back with its original label.
				existing.SetMessage("Connecting")
			}
			return joined, nil, nil
		}
		throttled := lastRetryable != nil && errors.Is(err, fserrors.ErrRateLimited)
		if throttled {
			err = lastRetryable
		}
		retryable := !throttled && (errors.Is(err, fserrors.ErrCodeNotFound) ||
			(opts.retryClaimed && errors.Is(err, fserrors.ErrCodeAlreadyClaimed)))
		if !retryable || time.Now().After(deadline) {
			// The server can't help; a LAN query still in flight might.
			if lan != nil && ctx.Err() == nil {
				select {
				case r := <-lan:
					if r.err == nil {
						return nil, r.q, nil
					}
				case <-ctx.Done():
				}
			}
			return nil, nil, err
		}
		lastRetryable = err
		// Animate a single line for the duration of the wait so the user
		// knows we're holding for the sender rather than stuck. A caller-
		// owned spinner is retitled in place — starting a second one would
		// fight it on stderr.
		if !retitled && !f.quiet {
			if existing != nil {
				existing.SetMessage(waitMsg)
			} else if spin == nil {
				spin = uxlog.StartSpinner(waitMsg, uxlog.HintCancel)
			}
			retitled = existing != nil
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case r := <-lan:
			lan = nil
			if r.err == nil {
				return nil, r.q, nil
			}
		case <-time.After(delay):
		}
		if delay < 4*time.Second {
			delay *= 2
		}
	}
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

// relayUDPWait is how long the relay's UDP registration may go unanswered
// before we take UDP as blocked and switch to the TCP fallback. A reachable
// relay answers in one RTT. Var so tests can shrink it.
var relayUDPWait = 2 * time.Second

// relayTCPWait bounds the TCP fallback's dial, and then its registration.
const relayTCPWait = 15 * time.Second

// relayTCPHeadStart is how long UDP may stay silent before the TCP
// fallback's WebSocket is opened alongside it. A reachable relay answers
// in one round trip, so on most networks the WebSocket is never opened;
// where UDP is blocked it is ready by the time UDP is given up on, and the
// switch costs a registration instead of a TLS handshake. Opening it
// decides nothing: the relay routes a peer by its last registration, and
// only the transport that wins registers. Var so tests can shrink it.
var relayTCPHeadStart = 700 * time.Millisecond

// wsPrep is the TCP fallback's WebSocket being opened in the background.
type wsPrep struct {
	done   chan struct{}
	now    chan struct{} // closed by wait: stop holding back
	once   sync.Once
	cancel context.CancelFunc
	link   *relay.WSLink
	err    error
}

// prepareRelayWS opens the fallback's WebSocket once delay has passed or
// wait is called, whichever comes first, unless discarded before that.
func prepareRelayWS(ctx context.Context, client *signaling.Client, sessionID, roleToken string, delay time.Duration) *wsPrep {
	wctx, cancel := context.WithTimeout(ctx, delay+relayTCPWait)
	p := &wsPrep{done: make(chan struct{}), now: make(chan struct{}), cancel: cancel}
	go func() {
		defer close(p.done)
		t := time.NewTimer(delay)
		defer t.Stop()
		select {
		case <-t.C:
		case <-p.now:
		case <-wctx.Done():
			p.err = wctx.Err()
			return
		}
		wsURL, hdr := client.RelayWSEndpoint(sessionID, roleToken)
		p.link, p.err = relay.ConnectWS(wctx, wsURL, hdr)
	}()
	return p
}

// wait returns the open link (or why there is none), opening it now if
// the delay is still running: UDP has been given up on.
func (p *wsPrep) wait() (*relay.WSLink, error) {
	p.once.Do(func() { close(p.now) })
	<-p.done
	return p.link, p.err
}

// discard abandons the WebSocket: UDP answered. Nil-safe.
func (p *wsPrep) discard() {
	if p == nil {
		return
	}
	p.cancel()
	go func() {
		<-p.done
		if p.link != nil {
			p.link.Close()
		}
	}()
}

// dialRelay connects to the relay for alloc and registers this side,
// returning a net.PacketConn ready for QUIC and the path to show the user.
// UDP first; if the relay never answers over UDP (or UDP fails outright),
// the same relay frames go over a WebSocket on the server's HTTPS port,
// opened while UDP was still being tried (see relayTCPHeadStart).
// Shared by sender and receiver.
func dialRelay(ctx context.Context, client *signaling.Client, alloc *server.RelayAllocateResponse, sessionID, roleToken string) (net.PacketConn, connpath.Info, error) {
	tok, err := relay.ParseToken(alloc.SessionToken)
	if err != nil {
		return nil, connpath.Info{}, fmt.Errorf("%w: parsing relay token: %v", fserrors.ErrConnectFailed, err)
	}
	// Stable per side, so a re-dial (or the switch to TCP) reclaims this
	// side's relay slot.
	id := relay.PeerIDFor(roleToken)
	// TCP first: the stream path measured ~2x the UDP relay for QUIC
	// (99 vs 48 MB/s on loopback), so prefer it when the server offers it.
	// UDP stays the fallback, and FSEND_RELAY_TRANSPORT=udp forces the old
	// UDP-first behavior.
	if alloc.TCPFallback && !forceRelayUDP() {
		if pc, info, err := dialRelayTCP(ctx, client, sessionID, roleToken, tok, id); err == nil {
			return pc, info, nil
		} else if ctx.Err() != nil {
			return nil, connpath.Info{}, ctx.Err()
		}
	}
	var ws *wsPrep
	if !forceRelayTCP() {
		if alloc.TCPFallback {
			ws = prepareRelayWS(ctx, client, sessionID, roleToken, relayTCPHeadStart)
		}
		pc, err := dialRelayUDP(ctx, alloc.RelayAddr, client.ServerHost(), tok, id)
		switch {
		case err == nil:
			ws.discard()
			return pc, connpath.FromRelay(alloc.RelayAddr), nil
		case ctx.Err() != nil:
			ws.discard()
			return nil, connpath.Info{}, ctx.Err()
		case !alloc.TCPFallback && errors.Is(err, relay.ErrNoReply):
			//nolint:staticcheck // ST1005: shown verbatim as E042's detail line
			return nil, connpath.Info{}, fmt.Errorf("%w: No UDP reply from the relay, and this server has no TCP fallback (it may need an update).", fserrors.ErrUDPBlocked)
		case !alloc.TCPFallback:
			return nil, connpath.Info{}, fmt.Errorf("%w: %v", fserrors.ErrConnectFailed, err)
		}
	} else if !alloc.TCPFallback {
		return nil, connpath.Info{}, fmt.Errorf("%w: this server has no relay TCP fallback", fserrors.ErrConnectFailed)
	}
	if ws == nil {
		ws = prepareRelayWS(ctx, client, sessionID, roleToken, 0)
	}
	defer ws.cancel() // bounds the dial only; an open link outlives it
	var pc net.PacketConn
	link, err := ws.wait()
	if err == nil {
		rctx, cancel := context.WithTimeout(ctx, relayTCPWait)
		defer cancel()
		pc, err = link.Register(rctx, tok, id)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, connpath.Info{}, ctx.Err()
		}
		//nolint:staticcheck // ST1005: shown verbatim as E042's detail line
		return nil, connpath.Info{}, fmt.Errorf("%w: The relay was unreachable over UDP, and the TCP fallback failed (%v).", fserrors.ErrUDPBlocked, err)
	}
	return pc, connpath.FromRelay(client.ServerHost() + " over TCP"), nil
}

// forceRelayTCP skips the UDP relay. Undocumented test knob: the e2e suite
// can't block UDP on loopback.
func forceRelayTCP() bool { return os.Getenv("FSEND_RELAY_TRANSPORT") == "tcp" }

// forceRelayUDP keeps the UDP-first order (the pre-TCP-first behavior), for
// tests and for a deployment that must not put QUIC over TCP.
func forceRelayUDP() bool { return os.Getenv("FSEND_RELAY_TRANSPORT") == "udp" }

// dialRelayTCP registers with the relay over the WebSocket on the server's
// HTTPS port: the same relay frames, carried by TCP. It measured about twice
// the UDP relay's QUIC throughput on loopback, at the cost of TCP's
// head-of-line blocking, which is why UDP stays the fallback.
func dialRelayTCP(ctx context.Context, client *signaling.Client, sessionID, roleToken string, tok relay.Token, id relay.PeerID) (net.PacketConn, connpath.Info, error) {
	wsURL, hdr := client.RelayWSEndpoint(sessionID, roleToken)
	wctx, cancel := context.WithTimeout(ctx, relayTCPWait)
	defer cancel()
	link, err := relay.ConnectWS(wctx, wsURL, hdr)
	if err != nil {
		return nil, connpath.Info{}, err
	}
	pc, err := link.Register(wctx, tok, id)
	if err != nil {
		link.Close()
		return nil, connpath.Info{}, err
	}
	return pc, connpath.FromRelay(client.ServerHost() + " over TCP"), nil
}

// dialRelayUDP registers with the relay over UDP. It returns
// relay.ErrNoReply when the relay stays silent for relayUDPWait.
//
// serverHost is the signaling server's host (signaling.Client.ServerHost);
// the relay address is server-chosen, so validateRelayAddr screens it before
// we dial (SSRF-ish defense against a hostile/misconfigured server).
func dialRelayUDP(ctx context.Context, relayAddr, serverHost string, tok relay.Token, id relay.PeerID) (net.PacketConn, error) {
	if err := validateRelayAddr(relayAddr, serverHost); err != nil {
		return nil, err
	}
	relayUDPAddr, err := net.ResolveUDPAddr("udp", relayAddr)
	if err != nil {
		return nil, fmt.Errorf("resolving relay: %w", err)
	}
	myUDP, err := net.ListenUDP("udp", &net.UDPAddr{Port: 0})
	if err != nil {
		return nil, fmt.Errorf("local UDP: %w", err)
	}
	iceconn.SizeBuffers(myUDP) // bursts at relay speed overflow the OS default
	rc := relay.NewClient(myUDP, relayUDPAddr, tok).WithPeerID(id)
	regCtx, cancel := context.WithTimeout(ctx, relayUDPWait)
	defer cancel()
	if err := rc.Register(regCtx); err != nil {
		_ = rc.Close()
		return nil, err
	}
	return rc, nil
}

// validateRelayAddr refuses a relay address the signaling server chose
// unless it is the same host we trusted enough to speak signaling to, or a
// public address. relayAddrFor normally pairs the client's Host with the
// relay's UDP port, so the trusted case is exact-host equality — even for a
// single-box deploy whose server host is loopback or a LAN IP. Anything else
// is a redirect we didn't ask for: a hostile/misconfigured server could
// otherwise aim our QUIC dialer at loopback, RFC1918, link-local, multicast,
// or a cloud-metadata address.
func validateRelayAddr(relayAddr, serverHost string) error {
	host, port, err := net.SplitHostPort(relayAddr)
	if err != nil {
		return fmt.Errorf("relay address %q: %w", relayAddr, err)
	}
	if host == "" || port == "" {
		return fmt.Errorf("relay address %q: missing host or port", relayAddr)
	}
	if serverHost != "" && strings.EqualFold(host, serverHost) {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil {
		// A name pointing somewhere other than our server. Resolving it
		// would invite DNS-rebinding, and the supported relay layout never
		// advertises a different host, so refuse.
		return fmt.Errorf("relay address %q: host is not the signaling server %q", relayAddr, serverHost)
	}
	if unsafeRelayIP(ip) {
		return fmt.Errorf("relay address %q: refusing non-public relay host", relayAddr)
	}
	return nil
}

// unsafeRelayIP reports whether ip is anything other than a globally
// routable address — the set a relay must never redirect a client to.
func unsafeRelayIP(ip net.IP) bool {
	return ip.IsUnspecified() || ip.IsLoopback() || ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsInterfaceLocalMulticast()
}

// linkViaInternet turns a successful join into a recvLink: ICE direct
// first (receiver = controlled, following the sender's choice), relay on
// failure. The relay is prepared while ICE runs (see prepareRelay). The
// link dials QUIC over the established PacketConn.
func linkViaInternet(ctx context.Context, f *flags, client *signaling.Client, joined *server.JoinSessionResponse) (*recvLink, error) {
	if joined.PeerBrowser {
		pc, werr := tryWebRTCOffer(ctx, client, joined.RelayAddr, joined.SessionID, joined.RoleToken)
		if werr == nil {
			tr := quicconn.NewTransport(pc)
			return &recvLink{
				path: connpath.Info{Kind: connpath.KindDirectNAT},
				dial: func(ctx context.Context, secret string) (*quicconn.AcceptResult, error) {
					return dialOverTransport(ctx, tr, secret)
				},
				close: func() {
					_ = tr.Close()
					_ = pc.Close()
				},
			}, nil
		}
		if f.debug && !f.quiet {
			uxlog.Debug(fmt.Sprintf("WebRTC failed: %v", werr))
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if joined.RelayForwardingDisabled {
			return nil, fmt.Errorf("%w: WebRTC direct connection failed and this server has relay forwarding disabled", fserrors.ErrConnectFailed)
		}
		pc2, path2, err := allocAndDialRelay(ctx, client, joined.SessionID, joined.RoleToken)
		if err != nil {
			return nil, err
		}
		tr := quicconn.NewTransport(pc2)
		return &recvLink{
			path:  path2,
			relay: &relayProbe{client: client, sessionID: joined.SessionID, roleToken: joined.RoleToken},
			dial: func(ctx context.Context, secret string) (*quicconn.AcceptResult, error) {
				return dialOverTransport(ctx, tr, secret)
			},
			close: func() {
				_ = tr.Close()
				_ = pc2.Close()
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
			return dialOverTransport(ctx, tr, secret)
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

// dialOverTransport is one QUIC dial plus the receiver PAKE over an
// established ICE or relay PacketConn.
func dialOverTransport(ctx context.Context, tr *quic.Transport, secret string) (*quicconn.AcceptResult, error) {
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	// The PacketConn ignores the dial address (both relay.Conn and our
	// iceOwningConn route via fixed underlying paths). quic-go uses the
	// address as a per-peer routing tag — the shared synthetic value
	// suffices. See relay.SyntheticPeer.
	qc, err := tr.Dial(dialCtx, relay.SyntheticPeer, quicconn.ReceiverTLSConfig(), quicconn.QuicConfig())
	if err != nil {
		return nil, fmt.Errorf("QUIC dial: %w", err)
	}
	// ReceiverHandshake bounds itself by HandshakeTimeout: a stalled peer
	// or a hostile relay can't hang the receiver.
	return quicconn.ReceiverHandshakeOver(ctx, tr, qc, secret)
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

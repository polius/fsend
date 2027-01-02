package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/polius/fsend/internal/connpath"
	"github.com/polius/fsend/internal/iceconn"
	"github.com/polius/fsend/internal/server"
)

// ICE timing defaults and path-choice protocol markers.
const (
	ICEBudget            = 5 * time.Second
	DefaultNoSrflxCutoff = 1500 * time.Millisecond
	PathDecisionWait     = 5 * time.Second
	PathChoicePrefix     = "fsend-path "
	PathChoiceICE        = PathChoicePrefix + "ice"
	PathChoiceRelay      = PathChoicePrefix + "relay"
)

// ICEOptions configures ICE.
type ICEOptions struct {
	Connection       iceconn.Options
	Controlling      bool
	Debugf           func(format string, args ...any)
	Budget           time.Duration
	NoSrflxCutoff    time.Duration
	PathDecisionWait time.Duration
}

// PublishPathChoice tells the receiver which path the sender committed to.
// Best effort: without it the receiver falls back to its own ICE outcome.
func PublishPathChoice(ctx context.Context, ch *SignalChannel, choice string) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_ = ch.SendControl(ctx, choice)
}

// ICE runs the full ICE handshake: starts an agent, pumps local candidates
// out via signaling, pulls remote candidates in via signaling, and drives
// Dial/Accept under a single budget timeout.
//
// Returns a net.PacketConn ready for quic.Transport, plus a classified
// connpath.Info derived from the selected candidate pair, on success. On
// failure, the agent is closed and the caller falls back to relay.
//
// Controlling=true → sender role: calls Dial, then publishes its path
// choice. Controlling=false → receiver role: calls Accept, and follows the
// sender's published choice, so the two never split between ICE and the
// relay when ICE completes right at the budget edge.
func ICE(parent context.Context, ch *SignalChannel, opts ICEOptions) (net.PacketConn, connpath.Info, error) {
	debugf := func(format string, args ...any) {
		if opts.Debugf != nil {
			opts.Debugf(format, args...)
		}
	}
	budget := opts.Budget
	if budget <= 0 {
		budget = ICEBudget
	}
	decisionWait := opts.PathDecisionWait
	if decisionWait <= 0 {
		decisionWait = PathDecisionWait
	}
	cutoff := opts.NoSrflxCutoff
	if cutoff <= 0 {
		cutoff = DefaultNoSrflxCutoff
	}
	if !opts.Controlling {
		budget += decisionWait
	}
	ctx, cancel := context.WithTimeout(parent, budget)
	defer cancel()

	agent, err := iceconn.New(opts.Connection)
	if err != nil {
		if opts.Controlling {
			PublishPathChoice(parent, ch, PathChoiceRelay)
		}
		return nil, connpath.Info{}, fmt.Errorf("agent: %w", err)
	}

	// Pump local candidates out and remote candidates in via signed
	// signaling envelopes; the channel verifies every inbound signature
	// before this loop parses it.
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
			if err := ch.SendCandidates(pumpCtx, batch); err != nil {
				// Best-effort: pion's ICE will keep going with whatever
				// candidates have already crossed.
				debugf("ICE send candidates failed: %v", err)
			}
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		// Poll every 200ms for newly signed envelopes from the peer.
		t := time.NewTicker(200 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-pumpCtx.Done():
				return
			case <-t.C:
			}
			signals, err := ch.Pull(pumpCtx)
			if err != nil {
				if pumpCtx.Err() == nil {
					debugf("ICE pull signals failed: %v", err)
				}
				continue
			}
			for _, signal := range signals {
				switch signal.Kind {
				case SignalKindControl:
					var msg server.ControlMessage
					if json.Unmarshal(signal.Body, &msg) != nil {
						continue
					}
					if strings.HasPrefix(msg.Control, PathChoicePrefix) {
						select {
						case decision <- msg.Control:
						default:
						}
					}
				case SignalKindCandidate:
					var msg server.CandidatesPushRequest
					if json.Unmarshal(signal.Body, &msg) != nil {
						continue
					}
					for _, cstr := range msg.Candidates {
						debugf("ICE remote candidate: %s", cstr)
						if isSrflx(cstr) {
							srflx.Store(true)
						}
						if err := agent.AddRemoteCandidate(cstr); err != nil {
							debugf("ICE remote candidate rejected: %v", err)
						}
					}
				}
			}
		}
	}()

	var (
		conn    net.PacketConn
		dialErr error
	)
	if opts.Controlling {
		dctx, dcancel := context.WithTimeout(ctx, budget)
		// A peer that cannot do ICE (a relay-only client) publishes the relay
		// choice up front; stop waiting for a direct path as soon as it
		// arrives.
		stopDecisionWatch := make(chan struct{})
		go func() {
			select {
			case c := <-decision:
				if c == PathChoiceRelay {
					debugf("ICE: remote peer requested relay; skipping direct wait")
					dcancel()
				}
			case <-stopDecisionWatch:
			}
		}()
		cutoffTimer := time.AfterFunc(cutoff, func() {
			if !srflx.Load() {
				debugf("ICE: no server-reflexive candidate on either side after %s; using the relay", cutoff)
				dcancel()
			}
		})
		conn, dialErr = agent.Dial(dctx)
		close(stopDecisionWatch)
		cutoffTimer.Stop()
		dcancel()
		if dialErr == nil {
			if _, _, ok := agent.SelectedPair(); !ok {
				dialErr = errors.New("ice: no selected candidate pair")
			}
		}
		choice := PathChoiceICE
		if dialErr != nil {
			choice = PathChoiceRelay
		}
		PublishPathChoice(parent, ch, choice)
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
// (budget + decisionWait). No choice by then: trust our own result.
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
		case choice == PathChoiceRelay:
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
		case got != nil && (choice == PathChoiceICE || got.err != nil):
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

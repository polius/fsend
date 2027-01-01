package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/connpath"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/iceconn"
	"github.com/polius/fsend/internal/landisc"
	"github.com/polius/fsend/internal/quicconn"
	"github.com/polius/fsend/internal/resume"
	"github.com/polius/fsend/internal/retry"
	"github.com/polius/fsend/internal/server"
	"github.com/polius/fsend/internal/session"
	"github.com/polius/fsend/internal/signaling"
)

// ReceivePhase identifies a receiver discovery/transfer phase for the adapter.
type ReceivePhase int

// Receiver discovery and transfer phases.
const (
	PhaseServer ReceivePhase = iota
	PhaseLAN
	PhaseChecking
	PhaseReconnecting
)

// ReceiveNoticeKind identifies receiver-side status notices.
type ReceiveNoticeKind int

// Receiver notices.
const (
	NoticeReconnecting ReceiveNoticeKind = iota
	NoticeLANFallback
)

// ReceiveNotice is a typed receiver status event.
type ReceiveNotice struct {
	Kind ReceiveNoticeKind
	Err  error
}

const (
	defaultLANQueryWindow      = 2500 * time.Millisecond
	defaultLANHeadStart        = 300 * time.Millisecond
	defaultLANFirstDialTimeout = 2 * time.Second
	defaultTCPConnectTimeout   = 300 * time.Millisecond
	defaultJoinRetryBudget     = 6 * time.Second
	defaultResumeJoinBudget    = 90 * time.Second
	// defaultCandidateTrialTimeout bounds one candidate's Pair + path setup +
	// PAKE. Receiver ICE can consume its 10s budget and the QUIC handshake
	// another 10s, so a 10s whole-trial timeout could cut off a legitimate
	// slow relay path; hedge starts the next candidate after 1.5s instead.
	defaultCandidateTrialTimeout = 25 * time.Second
	// defaultCandidatePhaseBudget bounds one candidate-trial pass, including
	// hedging across a large/dead room list. With eight concurrent trials of
	// 25s each, 90s covers a full default 16-slot room even if every
	// candidate stalls (plus the 1.5s hedge stagger and a scheduling margin).
	// The room-wait budget stays short for the common "no sender yet" case;
	// a real candidate still gets the full path allowance.
	defaultCandidatePhaseBudget = 90 * time.Second
	// defaultCandidateHedgeDelay starts the next untried candidate when the
	// current one is slow. Fast PAKE failures advance immediately, so normal
	// collisions stay sequential; a dead candidate cannot block the true
	// sender later in the list for its full timeout.
	defaultCandidateHedgeDelay = 1500 * time.Millisecond
	defaultMaxRepairRounds     = 2
)

// receiverPairBudget caps PAKE handshakes the receiver starts against room
// candidates. The sender already has the same per-code budget; without a
// receiver-side cap a malicious pairing server could return endless fake
// candidates and use the receiver as an online guessing oracle without ever
// touching the sender. Attempts are reserved before Dial so hedged
// concurrency cannot overshoot the cap: at most MaxPairAuthFailures
// handshakes start per receive attempt.
type receiverPairBudget struct {
	mu       sync.Mutex
	attempts int
}

// allow reserves one candidate PAKE handshake, returning false once the cap
// is spent.
func (b *receiverPairBudget) allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.attempts >= session.MaxPairAuthFailures {
		return false
	}
	b.attempts++
	return true
}

// exhausted reports whether the attempt cap has been reached.
func (b *receiverPairBudget) exhausted() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.attempts >= session.MaxPairAuthFailures
}

// RelayProbe identifies a relay allocation for eviction classification.
type RelayProbe struct {
	Client    *signaling.Client
	SessionID string
	RoleToken string
}

// Link is one route to the sender.
type Link struct {
	Path    connpath.Info
	First   *quicconn.AcceptResult
	Dial    func(ctx context.Context, secret string) (*quicconn.AcceptResult, error)
	Close   func()
	Relay   *RelayProbe
	LAN     bool
	Release func()
}

// ReceiveRequest is the policy input for a receiver.
type ReceiveRequest struct {
	Code         string
	PathMode     PathMode
	Sink         bool
	NewSignaling func() (*signaling.Client, error)
	Debugf       func(format string, args ...any)
	LoadResume   func(code string) (resume.Key, bool)
	SaveResume   func(code string, key resume.Key)
	ForgetResume func(code string)
	Hooks        ReceiveHooks
	DisableLAN   bool
}

// ReceiveHooks are receiver behavior callbacks.
type ReceiveHooks struct {
	OnPhase      func(ReceivePhase)
	OnNotice     func(ReceiveNotice)
	OnJoinWait   func(retryClaimed bool)
	OnJoinJoined func()
	OnLink       func(path connpath.Info, lan bool)
	OnRetry      func(attempt int, wait time.Duration, lastErr error)
	RunReceive   func(ctx context.Context, res *quicconn.AcceptResult, path connpath.Info, attempt int) error
}

type recvSessionState struct {
	code    string
	key     resume.Key
	resumed bool
	req     ReceiveRequest
}

func newRecvSessionState(req ReceiveRequest) *recvSessionState {
	if req.LoadResume != nil {
		if k, ok := req.LoadResume(req.Code); ok {
			return &recvSessionState{code: req.Code, key: k, resumed: true, req: req}
		}
	}
	return &recvSessionState{code: req.Code, key: resume.CodeKey(req.Code), req: req}
}

func (rs *recvSessionState) paired(binding []byte) {
	if rs.resumed {
		return
	}
	rs.key, rs.resumed = resume.FromBinding(binding), true
	if rs.req.SaveResume != nil {
		rs.req.SaveResume(rs.code, rs.key)
	}
}

// Receive runs the complete discovery, repair and in-place retry policy.
func Receive(ctx context.Context, req ReceiveRequest) error {
	codeStr := req.Code
	if err := code.Validate(codeStr); err != nil {
		return fserrors.ErrInvalidCodeFormat
	}
	req.Code = codeStr
	rs := newRecvSessionState(req)
	maxRounds := defaultMaxRepairRounds
	var dropErr error
	for round := 0; ; round++ {
		link, err := discoverSender(ctx, req, rs)
		if err != nil {
			if dropErr != nil && ctx.Err() == nil {
				return dropErr
			}
			return err
		}
		if req.Hooks.OnLink != nil {
			req.Hooks.OnLink(link.Path, link.LAN)
		}
		if req.Hooks.OnPhase != nil {
			req.Hooks.OnPhase(PhaseChecking)
		}
		err = receiveOver(ctx, req, rs, link, round < maxRounds)
		if link.Close != nil {
			link.Close()
		}
		if err == nil {
			if req.ForgetResume != nil {
				req.ForgetResume(req.Code)
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if req.Sink || round >= maxRounds || !rs.resumed || !errors.Is(err, fserrors.ErrTransientFailure) {
			return err
		}
		dropErr = err
		if req.Hooks.OnNotice != nil {
			req.Hooks.OnNotice(ReceiveNotice{Kind: NoticeReconnecting, Err: err})
		}
		if req.Hooks.OnPhase != nil {
			req.Hooks.OnPhase(PhaseReconnecting)
		}
	}
}

func discoverSender(ctx context.Context, req ReceiveRequest, rs *recvSessionState) (*Link, error) {
	// rs.key is replaced by rs.paired once a transfer succeeds. Trials and
	// the LAN query run in goroutines that can outlive this call, so read
	// the key once here instead of racing with that update.
	rendezvous, secret := rs.key.Rendezvous, rs.key.Secret
	var race <-chan session.LANResult
	var cancelLAN = func() {}
	if req.PathMode == PathLocal || !req.DisableLAN {
		lanCtx, cancel := context.WithCancel(ctx)
		cancelLAN = cancel
		lanCh := make(chan session.LANResult, 1)
		window := defaultLANQueryWindow
		go func() {
			q, err := landisc.Query(lanCtx, rendezvous, window)
			lanCh <- session.LANResult{Query: q, Err: err}
		}()
		if req.PathMode == PathLocal {
			select {
			case r := <-lanCh:
				if r.Err == nil && r.Query != nil {
					if link := dialLAN(ctx, req, rs, r.Query); link != nil {
						cancel()
						return link, nil
					}
				}
			case <-ctx.Done():
				cancel()
				return nil, ctx.Err()
			}
			cancel()
			return nil, fmt.Errorf("%w: not found on the local network (--local)", fserrors.ErrCodeNotFound)
		}
		head := time.NewTimer(defaultLANHeadStart)
		defer head.Stop()
		race = (<-chan session.LANResult)(lanCh)
		select {
		case r := <-lanCh:
			race = nil
			if r.Err == nil && r.Query != nil {
				if link := dialLAN(ctx, req, rs, r.Query); link != nil {
					cancel()
					return link, nil
				}
			}
		case <-head.C:
		case <-ctx.Done():
			cancel()
			return nil, ctx.Err()
		}
	}
	defer cancelLAN()

	if req.Hooks.OnPhase != nil {
		req.Hooks.OnPhase(PhaseServer)
	}
	client, err := req.NewSignaling()
	if err != nil {
		return nil, err
	}
	budget := defaultJoinRetryBudget
	if rs.resumed {
		budget = defaultResumeJoinBudget
	}
	var trialMu sync.Mutex
	var matched *Link
	var lastPathErr error
	var pairBudget receiverPairBudget
	notePathErr := func(err error) {
		trialMu.Lock()
		lastPathErr = err
		trialMu.Unlock()
	}
	// discardMatched closes and releases a link that won a candidate race
	// after the join took a terminal error or selected a LAN hit instead.
	discardMatched := func() {
		trialMu.Lock()
		m := matched
		matched = nil
		trialMu.Unlock()
		if m == nil {
			return
		}
		if m.First != nil {
			m.First.Close()
		}
		if m.Close != nil {
			m.Close()
		}
		if m.Release != nil {
			m.Release()
		}
	}
	opts := session.JoinOptions{
		Budget:      budget,
		TrialBudget: defaultCandidatePhaseBudget,
		LAN:         race,
		HedgeDelay:  defaultCandidateHedgeDelay,
		Try: func(ctx context.Context, cand server.Candidate) (session.CandidateOutcome, error) {
			if pairBudget.exhausted() {
				return session.CandidateOutcome{}, fserrors.ErrTooManyPairingFailures
			}
			candCtx, cancel := context.WithTimeout(ctx, defaultCandidateTrialTimeout)
			defer cancel()
			joined, err := client.Pair(candCtx, cand.SessionID)
			if err != nil {
				if ctx.Err() != nil {
					return session.CandidateOutcome{}, ctx.Err()
				}
				if candCtx.Err() != nil {
					notePathErr(fmt.Errorf("%w: candidate pairing timed out", fserrors.ErrConnectFailed))
					return session.CandidateOutcome{}, nil
				}
				if errors.Is(err, fserrors.ErrCodeAlreadyClaimed) || errors.Is(err, fserrors.ErrCodeNotFound) {
					// Stale candidate (paired/removed since the lookup): try
					// the next one, or refresh the room on the retry pass.
					return session.CandidateOutcome{}, nil
				}
				return session.CandidateOutcome{}, err
			}
			link, err := linkViaInternet(candCtx, req, client, joined)
			if err != nil {
				releaseCandidate(client, joined)
				if ctx.Err() != nil {
					return session.CandidateOutcome{}, ctx.Err()
				}
				if candCtx.Err() != nil {
					notePathErr(fmt.Errorf("%w: candidate path timed out", fserrors.ErrConnectFailed))
					return session.CandidateOutcome{}, nil
				}
				notePathErr(err)
				return session.CandidateOutcome{}, nil
			}
			if !pairBudget.allow() {
				link.Close()
				releaseCandidate(client, joined)
				return session.CandidateOutcome{}, fserrors.ErrTooManyPairingFailures
			}
			res, err := link.Dial(candCtx, secret)
			if err != nil {
				link.Close()
				releaseCandidate(client, joined)
				if ctx.Err() != nil {
					return session.CandidateOutcome{}, ctx.Err()
				}
				if candCtx.Err() != nil {
					notePathErr(fmt.Errorf("%w: candidate handshake timed out", fserrors.ErrConnectFailed))
					return session.CandidateOutcome{}, nil
				}
				if errors.Is(err, fserrors.ErrIncompatibleVersion) {
					return session.CandidateOutcome{}, err
				}
				// A wrong candidate fails PAKE (ErrPeerAuthFailed) or times
				// out unconfirmed. Remember it for this pass so we do not
				// re-pair it. The attempt was reserved before Dial, so a
				// malicious server cannot use fake candidates to test secrets
				// against the receiver past the cap.
				if errors.Is(err, fserrors.ErrPeerAuthFailed) || errors.Is(err, quicconn.ErrUnconfirmed) {
					if pairBudget.exhausted() {
						return session.CandidateOutcome{}, fserrors.ErrTooManyPairingFailures
					}
					return session.CandidateOutcome{AuthFailed: true}, nil
				}
				notePathErr(err)
				return session.CandidateOutcome{}, nil
			}
			if ctx.Err() != nil {
				res.Close()
				link.Close()
				releaseCandidate(client, joined)
				return session.CandidateOutcome{}, ctx.Err()
			}
			link.First = res
			link.Release = func() { releaseCandidate(client, joined) }
			trialMu.Lock()
			if matched == nil {
				matched = link
				trialMu.Unlock()
				return session.CandidateOutcome{Matched: true}, nil
			}
			trialMu.Unlock()
			// Duplicate matching responder: this one lost the race.
			res.Close()
			link.Close()
			releaseCandidate(client, joined)
			return session.CandidateOutcome{}, nil
		},
		OnWait: func() {
			if req.Hooks.OnJoinWait != nil {
				req.Hooks.OnJoinWait(rs.resumed)
			}
		},
		OnJoined: func() {
			if req.Hooks.OnJoinJoined != nil {
				req.Hooks.OnJoinJoined()
			}
		},
	}
	for {
		lanHit, err := session.JoinRace(ctx, client, rendezvous, opts)
		if lanHit != nil {
			discardMatched()
			cancelLAN()
			if link := dialLAN(ctx, req, rs, lanHit); link != nil {
				return link, nil
			}
			opts.LAN = nil
			continue
		}
		if err != nil {
			discardMatched()
			trialMu.Lock()
			pe := lastPathErr
			trialMu.Unlock()
			if pe != nil && errors.Is(err, fserrors.ErrCodeNotFound) {
				return nil, pe
			}
			return nil, err
		}
		cancelLAN()
		trialMu.Lock()
		m := matched
		trialMu.Unlock()
		if m != nil {
			return m, nil
		}
		return nil, fserrors.ErrCodeNotFound
	}
}

func releaseCandidate(client *signaling.Client, joined *server.JoinSessionResponse) {
	if joined == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultSessionDeleteTimeout)
	defer cancel()
	_ = client.Release(ctx, joined.SessionID, joined.RoleToken)
}

func dialLAN(ctx context.Context, req ReceiveRequest, rs *recvSessionState, q *landisc.QueryResult) *Link {
	addr := net.JoinHostPort(q.IP.String(), strconv.Itoa(q.Port))
	if req.Debugf != nil {
		req.Debugf("sender address: %s", addr)
	}
	if req.Hooks.OnPhase != nil {
		req.Hooks.OnPhase(PhaseLAN)
	}
	first, err := dialLANRoute(ctx, req, addr, rs.key.Secret, defaultLANFirstDialTimeout)
	if err != nil {
		if req.Hooks.OnNotice != nil {
			req.Hooks.OnNotice(ReceiveNotice{Kind: NoticeLANFallback, Err: err})
		}
		return nil
	}
	return &Link{
		Path:  connpath.FromLAN(),
		LAN:   true,
		First: first,
		Dial: func(ctx context.Context, secret string) (*quicconn.AcceptResult, error) {
			return dialLANRoute(ctx, req, addr, secret, quicconn.HandshakeTimeout)
		},
		Close: func() {},
	}
}

func dialLANRoute(ctx context.Context, req ReceiveRequest, addr, secret string, quicConnect time.Duration) (*quicconn.AcceptResult, error) {
	res, err := quicconn.DialTCP(ctx, addr, secret, defaultTCPConnectTimeout)
	if err == nil {
		if req.Debugf != nil {
			req.Debugf("route: TCP")
		}
		return res, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if tcpAnswerIsFinal(err) {
		return nil, err
	}
	if req.Debugf != nil {
		req.Debugf("route: QUIC (no TCP route: %v)", err)
	}
	return quicconn.DialTimeout(ctx, addr, secret, quicConnect)
}

func tcpAnswerIsFinal(err error) bool {
	if (errors.Is(err, fserrors.ErrPeerAuthFailed) || errors.Is(err, fserrors.ErrIncompatibleVersion)) &&
		!errors.Is(err, quicconn.ErrTCPData) {
		return true
	}
	return errors.Is(err, quicconn.ErrUnconfirmed)
}

func linkViaInternet(ctx context.Context, req ReceiveRequest, client *signaling.Client, joined *server.JoinSessionResponse) (*Link, error) {
	stun := stunAddrForICE(ctx, client, joined.RelayAddr, joined.SessionID, joined.RoleToken)
	var prep *relayPrep
	if !joined.RelayForwardingDisabled && req.PathMode != PathDirect {
		prep = prepareRelay(ctx, client, joined.SessionID, joined.RoleToken)
	}
	pc, pathInfo, iceErr := session.ICE(ctx, client, joined.SessionID, joined.RoleToken, session.ICEOptions{
		Connection: iceconn.Options{
			LocalUfrag:  joined.YourIceCredentials.Ufrag,
			LocalPwd:    joined.YourIceCredentials.Pwd,
			RemoteUfrag: joined.PeerIceCredentials.Ufrag,
			RemotePwd:   joined.PeerIceCredentials.Pwd,
			STUNAddr:    stun,
		},
		Controlling: false,
		Debugf:      req.Debugf,
	})
	var probe *RelayProbe
	if iceErr == nil {
		prep.discard()
	} else {
		if req.Debugf != nil {
			req.Debugf("ICE failed: %v", iceErr)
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
			pc, pathInfo, err = prep.wait()
		} else {
			pc, pathInfo, err = session.AllocateAndDialRelay(ctx, client, joined.SessionID, joined.RoleToken, session.DefaultRelayOptions())
		}
		if err != nil {
			return nil, err
		}
		probe = &RelayProbe{Client: client, SessionID: joined.SessionID, RoleToken: joined.RoleToken}
	}
	pc = wrapPC(pc)
	tr := quicconn.NewTransport(pc)
	return &Link{
		Path:  pathInfo,
		Relay: probe,
		Dial: func(ctx context.Context, secret string) (*quicconn.AcceptResult, error) {
			return session.DialQUICReceiver(ctx, tr, secret)
		},
		Close: func() {
			_ = tr.Close()
			_ = pc.Close()
		},
	}, nil
}

func receiveOver(ctx context.Context, req ReceiveRequest, rs *recvSessionState, link *Link, canRediscover bool) error {
	opts := retry.Options{OnRetry: req.Hooks.OnRetry}
	if req.Sink {
		opts.Attempts = 1
	}
	isTransient := func(err error) bool {
		if errors.Is(err, quicconn.ErrUnconfirmed) || errors.Is(err, fserrors.ErrPeerAuthFailed) {
			return false
		}
		return !errors.Is(err, errRouteGone) && retry.IsTransient(err)
	}
	err := retry.WithBackoff(ctx, opts, isTransient, func(attempt int) error {
		res := link.First
		link.First = nil
		if res == nil {
			var err error
			res, err = link.Dial(ctx, rs.key.Secret)
			if err != nil {
				if canRediscover && rs.resumed && isTransient(err) {
					return fmt.Errorf("%w: %w: dialing sender: %v", fserrors.ErrTransientFailure, errRouteGone, err)
				}
				return fmt.Errorf("dialing sender: %w", err)
			}
		}
		defer res.Close()
		rs.paired(res.Streams.Binding)
		if req.Hooks.RunReceive == nil {
			return errors.New("client: RunReceive hook is required")
		}
		return req.Hooks.RunReceive(ctx, res, link.Path, attempt)
	})
	if err != nil && link.Relay != nil && ctx.Err() == nil {
		err = ClassifyRelayDrop(ctx, link.Relay.Client, link.Relay.SessionID, link.Relay.RoleToken, err)
	}
	return err
}

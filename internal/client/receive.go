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
	defaultLANQueryWindow      = 1500 * time.Millisecond
	defaultLANHeadStart        = 300 * time.Millisecond
	defaultLANFirstDialTimeout = 2 * time.Second
	defaultTCPConnectTimeout   = 300 * time.Millisecond
	defaultJoinRetryBudget     = 6 * time.Second
	defaultResumeJoinBudget    = 90 * time.Second
	// defaultCandidateTrialTimeout bounds one candidate's path setup + PAKE.
	// A live candidate normally finishes in a few seconds (direct ICE or the
	// sender's relay choice); a dead/stalled candidate would otherwise hold
	// the receiver for ICE+decision+dial timeouts (~25s) per candidate.
	defaultCandidateTrialTimeout = 10 * time.Second
	// defaultCandidateHedgeDelay starts the next untried candidate when the
	// current one is slow. Fast PAKE failures advance immediately, so normal
	// collisions stay sequential; a dead candidate cannot block the true
	// sender later in the list for its full timeout.
	defaultCandidateHedgeDelay = 1500 * time.Millisecond
	defaultMaxRepairRounds     = 2
)

// RelayProbe identifies a relay allocation for eviction classification.
type RelayProbe struct {
	Client    *signaling.Client
	SessionID string
	RoleToken string
}

// Link is one route to the sender.
type Link struct {
	Path  connpath.Info
	First *quicconn.AcceptResult
	Dial  func(ctx context.Context, secret string) (*quicconn.AcceptResult, error)
	Close func()
	Relay *RelayProbe
	LAN   bool
	Leave func()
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
		if err != nil && !rs.resumed && link.Leave != nil {
			link.Leave()
		}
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
	var race <-chan session.LANResult
	var cancelLAN = func() {}
	if req.PathMode == PathLocal || !req.DisableLAN {
		lanCtx, cancel := context.WithCancel(ctx)
		cancelLAN = cancel
		lanCh := make(chan session.LANResult, 1)
		window := defaultLANQueryWindow
		go func() {
			q, err := landisc.Query(lanCtx, rs.key.Rendezvous, rs.key.Secret, window)
			lanCh <- session.LANResult{Results: q, Err: err}
		}()
		if req.PathMode == PathLocal {
			select {
			case r := <-lanCh:
				if r.Err == nil {
					if link := dialLANCandidates(ctx, req, rs, r.Results); link != nil {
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
			if r.Err == nil {
				if link := dialLANCandidates(ctx, req, rs, r.Results); link != nil {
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
	notePathErr := func(err error) {
		trialMu.Lock()
		lastPathErr = err
		trialMu.Unlock()
	}
	opts := session.JoinOptions{
		Budget:     budget,
		LAN:        race,
		HedgeDelay: defaultCandidateHedgeDelay,
		Try: func(ctx context.Context, cand server.Candidate) (bool, error) {
			candCtx, cancel := context.WithTimeout(ctx, defaultCandidateTrialTimeout)
			defer cancel()
			joined, err := client.Pair(candCtx, cand.SessionID)
			if err != nil {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				if candCtx.Err() != nil {
					notePathErr(fmt.Errorf("%w: candidate pairing timed out", fserrors.ErrConnectFailed))
					return false, nil
				}
				if errors.Is(err, fserrors.ErrCodeAlreadyClaimed) || errors.Is(err, fserrors.ErrCodeNotFound) {
					// Stale candidate (paired/removed since the lookup): try
					// the next one, or refresh the room on the retry pass.
					return false, nil
				}
				return false, err
			}
			link, err := linkViaInternet(candCtx, req, client, joined)
			if err != nil {
				releaseCandidate(client, joined)
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				if candCtx.Err() != nil {
					notePathErr(fmt.Errorf("%w: candidate path timed out", fserrors.ErrConnectFailed))
					return false, nil
				}
				notePathErr(err)
				return false, nil
			}
			res, err := link.Dial(candCtx, rs.key.Secret)
			if err != nil {
				link.Close()
				releaseCandidate(client, joined)
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				if candCtx.Err() != nil {
					notePathErr(fmt.Errorf("%w: candidate handshake timed out", fserrors.ErrConnectFailed))
					return false, nil
				}
				if errors.Is(err, fserrors.ErrIncompatibleVersion) {
					return false, err
				}
				// A wrong candidate fails PAKE (ErrPeerAuthFailed) or times
				// out unconfirmed; try the next candidate. The sender keeps
				// waiting and its shared budget records the wrong guess.
				if errors.Is(err, fserrors.ErrPeerAuthFailed) || errors.Is(err, quicconn.ErrUnconfirmed) {
					return false, nil
				}
				notePathErr(err)
				return false, nil
			}
			link.First = res
			link.Leave = func() { leaveSession(client, joined, req) }
			trialMu.Lock()
			if matched == nil {
				matched = link
				trialMu.Unlock()
				return true, nil
			}
			trialMu.Unlock()
			// Duplicate matching responder: this one lost the race.
			res.Close()
			link.Close()
			releaseCandidate(client, joined)
			return false, nil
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
		lanResults, err := session.JoinRace(ctx, client, rs.key.Rendezvous, opts)
		if lanResults != nil {
			cancelLAN()
			if link := dialLANCandidates(ctx, req, rs, lanResults); link != nil {
				return link, nil
			}
			opts.LAN = nil
			continue
		}
		if err != nil {
			trialMu.Lock()
			m, pe := matched, lastPathErr
			trialMu.Unlock()
			if pe != nil && errors.Is(err, fserrors.ErrCodeNotFound) && m == nil {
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

func dialLANCandidates(ctx context.Context, req ReceiveRequest, rs *recvSessionState, results []landisc.QueryResult) *Link {
	for i := range results {
		if ctx.Err() != nil {
			return nil
		}
		if link := dialLAN(ctx, req, rs, &results[i]); link != nil {
			return link
		}
	}
	return nil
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

func leaveSession(client *signaling.Client, joined *server.JoinSessionResponse, req ReceiveRequest) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultSessionDeleteTimeout)
	defer cancel()
	_ = client.Delete(ctx, joined.SessionID, joined.RoleToken)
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

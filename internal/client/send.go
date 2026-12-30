// Package client contains the shared send/receive orchestration used by both
// the CLI and the headless Go API. It owns pairing, path selection, retry and
// recovery policy; presentation remains in the adapters.
package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/quic-go/quic-go"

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
	"github.com/polius/fsend/internal/wire"
)

// PathMode selects the pairing paths enabled for a transfer.
type PathMode int

// Pairing path modes.
const (
	PathAuto PathMode = iota
	PathLocal
	PathDirect
	PathRelay
)

// WaitKind identifies a sender waiting-state change for the adapter's UI.
type WaitKind int

// Sender waiting states.
const (
	WaitReceiver WaitKind = iota
	WaitLAN
	WaitServer
)

// NoticeKind identifies a pairing/transfer notice emitted to the adapter.
type NoticeKind int

// Sender notices.
const (
	NoticeServerDown NoticeKind = iota
	NoticeLANUnavailable
	NoticeVanished
	NoticePasswordMiss
	NoticeDrop
)

// Notice is a typed status event. Adapters choose how to present it.
type Notice struct {
	Kind          NoticeKind
	Err           error
	ReceiverClose bool
}

// SendRequest is the policy input for a sender.
type SendRequest struct {
	Mode                 wire.TransferMode
	PathMode             PathMode
	NewSignaling         func() (*signaling.Client, error)
	PairTTL              time.Duration
	ExpiryWarn           time.Duration
	ServerRetryMax       time.Duration
	WaitRetryStep        time.Duration
	MaxConsecFails       int
	SessionWatchEvery    time.Duration
	SessionGoneGrace     time.Duration
	SessionDeleteTimeout time.Duration
	FirstAcceptTimeout   time.Duration
	ReacceptTimeout      time.Duration
	ICEBudget            time.Duration
	NoSrflxCutoff        time.Duration
	PathDecisionWait     time.Duration
	RelayOptions         session.RelayOptions
	Debugf               func(format string, args ...any)
	Hooks                SendHooks
	DisableLAN           bool
}

// SendHooks are behavior callbacks. They do not know about terminal UI.
type SendHooks struct {
	OnCode        func(code string)
	OnWaiting     func(kind WaitKind, remaining time.Duration)
	OnNotice      func(Notice)
	OnConnected   func(path connpath.Info)
	OnRetry       func(attempt int, wait time.Duration, lastErr error)
	OnTransferEnd func(err error)
	// RunTransfer executes transfer.Send on one authenticated connection.
	RunTransfer func(ctx context.Context, res *quicconn.AcceptResult, path connpath.Info, attempt int, charge func() bool) error
}

// SendResult is the outcome of the shared sender orchestration.
type SendResult struct {
	Code string
	Path connpath.Info
}

type senderSession struct {
	mu      sync.Mutex
	key     resume.Key
	resumed bool
	budget  *session.Budget
}

func (s *senderSession) current() (resume.Key, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.key, s.resumed
}

func (s *senderSession) paired(binding []byte) resume.Key {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.resumed {
		s.key = resume.FromBinding(binding)
		s.resumed = true
	}
	return s.key
}

type senderRound struct {
	key    resume.Key
	resume bool
	paired bool
	mu     sync.Mutex
}

func (r *senderRound) consumeCode() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.paired && !r.resume
}

type lanPairing struct {
	listener *quicconn.Listener
	firstRes *quicconn.AcceptResult
	cleanup  func()
}

type internetPairing struct {
	listener  *quicconn.Listener
	firstRes  *quicconn.AcceptResult
	pathInfo  connpath.Info
	cleanup   func()
	sigClient *signaling.Client
	sessionID string
	roleToken string
}

type pairOutcome struct {
	lan    *lanPairing
	server *internetPairing
	err    error
}

func (o pairOutcome) listener() *quicconn.Listener {
	if o.lan != nil {
		return o.lan.listener
	}
	return o.server.listener
}

func (o pairOutcome) firstRes() *quicconn.AcceptResult {
	if o.lan != nil {
		return o.lan.firstRes
	}
	return o.server.firstRes
}

func durationOr(v, def time.Duration) time.Duration {
	if v <= 0 {
		return def
	}
	return v
}

// Send runs the complete pairing and transfer-retry policy.
func Send(ctx context.Context, req SendRequest) (*SendResult, error) {
	hooks := req.Hooks
	shareCode, err := code.Generate()
	if err != nil {
		return nil, fmt.Errorf("generating code: %w", err)
	}
	if hooks.OnCode != nil {
		hooks.OnCode(shareCode)
	}
	sess := &senderSession{key: resume.CodeKey(shareCode), budget: session.NewBudget(shareCode)}
	var lastPath connpath.Info
	var transferDropped bool
	for {
		path, err := runSendRound(ctx, req, hooks, sess)
		if path != (connpath.Info{}) {
			lastPath = path
		}
		if ctx.Err() == nil && sess.budget.Failures() >= session.MaxPairAuthFailures {
			return nil, fserrors.ErrTooManyPairingFailures
		}
		if ctx.Err() == nil && (errors.Is(err, fserrors.ErrWrongPassword) || errors.Is(err, fserrors.ErrPasswordRequired)) {
			if hooks.OnNotice != nil {
				hooks.OnNotice(Notice{Kind: NoticePasswordMiss, Err: err})
			}
			continue
		}
		consumable := req.Mode == wire.ModeStream
		if err == nil || ctx.Err() != nil || consumable ||
			(!errors.Is(err, fserrors.ErrTransientFailure) && !isReceiverClose(err)) {
			if transferDropped && errors.Is(err, fserrors.ErrServerUnreachable) {
				return nil, fmt.Errorf("%w: %v", fserrors.ErrTransientFailure, err)
			}
			return &SendResult{Code: shareCode, Path: lastPath}, err
		}
		transferDropped = true
		if hooks.OnNotice != nil {
			hooks.OnNotice(Notice{Kind: NoticeDrop, Err: err, ReceiverClose: isReceiverClose(err)})
		}
	}
}

func isReceiverClose(err error) bool {
	var appErr *quic.ApplicationError
	if errors.As(err, &appErr) && appErr.Remote {
		return true
	}
	var streamErr *quic.StreamError
	return errors.As(err, &streamErr) && streamErr.Remote
}

func isServerDown(err error) bool { return errors.Is(err, fserrors.ErrServerUnreachable) }

func pickFinalSendError(lanErr, serverErr error) error {
	if isServerDown(serverErr) {
		return serverErr
	}
	if lanErr != nil {
		return lanErr
	}
	return serverErr
}

func drainBoth(lanCh, serverCh <-chan pairOutcome, lanDone, serverDone bool) {
	if !lanDone {
		if res := <-lanCh; res.lan != nil {
			res.lan.cleanup()
		}
	}
	if !serverDone {
		if res := <-serverCh; res.server != nil {
			res.server.cleanup()
		}
	}
}

func drainLoser(lanCh, serverCh <-chan pairOutcome, winner pairOutcome, lanDone, serverDone bool) {
	if winner.lan != nil {
		if serverDone {
			return
		}
		if res := <-serverCh; res.server != nil {
			res.server.cleanup()
		}
		return
	}
	if lanDone {
		return
	}
	if res := <-lanCh; res.lan != nil {
		res.lan.cleanup()
	}
}

// runSendRound runs one pairing race followed by the transfer retry loop.
func runSendRound(ctx context.Context, req SendRequest, hooks SendHooks, sess *senderSession) (connpath.Info, error) {
	pairCtx, cancelPair := context.WithCancel(ctx)
	defer cancelPair()

	charge := func() bool { return sess.budget.FailPassword() }
	key, resumed := sess.current()
	roundInfo := &senderRound{key: key, resume: resumed}

	lanCh := make(chan pairOutcome, 1)
	serverCh := make(chan pairOutcome, 1)
	serverDownCh := make(chan error, 1)
	vanishedCh := make(chan struct{}, 1)

	lanDisabled := req.PathMode == PathDirect || req.PathMode == PathRelay || (req.DisableLAN && req.PathMode != PathLocal)
	serverDisabled := req.PathMode == PathLocal
	if !lanDisabled {
		go func() {
			p, err := pairLAN(pairCtx, key, sess.budget, req)
			lanCh <- pairOutcome{lan: p, err: err}
		}()
	}
	if !serverDisabled {
		var onDown func(error)
		if !lanDisabled {
			onDown = func(err error) {
				select {
				case serverDownCh <- err:
				default:
				}
			}
		}
		go func() {
			onVanished := func() {
				select {
				case vanishedCh <- struct{}{}:
				default:
				}
			}
			p, err := pairInternet(pairCtx, req, roundInfo, sess.budget, onDown, onVanished)
			serverCh <- pairOutcome{server: p, err: err}
		}()
	}

	ttl := req.PairTTL
	if ttl <= 0 {
		ttl = time.Hour
	}
	warn := req.ExpiryWarn
	if warn <= 0 {
		warn = 10 * time.Minute
	}
	deadline := time.Now().Add(ttl)
	ttlTimer := time.NewTimer(ttl)
	defer ttlTimer.Stop()
	var warnTimer *time.Timer
	var warnC <-chan time.Time
	if ttl > warn {
		warnTimer = time.NewTimer(ttl - warn)
		warnC = warnTimer.C
		defer warnTimer.Stop()
	}
	var tickC <-chan time.Time
	var ticker *time.Ticker
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()
	waitKind := WaitReceiver
	notifyWait := func() {
		if hooks.OnWaiting != nil {
			hooks.OnWaiting(waitKind, time.Until(deadline))
		}
	}
	notifyWait()

	var (
		lanDone, serverDone bool
		lanErr, serverErr   error
		serverDownErr       error
		lanDownNoticed      bool
		winner              pairOutcome
		winnerPicked        bool
	)
	lanDone = lanDisabled
	serverDone = serverDisabled

	abort := func(err error) (connpath.Info, error) {
		cancelPair()
		drainBoth(lanCh, serverCh, lanDone, serverDone)
		return connpath.Info{}, err
	}
	noticeServerDown := func(err error) {
		if req.Debugf != nil {
			req.Debugf("server pairing failed: %v", err)
		}
		if serverDownErr != nil || lanDisabled {
			serverDownErr = err
			return
		}
		serverDownErr = err
		if hooks.OnNotice != nil {
			hooks.OnNotice(Notice{Kind: NoticeServerDown, Err: err})
		}
		waitKind = WaitLAN
		notifyWait()
	}

	for !winnerPicked && (!lanDone || !serverDone) {
		select {
		case <-ctx.Done():
			return abort(ctx.Err())
		case <-ttlTimer.C:
			return abort(fserrors.ErrSessionExpired)
		case <-warnC:
			warnC = nil
			ticker = time.NewTicker(time.Minute)
			tickC = ticker.C
			notifyWait()
		case <-tickC:
			notifyWait()
		case <-vanishedCh:
			if hooks.OnNotice != nil {
				hooks.OnNotice(Notice{Kind: NoticeVanished})
			}
			waitKind = WaitReceiver
			notifyWait()
		case err := <-serverDownCh:
			noticeServerDown(err)
			if lanDone && lanErr != nil && !errors.Is(lanErr, context.Canceled) {
				return abort(pickFinalSendError(lanErr, err))
			}
		case res := <-lanCh:
			lanDone = true
			if res.err == nil {
				winner = res
				winnerPicked = true
				continue
			}
			lanErr = res.err
			if errors.Is(lanErr, context.Canceled) {
				continue
			}
			if errors.Is(lanErr, fserrors.ErrTooManyPairingFailures) {
				return abort(lanErr)
			}
			if serverDownErr != nil {
				return abort(pickFinalSendError(lanErr, serverDownErr))
			}
			if !lanDownNoticed && !serverDisabled {
				lanDownNoticed = true
				if hooks.OnNotice != nil {
					hooks.OnNotice(Notice{Kind: NoticeLANUnavailable})
				}
				waitKind = WaitServer
				notifyWait()
			}
		case res := <-serverCh:
			serverDone = true
			if res.err == nil {
				winner = res
				winnerPicked = true
				continue
			}
			serverErr = res.err
			if errors.Is(serverErr, context.Canceled) {
				continue
			}
			if errors.Is(serverErr, fserrors.ErrTooManyPairingFailures) || errors.Is(serverErr, errPairedGone) {
				return abort(serverErr)
			}
			noticeServerDown(serverErr)
		}
	}
	if !winnerPicked {
		return connpath.Info{}, pickFinalSendError(lanErr, serverErr)
	}

	roundInfo.mu.Lock()
	roundInfo.paired = true
	roundInfo.mu.Unlock()
	newKey := sess.paired(winner.firstRes().Streams.Binding)
	winner.listener().SetSecret(newKey.Secret)

	cancelPair()
	var loserDone sync.WaitGroup
	loserDone.Add(1)
	go func() {
		defer loserDone.Done()
		drainLoser(lanCh, serverCh, winner, lanDone, serverDone)
	}()
	defer loserDone.Wait()

	pathInfo := connpath.FromLAN()
	if winner.lan == nil {
		pathInfo = winner.server.pathInfo
	}
	if hooks.OnConnected != nil {
		hooks.OnConnected(pathInfo)
	}
	if winner.lan != nil {
		defer winner.lan.cleanup()
		err := runTransferLoop(ctx, req, hooks, pathInfo, winner.lan.firstRes, func(ctx context.Context) (*quicconn.AcceptResult, error) {
			acceptCtx, cancel := context.WithTimeout(ctx, durationOr(req.ReacceptTimeout, 5*time.Second))
			defer cancel()
			res, err := session.AcceptCounting(acceptCtx, winner.lan.listener, "", nil)
			if err != nil {
				return nil, fmt.Errorf("QUIC accept: %w", err)
			}
			return res, nil
		}, charge)
		if hooks.OnTransferEnd != nil {
			hooks.OnTransferEnd(err)
		}
		return pathInfo, err
	}
	defer winner.server.cleanup()
	err := runTransferLoop(ctx, req, hooks, pathInfo, winner.server.firstRes, func(ctx context.Context) (*quicconn.AcceptResult, error) {
		acceptCtx, cancel := context.WithTimeout(ctx, durationOr(req.ReacceptTimeout, 5*time.Second))
		defer cancel()
		res, err := session.AcceptCounting(acceptCtx, winner.server.listener, "", nil)
		if err != nil {
			return nil, fmt.Errorf("QUIC accept: %w", err)
		}
		return res, nil
	}, charge)
	if pathInfo.Kind == connpath.KindRelay {
		err = ClassifyRelayDrop(ctx, winner.server.sigClient, winner.server.sessionID, winner.server.roleToken, err)
	}
	if hooks.OnTransferEnd != nil {
		hooks.OnTransferEnd(err)
	}
	return pathInfo, err
}

func runTransferLoop(ctx context.Context, req SendRequest, hooks SendHooks, pathInfo connpath.Info, firstRes *quicconn.AcceptResult, reaccept func(context.Context) (*quicconn.AcceptResult, error), charge func() bool) error {
	current := firstRes
	opts := retry.Options{OnRetry: hooks.OnRetry}
	if req.Mode == wire.ModeStream {
		opts.Attempts = 1
	}
	classify := func(err error) bool {
		return !isReceiverClose(err) && !errors.Is(err, errRouteGone) && retry.IsTransient(err)
	}
	if req.Mode == wire.ModeStream {
		classify = retry.IsTransient
	}
	return retry.WithBackoff(ctx, opts, classify, func(attempt int) error {
		if current == nil {
			res, err := reaccept(ctx)
			if err != nil {
				if ctx.Err() == nil && retry.IsTransient(err) {
					return fmt.Errorf("%w: %w: %v", fserrors.ErrTransientFailure, errRouteGone, err)
				}
				return err
			}
			current = res
		}
		res := current
		current = nil
		defer func() {
			if ctx.Err() != nil {
				res.Cancel()
				return
			}
			res.Close()
		}()
		if hooks.RunTransfer == nil {
			return errors.New("client: RunTransfer hook is required")
		}
		return hooks.RunTransfer(ctx, res, pathInfo, attempt, charge)
	})
}

// ListenLANWithRetry binds the deterministic LAN port, adding the TCP route
// when free and retrying briefly while a previous listener drains.
func ListenLANWithRetry(ctx context.Context, port int, secret string) (*quicconn.Listener, error) {
	deadline := time.Now().Add(2 * time.Second)
	for {
		ln, err := quicconn.ListenAddr(":"+strconv.Itoa(port), secret, quicconn.WithPeerFilter(landisc.LocalPeer))
		if err == nil {
			if tl, terr := net.Listen("tcp", ":"+strconv.Itoa(port)); terr == nil {
				if terr := ln.ServeTCP(tl); terr != nil {
					_ = tl.Close()
				}
			}
			return ln, nil
		}
		if time.Now().After(deadline) {
			return ln, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func pairLAN(ctx context.Context, key resume.Key, budget *session.Budget, req SendRequest) (*lanPairing, error) {
	epoch := code.Epoch(time.Now())
	port := landisc.PortForCode(key.Rendezvous, epoch)
	ln, err := ListenLANWithRetry(ctx, port, key.Secret)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", fserrors.ErrLANListenerFailed, err)
	}
	mdnsConn, err := landisc.Announce(key.Rendezvous, epoch, nil)
	if err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("%w: mDNS announce: %v", fserrors.ErrLANListenerFailed, err)
	}
	var once sync.Once
	stop := func() { once.Do(func() { landisc.StopAnnounce(mdnsConn) }) }
	res, err := session.AcceptCounting(ctx, ln, key.Secret, budget)
	stop()
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	return &lanPairing{
		listener: ln,
		firstRes: res,
		cleanup: func() {
			_ = ln.Close()
			res.Close()
		},
	}, nil
}

const maxVanishedReceivers = 3

var errPairedGone = fmt.Errorf("%w: the receiver paired but the connection could not be established", fserrors.ErrConnectFailed)

func pairInternet(ctx context.Context, req SendRequest, round *senderRound, budget *session.Budget, onDown func(error), onVanished func()) (*internetPairing, error) {
	client, err := req.NewSignaling()
	if err != nil {
		return nil, err
	}
	round.mu.Lock()
	key := round.key
	round.mu.Unlock()
	vanished := 0
	waitAgain := func() bool {
		if ctx.Err() != nil || vanished >= maxVanishedReceivers {
			return false
		}
		vanished++
		if onVanished != nil {
			onVanished()
		}
		return true
	}
	for {
		created, err := session.CreateWithRetry(ctx, client, key.Rendezvous, session.CreateOptions{
			RetryTransient: onDown != nil,
			OnDown:         onDown,
			MaxDelay:       durationOr(req.ServerRetryMax, 30*time.Second),
		})
		if err != nil {
			return nil, err
		}
		endSession := func() {
			cctx, cancel := context.WithTimeout(context.Background(), durationOr(req.SessionDeleteTimeout, 3*time.Second))
			defer cancel()
			if round.consumeCode() {
				_ = client.Consume(cctx, created.SessionID, created.RoleToken)
			} else {
				_ = client.Delete(cctx, created.SessionID, created.RoleToken)
			}
		}
		waitResp, err := session.WaitForReceiver(ctx, client, created.Code, session.WaitOptions{
			RetryStep:      durationOr(req.WaitRetryStep, 2*time.Second),
			MaxDelay:       durationOr(req.ServerRetryMax, 30*time.Second),
			MaxConsecFails: req.MaxConsecFails,
			OnDown:         onDown,
		})
		if errors.Is(err, fserrors.ErrSessionExpired) && ctx.Err() == nil {
			continue
		}
		if err != nil {
			endSession()
			return nil, err
		}
		pc, pathInfo, err := establishInternetDataPath(ctx, req, client, created, waitResp)
		if err == nil {
			pc = wrapPC(pc)
		}
		if err != nil {
			if errors.Is(err, fserrors.ErrRelayBudgetExhausted) {
				return nil, err
			}
			endSession()
			if waitAgain() {
				continue
			}
			if ctx.Err() == nil {
				err = fmt.Errorf("%w: %v", errPairedGone, err)
			}
			return nil, err
		}
		acceptCtx, cancelAccept := context.WithTimeout(ctx, durationOr(req.FirstAcceptTimeout, 60*time.Second))
		watched := make(chan struct{})
		go func() {
			defer close(watched)
			watchSessionGone(acceptCtx, client, created, cancelAccept, req)
		}()
		ln, res, teardown, err := session.AcceptSenderQUIC(acceptCtx, pc, key.Secret, budget)
		cancelAccept()
		<-watched
		if err != nil {
			endSession()
			if errors.Is(err, fserrors.ErrTooManyPairingFailures) || errors.Is(err, fserrors.ErrPeerAuthFailed) {
				return nil, err
			}
			if waitAgain() {
				continue
			}
			if ctx.Err() == nil {
				err = fmt.Errorf("%w: %v", errPairedGone, err)
			}
			return nil, err
		}
		return &internetPairing{
			listener:  ln,
			firstRes:  res,
			pathInfo:  pathInfo,
			sigClient: client,
			sessionID: created.SessionID,
			roleToken: created.RoleToken,
			cleanup: func() {
				teardown()
				endSession()
			},
		}, nil
	}
}

func watchSessionGone(ctx context.Context, client *signaling.Client, created *signaling.CreateResult, cancel context.CancelFunc, req SendRequest) {
	every := durationOr(req.SessionWatchEvery, time.Second)
	grace := durationOr(req.SessionGoneGrace, 2*time.Second)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		rctx, rcancel := context.WithTimeout(ctx, durationOr(req.SessionDeleteTimeout, 3*time.Second))
		_, err := client.PullCandidates(rctx, created.SessionID, created.RoleToken, 1<<30)
		rcancel()
		if !errors.Is(err, fserrors.ErrCodeNotFound) {
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(grace):
			cancel()
		}
		return
	}
}

type relayPrep struct {
	done   chan struct{}
	cancel context.CancelFunc
	pc     net.PacketConn
	path   connpath.Info
	err    error
}

func prepareRelay(ctx context.Context, client *signaling.Client, sessionID, roleToken string, opts session.RelayOptions) *relayPrep {
	rctx, cancel := context.WithCancel(ctx)
	p := &relayPrep{done: make(chan struct{}), cancel: cancel}
	go func() {
		defer close(p.done)
		p.pc, p.path, p.err = session.AllocateAndDialRelay(rctx, client, sessionID, roleToken, opts)
	}()
	return p
}

func (p *relayPrep) wait() (net.PacketConn, connpath.Info, error) {
	<-p.done
	p.cancel()
	return p.pc, p.path, p.err
}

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

func establishInternetDataPath(ctx context.Context, req SendRequest, client *signaling.Client, created *signaling.CreateResult, waitResp *server.WaitResponse) (net.PacketConn, connpath.Info, error) {
	if req.PathMode == PathRelay {
		session.PublishPathChoice(ctx, client, created.SessionID, created.RoleToken, session.PathChoiceRelay)
		return session.AllocateAndDialRelay(ctx, client, created.SessionID, created.RoleToken, req.RelayOptions)
	}
	stun := stunAddrForICE(ctx, client, created.RelayAddr, created.SessionID, created.RoleToken)
	var prep *relayPrep
	if req.PathMode != PathDirect && !created.RelayForwardingDisabled {
		prep = prepareRelay(ctx, client, created.SessionID, created.RoleToken, req.RelayOptions)
	}
	conn, pathInfo, err := session.ICE(ctx, client, created.SessionID, created.RoleToken, session.ICEOptions{
		Connection: iceconn.Options{
			LocalUfrag:  created.IceCredentials.Ufrag,
			LocalPwd:    created.IceCredentials.Pwd,
			RemoteUfrag: waitResp.PeerIceCredentials.Ufrag,
			RemotePwd:   waitResp.PeerIceCredentials.Pwd,
			STUNAddr:    stun,
		},
		Controlling:      true,
		Debugf:           req.Debugf,
		Budget:           req.ICEBudget,
		NoSrflxCutoff:    req.NoSrflxCutoff,
		PathDecisionWait: req.PathDecisionWait,
	})
	if err == nil {
		prep.discard()
		return conn, pathInfo, nil
	}
	if req.Debugf != nil {
		req.Debugf("ICE failed: %v", err)
	}
	if req.PathMode == PathDirect {
		return nil, connpath.Info{}, fmt.Errorf("%w: ICE failed under --mode=direct: %v", fserrors.ErrConnectFailed, err)
	}
	if prep == nil {
		return nil, connpath.Info{}, fmt.Errorf("%w: direct connection failed and this server has relay forwarding disabled", fserrors.ErrConnectFailed)
	}
	return prep.wait()
}

func stunAddrForICE(ctx context.Context, client *signaling.Client, advertised, sessionID, roleToken string) string {
	host := client.ServerHost()
	if advertised != "" {
		return session.ValidatedSTUNAddr(advertised, host)
	}
	if alloc, err := client.AllocateRelay(ctx, sessionID, roleToken); err == nil {
		return session.ValidatedSTUNAddr(alloc.RelayAddr, host)
	}
	return ""
}

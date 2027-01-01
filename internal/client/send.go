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

// SendTiming overrides sender wait and retry timings. Zero values use the
// shared defaults.
type SendTiming struct {
	PairTTL           time.Duration
	ExpiryWarn        time.Duration
	ServerRetryMax    time.Duration
	WaitRetryStep     time.Duration
	SessionWatchEvery time.Duration
	SessionGoneGrace  time.Duration
}

// SendRequest is the policy input for a sender.
type SendRequest struct {
	Mode         wire.TransferMode
	PathMode     PathMode
	NewSignaling func() (*signaling.Client, error)
	Timing       SendTiming
	Debugf       func(format string, args ...any)
	Hooks        SendHooks
	DisableLAN   bool
	CodeLength   int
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
	budget  *session.PasswordBudget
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

func (s *senderSession) resetFreshCode(codeStr string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.resumed {
		return
	}
	s.key = resume.CodeKey(codeStr)
	s.budget = session.NewPasswordBudget()
}

type senderRound struct {
	key    resume.Key
	resume bool
	mu     sync.Mutex
}

func (r *senderRound) currentKey() resume.Key {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.key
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

// freshCodeError tells Send to discard an unpublished code after a Create
// conflict or uncertain outcome and retry with a fresh code of the same
// length, preserving the underlying cause for the final error.
type freshCodeError struct{ cause error }

func (e *freshCodeError) Error() string {
	if e.cause != nil {
		return "fresh code required: " + e.cause.Error()
	}
	return "fresh code required"
}

func (e *freshCodeError) Unwrap() error { return e.cause }

func newFreshCodeError(cause error) error { return &freshCodeError{cause: cause} }

func sessionGone(err error) bool {
	return errors.Is(err, fserrors.ErrCodeNotFound) || errors.Is(err, fserrors.ErrSessionExpired)
}

// Send runs the complete pairing and transfer-retry policy.
func Send(ctx context.Context, req SendRequest) (*SendResult, error) {
	hooks := req.Hooks
	codeLength := req.CodeLength
	if codeLength == 0 {
		codeLength = code.DefaultLength
	}
	if !code.ValidLength(codeLength) {
		return nil, code.ErrInvalidLength
	}
	shareCode, err := code.Generate(codeLength)
	if err != nil {
		return nil, fmt.Errorf("generating code: %w", err)
	}
	sess := &senderSession{key: resume.CodeKey(shareCode), budget: session.NewPasswordBudget()}
	var lastPath connpath.Info
	var transferDropped bool
	const freshCodeAttempts = 3
	freshTries := 1
	for {
		path, err := runSendRound(ctx, req, hooks, sess)
		if path != (connpath.Info{}) {
			lastPath = path
		}
		var freshErr *freshCodeError
		if ctx.Err() == nil && errors.As(err, &freshErr) {
			if freshTries < freshCodeAttempts {
				freshTries++
				shareCode, err = code.Generate(codeLength)
				if err != nil {
					return nil, fmt.Errorf("generating code: %w", err)
				}
				sess.resetFreshCode(shareCode)
				continue
			}
			if errors.Is(freshErr.cause, fserrors.ErrCodeAlreadyClaimed) {
				err = fserrors.ErrCodeAlreadyClaimed
			} else {
				err = freshErr.cause
			}
		}
		if ctx.Err() == nil && sess.budget.Failures() >= session.MaxPasswordFailures {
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
			return &SendResult{Code: code.Format(shareCode), Path: lastPath}, err
		}
		transferDropped = true
		if hooks.OnNotice != nil {
			hooks.OnNotice(Notice{Kind: NoticeDrop, Err: err, ReceiverClose: isReceiverClose(err)})
		}
	}
}

// codeGate controls when the share code may be published: after server
// Create returned 2xx, when LAN pairing wins, or on LAN when the server path
// is unavailable/disabled.
type codeGate struct {
	mu         sync.Mutex
	code       string
	onCode     func(string)
	serverDown bool
	lanReady   bool
	published  bool
}

func newCodeGate(codeStr string, onCode func(string), serverUnavailable bool) *codeGate {
	if onCode == nil {
		return nil
	}
	return &codeGate{code: codeStr, onCode: onCode, serverDown: serverUnavailable}
}

func (g *codeGate) publish() {
	if g == nil {
		return
	}
	g.mu.Lock()
	cb := g.onCode
	codeStr := g.code
	publish := !g.published && codeStr != ""
	if publish {
		g.published = true
	}
	g.mu.Unlock()
	if publish && cb != nil {
		cb(codeStr)
	}
}

func (g *codeGate) serverReady() { g.publish() }

func (g *codeGate) serverUnavailable() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.serverDown = true
	publish := g.lanReady && !g.published
	codeStr, cb := g.code, g.onCode
	if publish {
		g.published = true
	}
	g.mu.Unlock()
	if publish && cb != nil {
		cb(codeStr)
	}
}

func (g *codeGate) markLANReady() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.lanReady = true
	publish := g.serverDown && !g.published
	codeStr, cb := g.code, g.onCode
	if publish {
		g.published = true
	}
	g.mu.Unlock()
	if publish && cb != nil {
		cb(codeStr)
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

	charge := func() bool { return sess.budget.Fail() }
	key, resumed := sess.current()
	roundInfo := &senderRound{key: key, resume: resumed}

	lanCh := make(chan pairOutcome, 1)
	serverCh := make(chan pairOutcome, 1)
	serverDownCh := make(chan error, 1)
	vanishedCh := make(chan struct{}, 1)

	lanDisabled := req.PathMode == PathDirect || req.PathMode == PathRelay || (req.DisableLAN && req.PathMode != PathLocal)
	serverDisabled := req.PathMode == PathLocal
	gateCode := ""
	if !resumed {
		gateCode = key.Code
	}
	gate := newCodeGate(gateCode, hooks.OnCode, serverDisabled)
	if !lanDisabled {
		go func() {
			p, err := pairLAN(pairCtx, key, req, gate)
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
			p, err := pairInternet(pairCtx, req, roundInfo, gate, onDown, onVanished)
			serverCh <- pairOutcome{server: p, err: err}
		}()
	}

	ttl := durationOr(req.Timing.PairTTL, DefaultPairTTL)
	warn := durationOr(req.Timing.ExpiryWarn, DefaultExpiryWarn)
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
		gate.serverUnavailable()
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
			var freshErr *freshCodeError
			if errors.As(serverErr, &freshErr) {
				return abort(serverErr)
			}
			if !resumed && errors.Is(serverErr, fserrors.ErrCodeAlreadyClaimed) {
				return abort(newFreshCodeError(serverErr))
			}
			if errors.Is(serverErr, fserrors.ErrTooManyPairingFailures) {
				return abort(serverErr)
			}
			noticeServerDown(serverErr)
		}
	}
	if !winnerPicked {
		return connpath.Info{}, pickFinalSendError(lanErr, serverErr)
	}

	newKey := sess.paired(winner.firstRes().Streams.Binding)
	winner.listener().SetSecret(newKey.PAKEString())
	// If the LAN path won before Create returned 2xx, the code was never
	// published; publish now that pairing is established so OnCode fires once.
	gate.publish()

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
			acceptCtx, cancel := context.WithTimeout(ctx, DefaultReacceptTimeout)
			defer cancel()
			res, err := session.AcceptCounting(acceptCtx, winner.lan.listener)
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
		acceptCtx, cancel := context.WithTimeout(ctx, DefaultReacceptTimeout)
		defer cancel()
		res, err := session.AcceptCounting(acceptCtx, winner.server.listener)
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

func pairLAN(ctx context.Context, key resume.Key, req SendRequest, gate *codeGate) (*lanPairing, error) {
	master := key.Master()
	if len(master) != 32 {
		return nil, fmt.Errorf("%w: invalid pairing key", fserrors.ErrLANListenerFailed)
	}
	port := landisc.PortForMaster(master)
	secret := key.PAKEString()
	ln, err := ListenLANWithRetry(ctx, port, secret)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", fserrors.ErrLANListenerFailed, err)
	}
	mdnsConn, err := landisc.Announce(master, nil)
	if err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("%w: mDNS announce: %v", fserrors.ErrLANListenerFailed, err)
	}
	gate.markLANReady()
	var once sync.Once
	stop := func() { once.Do(func() { landisc.StopAnnounce(mdnsConn) }) }
	res, err := session.AcceptCounting(ctx, ln)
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

func pairInternet(ctx context.Context, req SendRequest, round *senderRound, gate *codeGate, onDown func(error), onVanished func()) (*internetPairing, error) {
	client, err := req.NewSignaling()
	if err != nil {
		return nil, err
	}
	key := round.currentKey()
	var created *signaling.CreateResult
	create := func() error {
		c, err := session.CreateWithRetry(ctx, client, key, session.CreateOptions{
			RetryTransient: onDown != nil,
			RetryConflict:  key.IsResume(),
			OnDown:         onDown,
			MaxDelay:       durationOr(req.Timing.ServerRetryMax, defaultServerRetryMax),
		})
		if err != nil {
			if !key.IsResume() && errors.Is(err, signaling.ErrCreateOutcomeUnknown) {
				return newFreshCodeError(err)
			}
			return err
		}
		created = c
		if !key.IsResume() {
			gate.serverReady()
		}
		return nil
	}
	if err := create(); err != nil {
		return nil, err
	}
	endSession := func() {
		cctx, cancel := context.WithTimeout(context.Background(), defaultSessionDeleteTimeout)
		defer cancel()
		_ = client.Delete(cctx, created.SessionID, created.SenderToken)
	}
	release := func(epoch uint64) error {
		cctx, cancel := context.WithTimeout(context.Background(), defaultSessionDeleteTimeout)
		defer cancel()
		return client.Release(cctx, created.SessionID, created.SenderToken, epoch)
	}
	recreate := func() error {
		endSession()
		return create()
	}
	for {
		waitResp, err := session.WaitForReceiver(ctx, client, created.SessionID, created.SenderToken, created.Identity, session.WaitOptions{
			RetryStep: durationOr(req.Timing.WaitRetryStep, defaultWaitRetryStep),
			MaxDelay:  durationOr(req.Timing.ServerRetryMax, defaultServerRetryMax),
			OnDown:    onDown,
		})
		if errors.Is(err, fserrors.ErrSessionExpired) && ctx.Err() == nil {
			if err := recreate(); err != nil {
				return nil, err
			}
			continue
		}
		if err != nil {
			endSession()
			return nil, err
		}
		epoch := waitResp.Epoch
		channel := session.NewSignalChannel(client, created.SessionID, created.SenderToken, epoch, "sender", created.Identity)
		dataCtx, cancelData := context.WithTimeout(ctx, defaultTentativeConfirmBudget)
		pc, pathInfo, err := establishInternetDataPath(dataCtx, req, client, created, waitResp, channel)
		if err == nil {
			pc = wrapPC(pc)
		}
		if err != nil {
			cancelData()
			if errors.Is(err, fserrors.ErrRelayBudgetExhausted) {
				endSession()
				return nil, err
			}
			relErr := release(epoch)
			if sessionGone(relErr) && ctx.Err() == nil {
				if err := recreate(); err != nil {
					return nil, err
				}
				continue
			}
			if ctx.Err() != nil {
				endSession()
				return nil, ctx.Err()
			}
			if onVanished != nil {
				onVanished()
			}
			continue
		}
		acceptCtx, cancelAccept := context.WithTimeout(dataCtx, defaultFirstAcceptTimeout)
		watched := make(chan struct{})
		go func() {
			defer close(watched)
			watchSessionGone(acceptCtx, client, created, cancelAccept, req)
		}()
		ln, res, teardown, err := session.AcceptSenderQUIC(acceptCtx, pc, key.PAKEString())
		cancelAccept()
		<-watched
		if err != nil {
			cancelData()
			_ = pc.Close()
			relErr := release(epoch)
			if sessionGone(relErr) && ctx.Err() == nil {
				if err := recreate(); err != nil {
					return nil, err
				}
				continue
			}
			if ctx.Err() != nil {
				endSession()
				return nil, ctx.Err()
			}
			if onVanished != nil {
				onVanished()
			}
			continue
		}
		cctx, cancel := context.WithTimeout(context.Background(), defaultSessionDeleteTimeout)
		confirmErr := client.Confirm(cctx, created.SessionID, created.SenderToken, epoch)
		cancel()
		cancelData()
		if confirmErr != nil {
			teardown()
			switch {
			case errors.Is(confirmErr, fserrors.ErrSessionConflict):
				// The server requeued/changed epoch while we were finishing
				// the handshake; keep waiting for the next Join instead of
				// discarding the session or treating it as a code conflict.
				if onVanished != nil {
					onVanished()
				}
				continue
			case errors.Is(confirmErr, fserrors.ErrSessionExpired):
				if ctx.Err() != nil {
					endSession()
					return nil, ctx.Err()
				}
				if err := recreate(); err != nil {
					return nil, err
				}
				continue
			default:
				endSession()
				return nil, confirmErr
			}
		}
		return &internetPairing{
			listener:  ln,
			firstRes:  res,
			pathInfo:  pathInfo,
			sigClient: client,
			sessionID: created.SessionID,
			roleToken: created.SenderToken,
			cleanup: func() {
				teardown()
				endSession()
			},
		}, nil
	}
}

func watchSessionGone(ctx context.Context, client *signaling.Client, created *signaling.CreateResult, cancel context.CancelFunc, req SendRequest) {
	every := durationOr(req.Timing.SessionWatchEvery, defaultSessionWatchEvery)
	grace := durationOr(req.Timing.SessionGoneGrace, defaultSessionGoneGrace)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		rctx, rcancel := context.WithTimeout(ctx, defaultSessionDeleteTimeout)
		_, err := client.PullSignals(rctx, created.SessionID, created.SenderToken, ^uint64(0))
		rcancel()
		if !sessionGone(err) {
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

func prepareRelay(ctx context.Context, client *signaling.Client, sessionID, roleToken string) *relayPrep {
	rctx, cancel := context.WithCancel(ctx)
	p := &relayPrep{done: make(chan struct{}), cancel: cancel}
	go func() {
		defer close(p.done)
		p.pc, p.path, p.err = session.AllocateAndDialRelay(rctx, client, sessionID, roleToken, session.DefaultRelayOptions())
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

func establishInternetDataPath(ctx context.Context, req SendRequest, client *signaling.Client, created *signaling.CreateResult, waitResp *signaling.WaitResult, channel *session.SignalChannel) (net.PacketConn, connpath.Info, error) {
	if req.PathMode == PathRelay {
		session.PublishPathChoice(ctx, channel, session.PathChoiceRelay)
		return session.AllocateAndDialRelay(ctx, client, created.SessionID, created.SenderToken, session.DefaultRelayOptions())
	}
	stun := stunAddrForICE(ctx, client, created.RelayAddr, created.SessionID, created.SenderToken)
	var prep *relayPrep
	if req.PathMode != PathDirect && !created.RelayForwardingDisabled {
		prep = prepareRelay(ctx, client, created.SessionID, created.SenderToken)
	}
	conn, pathInfo, err := session.ICE(ctx, channel, session.ICEOptions{
		Connection: iceconn.Options{
			LocalUfrag:  created.LocalICE.Ufrag,
			LocalPwd:    created.LocalICE.Pwd,
			RemoteUfrag: waitResp.PeerICE.Ufrag,
			RemotePwd:   waitResp.PeerICE.Pwd,
			STUNAddr:    stun,
		},
		Controlling: true,
		Debugf:      req.Debugf,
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

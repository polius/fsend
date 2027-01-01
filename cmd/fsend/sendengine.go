package main

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"sync"
	"time"

	"github.com/polius/fsend/internal/client"
	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/config"
	"github.com/polius/fsend/internal/connpath"
	"github.com/polius/fsend/internal/conv"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/quicconn"
	"github.com/polius/fsend/internal/retry"
	"github.com/polius/fsend/internal/signaling"
	"github.com/polius/fsend/internal/transfer"
	"github.com/polius/fsend/internal/uxlog"
	"github.com/polius/fsend/internal/version"
	"github.com/polius/fsend/internal/wire"
)

type cliSendAdapter struct {
	f    *flags
	plan *sendPlan
	cfg  *config.Config
	code string

	waitMu   sync.Mutex
	waitSpin *uxlog.Spinner
	waitMsg  string

	closeProg     func()
	progressFn    func(uint32, uint64)
	onResume      func(uint32, uint64, uint64)
	onSkip        func(uint32, bool)
	stats         func() senderStats
	onStream      func(uint32, uint64)
	resetCounts   func()
	unreadable    func() []string
	unreadCount   func() int
	onUnreadable  func(uint32, error)
	onChanged     func(uint32)
	refused       func() ([]string, int)
	onRefused     func(uint32, string)
	onRefusedMore func(int)
	spin          *uxlog.Spinner
	peerVerified  int
	firstByte     time.Time
	start         time.Time
	pathInfo      connpath.Info
	finished      bool
	finishErr     error
}

func newCLISendAdapter(f *flags, plan *sendPlan, cfg *config.Config) *cliSendAdapter {
	return &cliSendAdapter{f: f, plan: plan, cfg: cfg}
}

func (a *cliSendAdapter) onCode(canonical string) {
	display := code.Format(canonical)
	// The code is published asynchronously once pairing allows it, so
	// onWaiting may already have started the waiting spinner. Stop that
	// one before replacing the artifact; two live spinners would keep
	// redrawing over later lines.
	a.waitMu.Lock()
	defer a.waitMu.Unlock()
	a.stopWaitLocked()
	a.code = display
	a.waitSpin = printSendArtifact(a.f, display, a.plan, withServerOverride(a.cfg).IsDefault())
}

func (a *cliSendAdapter) onWaiting(kind client.WaitKind, remaining time.Duration) {
	if a.f.quiet {
		return
	}
	msg := "Waiting for receiver"
	switch kind {
	case client.WaitLAN:
		msg = "Waiting for receiver on local network"
	case client.WaitServer:
		msg = "Waiting for receiver via server"
	}
	if remaining <= expiryWarn {
		msg = expiringLabel(msg, remaining)
	}
	a.waitMu.Lock()
	defer a.waitMu.Unlock()
	if a.waitSpin == nil {
		a.waitSpin = startWaitSpinner(a.f, msg)
	} else if a.waitMsg != msg {
		a.waitSpin.SetMessage(msg)
	}
	a.waitMsg = msg
}

func (a *cliSendAdapter) stopWait() {
	a.waitMu.Lock()
	defer a.waitMu.Unlock()
	a.stopWaitLocked()
}

func (a *cliSendAdapter) stopWaitLocked() {
	a.waitSpin.Stop()
	a.waitSpin = nil
}

func (a *cliSendAdapter) onNotice(n client.Notice) {
	switch n.Kind {
	case client.NoticeServerDown:
		if a.f.quiet {
			return
		}
		a.stopWait()
		uxlog.Status(uxlog.Warn(), serverPairNotice(n.Err))
	case client.NoticeLANUnavailable:
		if a.f.quiet {
			return
		}
		a.stopWait()
		uxlog.Status(uxlog.Info(), "Local-network discovery unavailable — connecting via the server instead.")
	case client.NoticeVanished:
		if a.f.quiet {
			return
		}
		a.stopWait()
		uxlog.Status(uxlog.Info(), "A receiver joined but didn't connect. The code still works.")
	case client.NoticePasswordMiss:
		if a.f.quiet {
			return
		}
		a.stopWait()
		uxlog.Status(uxlog.Warn(), passwordMissNotice(n.Err)+" — still waiting")
		uxlog.LineCommand("They can rerun with the right password:", "fsend "+a.code)
	case client.NoticeDrop:
		if a.f.quiet {
			return
		}
		a.stopWait()
		headline, label := dropNotice(n.ReceiverClose)
		uxlog.Status(uxlog.Info(), headline)
		uxlog.LineCommand(label, "fsend "+a.code)
	}
}

func (a *cliSendAdapter) onConnected(path connpath.Info) {
	a.stopWait()
	printPath(a.f, path)
	if !a.f.quiet {
		uxlog.Status(uxlog.Check(), "Receiver connected"+uxlog.Muted(uxlog.Sep+path.Chip()))
	}
	a.pathInfo = path
	a.closeProg, a.progressFn, a.onResume, a.onSkip, a.stats, a.onStream, a.resetCounts = newSenderProgress(a.f, a.plan)
	a.unreadable, a.unreadCount, a.onUnreadable, a.onChanged = sourceIssueHooks(a.f, a.plan)
	a.refused, a.onRefused, a.onRefusedMore = refusalHooks(a.plan)
	a.peerVerified = 0
	a.firstByte = time.Time{}
	a.start = time.Now()
	if uxlog.IsTTY(os.Stderr) {
		a.spin = startWaitSpinner(a.f, "Waiting for them to accept")
	} else {
		a.spin = nil
	}
}

func (a *cliSendAdapter) onRetry(attempt int, wait time.Duration, lastErr error) {
	a.spin.Stop()
	jsonEmitRetry(attempt, retry.DefaultAttempts, wait)
	if notice := retryNoticeFor(a.f); notice != nil {
		notice(attempt, wait, lastErr)
	}
}

func (a *cliSendAdapter) onTransferEnd(err error) {
	a.stopTransfer()
	if err == nil {
		a.finishErr = a.finishSummary()
		a.finished = true
	}
}

func (a *cliSendAdapter) stopTransfer() {
	if a.spin != nil {
		a.spin.Stop()
		a.spin = nil
	}
	if a.closeProg != nil {
		a.closeProg()
		a.closeProg = nil
	}
}

func (a *cliSendAdapter) waitFor(what string) {
	a.spin.Stop()
	if !sendState.acceptedBy(sendState.peerName()) {
		a.spin = startWaitSpinner(a.f, "Waiting for "+sendState.peerName()+" to "+what)
	}
}

func (a *cliSendAdapter) runTransfer(ctx context.Context, res *quicconn.AcceptResult, pathInfo connpath.Info, attempt int, charge func() bool) error {
	if attempt > 1 {
		a.resetCounts()
	}
	stream := a.plan.mode == wire.ModeStream
	peer := func(host string, accepted bool) {
		a.spin.Stop()
		onPeer(host, pathInfo)
		switch {
		case !accepted || stream:
		case a.f.passArg != "":
			a.waitFor("enter the password")
		default:
			a.waitFor("accept")
		}
	}
	passOK := func() {
		a.spin.Stop()
		if !stream {
			a.waitFor("accept")
		}
	}
	accepted := func() {
		a.spin.Stop()
		onAccepted(a.f)
		if stream && a.f.passArg != "" {
			a.spin = startWaitSpinner(a.f, "Waiting for "+sendState.peerName()+" to enter the password")
		}
	}
	progress := func(fi uint32, b uint64) {
		if a.firstByte.IsZero() {
			a.firstByte = time.Now()
			a.spin.Stop()
		}
		a.progressFn(fi, b)
	}
	resume := func(fi uint32, offset, total uint64) {
		a.spin.Stop()
		a.onResume(fi, offset, total)
	}
	skip := func(fi uint32, kept bool) {
		a.spin.Stop()
		a.onSkip(fi, kept)
	}
	var conn context.Context
	if res.Conn != nil {
		conn = res.Conn.Context()
	}
	return transfer.Send(ctx, &res.Streams, transfer.SendOptions{
		Conn:            conn,
		Hostname:        hostnameOrDefault(a.f.hostname),
		OS:              runtime.GOOS,
		ClientVersion:   version.Version,
		Mode:            a.plan.mode,
		Sources:         a.plan.sources,
		Stream:          a.plan.stream,
		IsText:          a.plan.isText,
		DisplayName:     a.plan.displayName,
		Password:        a.f.passArg,
		ProgressFn:      progress,
		OnResume:        resume,
		OnSkip:          skip,
		OnStreamingEOF:  a.onStream,
		OnPeer:          peer,
		OnPasswordOK:    passOK,
		OnPasswordFail:  charge,
		OnAccepted:      accepted,
		OnSourceSkipped: a.onUnreadable,
		OnSourceChanged: a.onChanged,
		OnRefused: func(i uint32, why string) {
			a.spin.Stop()
			a.onRefused(i, why)
		},
		OnRefusedMore: a.onRefusedMore,
		OnVerified:    func(n int) { a.peerVerified = n },
	})
}

func (a *cliSendAdapter) finishSummary() error {
	elapsed := time.Since(a.start)
	if !a.firstByte.IsZero() {
		elapsed = time.Since(a.firstByte)
	}
	s := a.stats()
	if a.plan.mode == wire.ModeFiles {
		s.verified = a.peerVerified
	}
	refusedRows, refusedMore := a.refused()
	s.allTransferred = a.plan.mode == wire.ModeFiles && s.verified > 0 &&
		s.skippedFiles == 0 && s.keptFiles == 0 &&
		len(refusedRows)+refusedMore == 0 && len(a.unreadable()) == 0
	printSendSummary(a.f, sendSubject(a.plan), conv.Int64(a.plan.totalBytes), s, elapsed)
	ev := jsonDoneEvent{Ok: true, Role: "sender",
		BytesMoved: ptr64(s.moved), DurationMS: msPtr(elapsed), Route: jsonRoute(a.pathInfo.Kind)}
	if s.verified > 0 {
		ev.FilesVerified = ptrInt(s.verified)
	}
	if a.plan.mode != wire.ModeStream || a.plan.isText {
		ev.BytesTotal = ptr64(conv.Int64(a.plan.totalBytes))
	}
	if a.plan.mode == wire.ModeFiles {
		sent := a.plan.totalFiles - s.skippedFiles - len(refusedRows) - refusedMore - a.unreadCount()
		ev.FilesSent = ptrInt(max(0, sent))
		ev.FilesSkipped = ptrInt(s.skippedFiles - s.keptFiles)
		ev.FilesKept = ptrInt(s.keptFiles)
	}
	var retErr error
	if n := len(a.unreadable()); n > 0 {
		printSkippedList(a.f, "could not be read", a.unreadable(), 0)
		retErr = fmt.Errorf("%w: %d unreadable on the sender", fserrors.ErrFilesSkipped, n)
	}
	if n := len(refusedRows) + refusedMore; n > 0 {
		printSkippedList(a.f, "could not be created on the receiver", refusedRows, refusedMore)
		if retErr == nil {
			retErr = fmt.Errorf("%w: %d refused by the receiver", fserrors.ErrFilesSkipped, n)
		}
	}
	if retErr != nil {
		entry, _ := fserrors.Lookup(retErr)
		ev.Ok, ev.Error, ev.Exit = false, entry.Code, entry.Exit
	}
	jsonEmitDone(ev)
	return retErr
}

func runSendEngine(ctx context.Context, f *flags, plan *sendPlan, cfg *config.Config) error {
	codeLength := f.codeLength
	if !f.codeLengthSet && cfg.CodeLength != 0 {
		codeLength = cfg.CodeLength
	}
	if !code.ValidLength(codeLength) {
		return fmt.Errorf("%w: invalid code_length %d in config (expected 16 or 32)", fserrors.ErrUsage, codeLength)
	}
	a := newCLISendAdapter(f, plan, cfg)
	defer a.stopWait()
	hooks := client.SendHooks{
		OnCode:        a.onCode,
		OnWaiting:     a.onWaiting,
		OnNotice:      a.onNotice,
		OnConnected:   a.onConnected,
		OnRetry:       a.onRetry,
		OnTransferEnd: a.onTransferEnd,
		RunTransfer:   a.runTransfer,
	}
	debugf := func(format string, args ...any) {
		if f.debug && !f.quiet {
			uxlog.Debug(fmt.Sprintf(format, args...))
		}
	}
	_, err := client.Send(ctx, client.SendRequest{
		Mode:         plan.mode,
		PathMode:     clientPathMode(f),
		NewSignaling: func() (*signaling.Client, error) { c, _, err := signalingClient(cfg); return c, err },
		Timing:       client.SendTiming{PairTTL: pairTTL, ExpiryWarn: expiryWarn},
		CodeLength:   codeLength,
		Debugf:       debugf,
		Hooks:        hooks,
	})
	if err != nil {
		return err
	}
	if !a.finished {
		a.finishErr = a.finishSummary()
		a.finished = true
	}
	return a.finishErr
}

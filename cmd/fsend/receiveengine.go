package main

import (
	"context"
	"fmt"
	"time"

	"github.com/polius/fsend/internal/client"
	"github.com/polius/fsend/internal/connpath"
	"github.com/polius/fsend/internal/quicconn"
	"github.com/polius/fsend/internal/resume"
	"github.com/polius/fsend/internal/signaling"
	"github.com/polius/fsend/internal/uxlog"
)

type cliRecvAdapter struct {
	ctx    context.Context
	f      *flags
	outDir string
	sink   bool

	spin *uxlog.Spinner
	ui   *receiverUI
	lan  bool
}

func newCLIRecvAdapter(ctx context.Context, f *flags, outDir string, sink bool) *cliRecvAdapter {
	a := &cliRecvAdapter{ctx: ctx, f: f, outDir: outDir, sink: sink}
	if !f.quiet {
		uxlog.DetectTheme()
		a.spin = uxlog.StartSpinner("Looking for sender on the local network", uxlog.HintCancel)
	}
	return a
}

func (a *cliRecvAdapter) close() {
	a.spin.Stop()
	if a.ui != nil {
		a.ui.close()
	}
}

func (a *cliRecvAdapter) onPhase(phase client.ReceivePhase) {
	switch phase {
	case client.PhaseServer:
		if a.spin != nil {
			a.spin.SetMessage("Connecting via the server")
		}
	case client.PhaseLAN:
		if a.spin != nil {
			a.spin.SetMessage("Connecting to the sender")
		}
	case client.PhaseChecking:
		if a.ui == nil {
			return
		}
		if !a.lan || a.f.checksum {
			if a.spin != nil {
				a.spin.SetMessage("Checking existing files")
			}
			a.ui.spin = a.spin
		} else {
			a.spin.Stop()
		}
	case client.PhaseReconnecting:
		if !a.f.quiet {
			a.spin = uxlog.StartSpinner("Reconnecting to the sender", uxlog.HintCancel)
		}
	}
}

func (a *cliRecvAdapter) onNotice(n client.ReceiveNotice) {
	if a.f.quiet {
		return
	}
	switch n.Kind {
	case client.NoticeReconnecting:
		a.spin.Stop()
		uxlog.Status(uxlog.Retry(), "Connection lost — looking for the sender again")
	case client.NoticeLANFallback:
		if a.f.debug {
			uxlog.Status(uxlog.Info(), fmt.Sprintf("Local sender unreachable — falling back to server: %v", n.Err))
		}
	}
}

func (a *cliRecvAdapter) onJoinWait(retryClaimed bool) {
	if a.f.quiet || a.spin == nil {
		return
	}
	msg := "No sender on this code yet — waiting"
	if retryClaimed {
		wait := quicconn.QuicConfig().MaxIdleTimeout +
			time.Duration(3-1)*reacceptTimeout
		msg = fmt.Sprintf("Waiting for the sender to reconnect (about %s if the transfer just dropped)", uxlog.HumanDuration(wait))
	}
	a.spin.SetMessage(msg)
}

func (a *cliRecvAdapter) onJoinJoined() {
	if a.spin != nil {
		a.spin.SetMessage("Connecting")
	}
}

func (a *cliRecvAdapter) onLink(path connpath.Info, lan bool) {
	a.lan = lan
	if a.ui == nil {
		a.ui = newReceiverUI(a.ctx, a.f, a.outDir, a.sink, path)
	}
	a.ui.pathInfo = path
}

func (a *cliRecvAdapter) onRetry(attempt int, wait time.Duration, lastErr error) {
	if a.ui != nil {
		a.ui.retryNotice()(attempt, wait, lastErr)
	}
}

func (a *cliRecvAdapter) runReceive(ctx context.Context, res *quicconn.AcceptResult, _ connpath.Info, attempt int) error {
	if attempt > 1 {
		a.ui.resetAttemptCounts()
	}
	return recvOnce(ctx, a.f, a.ui, res)
}

func runReceiveEngine(ctx context.Context, f *flags, code string, a *cliRecvAdapter) error {
	hooks := client.ReceiveHooks{
		OnPhase:      a.onPhase,
		OnNotice:     a.onNotice,
		OnJoinWait:   a.onJoinWait,
		OnJoinJoined: a.onJoinJoined,
		OnLink:       a.onLink,
		OnRetry:      a.onRetry,
		RunReceive:   a.runReceive,
	}
	debugf := func(format string, args ...any) {
		if f.debug && !f.quiet {
			uxlog.Debug(fmt.Sprintf(format, args...))
		}
	}
	return client.Receive(ctx, client.ReceiveRequest{
		Code:                 code,
		PathMode:             clientPathMode(f),
		Sink:                 a.sink,
		NewSignaling:         func() (*signaling.Client, error) { c, _, err := signalingClient(loadConfig(f.quiet)); return c, err },
		JoinRetryBudget:      joinRetryBudget,
		ResumeJoinBudget:     resumeJoinBudget,
		LANQueryWindow:       lanQueryWindow,
		LANHeadStart:         lanHeadStart,
		LANFirstDialTimeout:  lanFirstDialTimeout,
		TCPConnectTimeout:    tcpConnectTimeout,
		MaxRepairRounds:      maxRepairRounds,
		SessionDeleteTimeout: sessionDeleteTimeout,
		ICEBudget:            iceBudget,
		NoSrflxCutoff:        noSrflxCutoff,
		PathDecisionWait:     pathDecisionWait,
		RelayOptions:         relayOptions(),
		Debugf:               debugf,
		LoadResume: func(c string) (resume.Key, bool) {
			k, ok := loadResumeKey(c)
			return resume.Key{Rendezvous: k.rendezvous, Secret: k.secret}, ok
		},
		SaveResume: func(c string, k resume.Key) {
			saveResumeKey(c, pairKey{rendezvous: k.Rendezvous, secret: k.Secret})
		},
		ForgetResume: func(c string) { forgetResumeKey(c) },
		Hooks:        hooks,
	})
}

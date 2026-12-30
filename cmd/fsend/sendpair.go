package main

import (
	"errors"
	"fmt"
	"time"

	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/uxlog"
)

// Sender timing knobs passed to the shared client engine. They remain package
// variables so existing tests and CLI callers can tune behavior.
const (
	waitMaxConsecFails   = 6
	firstAcceptTimeout   = 60 * time.Second
	sessionDeleteTimeout = 3 * time.Second
	reacceptTimeout      = 5 * time.Second
)

var (
	sessionWatchEvery = time.Second
	sessionGoneGrace  = 2 * time.Second
	pairTTL           = time.Hour
	expiryWarn        = 10 * time.Minute
	serverRetryMax    = 30 * time.Second
	waitRetryStep     = 2 * time.Second
)

// codeLifetime says how long a code lasts, for the line under it: "1 hour",
// "2 hours", "90 min".
func codeLifetime(d time.Duration) string {
	if d >= time.Hour && d%time.Hour == 0 {
		return uxlog.CountNoun(int(d/time.Hour), "hour")
	}
	return fmt.Sprintf("%d min", int((d+time.Minute-1)/time.Minute))
}

// expiringLabel is a waiting line once the code has less than expiryWarn
// left: "Waiting for receiver · code expires in 4 min".
func expiringLabel(msg string, left time.Duration) string {
	return msg + uxlog.Sep + fmt.Sprintf("code expires in %d min", max(1, int((left+time.Minute-1)/time.Minute)))
}

// startWaitSpinner returns a quiet-aware spinner. In --quiet mode we
// emit no animation and return nil; Stop is nil-safe so call sites stay
// free of branches.
func startWaitSpinner(f *flags, msg string) *uxlog.Spinner {
	if f.quiet {
		return nil
	}
	return uxlog.StartSpinner(msg, uxlog.HintCancel)
}

// serverPairNotice renders the mid-wait warning for a failed server path.
func serverPairNotice(err error) string {
	const lanOnly = "Until then, only receivers on your local network can connect."
	head, fix := "Server unavailable; retrying", ""
	switch {
	case errors.Is(err, fserrors.ErrServerAuthRequired):
		head, fix = "The server requires a password", "Run fsend --connect <host:port>,<password>. "
	case errors.Is(err, fserrors.ErrRateLimited):
		head = "The server rate-limited this device; retrying"
	case errors.Is(err, fserrors.ErrClientTooOld):
		head, fix = "This fsend is too old for the server", "Run fsend --update. "
	case errors.Is(err, fserrors.ErrServerCertUntrusted):
		head = "The server's certificate isn't trusted (a Wi-Fi login page?); retrying"
	}
	return head + "\n" + uxlog.Detail(fix+lanOnly)
}

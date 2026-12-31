package session

import (
	"context"
	"errors"
	"time"

	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/landisc"
	"github.com/polius/fsend/internal/server"
	"github.com/polius/fsend/internal/signaling"
)

const (
	defaultServerRetryMax = 30 * time.Second
	defaultWaitRetryStep  = 2 * time.Second
	defaultWaitMaxFails   = 6
	defaultConflictWait   = 10 * time.Second
)

// CreateOptions tunes CreateWithRetry.
type CreateOptions struct {
	// RetryTransient keeps retrying server outages with capped backoff.
	RetryTransient bool
	// RetryConflict retries ErrCodeAlreadyClaimed while an old session on
	// the same resume rendezvous is being cleaned up.
	RetryConflict bool
	// OnDown runs once per transient failure when RetryTransient is set.
	OnDown func(error)
	// MaxDelay caps the transient backoff (default 30s).
	MaxDelay time.Duration
}

// CreateWithRetry creates a session, applying the caller's retry policy.
func CreateWithRetry(ctx context.Context, client *signaling.Client, rendezvous string, opts CreateOptions) (*signaling.CreateResult, error) {
	maxDelay := opts.MaxDelay
	if maxDelay <= 0 {
		maxDelay = defaultServerRetryMax
	}
	conflictDeadline := time.Now().Add(defaultConflictWait)
	wait := min(time.Second, maxDelay)
	if opts.RetryConflict && !opts.RetryTransient {
		wait = 300 * time.Millisecond
	}
	for {
		created, err := client.Create(ctx, rendezvous)
		if err == nil {
			return created, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if opts.RetryConflict && errors.Is(err, fserrors.ErrCodeAlreadyClaimed) {
			if time.Now().After(conflictDeadline) {
				return nil, err
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait):
			}
			if wait < 2*time.Second {
				wait *= 2
			}
			continue
		}
		if !opts.RetryTransient ||
			errors.Is(err, fserrors.ErrServerAuthRequired) ||
			errors.Is(err, fserrors.ErrServerRetired) ||
			errors.Is(err, fserrors.ErrClientTooOld) ||
			errors.Is(err, fserrors.ErrServerTooOld) ||
			errors.Is(err, fserrors.ErrServerBusy) ||
			errors.Is(err, fserrors.ErrCodeAlreadyClaimed) {
			return nil, err
		}
		if opts.OnDown != nil {
			opts.OnDown(err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
		wait = min(2*wait, maxDelay)
	}
}

// WaitOptions tunes WaitForReceiver.
type WaitOptions struct {
	RetryStep      time.Duration
	MaxDelay       time.Duration
	MaxConsecFails int
	// OnDown is called when consecutive failures reach MaxConsecFails. With
	// OnDown set polling continues; without it the last error is returned.
	OnDown func(error)
}

// WaitForReceiver long-polls Wait until the receiver pairs, ctx ends, or the
// server reaps the session. Periodic nil responses from the server's
// long-poll timeout simply re-issue Wait. Transient failures retry with
// capped backoff; ErrCodeNotFound becomes ErrSessionExpired.
func WaitForReceiver(ctx context.Context, client *signaling.Client, sessionID, roleToken string, opts WaitOptions) (*server.WaitResponse, error) {
	step := opts.RetryStep
	if step <= 0 {
		step = defaultWaitRetryStep
	}
	maxDelay := opts.MaxDelay
	if maxDelay <= 0 {
		maxDelay = defaultServerRetryMax
	}
	maxFails := opts.MaxConsecFails
	if maxFails <= 0 {
		maxFails = defaultWaitMaxFails
	}
	consecFails := 0
	for {
		resp, err := client.Wait(ctx, sessionID, roleToken)
		switch {
		case err == nil:
			consecFails = 0
			if resp != nil {
				return resp, nil
			}
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case errors.Is(err, fserrors.ErrCodeNotFound):
			return nil, fserrors.ErrSessionExpired
		default:
			consecFails++
			if consecFails >= maxFails {
				if opts.OnDown == nil {
					return nil, err
				}
				opts.OnDown(err)
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(min(time.Duration(consecFails)*step, maxDelay)):
			}
		}
	}
}

// LANResult is one completed mDNS discovery query. Results may hold
// several responders for the same room; the receiver tries each.
type LANResult struct {
	Results []landisc.QueryResult
	Err     error
}

// CandidateTry attempts one waiting candidate in a room. matched reports
// whether the PAKE succeeded (the caller typically captured the ready link
// in a closure); a non-nil err is terminal for the join attempt.
type CandidateTry func(ctx context.Context, cand server.Candidate) (matched bool, err error)

// JoinOptions tunes JoinRace.
type JoinOptions struct {
	Budget time.Duration
	LAN    <-chan LANResult
	// Try attempts one candidate. When all candidates fail without a
	// terminal error, JoinRace retries the room lookup within Budget.
	Try CandidateTry
	// OnWait runs once when the join enters a retry wait.
	OnWait func()
	// OnJoined runs when the join succeeds after waiting.
	OnJoined func()
}

// JoinRace looks up the room's candidate list, tries each candidate via
// opts.Try, and retries empty/no-match lookups within Budget while racing
// an optional in-flight LAN discovery query. A LAN hit returns its results.
func JoinRace(ctx context.Context, client *signaling.Client, rendezvous string, opts JoinOptions) ([]landisc.QueryResult, error) {
	if opts.Budget <= 0 {
		opts.Budget = 6 * time.Second
	}
	deadline := time.Now().Add(opts.Budget)
	delay := 500 * time.Millisecond
	var lastRetryable error
	lan := opts.LAN
	waited := false
	lanHit := func() []landisc.QueryResult {
		select {
		case r := <-lan:
			lan = nil
			if r.Err == nil && len(r.Results) > 0 {
				return r.Results
			}
		default:
		}
		return nil
	}
	for {
		if q := lanHit(); q != nil {
			return q, nil
		}
		roomResp, err := client.JoinRoom(ctx, rendezvous)
		if err == nil {
			candidates := roomResp.Candidates
			if len(candidates) == 0 {
				err = fserrors.ErrCodeNotFound
			} else {
				for _, cand := range candidates {
					if q := lanHit(); q != nil {
						return q, nil
					}
					if opts.Try == nil {
						return nil, errors.New("session: JoinRace called without a candidate trial")
					}
					matched, terr := opts.Try(ctx, cand)
					if terr != nil {
						return nil, terr
					}
					if matched {
						if waited && opts.OnJoined != nil {
							opts.OnJoined()
						}
						return nil, nil
					}
				}
				// Every candidate in the room failed its PAKE trial.
				// Surface as not-found so the caller retries within the
				// budget (the true sender may not have registered yet).
				err = fserrors.ErrCodeNotFound
			}
		}
		throttled := lastRetryable != nil && errors.Is(err, fserrors.ErrRateLimited)
		if throttled {
			err = lastRetryable
		}
		retryable := !throttled && errors.Is(err, fserrors.ErrCodeNotFound)
		if !retryable || time.Now().After(deadline) {
			if lan != nil && ctx.Err() == nil {
				select {
				case r := <-lan:
					if r.Err == nil && len(r.Results) > 0 {
						return r.Results, nil
					}
				case <-ctx.Done():
				}
			}
			return nil, err
		}
		lastRetryable = err
		if !waited {
			waited = true
			if opts.OnWait != nil {
				opts.OnWait()
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case r := <-lan:
			lan = nil
			if r.Err == nil && len(r.Results) > 0 {
				return r.Results, nil
			}
		case <-time.After(delay):
		}
		if delay < 4*time.Second {
			delay *= 2
		}
	}
}

// JoinWithRetry joins without an mDNS race. It returns the error only;
// candidate trials are performed through opts.Try.
func JoinWithRetry(ctx context.Context, client *signaling.Client, rendezvous string, opts JoinOptions) error {
	_, err := JoinRace(ctx, client, rendezvous, opts)
	return err
}

package session

import (
	"context"
	"errors"
	"time"

	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/landisc"
	"github.com/polius/fsend/internal/resume"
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
	RetryTransient bool
	RetryConflict  bool
	OnDown         func(error)
	MaxDelay       time.Duration
}

// CreateWithRetry creates a session for key. Fresh share codes are supplied
// to the server without regeneration here: a conflict surfaces so the sender
// can discard the unpublished code and generate a fresh one. Resume keys can
// wait out an old conflicting session when RetryConflict is set.
func CreateWithRetry(ctx context.Context, client *signaling.Client, key resume.Key, opts CreateOptions) (*signaling.CreateResult, error) {
	maxDelay := opts.MaxDelay
	if maxDelay <= 0 {
		maxDelay = defaultServerRetryMax
	}
	conflictDeadline := time.Now().Add(defaultConflictWait)
	wait := min(time.Second, maxDelay)
	if opts.RetryConflict && !opts.RetryTransient {
		wait = 300 * time.Millisecond
	}
	var identity *code.Identity
	if key.IsResume() {
		var err error
		identity, err = key.Identity()
		if err != nil {
			return nil, err
		}
	}
	for {
		var (
			created *signaling.CreateResult
			err     error
		)
		if key.IsResume() {
			created, err = client.CreateIdentity(ctx, identity)
		} else {
			created, err = client.Create(ctx, key.Code, 0)
		}
		if err == nil {
			return created, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, signaling.ErrCreateOutcomeUnknown) {
			return nil, err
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
			errors.Is(err, fserrors.ErrServerTooOld) ||
			errors.Is(err, fserrors.ErrClientTooOld) ||
			errors.Is(err, fserrors.ErrCodeAlreadyClaimed) ||
			errors.Is(err, fserrors.ErrPeerAuthFailed) {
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

// WaitForReceiver long-polls until the receiver pairs, ctx ends, or the
// server reaps the session. Waiting responses simply re-issue Wait.
func WaitForReceiver(ctx context.Context, client *signaling.Client, sessionID, senderToken string, id *code.Identity, opts WaitOptions) (*signaling.WaitResult, error) {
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
		resp, err := client.Wait(ctx, sessionID, senderToken, id)
		switch {
		case err == nil:
			consecFails = 0
			if resp.State == "paired" {
				return resp, nil
			}
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case errors.Is(err, fserrors.ErrCodeNotFound):
			return nil, fserrors.ErrSessionExpired
		case errors.Is(err, fserrors.ErrSessionExpired):
			return nil, err
		case permanentWaitError(err):
			return nil, err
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

func permanentWaitError(err error) bool {
	return errors.Is(err, fserrors.ErrServerAuthRequired) ||
		errors.Is(err, fserrors.ErrClientTooOld) ||
		errors.Is(err, fserrors.ErrServerTooOld) ||
		errors.Is(err, fserrors.ErrProtocolError) ||
		errors.Is(err, fserrors.ErrPeerAuthFailed) ||
		errors.Is(err, fserrors.ErrSessionConflict)
}

// LANResult is one completed mDNS discovery query.
type LANResult struct {
	Query *landisc.QueryResult
	Err   error
}

// JoinOptions tunes JoinRace.
type JoinOptions struct {
	Budget   time.Duration
	LAN      <-chan LANResult
	OnWait   func()
	OnJoined func()
}

// JoinRace calls Join, retrying not-found, conflict, and lost-Join-outcome
// errors within Budget while racing an optional in-flight LAN discovery
// query. A LAN hit returns (nil, Query, nil).
func JoinRace(ctx context.Context, client *signaling.Client, key resume.Key, opts JoinOptions) (*signaling.JoinResult, *landisc.QueryResult, error) {
	id, err := key.Identity()
	if err != nil {
		return nil, nil, fserrors.ErrInvalidCodeFormat
	}
	if opts.Budget <= 0 {
		opts.Budget = 6 * time.Second
	}
	deadline := time.Now().Add(opts.Budget)
	delay := 500 * time.Millisecond
	var lastRetryable error
	lan := opts.LAN
	waited := false
	lanHit := func() *landisc.QueryResult {
		select {
		case r := <-lan:
			lan = nil
			if r.Err == nil {
				return r.Query
			}
		default:
		}
		return nil
	}
	for {
		if q := lanHit(); q != nil {
			return nil, q, nil
		}
		joined, err := client.JoinIdentity(ctx, id)
		if err == nil {
			if waited && opts.OnJoined != nil {
				opts.OnJoined()
			}
			return joined, nil, nil
		}
		throttled := lastRetryable != nil && errors.Is(err, fserrors.ErrRateLimited)
		if throttled {
			err = lastRetryable
		}
		retryable := !throttled && (errors.Is(err, fserrors.ErrCodeNotFound) ||
			errors.Is(err, fserrors.ErrCodeAlreadyClaimed) ||
			errors.Is(err, fserrors.ErrSessionConflict) ||
			errors.Is(err, signaling.ErrJoinOutcomeUnknown))
		if !retryable || time.Now().After(deadline) {
			if lan != nil && ctx.Err() == nil {
				select {
				case r := <-lan:
					if r.Err == nil {
						return nil, r.Query, nil
					}
				case <-ctx.Done():
				}
			}
			return nil, nil, err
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
			return nil, nil, ctx.Err()
		case r := <-lan:
			lan = nil
			if r.Err == nil {
				return nil, r.Query, nil
			}
		case <-time.After(delay):
		}
		if delay < 4*time.Second {
			delay *= 2
		}
	}
}

// JoinWithRetry joins without a LAN race.
func JoinWithRetry(ctx context.Context, client *signaling.Client, key resume.Key, opts JoinOptions) (*signaling.JoinResult, error) {
	joined, _, err := JoinRace(ctx, client, key, opts)
	return joined, err
}

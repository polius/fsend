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
func WaitForReceiver(ctx context.Context, client *signaling.Client, code string, opts WaitOptions) (*server.WaitResponse, error) {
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
		resp, err := client.Wait(ctx, code)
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

// LANResult is one completed mDNS discovery query.
type LANResult struct {
	Query *landisc.QueryResult
	Err   error
}

// JoinOptions tunes JoinRace.
type JoinOptions struct {
	Budget       time.Duration
	RetryClaimed bool
	LAN          <-chan LANResult
	// OnWait runs once when the join enters a retry wait.
	OnWait func()
	// OnJoined runs when the join succeeds after waiting.
	OnJoined func()
}

// JoinRace calls Join, retrying ErrCodeNotFound (and, with RetryClaimed,
// ErrCodeAlreadyClaimed) within Budget while racing an optional in-flight
// LAN discovery query. A LAN hit returns (nil, Query, nil). Other errors
// propagate immediately unless a LAN answer is still pending.
func JoinRace(ctx context.Context, client *signaling.Client, rendezvous string, opts JoinOptions) (*server.JoinSessionResponse, *landisc.QueryResult, error) {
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
		joined, err := client.Join(ctx, rendezvous)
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
			(opts.RetryClaimed && errors.Is(err, fserrors.ErrCodeAlreadyClaimed)))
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
func JoinWithRetry(ctx context.Context, client *signaling.Client, rendezvous string, opts JoinOptions) (*server.JoinSessionResponse, error) {
	joined, _, err := JoinRace(ctx, client, rendezvous, opts)
	return joined, err
}

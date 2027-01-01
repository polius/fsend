package session

import (
	"context"
	"errors"
	"sync"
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
)

// CreateOptions tunes CreateWithRetry.
type CreateOptions struct {
	// RetryTransient keeps retrying server outages with capped backoff.
	RetryTransient bool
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
	wait := min(time.Second, maxDelay)
	for {
		created, err := client.Create(ctx, rendezvous)
		if err == nil {
			return created, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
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

// LANResult is one completed mDNS discovery query.
type LANResult struct {
	Query *landisc.QueryResult
	Err   error
}

// CandidateOutcome reports how a candidate trial ended when it did not
// match. AuthFailed is set only when the PAKE rejected the receiver's
// secret: JoinRace remembers that session ID for this pass so it does not
// burn the sender's budget again. Transient path/stale-session failures
// leave it false so a later pass can retry the same sender.
type CandidateOutcome struct {
	Matched    bool
	AuthFailed bool
}

// CandidateTry attempts one waiting candidate in a room. A non-nil err is
// terminal for the join attempt.
type CandidateTry func(ctx context.Context, cand server.Candidate) (CandidateOutcome, error)

// JoinOptions tunes JoinRace.
type JoinOptions struct {
	// Budget bounds room-lookup retries while waiting for a sender.
	Budget time.Duration
	LAN    <-chan LANResult
	// Try attempts one candidate. When all candidates fail without a
	// terminal error, JoinRace retries the room lookup within Budget.
	Try CandidateTry
	// TrialBudget bounds one candidate-trial pass. Zero reuses Budget.
	// Kept separate so a slow-but-real data path is not cut off by the
	// short room-wait budget, while a dead/malicious candidate list still
	// has a hard upper bound.
	TrialBudget time.Duration
	// HedgeDelay, when positive, starts the next untried candidate if the
	// current one has not finished within this delay. Fast PAKE failures
	// advance immediately; a dead/stalled candidate can no longer hold the
	// receiver for its full path timeout while the true sender waits later
	// in the shuffled list.
	HedgeDelay time.Duration
	// OnWait runs once when the join enters a retry wait.
	OnWait func()
	// OnJoined runs when the join succeeds after waiting.
	OnJoined func()
}

// maxHedgedCandidates bounds concurrent candidate trials. Eight lets a
// default 16-slot room be scanned in two 25s waves even if every candidate
// stalls, without fanning a malicious server's 64-candidate list out at once.
const maxHedgedCandidates = 8

// maxCandidatesPerLookup bounds how many server-supplied candidates one
// receiver will process. The server's default room cap is 16; 64 leaves
// room for operators who raise it while keeping a malicious server from
// forcing thousands of PAKE/path trials in one response.
const maxCandidatesPerLookup = 64

type candidateResult struct {
	id      string
	outcome CandidateOutcome
	err     error
}

// tryCandidates trials the not-yet-failed candidates, optionally hedging
// slow attempts with the next candidate. It records PAKE-rejected session
// IDs in failed so later retry passes skip them. A live LAN result cancels
// and waits for the active candidate trials and is returned immediately; a
// pointer is used for the channel so a consumed error is not read again.
func tryCandidates(ctx context.Context, candidates []server.Candidate, failed map[string]bool, opts JoinOptions, lan *<-chan LANResult) (bool, *landisc.QueryResult, error) {
	todo := candidates[:0]
	for _, c := range candidates {
		if !failed[c.SessionID] {
			todo = append(todo, c)
		}
	}
	next := 0
	active := 0
	cancels := map[string]context.CancelFunc{}
	results := make(chan candidateResult, len(todo))
	var wg sync.WaitGroup
	start := func() bool {
		if next >= len(todo) || active >= maxHedgedCandidates {
			return false
		}
		cand := todo[next]
		next++
		actx, acancel := context.WithCancel(ctx)
		cancels[cand.SessionID] = acancel
		active++
		wg.Add(1)
		go func() {
			defer wg.Done()
			outcome, err := opts.Try(actx, cand)
			results <- candidateResult{id: cand.SessionID, outcome: outcome, err: err}
		}()
		return true
	}
	cancelAll := func() {
		for _, c := range cancels {
			c()
		}
	}
	// Wait for canceled attempts when the caller is still active, so a
	// losing trial releases its tentative pairing before JoinRace returns.
	// On parent-context cancellation the caller wants to leave promptly
	// and each released trial has its own bounded cleanup context.
	waitForCanceled := func() {
		if ctx.Err() == nil {
			wg.Wait()
		}
	}
	var hedgeTimer *time.Timer
	var hedgeC <-chan time.Time
	armHedge := func() {
		if opts.HedgeDelay <= 0 || next >= len(todo) || active >= maxHedgedCandidates {
			hedgeC = nil
			if hedgeTimer != nil {
				hedgeTimer.Stop()
			}
			return
		}
		if hedgeTimer == nil {
			hedgeTimer = time.NewTimer(opts.HedgeDelay)
		} else {
			if !hedgeTimer.Stop() {
				select {
				case <-hedgeTimer.C:
				default:
				}
			}
			hedgeTimer.Reset(opts.HedgeDelay)
		}
		hedgeC = hedgeTimer.C
	}
	defer func() {
		if hedgeTimer != nil {
			hedgeTimer.Stop()
		}
	}()
	for next < len(todo) || active > 0 {
		if active == 0 {
			if !start() {
				break
			}
			armHedge()
		}
		var lanC <-chan LANResult
		if lan != nil {
			lanC = *lan
		}
		select {
		case res := <-results:
			if c, ok := cancels[res.id]; ok {
				c()
				delete(cancels, res.id)
			}
			active--
			if res.err != nil {
				cancelAll()
				waitForCanceled()
				if ctx.Err() != nil {
					return false, nil, ctx.Err()
				}
				return false, nil, res.err
			}
			if res.outcome.Matched {
				cancelAll()
				waitForCanceled()
				return true, nil, nil
			}
			if res.outcome.AuthFailed {
				failed[res.id] = true
			}
			start()
			armHedge()
		case r, ok := <-lanC:
			if !ok {
				*lan = nil
				continue
			}
			*lan = nil
			if r.Err == nil && r.Query != nil {
				cancelAll()
				waitForCanceled()
				if ctx.Err() != nil {
					return false, nil, ctx.Err()
				}
				return false, r.Query, nil
			}
		case <-hedgeC:
			hedgeC = nil
			start()
			armHedge()
		case <-ctx.Done():
			cancelAll()
			return false, nil, ctx.Err()
		}
	}
	return false, nil, nil
}

// JoinRace looks up the room's candidate list, tries each candidate via
// opts.Try, and retries empty/no-match lookups within Budget while racing
// an optional in-flight LAN discovery query. A LAN hit returns its result.
func JoinRace(ctx context.Context, client *signaling.Client, rendezvous string, opts JoinOptions) (*landisc.QueryResult, error) {
	if opts.Budget <= 0 {
		opts.Budget = 6 * time.Second
	}
	trialBudget := opts.TrialBudget
	if trialBudget <= 0 {
		trialBudget = opts.Budget
	}
	deadline := time.Now().Add(opts.Budget)
	delay := 500 * time.Millisecond
	var lastRetryable error
	lan := opts.LAN
	waited := false
	trialExhausted := false
	// Remember candidates whose PAKE failed. Re-pairing the same wrong
	// sender across retry passes would burn its failure budget and slow
	// the scan; a sender that registers later gets a new session ID and is
	// tried normally. Transient path failures are not remembered.
	failed := map[string]bool{}
	lanHit := func() *landisc.QueryResult {
		select {
		case r := <-lan:
			lan = nil
			if r.Err == nil && r.Query != nil {
				return r.Query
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
				if q := lanHit(); q != nil {
					return q, nil
				}
				if opts.Try == nil {
					return nil, errors.New("session: JoinRace called without a candidate trial")
				}
				seen := make(map[string]struct{}, min(len(candidates), maxCandidatesPerLookup))
				unique := make([]server.Candidate, 0, min(len(candidates), maxCandidatesPerLookup))
				for _, cand := range candidates {
					if _, ok := seen[cand.SessionID]; ok {
						continue
					}
					seen[cand.SessionID] = struct{}{}
					unique = append(unique, cand)
					if len(unique) == maxCandidatesPerLookup {
						break
					}
				}
				candidates = unique
				trialCtx, trialCancel := context.WithTimeout(ctx, trialBudget)
				matched, lanRes, terr := tryCandidates(trialCtx, candidates, failed, opts, &lan)
				trialCancel()
				if lanRes != nil {
					return lanRes, nil
				}
				if terr != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					if errors.Is(terr, context.DeadlineExceeded) || errors.Is(terr, context.Canceled) {
						// The candidate-trial pass spent its own budget; do
						// not immediately repeat the same dead list.
						err = fserrors.ErrCodeNotFound
						trialExhausted = true
					} else {
						return nil, terr
					}
				} else if matched {
					if waited && opts.OnJoined != nil {
						opts.OnJoined()
					}
					return nil, nil
				} else {
					// No matching candidate yet. Keep polling for a new
					// sender within the budget, but do not re-pair
					// candidates whose PAKE failed above.
					err = fserrors.ErrCodeNotFound
				}
			}
		}
		throttled := lastRetryable != nil && errors.Is(err, fserrors.ErrRateLimited)
		if throttled {
			err = lastRetryable
		}
		retryable := !throttled && errors.Is(err, fserrors.ErrCodeNotFound)
		if trialExhausted || !retryable || time.Now().After(deadline) {
			if q := lanHit(); q != nil {
				return q, nil
			}
			if lan != nil && ctx.Err() == nil {
				if remain := time.Until(deadline); remain > 0 {
					timer := time.NewTimer(remain)
					select {
					case r := <-lan:
						lan = nil
						timer.Stop()
						if r.Err == nil && r.Query != nil {
							return r.Query, nil
						}
					case <-ctx.Done():
						timer.Stop()
					case <-timer.C:
					}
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
			if r.Err == nil && r.Query != nil {
				return r.Query, nil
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

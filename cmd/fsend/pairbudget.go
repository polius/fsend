package main

import "sync"

// maxPairAuthFailures is the hard per-code budget for failed PAKEs on
// the sender. Three wrong codes end the pairing round: the listener is
// closed, the code is dead, and the user is told to start a new
// transfer. It is not a rate limit and a reconnect cannot reset it.
//
// Ten was the old LAN cap (maxLANAuthFailures). It never ended the send,
// so an attacker got ten guesses per round and a fresh ten after every
// re-announce. Three is the online bound the security notes assume; the
// code has ~45.2 bits, so three guesses leave ~43.6 effective bits.
// Five would be defensible if typo lockout proves painful in practice.
const maxPairAuthFailures = 3

// pairBudget counts failed PAKEs against the code that opened the
// pairing round. It lives on sendSession, so it survives listener
// re-creation, re-announcements, and a receiver that reconnects within
// the same round. It is keyed by the code itself: the full-strength
// resume secret used after a successful pairing is ignored, and a new
// code (a new process) starts a new budget.
//
// Only the sender sees direct-path PAKE failures, so only the sender
// can enforce this. Relay-path probes of unknown slots never reach the
// sender (the server returns 404), so those stay bounded by the
// server's per-network rate limit.
type pairBudget struct {
	mu    sync.Mutex
	code  string
	fails int
}

func newPairBudget(code string) *pairBudget { return &pairBudget{code: code} }

// fail charges one failed PAKE to the code and reports whether that
// failure exhausted the budget. key is the secret the listener was
// opened with, not the peer's guess: a listener running on the resume
// key is full-strength, so its failures are not charged to the code.
func (b *pairBudget) fail(key string) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if key != b.code {
		return false
	}
	b.fails++
	return b.fails >= maxPairAuthFailures
}

// failPassword charges a failed password attempt to the code itself. The
// password gate runs after a successful PAKE has switched the session to
// its resume key, so fail(key) would never charge it.
func (b *pairBudget) failPassword() bool {
	if b == nil {
		return false
	}
	return b.fail(b.code)
}

// failures reports the charged failures so far (tests and UX).
func (b *pairBudget) failures() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fails
}

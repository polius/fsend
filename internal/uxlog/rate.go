package uxlog

import (
	"sync"
	"time"
)

// rateWindowSpan is how much recent history the rate/ETA reflect. Long
// enough to smooth per-frame jitter, short enough that a mid-transfer
// speed change shows within seconds.
const rateWindowSpan = 5 * time.Second

// stallThreshold is how long the window may see no new bytes before the
// bar names the condition. Deliberately shorter than rateWindowSpan:
// during a stall the windowed rate decays through fictional values (the
// span grows while the byte delta doesn't), so the switch away from a
// rate must happen before that decay plays out.
//
// The first word is "waiting", not "stalled": a healthy receive pauses
// for seconds at a time while the receiver fsyncs a commit batch, so the
// warning word is reserved for stalledThreshold.
const stallThreshold = 3 * time.Second

// stalledThreshold is when a pause stops looking like routine local work
// (a commit flush, a slow read) and earns the warning colour. The
// transport's idle timeout is around 30 s, so a real network stall has
// usually become an error by then.
const stalledThreshold = 10 * time.Second

// rateWindow measures throughput over the last rateWindowSpan of samples
// so the bar's rate and ETA track current conditions instead of the
// lifetime mean, which a slow handshake or a speed change would skew for
// the rest of the transfer. Fed once per refresh frame by the rate
// decorator; the ETA decorator reads it.
type rateWindow struct {
	mu          sync.Mutex
	samples     []rateSample
	lastAdvance time.Time // when cum last increased; zero before any sample
}

type rateSample struct {
	t   time.Time
	cum int64 // cumulative bytes at t
}

// observe records the cumulative byte count at now and returns the
// windowed rate in bytes/sec (see rate).
func (w *rateWindow) observe(now time.Time, cum int64) float64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.samples) == 0 || cum > w.samples[len(w.samples)-1].cum {
		w.lastAdvance = now
	}
	w.samples = append(w.samples, rateSample{now, cum})
	// Drop samples older than the window, but keep the newest of them as
	// the baseline so the measured span stays ~window wide instead of
	// shrinking toward the sampling interval.
	cutoff := now.Add(-rateWindowSpan)
	i := 0
	for i < len(w.samples)-1 && w.samples[i+1].t.Before(cutoff) {
		i++
	}
	w.samples = w.samples[i:]
	return w.rateLocked()
}

// rate returns the current windowed rate in bytes/sec, or 0 when the
// window is too short to divide by meaningfully.
func (w *rateWindow) rate() float64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.rateLocked()
}

// stalled reports whether observe has seen no byte advance for more than
// stallThreshold. False before the first sample. The caller uses it to
// hide the ETA and the decayed rate; the chip itself distinguishes
// waiting from stalled (see idleFor).
func (w *rateWindow) stalled(now time.Time) bool {
	return w.idleFor(now) > stallThreshold
}

// idleFor is how long observe has seen no new bytes, or 0 before the
// first sample.
func (w *rateWindow) idleFor(now time.Time) time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.lastAdvance.IsZero() {
		return 0
	}
	return max(now.Sub(w.lastAdvance), 0)
}

func (w *rateWindow) rateLocked() float64 {
	if len(w.samples) < 2 {
		return 0
	}
	first, last := w.samples[0], w.samples[len(w.samples)-1]
	span := last.t.Sub(first.t)
	// A few frames of history minimum — a near-zero span would just
	// amplify per-chunk jitter (and 0 would divide by zero).
	if span < 300*time.Millisecond || last.cum <= first.cum {
		return 0
	}
	return float64(last.cum-first.cum) / span.Seconds()
}

package main

import (
	"testing"

	"github.com/polius/fsend/internal/wire"
)

// A retry that re-sends a file from the start must not count its bytes
// twice: the bar and the summary's moved total are progress, capped by the
// file size, so they never exceed the offered total.
func TestSenderProgress_RetryDoesNotDoubleCount(t *testing.T) {
	f := &flags{quiet: true}
	plan := &sendPlan{mode: wire.ModeFiles, totalFiles: 1, totalBytes: 100}
	closeProg, progress, onResume, _, stats, _, reset := newSenderProgress(f, plan)
	defer closeProg()

	// First attempt reaches 80 of 100 bytes, then drops.
	progress(0, 40)
	progress(0, 80)

	// Retry: the receiver has no partial, so the file restarts from 0.
	reset()
	progress(0, 10)
	progress(0, 50)
	if got := stats().moved; got != 80 {
		t.Fatalf("moved after a restart re-send = %d, want 80: bytes below the high-water mark are counted twice", got)
	}

	// Retry: the receiver resumes below the mark; the prefix is not re-added.
	onResume(0, 60, 100)
	if got := stats().moved; got != 80 {
		t.Fatalf("moved after a resume below the mark = %d, want 80", got)
	}

	// Past the mark, the remainder counts once and the total is exact.
	progress(0, 100)
	if got := stats().moved; got != 100 {
		t.Fatalf("moved at completion = %d, want 100", got)
	}
}

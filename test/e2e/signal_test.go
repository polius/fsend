//go:build !windows

package e2e

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zeebo/blake3"
)

// Sender SIGINT mid-transfer must leave the receiver in a clean
// non-zero state with no full-size destination file.
func TestSignal_SenderSIGINTMidTransfer(t *testing.T) {
	requireE2E(t)
	t.Parallel() // mostly waits out timeouts; overlap it with the rest
	src, dst := t.TempDir(), t.TempDir()
	srcFile := filepath.Join(src, "big.bin")
	const size = 64 * 1024 * 1024
	writeRandom(t, srcFile, size)

	xdg := h.newXDG(t)
	s := h.startSender(t, xdg, srcFile)
	t.Cleanup(func() { _ = s.cmd.Process.Kill() })
	code := s.waitForCode(t, 5*time.Second)

	// Launch the receiver in a goroutine; interrupt the sender mid-flow.
	rCmd := h.fsendCmd(xdg, "--yes", code)
	rCmd.Dir = dst
	// If the sender's cancel close is lost under load, the receiver only
	// learns from its idle timeout; the 30 s default plus retries and a
	// re-discovery round can outlast the 60 s bound below.
	rCmd.Env = append(rCmd.Env, "FSEND_QUIC_IDLE_TIMEOUT=2s")
	var rOut, rErr bytes.Buffer
	rCmd.Stdout = &rOut
	rCmd.Stderr = &rErr
	if err := rCmd.Start(); err != nil {
		t.Fatalf("start receiver: %v", err)
	}
	rDone := make(chan error, 1)
	go func() { rDone <- rCmd.Wait() }()

	// Poll for the sidecar instead of a fixed sleep — a 400 ms wait was
	// below CI's noise floor on fast Ubuntu runners, where the 64 MiB
	// loopback transfer could finish before SIGINT landed and the
	// receiver would legitimately exit 0. Sidecar presence proves the
	// receiver is actively writing chunks, so SIGINT is guaranteed to
	// interrupt an in-flight transfer.
	if !waitForSidecar(dst, 5*time.Second) {
		_ = s.cmd.Process.Kill()
		_ = rCmd.Process.Kill()
		<-rDone
		t.Fatal("no partial (.fsend/*.partial) appeared within 5s — receiver never started writing")
	}
	s.signal(t, syscall.SIGINT)
	s.wait(t, 5*time.Second)

	// Normally the sender's cancel notice reaches the receiver and it exits
	// at once. If the notice is lost under load, the receiver sees a drop,
	// looks for the sender again and waits resumeJoinBudget (90 s) for it
	// to come back before giving up: about 105 s with a killed sender. We
	// only care that it eventually surfaces a non-zero exit.
	select {
	case err := <-rDone:
		if err == nil {
			t.Fatalf("receiver returned 0 after sender SIGINT — should be non-zero")
		}
	case <-time.After(150 * time.Second):
		_ = rCmd.Process.Kill()
		<-rDone
		t.Fatalf("receiver did not exit within 150s\n%s", rErr.String())
	}

	if fi, err := os.Stat(filepath.Join(dst, "big.bin")); err == nil {
		if fi.Size() == int64(size) {
			t.Fatalf("dst file is full size — should have been interrupted")
		}
	}
}

// SIGINT before any receiver pairs must let the sender shut down within
// a few seconds (signalContext + LAN listener teardown).
func TestSignal_SenderSIGINTPreTransfer(t *testing.T) {
	requireE2E(t)
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := h.startSender(t, h.newXDG(t), filepath.Join(src, "x"))
	t.Cleanup(func() { _ = s.cmd.Process.Kill() })

	_ = s.waitForCode(t, 5*time.Second)
	s.signal(t, syscall.SIGINT)
	if exit := s.wait(t, 3*time.Second); exit == -1 {
		t.Fatal("sender did not exit within 3s of SIGINT")
	}
}

// Three sequential transfers exercise socket and port reuse on both
// sides.
func TestSignal_SequentialTransfers(t *testing.T) {
	requireE2E(t)
	for i := 0; i < 3; i++ {
		src, dst := t.TempDir(), t.TempDir()
		srcFile := filepath.Join(src, "p.bin")
		writeRandom(t, srcFile, 256*1024)
		r := h.runPair(t, []string{srcFile}, dst, []string{"--yes"}, "")
		r.requireSuccess(t)
		assertFilesEqual(t, srcFile, filepath.Join(dst, "p.bin"))
	}
}

// Sending a nonexistent path must exit non-zero without crashing.
func TestSignal_NonexistentSource(t *testing.T) {
	requireE2E(t)
	_, _, code := h.runFsend(t, h.newXDG(t),
		"--send", "--quiet", filepath.Join(t.TempDir(), "does-not-exist.bin"))
	if code == 0 {
		t.Fatal("expected non-zero exit on missing source")
	}
}

// After a successful transfer the partial (.fsend/*.partial) must not be
// left behind.
func TestSignal_NoPartialAfterSuccess(t *testing.T) {
	requireE2E(t)
	src, dst := t.TempDir(), t.TempDir()
	srcFile := filepath.Join(src, "p.bin")
	writeRandom(t, srcFile, 256*1024)
	r := h.runPair(t, []string{srcFile}, dst, []string{"--yes"}, "")
	r.requireSuccess(t)

	matches, _ := filepath.Glob(filepath.Join(dst, ".fsend", "*.partial"))
	if len(matches) > 0 {
		t.Fatalf("sidecar(s) left behind: %v", matches)
	}
}

// Resume across an interrupted attempt: send → SIGINT mid-stream →
// re-send with same dst → final file is byte-identical.
//
// Receiver1 is killed once the sender is gone instead of waited on —
// its retry budget (3 attempts × 10s QUIC handshake) would otherwise
// stretch this test to ~25s, and its clean exit is not part of the
// coverage goal.
func TestSignal_ResumeAfterSIGINT(t *testing.T) {
	requireE2E(t)
	src, dst := t.TempDir(), t.TempDir()
	srcFile := filepath.Join(src, "big.bin")
	writeRandom(t, srcFile, 64*1024*1024)

	xdg := h.newXDG(t)

	// Attempt 1 — kill the sender mid-stream so a sidecar lands.
	s := h.startSender(t, xdg, srcFile)
	code1 := s.waitForCode(t, 5*time.Second)
	r1 := h.fsendCmd(xdg, "--yes", code1)
	r1.Dir = dst
	var r1Err bytes.Buffer
	r1.Stderr = &r1Err
	if err := r1.Start(); err != nil {
		t.Fatalf("start recv1: %v", err)
	}

	// Poll for the sidecar instead of sleeping. Its existence proves
	// the receiver has gone past the QUIC handshake and is writing
	// chunks — i.e. the SIGINT that follows will actually interrupt a
	// transfer in flight, which is the property under test. A fixed
	// sleep (the old 400 ms) was below CI's noise floor and produced
	// flakes on loaded runners.
	if !waitForSidecar(dst, 5*time.Second) {
		_ = s.cmd.Process.Kill()
		_ = r1.Process.Kill()
		_ = r1.Wait()
		t.Fatal("no partial (.fsend/*.partial) appeared within 5s — receiver never started writing")
	}

	s.signal(t, syscall.SIGINT)
	s.wait(t, 5*time.Second)
	_ = r1.Process.Kill()
	_ = r1.Wait()

	// Brief settle so the LAN port is fully released.
	time.Sleep(250 * time.Millisecond)

	// Attempt 2 — same dst dir; resume should kick in.
	r := h.runPair(t, []string{srcFile}, dst, []string{"--yes"}, "")
	r.requireSuccess(t)
	assertFilesEqual(t, srcFile, filepath.Join(dst, "big.bin"))
}

// waitForSidecar polls for any partial under dir/.fsend, returning
// true once one appears or false on timeout. 25 ms cadence is short
// enough to catch a transfer that bursts past in <100 ms without
// busy-spinning.
func waitForSidecar(dir string, budget time.Duration) bool {
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		matches, _ := filepath.Glob(filepath.Join(dir, ".fsend", "*.partial"))
		if len(matches) > 0 {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return false
}

// Plant a chunk-aligned partial sidecar and confirm the receiver elects
// ActionResume: the destination file's inode matches the planted
// partial, proving the bytes were not re-written from scratch.
func TestSignal_ResumeReusesPartialInodePreserved(t *testing.T) {
	requireE2E(t)
	src, dst := t.TempDir(), t.TempDir()
	srcFile := filepath.Join(src, "big.bin")
	writeRandom(t, srcFile, 4*1024*1024)

	// Plant a 2 MiB partial = first half of the source.
	body, err := os.ReadFile(srcFile)
	if err != nil {
		t.Fatal(err)
	}
	partial := plantPartial(t, dst, "big.bin", srcFile, body[:2*1024*1024])

	inoBefore, err := inodeOf(partial)
	if err != nil {
		t.Fatalf("stat partial: %v", err)
	}

	r := h.runPair(t, []string{srcFile}, dst, []string{"--yes"}, "")
	r.requireSuccess(t)

	dstFile := filepath.Join(dst, "big.bin")
	assertFilesEqual(t, srcFile, dstFile)
	if _, err := os.Stat(partial); err == nil {
		t.Fatalf("sidecar left behind after resume")
	}

	inoAfter, err := inodeOf(dstFile)
	if err != nil {
		t.Fatalf("stat dst: %v", err)
	}
	if inoBefore != inoAfter {
		t.Fatalf("inode changed %d → %d — receiver re-created the file instead of resuming",
			inoBefore, inoAfter)
	}
}

func inodeOf(path string) (uint64, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, nil
	}
	return uint64(st.Ino), nil
}

// The flagship recovery path: the receiver dies mid-transfer (Ctrl-C)
// and is re-run with the same code. The sender must re-enter pairing —
// fresh mDNS announce, fresh server session — and the rerun must resume
// from its partial rather than restart.
func TestSignal_ReceiverSIGINTRerunSameCode(t *testing.T) {
	requireE2E(t)
	src, dst := t.TempDir(), t.TempDir()
	srcFile := filepath.Join(src, "big.bin")
	writeRandom(t, srcFile, 64*1024*1024)

	xdg := h.newXDG(t)
	s := h.startSender(t, xdg, srcFile)
	t.Cleanup(func() { _ = s.cmd.Process.Kill() })
	code := s.waitForCode(t, 5*time.Second)

	// Attempt 1 — interrupt the receiver once a meaningful prefix is on
	// disk, so the rerun has something to resume from.
	r1 := h.fsendCmd(xdg, "--yes", code)
	r1.Dir = dst
	var r1Err bytes.Buffer
	r1.Stderr = &r1Err
	if err := r1.Start(); err != nil {
		t.Fatalf("start recv1: %v", err)
	}
	if !waitForSidecarSize(dst, 4*1024*1024, 10*time.Second) {
		_ = r1.Process.Kill()
		_ = r1.Wait()
		t.Fatal("sidecar never reached 4 MiB — receiver never got going")
	}
	if err := r1.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatalf("signal recv1: %v", err)
	}
	_ = r1.Wait()

	// The interrupt must explain itself: that it is cancelling (the
	// force-quit hint only follows if teardown passes a second) and that
	// the partial survives for the resume exercised below.
	if !strings.Contains(r1Err.String(), "Cancelling") {
		t.Errorf("no cancel notice on first SIGINT\n--- recv1 stderr ---\n%s", r1Err.String())
	}
	if !strings.Contains(r1Err.String(), "Partial data kept") {
		t.Errorf("no partial-kept resume hint after mid-transfer SIGINT\n--- recv1 stderr ---\n%s", r1Err.String())
	}

	// The sender must go back to waiting rather than exit. 60s: a pure
	// upper bound costs nothing when healthy, and 30s flaked on loaded
	// runners (the sender can sit in a QUIC handshake attempt before
	// classifying the drop).
	if !waitForStderr(s, " stopped", 60*time.Second) {
		t.Fatalf("sender never re-entered pairing\n--- sender stderr ---\n%s", s.stderr.String())
	}

	// Attempt 2 — same code, same dst: must pair again and resume.
	r2 := h.fsendCmd(xdg, "--yes", code)
	r2.Dir = dst
	var r2Err bytes.Buffer
	r2.Stderr = &r2Err
	if err := r2.Run(); err != nil {
		t.Fatalf("rerun receiver failed (exit %d)\n--- recv2 stderr ---\n%s\n--- sender stderr ---\n%s",
			exitCodeOf(t, err), r2Err.String(), s.stderr.String())
	}
	if got := s.wait(t, 10*time.Second); got != 0 {
		t.Fatalf("sender exit = %d\n--- sender stderr ---\n%s", got, s.stderr.String())
	}
	if !strings.Contains(r2Err.String(), "Resuming from") {
		t.Errorf("rerun did not resume from the partial\n--- recv2 stderr ---\n%s", r2Err.String())
	}
	assertFilesEqual(t, srcFile, filepath.Join(dst, "big.bin"))
}

// waitForSidecarSize polls until a partial under dir/.fsend reaches
// minBytes, or the budget elapses.
func waitForSidecarSize(dir string, minBytes int64, budget time.Duration) bool {
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		matches, _ := filepath.Glob(filepath.Join(dir, ".fsend", "*.partial"))
		for _, m := range matches {
			if st, err := os.Stat(m); err == nil && st.Size() >= minBytes {
				return true
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	return false
}

// waitForResumeKey polls for the receiver's saved resume key under xdg.
// [^.]* skips atomicfile's dot-prefixed temp file, which exists before
// the key is complete.
func waitForResumeKey(xdg string, budget time.Duration) bool {
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		matches, _ := filepath.Glob(filepath.Join(xdg, "fsend", "resume", "[^.]*"))
		for _, m := range matches {
			// The receive lock (<key file>.lock) is there from the start
			// of the receive; only the key file says the key is saved.
			if !strings.HasSuffix(m, ".lock") {
				return true
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	return false
}

// waitForStderr polls a sender's stderr for substr within budget.
func waitForStderr(s *senderProc, substr string, budget time.Duration) bool {
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		if strings.Contains(s.stderr.String(), substr) {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return false
}

// waitForLostContact waits for the sender's "Lost contact with" notice,
// failing at once with its status if it exits first.
func waitForLostContact(t *testing.T, s *senderProc, budget time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		if strings.Contains(s.stderr.String(), "Lost contact with") {
			return true
		}
		if done, status := s.exited(); done {
			t.Fatalf("sender exited before reporting the lost receiver (%s)\n--- sender stderr ---\n%s", status, s.stderr.String())
		}
		time.Sleep(25 * time.Millisecond)
	}
	return false
}

// exited must be non-blocking while the sender runs and report its status
// once it exits.
func TestSignal_SenderExited(t *testing.T) {
	s := &senderProc{cmd: exec.Command("sh", "-c", "sleep 0.3; exit 7")}
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.cmd.Process.Kill() })
	if done, status := s.exited(); done {
		t.Fatalf("exited before the process did (%s)", status)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		done, status := s.exited()
		if done {
			if !strings.Contains(status, "exit status 7") {
				t.Fatalf("status = %q, want exit status 7", status)
			}
			if got := s.wait(t, time.Second); got != 7 {
				t.Fatalf("wait after exited = %d, want 7", got)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("exited never reported the finished process")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A receiver that dies uncleanly (SIGKILL — crash, power loss, network
// gone) must not strand the sender: after the QUIC idle timeout and the
// bounded re-accept retries, the sender reports the lost contact
// honestly (no "reconnect" from a dead process) and returns to waiting —
// and the same code must still complete a transfer with a fresh
// receiver. FSEND_QUIC_IDLE_TIMEOUT shrinks the 30 s death-detection
// window so the test doesn't wait a minute per run.
func TestSignal_ReceiverKilledCodeStaysLive(t *testing.T) {
	requireE2E(t)
	t.Parallel() // mostly waits out timeouts; overlap it with the rest
	src, dst := t.TempDir(), t.TempDir()
	srcFile := filepath.Join(src, "p.bin")
	writeRandom(t, srcFile, 256*1024)

	xdg := h.newXDG(t)
	s := &senderProc{cmd: h.fsendCmd(xdg, srcFile), stdout: &safeBuffer{}, stderr: &safeBuffer{}}
	s.cmd.Env = append(s.cmd.Env, "FSEND_QUIC_IDLE_TIMEOUT=2s")
	s.cmd.Stdout, s.cmd.Stderr = s.stdout, s.stderr
	if err := s.cmd.Start(); err != nil {
		t.Fatalf("start sender: %v", err)
	}
	t.Cleanup(func() { _ = s.cmd.Process.Kill() })
	code := s.waitForCode(t, 5*time.Second)

	// Receiver 1 pairs (no --yes: it parks at the accept prompt, held
	// open by a pipe we never write to) and is then hard-killed. An
	// os.Pipe passes the fd straight through, so Wait doesn't hang on
	// an exec stdin-copy goroutine after the Kill.
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pr.Close(); _ = pw.Close() }()
	r1 := h.fsendCmd(xdg, code)
	r1.Dir = dst
	r1.Stdin = pr
	var r1Err bytes.Buffer
	r1.Stderr = &r1Err
	if err := r1.Start(); err != nil {
		t.Fatalf("start recv1: %v", err)
	}
	if !waitForStderr(s, "Receiver connected", 10*time.Second) {
		t.Fatalf("receiver never paired\n--- sender stderr ---\n%s", s.stderr.String())
	}
	// The sender logs the pairing before the receiver saves its resume key;
	// a kill in between leaves the rerun only the spent code (E003).
	if !waitForResumeKey(xdg, 5*time.Second) {
		t.Fatalf("receiver never saved a resume key\n%s", r1Err.String())
	}
	if err := r1.Process.Kill(); err != nil {
		t.Fatalf("kill recv1: %v", err)
	}
	_ = r1.Wait()

	// ~16 s nominal (idle 2 s + two 5 s re-accepts + backoff); 60 s is
	// headroom for a loaded runner.
	if !waitForLostContact(t, s, 60*time.Second) {
		// SIGQUIT dumps a stuck sender's goroutines. Its relay to every
		// thread can take 10 s, so wait that long; an exited sender was
		// already reported by the helper.
		_ = s.cmd.Process.Signal(syscall.SIGQUIT)
		dumped := waitForStderr(s, "goroutine ", 15*time.Second)
		time.Sleep(500 * time.Millisecond) // the rest of the dump
		// Distinguish a process that exited from one too wedged to dump.
		state := "the sender is alive but printed no goroutine dump"
		if done, status := s.exited(); done {
			state = "the sender exited (" + status + ")"
		} else if dumped {
			state = "the sender dumped its goroutines but is still running"
		}
		t.Fatalf("sender never reported the lost receiver (%s)\n--- sender stderr ---\n%s", state, s.stderr.String())
	}
	// The user-facing retry notice must carry a rounded wait, not the raw
	// jittered duration ("618.167744ms").
	if rawDuration.MatchString(s.stderr.String()) {
		t.Errorf("retry notice leaked a raw duration\n--- sender stderr ---\n%s", s.stderr.String())
	}

	// The code is still live: a fresh receiver completes the transfer.
	rOut, rErr, exit := h.runFsendIn(t, xdg, dst, "--yes", code)
	if exit != 0 {
		t.Fatalf("fresh receiver exit %d\n%s\n%s\n--- sender stderr ---\n%s", exit, rOut, rErr, s.stderr.String())
	}
	if got := s.wait(t, 10*time.Second); got != 0 {
		t.Fatalf("sender exit = %d\n--- sender stderr ---\n%s", got, s.stderr.String())
	}
	assertFilesEqual(t, srcFile, filepath.Join(dst, "p.bin"))
}

// rawDuration matches Go's un-rounded Duration rendering (5+ decimals),
// e.g. "618.167744ms" — what the retry notice must never show.
var rawDuration = regexp.MustCompile(`[0-9]+\.[0-9]{5,}m?s`)

// plantPartial writes a partial for rel the way the receiver stores one:
// <dst>/.fsend/<id>.partial plus a sidecar naming the source version (its
// size and mtime). Mirrors transfer/partials.go.
func plantPartial(t *testing.T, dst, rel, srcFile string, data []byte) string {
	t.Helper()
	st, err := os.Stat(srcFile)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(dst, ".fsend")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sum := blake3.Sum256([]byte(rel))
	id := hex.EncodeToString(sum[:16])
	meta, _ := json.Marshal(map[string]any{"path": rel, "size": st.Size(), "mtime": st.ModTime().Unix()})
	if err := os.WriteFile(filepath.Join(dir, id+".meta"), meta, 0o600); err != nil {
		t.Fatal(err)
	}
	partial := filepath.Join(dir, id+".partial")
	if err := os.WriteFile(partial, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return partial
}

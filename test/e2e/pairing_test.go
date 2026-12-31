//go:build !windows

package e2e

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// startReceiver launches `fsend <args>` in dir with its own stderr buffer.
func startReceiver(t *testing.T, xdg, dir string, stdin *os.File, args ...string) (*exec.Cmd, *safeBuffer, chan error) {
	t.Helper()
	cmd := h.fsendCmd(xdg, args...)
	cmd.Dir = dir
	if stdin != nil {
		cmd.Stdin = stdin
	}
	stderr := &safeBuffer{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start receiver: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	return cmd, stderr, done
}

// waitExit returns the receiver's exit code and how long it took after
// since, failing the test past budget.
func waitExit(t *testing.T, done chan error, since time.Time, budget time.Duration, stderr *safeBuffer) (int, time.Duration) {
	t.Helper()
	select {
	case err := <-done:
		return exitCodeOrZero(err), time.Since(since)
	case <-time.After(budget):
		t.Fatalf("receiver still running %v later\n--- receiver stderr ---\n%s", budget, stderr.String())
		return -1, 0
	}
}

// A sender's Ctrl-C mid-transfer reaches the receiver at once as E032 —
// not as E020 after ~20 s of retrying a sender that is gone.
func TestPairing_SenderCancelMidTransferIsE032(t *testing.T) {
	requireE2E(t)
	src, dst := t.TempDir(), t.TempDir()
	srcFile := filepath.Join(src, "big.bin")
	writeRandom(t, srcFile, 64*1024*1024)

	xdg := h.newXDG(t)
	s := h.startSender(t, xdg, srcFile)
	t.Cleanup(func() { _ = s.cmd.Process.Kill() })
	code := s.waitForCode(t, 5*time.Second)

	_, rErr, done := startReceiver(t, h.newXDG(t), dst, nil, "--yes", code)
	if !waitForSidecar(dst, 10*time.Second) {
		t.Fatalf("receiver never started writing\n%s", rErr.String())
	}
	s.signal(t, syscall.SIGINT)
	sent := time.Now()
	exit, took := waitExit(t, done, sent, 15*time.Second, rErr)
	if exit != 32 {
		t.Fatalf("receiver exit = %d, want 32 (E032)\n--- receiver stderr ---\n%s", exit, rErr.String())
	}
	if took > 5*time.Second {
		t.Errorf("receiver took %v to report the cancel", took)
	}
	if !strings.Contains(rErr.String(), "E032") {
		t.Errorf("no E032 in receiver output\n%s", rErr.String())
	}
}

// A receiver parked at the accept prompt learns of the sender's Ctrl-C
// instead of hanging on the prompt.
func TestPairing_SenderCancelAtPromptIsE032(t *testing.T) {
	requireE2E(t)
	src, dst := t.TempDir(), t.TempDir()
	srcFile := filepath.Join(src, "p.bin")
	writeRandom(t, srcFile, 64*1024)

	xdg := h.newXDG(t)
	s := h.startSender(t, xdg, srcFile)
	t.Cleanup(func() { _ = s.cmd.Process.Kill() })
	code := s.waitForCode(t, 5*time.Second)

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pr.Close(); _ = pw.Close() }()
	_, rErr, done := startReceiver(t, h.newXDG(t), dst, pr, code)
	if !waitForStderr(s, "Receiver connected", 10*time.Second) {
		t.Fatalf("receiver never paired\n%s", s.stderr.String())
	}
	time.Sleep(300 * time.Millisecond) // let the prompt render
	s.signal(t, syscall.SIGINT)
	exit, took := waitExit(t, done, time.Now(), 15*time.Second, rErr)
	if exit != 32 {
		t.Fatalf("receiver exit = %d, want 32 (E032)\n--- receiver stderr ---\n%s", exit, rErr.String())
	}
	if took > 5*time.Second {
		t.Errorf("receiver took %v to leave the prompt", took)
	}
}

// A second receiver arriving after the sender paired sees an empty room
// (E002), since a paired session is removed from the room index. It no
// longer sees E003 "already claimed": the room is not tombstoned.
func TestPairing_LateSecondReceiverGetsE002(t *testing.T) {
	requireE2E(t)
	src, dst := t.TempDir(), t.TempDir()
	srcFile := filepath.Join(src, "p.bin")
	writeRandom(t, srcFile, 64*1024)

	xdg := h.newXDG(t)
	s := h.startSender(t, xdg, srcFile)
	t.Cleanup(func() { _ = s.cmd.Process.Kill() })
	code := s.waitForCode(t, 5*time.Second)

	// Receiver 1 pairs (over LAN on this host) and parks at the prompt.
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pr.Close(); _ = pw.Close() }()
	startReceiver(t, h.newXDG(t), dst, pr, code)
	if !waitForStderr(s, "Receiver connected", 10*time.Second) {
		t.Fatalf("receiver never paired\n%s", s.stderr.String())
	}
	time.Sleep(500 * time.Millisecond) // the paired session has left the room index

	start := time.Now()
	_, rErr, exit := h.runFsendIn(t, h.newXDG(t), t.TempDir(), "--yes", code)
	took := time.Since(start)
	if exit != 2 {
		t.Fatalf("late receiver exit = %d, want 2 (E002)\n%s", exit, rErr)
	}
	if took > 12*time.Second {
		t.Errorf("late receiver took %v to hear E002", took)
	}
}

// The same on one device: a second `fsend <code>` while the first is at
// the prompt is told at once that this device is already receiving it. It
// used to find the first one's resume key and wait a minute and a half
// for the sender to "reconnect".
func TestPairing_SecondReceiverOnTheSameDeviceGetsE003(t *testing.T) {
	requireE2E(t)
	src, dst := t.TempDir(), t.TempDir()
	srcFile := filepath.Join(src, "p.bin")
	writeRandom(t, srcFile, 64*1024)

	s := h.startSender(t, h.newXDG(t), srcFile)
	t.Cleanup(func() { _ = s.cmd.Process.Kill() })
	code := s.waitForCode(t, 5*time.Second)

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pr.Close(); _ = pw.Close() }()
	recvXDG := h.newXDG(t)
	_, _, firstDone := startReceiver(t, recvXDG, dst, pr, code)
	if !waitForStderr(s, "Receiver connected", 10*time.Second) {
		t.Fatalf("receiver never paired\n%s", s.stderr.String())
	}

	start := time.Now()
	_, rErr, exit := h.runFsendIn(t, recvXDG, t.TempDir(), "--yes", code)
	took := time.Since(start)
	if exit != 3 {
		t.Fatalf("second receiver exit = %d, want 3 (E003)\n%s", exit, rErr)
	}
	if took > 3*time.Second {
		t.Errorf("second receiver took %v to hear E003", took)
	}
	if !strings.Contains(rErr, "already being received on this device") || !strings.Contains(rErr, "E003") {
		t.Errorf("unclear wording:\n%s", rErr)
	}

	// The first receiver is untouched: it accepts and finishes, and the
	// lock goes with it, so the same command can run again afterwards.
	if _, err := pw.WriteString("y\n"); err != nil {
		t.Fatal(err)
	}
	if exit, _ := waitExit(t, firstDone, time.Now(), 20*time.Second, &safeBuffer{}); exit != 0 {
		t.Fatalf("first receiver exit = %d after the second was turned away", exit)
	}
	assertFilesEqual(t, srcFile, filepath.Join(dst, "p.bin"))
	_, rErr, exit = h.runFsendIn(t, recvXDG, t.TempDir(), "--yes", code)
	if exit == 3 && strings.Contains(rErr, "on this device") {
		t.Fatalf("the lock outlived the first receiver:\n%s", rErr)
	}
}

// A mistyped code fails fast with wording that says no sender is there.
func TestPairing_UnknownCodeFailsFast(t *testing.T) {
	requireE2E(t)
	start := time.Now()
	_, stderr, exit := h.runFsendIn(t, h.newXDG(t), t.TempDir(), "--yes", "zzz-zzzz-zzz")
	took := time.Since(start)
	if exit != 2 {
		t.Fatalf("exit = %d, want 2 (E002)\n%s", exit, stderr)
	}
	if took > 10*time.Second {
		t.Errorf("unknown code took %v to fail", took)
	}
	if !strings.Contains(stderr, "No sender is waiting on that code") {
		t.Errorf("unclear E002 wording:\n%s", stderr)
	}
}

// After a drop, only the original receiver device can re-pair: someone
// who read the original code sees an empty room (E002), while a rerun of
// the same command on the original device resumes under the resume key.
func TestPairing_DroppedTransferNeedsOriginalReceiver(t *testing.T) {
	requireE2E(t)
	src, dst := t.TempDir(), t.TempDir()
	srcFile := filepath.Join(src, "p.bin")
	writeRandom(t, srcFile, 64*1024*1024)

	s := h.startSender(t, h.newXDG(t), srcFile)
	t.Cleanup(func() { _ = s.cmd.Process.Kill() })
	code := s.waitForCode(t, 5*time.Second)

	// The original receiver starts the transfer, then quits mid-stream.
	recvXDG := h.newXDG(t)
	r1, r1Err, r1Done := startReceiver(t, recvXDG, dst, nil, "--yes", code)
	if !waitForSidecarSize(dst, 1024*1024, 10*time.Second) {
		t.Fatalf("receiver never got going\n%s", r1Err.String())
	}
	if err := r1.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	<-r1Done
	if !waitForStderr(s, "rerun on that device", 30*time.Second) {
		t.Fatalf("sender never re-entered pairing\n%s", s.stderr.String())
	}

	// An onlooker with the original code sees no sender: the re-pairing
	// sender moved to its binding-derived resume room, so the original
	// code is not a claimable session anymore.
	_, oErr, exit := h.runFsendIn(t, h.newXDG(t), t.TempDir(), "--yes", code)
	if exit != 2 {
		t.Fatalf("onlooker exit = %d, want 2 (E002)\n%s", exit, oErr)
	}

	// The original device resumes with the same command.
	var r2Err bytes.Buffer
	r2 := h.fsendCmd(recvXDG, "--yes", code)
	r2.Dir = dst
	r2.Stderr = &r2Err
	if err := r2.Run(); err != nil {
		t.Fatalf("original receiver rerun failed (exit %d)\n%s\n--- sender ---\n%s",
			exitCodeOf(t, err), r2Err.String(), s.stderr.String())
	}
	if got := s.wait(t, 10*time.Second); got != 0 {
		t.Fatalf("sender exit = %d\n%s", got, s.stderr.String())
	}
	assertFilesEqual(t, srcFile, filepath.Join(dst, "p.bin"))
}

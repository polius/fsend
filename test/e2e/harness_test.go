// Package e2e exercises the built fsend binary end-to-end.
//
// TestMain compiles the binary from the current working tree into a
// temp dir, starts an isolated `fsend server` process on loopback, and
// exposes a shared harness via the package-level h. The suite skips
// under `go test -short`.
package e2e

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// buildTags is passed to the child `go build` so the binary under test
// matches the test process. The old authentication build tags are gone.
const buildTags = ""

// codeRegex matches the canonical 3-4-3 fsend pairing code (Crockford
// alphabet minus i/l/o).
var codeRegex = regexp.MustCompile(`[a-hjkmnp-z]{3}-[a-hjkmnp-z]{4}-[a-hjkmnp-z]{3}`)

// h is the singleton harness shared by every test. nil while running
// under -short.
var h *harness

type harness struct {
	repoDir  string
	fsendBin string
	httpPort int
	udpPort  int

	// withCover is true when the suite ran under `go test -cover`. In
	// that mode the binary is built with -cover -coverpkg=./... and the
	// harness converts the covdata go test writes to GOCOVERDIR into a
	// textual profile on shutdown. Subprocesses inherit GOCOVERDIR
	// automatically via os.Environ().
	withCover bool

	serverCmd    *exec.Cmd
	serverOutput safeBuffer
}

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		os.Exit(m.Run())
	}

	var err error
	h, err = startHarness()
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e: harness setup failed:", err)
		os.Exit(1)
	}
	code := m.Run()
	h.shutdown()
	os.Exit(code)
}

func startHarness() (*harness, error) {
	repoDir, err := repoRoot()
	if err != nil {
		return nil, err
	}

	binDir, err := os.MkdirTemp("", "fsend-e2e-bin-")
	if err != nil {
		return nil, err
	}

	binName := "fsend"
	if runtime.GOOS == "windows" {
		binName = "fsend.exe"
	}
	hh := &harness{
		repoDir:  repoDir,
		fsendBin: filepath.Join(binDir, binName),
	}

	hh.withCover = testing.CoverMode() != ""
	if err := goBuild(repoDir, hh.fsendBin, "./cmd/fsend", hh.withCover); err != nil {
		return nil, fmt.Errorf("build fsend: %w", err)
	}

	// A free port can be taken between picking it and the server's bind
	// (an outgoing connection elsewhere gets it as its ephemeral port, as
	// on macOS runners), so a server that can't bind gets fresh ports.
	for attempt := 1; ; attempt++ {
		if err := hh.startServer(); err == nil {
			break
		} else if attempt == 3 {
			return nil, err
		}
	}
	return hh, nil
}

// startServer picks free ports and starts the pairing server on them.
func (hh *harness) startServer() error {
	var err error
	hh.httpPort, err = freePort()
	if err != nil {
		return fmt.Errorf("pick http port: %w", err)
	}
	hh.udpPort, err = freeUDPPort()
	if err != nil {
		return fmt.Errorf("pick udp port: %w", err)
	}
	hh.serverOutput.Reset()
	hh.serverCmd = exec.Command(hh.fsendBin, "server")
	hh.serverCmd.Env = append(os.Environ(),
		"FSEND_SERVER_ADDR=:"+strconv.Itoa(hh.httpPort),
		"FSEND_RELAY_ADDR=:"+strconv.Itoa(hh.udpPort),
		"FSEND_LOG_LEVEL=warn",
		// Both peers in this harness come from 127.0.0.1, so a single
		// pair burns two slots against one bucket. The suite runs
		// dozens of pairs back-to-back, especially under -count=N;
		// the production default of 30/min would throttle the harness
		// itself. Production sender/receiver come from distinct IPs
		// and each get their own bucket.
		"FSEND_SERVER_MAX_SESSIONS_PER_IP_PER_MINUTE=10000",
		"FSEND_SERVER_MAX_SESSIONS_PER_IP=1000",
	)
	hh.serverCmd.Stdout = &hh.serverOutput
	hh.serverCmd.Stderr = &hh.serverOutput
	if err := hh.serverCmd.Start(); err != nil {
		return fmt.Errorf("start fsend server: %w", err)
	}
	if err := waitServerReady("127.0.0.1:"+strconv.Itoa(hh.httpPort), &hh.serverOutput, 5*time.Second); err != nil {
		_ = hh.serverCmd.Process.Kill()
		_, _ = hh.serverCmd.Process.Wait()
		return fmt.Errorf("fsend server not ready: %w", err)
	}
	return nil
}

func (hh *harness) shutdown() {
	if hh == nil || hh.serverCmd == nil || hh.serverCmd.Process == nil {
		return
	}
	_ = hh.serverCmd.Process.Kill()
	_, _ = hh.serverCmd.Process.Wait()
	hh.emitCoverageProfile()
	_ = os.RemoveAll(filepath.Dir(hh.fsendBin))
}

// emitCoverageProfile converts the covdata go test wrote to its
// GOCOVERDIR into a textual profile at <repoDir>/e2e_coverage.out.
// No-op when the harness ran without -cover.
func (hh *harness) emitCoverageProfile() {
	if !hh.withCover {
		return
	}
	covdir := os.Getenv("GOCOVERDIR")
	if covdir == "" {
		fmt.Fprintln(os.Stderr, "e2e: -cover is on but GOCOVERDIR is unset; no profile to emit")
		return
	}
	out := filepath.Join(hh.repoDir, "e2e_coverage.out")
	cmd := exec.Command("go", "tool", "covdata", "textfmt", "-i="+covdir, "-o="+out)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "e2e: covdata textfmt failed: %v\n", err)
		return
	}
	fmt.Fprintf(os.Stderr, "e2e: coverage profile written to %s\n", out)
}

// repoRoot returns the directory containing go.mod for the current module.
func repoRoot() (string, error) {
	out, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		return "", fmt.Errorf("go env GOMOD: %w", err)
	}
	gomod := strings.TrimSpace(string(out))
	if gomod == "" || gomod == os.DevNull {
		return "", errors.New("not inside a Go module")
	}
	return filepath.Dir(gomod), nil
}

func goBuild(repoDir, outPath, pkg string, withCover bool) error {
	args := []string{"build"}
	if buildTags != "" {
		args = append(args, "-tags", buildTags)
	}
	if withCover {
		args = append(args, "-cover", "-coverpkg=./...")
	}
	args = append(args, "-o", outPath, pkg)
	cmd := exec.Command("go", args...)
	cmd.Dir = repoDir
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port, nil
}

// freeUDPPort is freePort for UDP listeners. Windows keeps separate
// (Hyper-V/WinNAT) excluded port ranges per protocol, so a TCP-free
// port can be UDP-forbidden (WSAEACCES) — probe with the protocol the
// port will actually serve.
func freeUDPPort() (int, error) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := pc.LocalAddr().(*net.UDPAddr).Port
	_ = pc.Close()
	return port, nil
}

func waitTCP(addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("no listener on %s after %s", addr, timeout)
}

// waitServerReady waits for an fsend server subprocess to accept connections
// on addr, appending its captured output to any failure. Without this a bind
// or config error surfaces only as a bare "no listener" timeout, which is why
// a rare CI port collision was undiagnosable.
func waitServerReady(addr string, output fmt.Stringer, timeout time.Duration) error {
	if err := waitTCP(addr, timeout); err != nil {
		return fmt.Errorf("%w\n--- server output ---\n%s", err, output.String())
	}
	return nil
}

// ----------------------------------------------------------------------
// Per-test helpers
// ----------------------------------------------------------------------

// requireE2E skips the calling test under `go test -short`.
func requireE2E(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("e2e: skipped in -short mode")
	}
	if h == nil {
		t.Skip("e2e: harness not initialized")
	}
}

// newXDG returns a fresh XDG_CONFIG_HOME pre-seeded with a config that
// points fsend at our local server. Use this for any fsend invocation
// so the user's real config is untouched and tests don't reach out to
// the public pairing server.
func (hh *harness) newXDG(t *testing.T) string {
	t.Helper()
	return hh.newXDGVia(t, "127.0.0.1:"+strconv.Itoa(hh.httpPort))
}

// newXDGVia is newXDG with the pairing server at addr (host:port), e.g. a
// proxy in front of the harness server.
func (hh *harness) newXDGVia(t *testing.T, addr string) string {
	t.Helper()
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, "fsend")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("mkdir xdg: %v", err)
	}
	cfg := fmt.Sprintf(`{"schema_version":1,"server":%q}`, addr)
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(cfg), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return dir
}

// fsendCmd builds an *exec.Cmd for fsend with the given XDG_CONFIG_HOME
// and args. The caller owns stdin/stdout/stderr.
func (hh *harness) fsendCmd(xdgHome string, args ...string) *exec.Cmd {
	cmd := exec.Command(hh.fsendBin, args...)
	cmd.Env = append(os.Environ(), "XDG_CONFIG_HOME="+xdgHome)
	return cmd
}

// runFsend runs fsend to completion and returns stdout, stderr, exit code.
// Use this for non-paired invocations (smoke, --connect, --help, etc.).
func (hh *harness) runFsend(t *testing.T, xdgHome string, args ...string) (stdout, stderr string, exitCode int) {
	t.Helper()
	cmd := hh.fsendCmd(xdgHome, args...)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	return out.String(), errb.String(), exitCodeOf(t, err)
}

func exitCodeOf(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	t.Fatalf("unexpected exec error: %v", err)
	return -1
}

// ----------------------------------------------------------------------
// Sender process: long-lived, code emitted asynchronously
// ----------------------------------------------------------------------

type senderProc struct {
	cmd    *exec.Cmd
	stdout *safeBuffer
	stderr *safeBuffer

	// waitOnce guards launching the single cmd.Wait goroutine.
	// waitDone is closed once that goroutine returns, after which waitErr
	// and cmd.ProcessState are safe to read. Concurrent calls to wait
	// observe the same channel and never race on ProcessState directly.
	waitOnce sync.Once
	waitDone chan struct{}
	waitErr  error
}

// startSender launches fsend in the background and returns immediately.
// The caller must call wait or kill to release resources.
func (hh *harness) startSender(t *testing.T, xdgHome string, args ...string) *senderProc {
	return hh.startSenderStdin(t, xdgHome, "", args...)
}

// startSenderStdin is like startSender but pipes stdin into the sender.
func (hh *harness) startSenderStdin(t *testing.T, xdgHome, stdin string, args ...string) *senderProc {
	t.Helper()
	var r io.Reader
	if stdin != "" {
		r = strings.NewReader(stdin)
	}
	return hh.startSenderStdinReader(t, xdgHome, r, args...)
}

// startSenderStdinReader is like startSenderStdin but accepts an
// arbitrary io.Reader for stdin. Used by tests that want to drive a
// producer (e.g. a goroutine that writes in chunks with delays) into
// the sender to exercise the streaming path.
func (hh *harness) startSenderStdinReader(t *testing.T, xdgHome string, stdin io.Reader, args ...string) *senderProc {
	t.Helper()
	s := &senderProc{
		cmd:    hh.fsendCmd(xdgHome, args...),
		stdout: &safeBuffer{},
		stderr: &safeBuffer{},
	}
	if stdin != nil {
		s.cmd.Stdin = stdin
	}
	s.cmd.Stdout = s.stdout
	s.cmd.Stderr = s.stderr
	if err := s.cmd.Start(); err != nil {
		t.Fatalf("start sender: %v", err)
	}
	return s
}

// waitForCode polls the sender's stdout+stderr until a pairing code
// appears or the timeout elapses. Fails the test on timeout.
func (s *senderProc) waitForCode(t *testing.T, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if m := codeRegex.FindString(s.stderr.String()); m != "" {
			return m
		}
		if m := codeRegex.FindString(s.stdout.String()); m != "" {
			return m
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("sender did not emit a pairing code within %s\n--- stdout ---\n%s\n--- stderr ---\n%s",
		timeout, s.stdout.String(), s.stderr.String())
	return ""
}

// signal forwards a signal to the running sender.
func (s *senderProc) signal(t *testing.T, sig os.Signal) {
	t.Helper()
	if err := s.cmd.Process.Signal(sig); err != nil {
		t.Fatalf("signal sender: %v", err)
	}
}

// exited reports whether the sender has already finished, without blocking
// (starting the single Wait goroutine if it isn't running yet), and the
// process status once it has. A test waiting on the sender's output uses it
// to fail on a dead sender instead of polling out its whole budget: a
// process that exited prints nothing more, and its status is the evidence.
func (s *senderProc) exited(t *testing.T) (done bool, status string) {
	t.Helper()
	s.waitOnce.Do(func() {
		s.waitDone = make(chan struct{})
		go func() {
			s.waitErr = s.cmd.Wait()
			close(s.waitDone)
		}()
	})
	select {
	case <-s.waitDone:
		return true, s.cmd.ProcessState.String()
	default:
		return false, ""
	}
}

// wait blocks until the sender exits or timeout elapses. On timeout the
// process is killed and -1 is returned. Safe to call multiple times —
// subsequent calls observe the same waitDone channel and never touch
// cmd.ProcessState concurrently with the Wait goroutine that owns it.
func (s *senderProc) wait(t *testing.T, timeout time.Duration) int {
	t.Helper()
	s.waitOnce.Do(func() {
		s.waitDone = make(chan struct{})
		go func() {
			s.waitErr = s.cmd.Wait()
			close(s.waitDone)
		}()
	})
	select {
	case <-s.waitDone:
		return exitCodeOrZero(s.waitErr)
	case <-time.After(timeout):
		_ = s.cmd.Process.Kill()
		<-s.waitDone
		return -1
	}
}

func exitCodeOrZero(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// ----------------------------------------------------------------------
// runPair: the dominant happy-path pattern
// ----------------------------------------------------------------------

type pairResult struct {
	code             string
	senderOut        string
	senderErr        string
	receiverOut      string
	receiverErr      string
	receiverExitCode int
	senderExitCode   int
}

// runPair starts a sender with senderArgs, waits for its code, then
// runs `fsend recvArgs... <code>` in recvDir. Waits for both to exit
// and returns captured streams.
//
// Both sides use the same isolated XDG so they hit the same local
// server.
//
// recvStdin, if non-empty, is piped into the receiver — used for the
// interactive prompt cases.
func (hh *harness) runPair(t *testing.T, senderArgs []string, recvDir string, recvArgs []string, recvStdin string) pairResult {
	t.Helper()
	xdg := hh.newXDG(t)
	s := hh.startSender(t, xdg, senderArgs...)
	t.Cleanup(func() { _ = s.cmd.Process.Kill() })

	code := s.waitForCode(t, 5*time.Second)

	recvCmd := hh.fsendCmd(xdg, append(append([]string{}, recvArgs...), code)...)
	recvCmd.Dir = recvDir
	if recvStdin != "" {
		recvCmd.Stdin = strings.NewReader(recvStdin)
	}
	var rOut, rErr bytes.Buffer
	recvCmd.Stdout = &rOut
	recvCmd.Stderr = &rErr
	recvErr := recvCmd.Run()

	senderExit := s.wait(t, 5*time.Second)

	return pairResult{
		code:             code,
		senderOut:        s.stdout.String(),
		senderErr:        s.stderr.String(),
		receiverOut:      rOut.String(),
		receiverErr:      rErr.String(),
		receiverExitCode: exitCodeOf(t, recvErr),
		senderExitCode:   senderExit,
	}
}

// requirePairSuccess fails the test unless both sides exited 0.
func (r pairResult) requireSuccess(t *testing.T) {
	t.Helper()
	if r.senderExitCode != 0 || r.receiverExitCode != 0 {
		t.Fatalf("pair failed: sender=%d receiver=%d\n--- sender stderr ---\n%s\n--- receiver stderr ---\n%s",
			r.senderExitCode, r.receiverExitCode, r.senderErr, r.receiverErr)
	}
}

// ----------------------------------------------------------------------
// File assertions
// ----------------------------------------------------------------------

// writeRandom creates path with sizeBytes of random data.
func writeRandom(t *testing.T, path string, sizeBytes int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer f.Close()
	if sizeBytes == 0 {
		return
	}
	if _, err := io.CopyN(f, rand.Reader, int64(sizeBytes)); err != nil {
		t.Fatalf("write random: %v", err)
	}
}

// assertFilesEqual fails unless a and b have identical bytes.
func assertFilesEqual(t *testing.T, a, b string) {
	t.Helper()
	ah, err := fileSum(a)
	if err != nil {
		t.Fatalf("hash %s: %v", a, err)
	}
	bh, err := fileSum(b)
	if err != nil {
		t.Fatalf("hash %s: %v", b, err)
	}
	if ah != bh {
		t.Fatalf("files differ: %s vs %s", a, b)
	}
}

func fileSum(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ----------------------------------------------------------------------
// safeBuffer: concurrent-safe io.Writer used for live stderr/stdout
// capture during code polling.
// ----------------------------------------------------------------------

type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// Reset empties the buffer (a retried server start).
func (b *safeBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

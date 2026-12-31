package e2e

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/polius/fsend/internal/client"
	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/quicconn"
	"github.com/polius/fsend/internal/session"
	"github.com/polius/fsend/internal/signaling"
)

func codeWithRoom(room, secret string) string {
	letters := room + secret
	return letters[:3] + "-" + letters[3:7] + "-" + letters[7:]
}

// TestRoomCollision_TwoSendersSameRoom transfers successfully when another
// sender is waiting in the same 4-letter room with a different secret. The
// receiver may try the wrong candidate first; that candidate's PAKE fails,
// it is released, and the sender with the true code still pairs.
func TestRoomCollision_TwoSendersSameRoom(t *testing.T) {
	requireE2E(t)
	src, dst := t.TempDir(), t.TempDir()
	payload := filepath.Join(src, "payload.bin")
	writeRandom(t, payload, 64*1024)

	xdg := h.newXDG(t)
	trueSender := h.startSender(t, xdg, "--mode", "direct", payload)
	t.Cleanup(func() { _ = trueSender.cmd.Process.Kill() })
	trueCode := trueSender.waitForCode(t, 5*time.Second)
	room, _, err := code.Split(trueCode)
	if err != nil {
		t.Fatalf("split %q: %v", trueCode, err)
	}

	// Add colliding senders in the same room with other secrets.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	colliders := 3
	started := make(chan struct{}, colliders)
	collideErr := make(chan error, colliders)
	for i := 0; i < colliders; i++ {
		secret := "aaaaa" + string(code.Alphabet[i+1])
		sameRoomCode := codeWithRoom(room, secret)
		if sameRoomCode == trueCode {
			continue
		}
		go func(c string) {
			_, err := client.Send(ctx, client.SendRequest{
				Code:     c,
				PathMode: client.PathDirect,
				NewSignaling: func() (*signaling.Client, error) {
					return signaling.New("http://"+h.serverAddr(), "test"), nil
				},
				DisableLAN: true,
			})
			collideErr <- err
		}(sameRoomCode)
		started <- struct{}{}
	}
	for i := 0; i < colliders; i++ {
		<-started
	}

	// Wait until all colliding sessions are visible as candidates.
	probe := signaling.New("http://"+h.serverAddr(), "test")
	deadline := time.Now().Add(10 * time.Second)
	for {
		roomResp, err := probe.JoinRoom(ctx, room)
		if err == nil && len(roomResp.Candidates) >= colliders+1 {
			break
		}
		if time.Now().After(deadline) {
			select {
			case e := <-collideErr:
				t.Logf("a collider exited early: %v", e)
			default:
			}
			t.Fatalf("room %s never reached %d candidates (%v, %+v)", room, colliders+1, err, roomResp)
		}
		time.Sleep(500 * time.Millisecond)
	}

	out, errb, exit := h.runFsendIn(t, xdg, dst, "--yes", "--mode", "direct", trueCode)
	if exit != 0 {
		t.Fatalf("receiver exit %d\nstdout:\n%s\nstderr:\n%s\n--- sender ---\n%s",
			exit, out, errb, trueSender.stderr.String())
	}
	if got := trueSender.wait(t, 10*time.Second); got != 0 {
		t.Fatalf("true sender exit = %d\n%s", got, trueSender.stderr.String())
	}
	assertFilesEqual(t, payload, filepath.Join(dst, "payload.bin"))

	cancel()
}

// TestSelfHost_DefaultLimits starts a self-hosted server without tuning any
// limit and checks that the default caps are active: 17th waiter in one room
// is refused as room full, and the 31st new session from one IP hits the
// per-IP rate/concurrency cap.
func TestSelfHost_DefaultLimits(t *testing.T) {
	requireE2E(t)
	addr, stop := startBareServer(t, h.fsendBin)
	defer stop()

	c := signaling.New("http://"+addr, "test")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for i := 0; i < 16; i++ {
		if _, err := c.Create(ctx, "abcd"); err != nil {
			t.Fatalf("create waiter %d: %v", i+1, err)
		}
	}
	if _, err := c.Create(ctx, "abcd"); !errors.Is(err, fserrors.ErrServerBusy) {
		t.Fatalf("17th waiter in one room = %v, want ErrServerBusy (room full)", err)
	}
	// The rejected 17th waiter also consumed one of the 30/min per-IP
	// attempts, so 13 more succeeds (16+1+13 = 30); the next is refused.
	for i := 0; i < 13; i++ {
		room, err := code.Generate()
		if err != nil {
			t.Fatal(err)
		}
		r, err := code.RoomOf(room)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Create(ctx, r); err != nil {
			t.Fatalf("create distinct room %d: %v", i+1, err)
		}
	}
	room, _ := code.Generate()
	r, _ := code.RoomOf(room)
	if _, err := c.Create(ctx, r); !errors.Is(err, fserrors.ErrRateLimited) {
		t.Fatalf("31st session from one IP = %v, want ErrRateLimited", err)
	}
}

// TestProtocol_OldClientRejected checks old/new signallers fail cleanly:
// the old protocol version gets 426 upgrading the client, and an old
// slot-shaped body gets 400 from the new room-based server.
func TestProtocol_OldClientRejected(t *testing.T) {
	requireE2E(t)
	post := func(proto, body string) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, "http://"+h.serverAddr()+"/v1/session", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Fsend-Protocol", proto)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	if got := post("4", `{"client_version":"old","slot":"0123456789abcdef0123456789abcdef"}`); got != http.StatusUpgradeRequired {
		t.Errorf("old protocol create = %d, want 426", got)
	}
	if got := post("5", `{"client_version":"old","slot":"0123456789abcdef0123456789abcdef"}`); got != http.StatusBadRequest {
		t.Errorf("old slot body on new server = %d, want 400", got)
	}
}

// TestFailureBudget_TransportCap exercises the per-code PAKE cap over real
// QUIC sockets: with the budget one short of K, the final wrong secret kills
// the listener and a correct secret is refused afterwards.
func TestFailureBudget_TransportCap(t *testing.T) {
	requireE2E(t)
	const secret = "efgjkm"
	ln, err := quicconn.ListenAddr("127.0.0.1:0", secret)
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	budget := session.NewBudget(secret)
	for i := 0; i < session.MaxPairAuthFailures-1; i++ {
		budget.Charge(secret)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := session.AcceptCounting(ctx, ln, secret, budget)
		_ = ln.Close()
		done <- err
	}()
	dctx, dcancel := context.WithTimeout(ctx, 10*time.Second)
	_, _ = quicconn.Dial(dctx, addr, "wrong-secret")
	dcancel()
	select {
	case err := <-done:
		if !errors.Is(err, fserrors.ErrTooManyPairingFailures) {
			t.Fatalf("AcceptCounting = %v, want ErrTooManyPairingFailures", err)
		}
	case <-ctx.Done():
		t.Fatal("listener did not enforce the failure cap")
	}
	dctx, dcancel = context.WithTimeout(context.Background(), 2*time.Second)
	defer dcancel()
	if _, err := quicconn.Dial(dctx, addr, secret); err == nil {
		t.Fatal("the code still authenticated after the cap")
	}
}

func startBareServer(t *testing.T, bin string, extraEnv ...string) (string, func()) {
	t.Helper()
	httpPort, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	udpPort, err := freeUDPPort()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "server")
	cmd.Env = append(cleanEnv(), []string{
		"FSEND_SERVER_ADDR=127.0.0.1:" + strconv.Itoa(httpPort),
		"FSEND_RELAY_ADDR=127.0.0.1:" + strconv.Itoa(udpPort),
		"FSEND_LOG_LEVEL=warn",
	}...)
	cmd.Env = append(cmd.Env, extraEnv...)
	var out safeBuffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start server: %v", err)
	}
	stop := func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}
	addr := "127.0.0.1:" + strconv.Itoa(httpPort)
	if err := waitServerReady(addr, &out, 5*time.Second); err != nil {
		stop()
		t.Fatalf("server not ready: %v", err)
	}
	return addr, stop
}

func cleanEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "FSEND_") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

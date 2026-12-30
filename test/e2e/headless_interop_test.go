package e2e

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/polius/fsend/pkg/fsend"
)

// TestHeadlessSenderCLIReceiver proves the Go library sender interoperates
// with the built CLI receiver over the real pairing server and native ICE/QUIC path.
func TestHeadlessSenderCLIReceiver(t *testing.T) {
	requireE2E(t)
	src, dst := t.TempDir(), t.TempDir()
	payload := filepath.Join(src, "from-headless.bin")
	writeRandom(t, payload, 256*1024)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	codeCh := make(chan string, 1)
	sendErr := make(chan error, 1)
	go func() {
		_, err := fsend.Send(ctx, fsend.SendOptions{
			Paths:  []string{payload},
			Server: "127.0.0.1:" + strconv.Itoa(h.httpPort),
			OnCode: func(code string) { codeCh <- code },
		})
		sendErr <- err
	}()
	code := <-codeCh

	xdg := h.newXDG(t)
	recvCmd := h.fsendCmd(xdg, "--yes", code)
	recvCmd.Dir = dst
	var recvOut, recvErr bytes.Buffer
	recvCmd.Stdout = &recvOut
	recvCmd.Stderr = &recvErr
	if err := recvCmd.Run(); err != nil {
		t.Fatalf("CLI receiver: %v\nstdout:\n%s\nstderr:\n%s", err, recvOut.String(), recvErr.String())
	}
	if err := <-sendErr; err != nil {
		t.Fatalf("headless Send: %v", err)
	}
	assertFilesEqual(t, payload, filepath.Join(dst, "from-headless.bin"))
}

// TestCLISenderHeadlessReceiver proves the built CLI sender interoperates
// with the Go library receiver over the real pairing server and native ICE/QUIC path.
func TestCLISenderHeadlessReceiver(t *testing.T) {
	requireE2E(t)
	src, dst := t.TempDir(), t.TempDir()
	root := filepath.Join(src, "tree")
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "one.txt"), []byte("headless receive\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeRandom(t, filepath.Join(root, "sub", "two.bin"), 128*1024)

	xdg := h.newXDG(t)
	sender := h.startSender(t, xdg, root)
	t.Cleanup(func() { _ = sender.cmd.Process.Kill() })
	code := sender.waitForCode(t, 5*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := fsend.Receive(ctx, fsend.ReceiveOptions{
		Code:      code,
		Server:    "127.0.0.1:" + strconv.Itoa(h.httpPort),
		TargetDir: dst,
		Accept:    func(fsend.Offer) bool { return true },
	})
	if err != nil {
		t.Fatalf("headless Receive: %v", err)
	}
	if exit := sender.wait(t, 10*time.Second); exit != 0 {
		t.Fatalf("CLI sender exit = %d", exit)
	}
	if len(res.Files) != 2 {
		t.Fatalf("received %d files, want 2", len(res.Files))
	}
	assertFilesEqual(t, filepath.Join(root, "one.txt"), filepath.Join(dst, "tree", "one.txt"))
	assertFilesEqual(t, filepath.Join(root, "sub", "two.bin"), filepath.Join(dst, "tree", "sub", "two.bin"))
}

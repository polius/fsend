package e2e

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/polius/fsend/pkg/fsend"
)

func (hh *harness) serverAddr() string {
	return "127.0.0.1:" + strconv.Itoa(hh.httpPort)
}

// TestHeadlessSenderCLIReceiver proves the Go library sender interoperates
// with the built CLI receiver over the native LAN/ICE/QUIC path.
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
			Server: h.serverAddr(),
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
// with the Go library receiver over the native LAN/ICE/QUIC path.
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
		Server:    h.serverAddr(),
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

func TestHeadlessTextAndStreamCLIReceiver(t *testing.T) {
	requireE2E(t)
	t.Run("text", func(t *testing.T) {
		const text = "headless text interop-1234"
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		codeCh := make(chan string, 1)
		sendErr := make(chan error, 1)
		go func() {
			_, err := fsend.SendText(ctx, text, fsend.SendOptions{
				Server: h.serverAddr(),
				OnCode: func(code string) { codeCh <- code },
			})
			sendErr <- err
		}()
		code := <-codeCh
		xdg := h.newXDG(t)
		dst := t.TempDir()
		stdout, stderr, exit := h.runFsendIn(t, xdg, dst, "--yes", code)
		if exit != 0 {
			t.Fatalf("CLI receiver exit %d\nstdout:\n%s\nstderr:\n%s", exit, stdout, stderr)
		}
		if err := <-sendErr; err != nil {
			t.Fatalf("headless SendText: %v", err)
		}
		if !strings.Contains(stdout, text) {
			t.Fatalf("receiver stdout = %q, want text %q", stdout, text)
		}
	})

	t.Run("raw_stream_sink", func(t *testing.T) {
		payload := []byte("raw headless stream bytes\n")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		codeCh := make(chan string, 1)
		sendErr := make(chan error, 1)
		go func() {
			_, err := fsend.Send(ctx, fsend.SendOptions{
				Stream:      bytes.NewReader(payload),
				DisplayName: "from-headless.bin",
				Server:      h.serverAddr(),
				OnCode:      func(code string) { codeCh <- code },
			})
			sendErr <- err
		}()
		code := <-codeCh
		xdg := h.newXDG(t)
		stdout, stderr, exit := h.runFsendIn(t, xdg, t.TempDir(), "--yes", "--out", "-", code)
		if exit != 0 {
			t.Fatalf("CLI receiver exit %d\nstdout:\n%s\nstderr:\n%s", exit, stdout, stderr)
		}
		if err := <-sendErr; err != nil {
			t.Fatalf("headless Send stream: %v", err)
		}
		if stdout != string(payload) {
			t.Fatalf("receiver stdout = %q, want %q", stdout, payload)
		}
	})
}

func TestCLITextAndStreamHeadlessReceiver(t *testing.T) {
	requireE2E(t)
	t.Run("text", func(t *testing.T) {
		const text = "from-cli-text"
		xdg := h.newXDG(t)
		sender := h.startSender(t, xdg, "--text", text)
		t.Cleanup(func() { _ = sender.cmd.Process.Kill() })
		code := sender.waitForCode(t, 5*time.Second)

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var out bytes.Buffer
		var gotText string
		_, err := fsend.Receive(ctx, fsend.ReceiveOptions{
			Code:   code,
			Server: h.serverAddr(),
			Sink:   &out,
			Accept: func(o fsend.Offer) bool {
				return o.Text && len(o.Files) == 0
			},
			OnText: func(s string) { gotText = s },
		})
		if err != nil {
			t.Fatalf("headless Receive: %v", err)
		}
		if exit := sender.wait(t, 10*time.Second); exit != 0 {
			t.Fatalf("CLI sender exit = %d", exit)
		}
		if out.String() != text || gotText != text {
			t.Fatalf("sink=%q OnText=%q, want %q", out.String(), gotText, text)
		}
	})

	t.Run("stdin_stream", func(t *testing.T) {
		const payload = "raw-cli-stream-bytes"
		xdg := h.newXDG(t)
		sender := h.startSenderStdin(t, xdg, payload, "-")
		t.Cleanup(func() { _ = sender.cmd.Process.Kill() })
		code := sender.waitForCode(t, 5*time.Second)

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var out bytes.Buffer
		_, err := fsend.Receive(ctx, fsend.ReceiveOptions{
			Code:   code,
			Server: h.serverAddr(),
			Sink:   &out,
			Accept: func(o fsend.Offer) bool {
				return !o.Text && len(o.Files) == 1 && o.Files[0].Status == "new"
			},
		})
		if err != nil {
			t.Fatalf("headless Receive: %v", err)
		}
		if exit := sender.wait(t, 10*time.Second); exit != 0 {
			t.Fatalf("CLI sender exit = %d", exit)
		}
		if out.String() != payload {
			t.Fatalf("sink=%q, want %q", out.String(), payload)
		}
	})
}

func TestPasswordInteropHeadlessCLI(t *testing.T) {
	requireE2E(t)
	t.Run("headless_sender_cli_receiver", func(t *testing.T) {
		src, dst := t.TempDir(), t.TempDir()
		payload := filepath.Join(src, "secret.bin")
		writeRandom(t, payload, 64*1024)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		codeCh := make(chan string, 1)
		sendErr := make(chan error, 1)
		go func() {
			_, err := fsend.Send(ctx, fsend.SendOptions{
				Paths:    []string{payload},
				Password: "swordfish",
				Server:   h.serverAddr(),
				OnCode:   func(code string) { codeCh <- code },
			})
			sendErr <- err
		}()
		code := <-codeCh
		xdg := h.newXDG(t)
		stdout, stderr, exit := h.runFsendIn(t, xdg, dst, "--yes", "--password=swordfish", code)
		if exit != 0 {
			t.Fatalf("CLI receiver exit %d\nstdout:\n%s\nstderr:\n%s", exit, stdout, stderr)
		}
		if err := <-sendErr; err != nil {
			t.Fatalf("headless Send: %v", err)
		}
		assertFilesEqual(t, payload, filepath.Join(dst, "secret.bin"))
	})

	t.Run("cli_sender_headless_prompt_retry", func(t *testing.T) {
		src, dst := t.TempDir(), t.TempDir()
		payload := filepath.Join(src, "secret.bin")
		writeRandom(t, payload, 64*1024)
		xdg := h.newXDG(t)
		sender := h.startSender(t, xdg, "--password=swordfish", payload)
		t.Cleanup(func() { _ = sender.cmd.Process.Kill() })
		code := sender.waitForCode(t, 5*time.Second)

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var prompts []int
		_, err := fsend.Receive(ctx, fsend.ReceiveOptions{
			Code:      code,
			Server:    h.serverAddr(),
			TargetDir: dst,
			Accept:    func(fsend.Offer) bool { return true },
			PromptPassword: func(attempt int) (string, error) {
				prompts = append(prompts, attempt)
				if attempt == 1 {
					return "wrong", nil
				}
				return "swordfish", nil
			},
		})
		if err != nil {
			t.Fatalf("headless Receive: %v", err)
		}
		if exit := sender.wait(t, 10*time.Second); exit != 0 {
			t.Fatalf("CLI sender exit = %d", exit)
		}
		if len(prompts) != 2 || prompts[0] != 1 || prompts[1] != 2 {
			t.Fatalf("password prompts = %v, want [1 2]", prompts)
		}
		assertFilesEqual(t, payload, filepath.Join(dst, "secret.bin"))
	})
}

func TestCLISenderHeadlessOverwrite(t *testing.T) {
	requireE2E(t)
	src, dst := t.TempDir(), t.TempDir()
	payload := filepath.Join(src, "same.txt")
	if err := os.WriteFile(payload, []byte("new content that differs"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "same.txt"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	xdg := h.newXDG(t)
	sender := h.startSender(t, xdg, payload)
	t.Cleanup(func() { _ = sender.cmd.Process.Kill() })
	code := sender.waitForCode(t, 5*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := fsend.Receive(ctx, fsend.ReceiveOptions{
		Code:      code,
		Server:    h.serverAddr(),
		TargetDir: dst,
		Overwrite: true,
		Accept: func(o fsend.Offer) bool {
			return len(o.Files) == 1 && o.Files[0].Status == "differs"
		},
	})
	if err != nil {
		t.Fatalf("headless Receive: %v", err)
	}
	if exit := sender.wait(t, 10*time.Second); exit != 0 {
		t.Fatalf("CLI sender exit = %d", exit)
	}
	assertFilesEqual(t, payload, filepath.Join(dst, "same.txt"))
}

func TestHeadlessDeclineCLISender(t *testing.T) {
	requireE2E(t)
	xdg := h.newXDG(t)
	sender := h.startSender(t, xdg, "--text", "decline me")
	t.Cleanup(func() { _ = sender.cmd.Process.Kill() })
	code := sender.waitForCode(t, 5*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := fsend.Receive(ctx, fsend.ReceiveOptions{
		Code:      code,
		Server:    h.serverAddr(),
		TargetDir: t.TempDir(),
		Accept:    func(fsend.Offer) bool { return false },
	})
	if !errors.Is(err, fsend.ErrReceiverDeclined) {
		t.Fatalf("headless Receive = %v, want ErrReceiverDeclined", err)
	}
	if exit := sender.wait(t, 10*time.Second); exit != 6 {
		t.Fatalf("CLI sender exit = %d, want 6 (receiver declined)", exit)
	}
}

func TestHeadlessLocalOnlyInterop(t *testing.T) {
	requireE2E(t)
	t.Run("headless_sender_cli_receiver", func(t *testing.T) {
		src, dst := t.TempDir(), t.TempDir()
		payload := filepath.Join(src, "local.bin")
		writeRandom(t, payload, 64*1024)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		codeCh := make(chan string, 1)
		sendErr := make(chan error, 1)
		go func() {
			_, err := fsend.Send(ctx, fsend.SendOptions{
				Paths:     []string{payload},
				LocalOnly: true,
				Server:    "http://127.0.0.1:1",
				OnCode:    func(code string) { codeCh <- code },
			})
			sendErr <- err
		}()
		var code string
		select {
		case code = <-codeCh:
		case err := <-sendErr:
			t.Fatalf("headless Send ended before a code: %v", err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for the local-only code")
		}
		xdg := h.newXDG(t)
		stdout, stderr, exit := h.runFsendIn(t, xdg, dst, "--local", "--yes", code)
		if exit != 0 {
			t.Fatalf("CLI receiver exit %d\nstdout:\n%s\nstderr:\n%s", exit, stdout, stderr)
		}
		if err := <-sendErr; err != nil {
			t.Fatalf("headless Send: %v", err)
		}
		assertFilesEqual(t, payload, filepath.Join(dst, "local.bin"))
	})

	t.Run("cli_sender_headless_receiver", func(t *testing.T) {
		src, dst := t.TempDir(), t.TempDir()
		payload := filepath.Join(src, "local.bin")
		writeRandom(t, payload, 64*1024)
		xdg := h.newXDG(t)
		sender := h.startSender(t, xdg, "--local", payload)
		t.Cleanup(func() { _ = sender.cmd.Process.Kill() })
		code := sender.waitForCode(t, 5*time.Second)

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, err := fsend.Receive(ctx, fsend.ReceiveOptions{
			Code:      code,
			Server:    "http://127.0.0.1:1",
			TargetDir: dst,
			LocalOnly: true,
		})
		if err != nil {
			t.Fatalf("headless Receive: %v", err)
		}
		if exit := sender.wait(t, 10*time.Second); exit != 0 {
			t.Fatalf("CLI sender exit = %d", exit)
		}
		assertFilesEqual(t, payload, filepath.Join(dst, "local.bin"))
	})
}

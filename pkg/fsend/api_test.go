package fsend_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/polius/fsend/pkg/fsend"
)

func TestHeadlessOptionValidation(t *testing.T) {
	_, err := fsend.Send(context.Background(), fsend.SendOptions{})
	if !errors.Is(err, fsend.ErrUsage) {
		t.Fatalf("Send with no payload = %v, want ErrUsage", err)
	}
	_, err = fsend.Send(context.Background(), fsend.SendOptions{
		Paths:  []string{"x"},
		Stream: strings.NewReader("x"),
	})
	if !errors.Is(err, fsend.ErrUsage) {
		t.Fatalf("Send with Paths and Stream = %v, want ErrUsage", err)
	}
	_, err = fsend.Receive(context.Background(), fsend.ReceiveOptions{
		Code:      "7K3M-9Q2X-4V8B-R5TZ",
		TargetDir: t.TempDir(),
		Sink:      &bytes.Buffer{},
	})
	if !errors.Is(err, fsend.ErrUsage) {
		t.Fatalf("Receive with TargetDir and Sink = %v, want ErrUsage", err)
	}
	_, err = fsend.Receive(context.Background(), fsend.ReceiveOptions{
		Code:      "not-a-code",
		TargetDir: t.TempDir(),
	})
	if !errors.Is(err, fsend.ErrInvalidCodeFormat) {
		t.Fatalf("Receive invalid code = %v, want ErrInvalidCodeFormat", err)
	}
}

func TestHeadlessOverwriteConflict(t *testing.T) {
	serverURL := startTestServer(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "same.txt")
	if err := os.WriteFile(src, []byte("new content that differs"), 0o644); err != nil {
		t.Fatal(err)
	}
	dstDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dstDir, "same.txt"), []byte("old content"), 0o644); err != nil {
		t.Fatal(err)
	}
	codeCh := make(chan string, 1)
	sendErr := make(chan error, 1)
	go func() {
		_, err := fsend.Send(ctx, fsend.SendOptions{
			Paths:  []string{src},
			Server: serverURL,
			OnCode: func(c string) { codeCh <- c },
		})
		sendErr <- err
	}()

	_, err := fsend.Receive(ctx, fsend.ReceiveOptions{
		Code:      <-codeCh,
		Server:    serverURL,
		TargetDir: dstDir,
		Overwrite: true,
		Accept: func(o fsend.Offer) bool {
			if len(o.Files) != 1 || o.Files[0].Status != "differs" {
				t.Errorf("offer = %+v, want one differing file", o)
			}
			return true
		},
	})
	if err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if err := <-sendErr; err != nil {
		t.Fatalf("Send: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dstDir, "same.txt"))
	if err != nil || string(got) != "new content that differs" {
		t.Fatalf("overwritten file = %q, err=%v", got, err)
	}
	entries, err := os.ReadDir(dstDir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "same.txt" {
		t.Fatalf("overwrite left unexpected files: %v, err=%v", entries, err)
	}
}

func TestHeadlessPromptPasswordRetries(t *testing.T) {
	serverURL := startTestServer(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	codeCh := make(chan string, 1)
	sendErr := make(chan error, 1)
	go func() {
		_, err := fsend.SendText(ctx, "secret payload", fsend.SendOptions{
			Password: "correct horse",
			Server:   serverURL,
			OnCode:   func(c string) { codeCh <- c },
		})
		sendErr <- err
	}()
	var out bytes.Buffer
	var attempts []int
	_, err := fsend.Receive(ctx, fsend.ReceiveOptions{
		Code:   <-codeCh,
		Server: serverURL,
		Sink:   &out,
		Accept: func(o fsend.Offer) bool {
			if !o.HasPassword || !o.Text {
				t.Errorf("offer = %+v, want password-protected text", o)
			}
			return true
		},
		PromptPassword: func(attempt int) (string, error) {
			attempts = append(attempts, attempt)
			if attempt == 1 {
				return "wrong horse", nil
			}
			return "correct horse", nil
		},
	})
	if err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if err := <-sendErr; err != nil {
		t.Fatalf("Send: %v", err)
	}
	if len(attempts) != 2 || attempts[0] != 1 || attempts[1] != 2 {
		t.Fatalf("password attempts = %v, want [1 2]", attempts)
	}
	if out.String() != "secret payload" {
		t.Fatalf("payload = %q", out.String())
	}
}

func TestHeadlessPasswordErrors(t *testing.T) {
	serverURL := startTestServer(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	codeCh := make(chan string, 1)
	sendErr := make(chan error, 1)
	go func() {
		_, err := fsend.SendText(ctx, "secret payload", fsend.SendOptions{
			Password: "correct",
			Server:   serverURL,
			OnCode:   func(c string) { codeCh <- c },
		})
		sendErr <- err
	}()
	_, err := fsend.Receive(ctx, fsend.ReceiveOptions{
		Code:      <-codeCh,
		Server:    serverURL,
		TargetDir: t.TempDir(),
	})
	if !errors.Is(err, fsend.ErrPasswordRequired) {
		t.Fatalf("Receive without password = %v, want ErrPasswordRequired", err)
	}
	cancel()
	<-sendErr

	ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel2()
	codeCh2 := make(chan string, 1)
	sendErr2 := make(chan error, 1)
	go func() {
		_, err := fsend.SendText(ctx2, "secret payload", fsend.SendOptions{
			Password: "correct",
			Server:   serverURL,
			OnCode:   func(c string) { codeCh2 <- c },
		})
		sendErr2 <- err
	}()
	var prompts int32
	_, err = fsend.Receive(ctx2, fsend.ReceiveOptions{
		Code:   <-codeCh2,
		Server: serverURL,
		Sink:   &bytes.Buffer{},
		PromptPassword: func(int) (string, error) {
			atomic.AddInt32(&prompts, 1)
			return "wrong", nil
		},
	})
	if !errors.Is(err, fsend.ErrWrongPassword) {
		t.Fatalf("Receive with wrong password = %v, want ErrWrongPassword", err)
	}
	if got := atomic.LoadInt32(&prompts); got != 3 {
		t.Fatalf("PromptPassword called %d times, want 3", got)
	}
	cancel2()
	<-sendErr2
}

func TestHeadlessCancelsDuringAccept(t *testing.T) {
	serverURL := startTestServer(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	codeCh := make(chan string, 1)
	sendErr := make(chan error, 1)
	go func() {
		_, err := fsend.SendText(ctx, "waiting", fsend.SendOptions{
			Server: serverURL,
			OnCode: func(c string) { codeCh <- c },
		})
		sendErr <- err
	}()
	entered := make(chan struct{})
	recvErr := make(chan error, 1)
	go func() {
		_, err := fsend.Receive(ctx, fsend.ReceiveOptions{
			Code:      <-codeCh,
			Server:    serverURL,
			TargetDir: t.TempDir(),
			Accept: func(fsend.Offer) bool {
				close(entered)
				<-ctx.Done()
				return false
			},
		})
		recvErr <- err
	}()
	select {
	case <-entered:
		cancel()
	case <-ctx.Done():
		t.Fatal("Accept was not reached")
	}
	if err := <-recvErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("Receive = %v, want context.Canceled", err)
	}
	<-sendErr
}

func TestHeadlessSanitizesPeerMetadata(t *testing.T) {
	serverURL := startTestServer(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	codeCh := make(chan string, 1)
	sendErr := make(chan error, 1)
	peerCh := make(chan string, 1)
	go func() {
		_, err := fsend.SendText(ctx, "hi", fsend.SendOptions{
			Server:     serverURL,
			DeviceName: "bad\x1b\u202ehost",
			OnCode:     func(c string) { codeCh <- c },
			OnPeer:     func(peer, _ string, _ bool) { peerCh <- peer },
		})
		sendErr <- err
	}()
	var offerPeer string
	_, err := fsend.Receive(ctx, fsend.ReceiveOptions{
		Code:       <-codeCh,
		Server:     serverURL,
		Sink:       &bytes.Buffer{},
		DeviceName: "evil\u2066peer",
		Accept: func(o fsend.Offer) bool {
			offerPeer = o.Peer
			return true
		},
	})
	if err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if err := <-sendErr; err != nil {
		t.Fatalf("Send: %v", err)
	}
	if offerPeer != "badhost" {
		t.Fatalf("offer peer = %q, want badhost", offerPeer)
	}
	if peer := <-peerCh; peer != "evilpeer" {
		t.Fatalf("OnPeer peer = %q, want evilpeer", peer)
	}
}

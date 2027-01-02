package fsend_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/polius/fsend/pkg/fsend"
)

func TestHeadlessSendReceivePathsAndTargetDir(t *testing.T) {
	const serverPw = "headless-server-password-1234"
	serverURL := startTestServer(t, serverPw)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	srcDir := t.TempDir()
	data1 := []byte("first headless file\n")
	data2 := []byte("nested headless file\n")
	if err := os.MkdirAll(filepath.Join(srcDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "one.txt"), data1, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "sub", "two.txt"), data2, 0o644); err != nil {
		t.Fatal(err)
	}
	dstDir := t.TempDir()

	codeCh := make(chan string, 1)
	sendResult := make(chan struct {
		res *fsend.SendResult
		err error
	}, 1)
	go func() {
		var peer, route string
		res, err := fsend.Send(ctx, fsend.SendOptions{
			Paths:          []string{srcDir},
			Server:         serverURL,
			ServerPassword: serverPw,
			Password:       "transfer-secret",
			OnCode:         func(c string) { codeCh <- c },
			OnPeer: func(p, r string, accepted bool) {
				if accepted {
					peer, route = p, r
				}
			},
			OnProgress: func(p fsend.Progress) {
				if res := p; res.Total > 0 && p.Transferred > p.Total {
					t.Errorf("progress beyond total: %+v", p)
				}
			},
		})
		if res != nil {
			if res.Peer == "" {
				res.Peer = peer
			}
			if res.Route == "" {
				res.Route = route
			}
		}
		sendResult <- struct {
			res *fsend.SendResult
			err error
		}{res, err}
	}()

	var (
		mu     sync.Mutex
		offer  fsend.Offer
		accept bool
	)
	recvRes, err := fsend.Receive(ctx, fsend.ReceiveOptions{
		Code:           <-codeCh,
		Server:         serverURL,
		ServerPassword: serverPw,
		TargetDir:      dstDir,
		PromptPassword: func(attempt int) (string, error) { return "transfer-secret", nil },
		Accept: func(o fsend.Offer) bool {
			mu.Lock()
			offer = o
			accept = true
			mu.Unlock()
			return true
		},
	})
	if err != nil {
		t.Fatalf("Receive: %v", err)
	}
	got := <-sendResult
	if got.err != nil {
		t.Fatalf("Send: %v", got.err)
	}
	if got.res.Code == "" || got.res.TotalFiles != 2 || got.res.TotalBytes != uint64(len(data1)+len(data2)) {
		t.Fatalf("send result = %+v", got.res)
	}
	if got.res.Peer == "" || got.res.Route == "" {
		t.Fatalf("send result missing peer/route: %+v", got.res)
	}
	if recvRes.Peer == "" || recvRes.Route == "" || recvRes.TotalBytes != uint64(len(data1)+len(data2)) {
		t.Fatalf("receive result = %+v", recvRes)
	}
	if len(recvRes.Files) != 2 {
		t.Fatalf("receive files = %+v", recvRes.Files)
	}
	mu.Lock()
	if !accept || offer.Peer == "" || offer.Route == "" || len(offer.Files) != 2 || offer.DisplayName == "" || offer.TotalBytes != uint64(len(data1)+len(data2)) {
		t.Fatalf("offer = %+v", offer)
	}
	for _, f := range offer.Files {
		if f.Path == "" || f.Status != "new" {
			t.Fatalf("offer file = %+v, want a new path", f)
		}
	}
	mu.Unlock()
	wrapper := filepath.Base(srcDir)
	if b, err := os.ReadFile(filepath.Join(dstDir, wrapper, "one.txt")); err != nil || !bytes.Equal(b, data1) {
		t.Fatalf("one.txt = %q, err=%v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(dstDir, wrapper, "sub", "two.txt")); err != nil || !bytes.Equal(b, data2) {
		t.Fatalf("two.txt = %q, err=%v", b, err)
	}
}

func TestHeadlessStreamSinkAndValidateCode(t *testing.T) {
	const serverPw = "headless-stream-password-1234"
	serverURL := startTestServer(t, serverPw)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	code, err := fsend.GenerateCode()
	if err != nil {
		t.Fatal(err)
	}
	if err := fsend.ValidateCode(strings.ToUpper(code)); err != nil {
		t.Fatalf("ValidateCode(%q): %v", code, err)
	}
	if err := fsend.ValidateCode("not-a-code"); err == nil {
		t.Fatal("ValidateCode accepted invalid code")
	}

	codeCh := make(chan string, 1)
	sendErr := make(chan error, 1)
	go func() {
		_, err := fsend.Send(ctx, fsend.SendOptions{
			Stream:         strings.NewReader("hello stream\n"),
			IsText:         true,
			DisplayName:    "note.txt",
			Server:         serverURL,
			ServerPassword: serverPw,
			OnCode:         func(c string) { codeCh <- c },
		})
		sendErr <- err
	}()
	var out bytes.Buffer
	res, err := fsend.Receive(ctx, fsend.ReceiveOptions{
		Code:           <-codeCh,
		Server:         serverURL,
		ServerPassword: serverPw,
		Sink:           &out,
		Accept: func(o fsend.Offer) bool {
			if !o.Text || len(o.Files) != 0 {
				t.Errorf("text offer = %+v", o)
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
	if out.String() != "hello stream\n" {
		t.Fatalf("sink got %q", out.String())
	}
	if res.Peer == "" || res.Route == "" {
		t.Fatalf("result = %+v", res)
	}
}

func TestHeadlessRawStreamOffer(t *testing.T) {
	serverURL := startTestServer(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	codeCh := make(chan string, 1)
	sendErr := make(chan error, 1)
	go func() {
		_, err := fsend.Send(ctx, fsend.SendOptions{
			Stream:      strings.NewReader("raw stream payload"),
			DisplayName: "blob.bin",
			Server:      serverURL,
			OnCode:      func(c string) { codeCh <- c },
		})
		sendErr <- err
	}()
	var out bytes.Buffer
	_, err := fsend.Receive(ctx, fsend.ReceiveOptions{
		Code:   <-codeCh,
		Server: serverURL,
		Sink:   &out,
		Accept: func(o fsend.Offer) bool {
			if o.Text || len(o.Files) != 1 || o.Files[0].Path != "blob.bin" || o.Files[0].Status != "new" {
				t.Errorf("raw stream offer = %+v", o)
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
	if out.String() != "raw stream payload" {
		t.Fatalf("sink got %q", out.String())
	}
}

func TestHeadlessLocalOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	srcDir := t.TempDir()
	data := []byte("local only payload\n")
	src := filepath.Join(srcDir, "local.txt")
	if err := os.WriteFile(src, data, 0o644); err != nil {
		t.Fatal(err)
	}
	dstDir := t.TempDir()
	codeCh := make(chan string, 1)
	sendErr := make(chan error, 1)
	go func() {
		_, err := fsend.Send(ctx, fsend.SendOptions{
			Paths:     []string{src},
			LocalOnly: true,
			OnCode:    func(c string) { codeCh <- c },
		})
		sendErr <- err
	}()
	var code string
	select {
	case code = <-codeCh:
	case err := <-sendErr:
		t.Fatalf("Send local-only ended before a code: %v", err)
	case <-ctx.Done():
		t.Fatal("timed out waiting for the local-only code")
	}
	res, err := fsend.Receive(ctx, fsend.ReceiveOptions{
		Code:      code,
		TargetDir: dstDir,
		LocalOnly: true,
	})
	if err != nil {
		t.Fatalf("Receive local-only: %v", err)
	}
	if err := <-sendErr; err != nil {
		t.Fatalf("Send local-only: %v", err)
	}
	if res.Route == "" || len(res.Files) != 1 {
		t.Fatalf("result = %+v", res)
	}
	got, err := os.ReadFile(filepath.Join(dstDir, "local.txt"))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("local file = %q, err=%v", got, err)
	}
}

func TestHeadlessTargetDirRetryAfterDrop(t *testing.T) {
	const serverPw = "headless-resume-password-1234"
	serverURL := startTestServer(t, serverPw)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	drop := &dropController{dropAt: 3<<20 + 12345}
	restore := fsend.SetTestPacketConnWrapper(drop.wrap)
	defer restore()

	srcDir := t.TempDir()
	data := make([]byte, 5<<20+12345)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(srcDir, "resume-headless.bin")
	if err := os.WriteFile(src, data, 0o644); err != nil {
		t.Fatal(err)
	}
	dstDir := t.TempDir()
	codeCh := make(chan string, 1)
	sendErr := make(chan error, 1)
	go func() {
		_, err := fsend.Send(ctx, fsend.SendOptions{
			Paths:          []string{src},
			Server:         serverURL,
			ServerPassword: serverPw,
			OnCode:         func(c string) { codeCh <- c },
		})
		sendErr <- err
	}()
	res, err := fsend.Receive(ctx, fsend.ReceiveOptions{
		Code:           <-codeCh,
		Server:         serverURL,
		ServerPassword: serverPw,
		TargetDir:      dstDir,
	})
	if err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if err := <-sendErr; err != nil {
		t.Fatalf("Send: %v", err)
	}
	if !drop.fired {
		t.Fatal("drop was not injected")
	}
	if len(res.Files) != 1 || res.Files[0].Size != uint64(len(data)) {
		t.Fatalf("result = %+v", res)
	}
	got, err := os.ReadFile(filepath.Join(dstDir, "resume-headless.bin"))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("received file mismatch: %d bytes, err=%v", len(got), err)
	}
}

func TestHeadlessDefaultLANWithServerUnavailable(t *testing.T) {
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		if attempt > 1 {
			time.Sleep(100 * time.Millisecond)
		}
		if lastErr = runDefaultLANWithServerUnavailable(t); lastErr == nil {
			return
		}
		t.Logf("attempt %d: %v", attempt, lastErr)
	}
	t.Fatalf("default LAN fallback failed after retries: %v", lastErr)
}

func runDefaultLANWithServerUnavailable(t *testing.T) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	srcDir, dstDir := t.TempDir(), t.TempDir()
	data := []byte("default lan payload\n")
	src := filepath.Join(srcDir, "lan.txt")
	if err := os.WriteFile(src, data, 0o644); err != nil {
		return err
	}
	codeCh := make(chan string, 1)
	sendErr := make(chan error, 1)
	go func() {
		_, err := fsend.Send(ctx, fsend.SendOptions{
			Paths:  []string{src},
			Server: "http://127.0.0.1:1",
			OnCode: func(c string) { codeCh <- c },
		})
		sendErr <- err
	}()
	res, err := fsend.Receive(ctx, fsend.ReceiveOptions{
		Code:      <-codeCh,
		TargetDir: dstDir,
		Server:    "http://127.0.0.1:1",
	})
	if err != nil {
		cancel()
		<-sendErr
		return fmt.Errorf("Receive over default LAN fallback: %w", err)
	}
	if err := <-sendErr; err != nil {
		return fmt.Errorf("Send over default LAN fallback: %w", err)
	}
	if res.Route == "" || len(res.Files) != 1 {
		return fmt.Errorf("result = %+v", res)
	}
	got, err := os.ReadFile(filepath.Join(dstDir, "lan.txt"))
	if err != nil || !bytes.Equal(got, data) {
		return fmt.Errorf("file = %q, err=%v", got, err)
	}
	return nil
}

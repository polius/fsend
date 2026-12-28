package fsend_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/polius/fsend/internal/relay"
	"github.com/polius/fsend/internal/server"
	"github.com/polius/fsend/pkg/fsend"
)

func startTestServer(t *testing.T, serverPassword string) string {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("ListenUDP: %v", err)
	}
	udpPort := udpConn.LocalAddr().(*net.UDPAddr).Port
	relaySrv := relay.NewServer(udpConn, relay.ServerConfig{Logger: logger})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = relaySrv.Run(ctx)
		close(done)
	}()

	srv := server.New(server.Config{
		Logger:         logger,
		ServerPassword: serverPassword,
	}).WithRelay(relaySrv, udpPort)
	go srv.StartJanitor(ctx)

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		srv.ReleaseWaiters()
		ts.Close()
		cancel()
		_ = udpConn.Close()
		<-done
	})
	return ts.URL
}

func TestGenerateAndValidateCode(t *testing.T) {
	c, err := fsend.GenerateCode()
	if err != nil {
		t.Fatalf("GenerateCode: %v", err)
	}
	if err := fsend.ValidateCode(c); err != nil {
		t.Fatalf("ValidateCode(%q): %v", c, err)
	}
	if err := fsend.ValidateCode("bad-code"); err == nil {
		t.Fatal("expected invalid code to fail ValidateCode")
	}
}

func TestSendAndReceiveFileAndStream(t *testing.T) {
	const srvPw = "embeddable-sdk-server-password-1234"
	srvURL := startTestServer(t, srvPw)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	dir := t.TempDir()
	srcPath := filepath.Join(dir, "payload.bin")
	want := bytes.Repeat([]byte("post-quantum-sdk-file-transfer\n"), 2048)
	if err := os.WriteFile(srcPath, want, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	codeCh := make(chan string, 1)
	sendResCh := make(chan *fsend.SendResult, 1)
	sendErrCh := make(chan error, 1)

	go func() {
		res, err := fsend.Send(ctx, fsend.SendOptions{
			Paths:          []string{srcPath},
			Password:       "extra-pass",
			Server:         srvURL,
			ServerPassword: srvPw,
			DeviceName:     "sdk-sender",
			OnCode: func(c string) {
				codeCh <- c
			},
			OnPeer: func(_ string, _ string, _ bool) {},
			OnProgress: func(_, _ uint64) {
			},
		})
		sendResCh <- res
		sendErrCh <- err
	}()

	shareCode := <-codeCh
	dstDir := filepath.Join(dir, "out")
	var offered fsend.Offer

	recvRes, err := fsend.Receive(ctx, fsend.ReceiveOptions{
		Code:           shareCode,
		TargetDir:      dstDir,
		Server:         srvURL,
		DeviceName:     "sdk-receiver",
		Overwrite:      true,
		ServerPassword: srvPw,
		PromptPassword: func(_ int) (string, error) {
			return "extra-pass", nil
		},
		Accept: func(o fsend.Offer) bool {
			offered = o
			return true
		},
		OnProgress: func(_, _ uint64) {},
	})
	if err != nil {
		t.Fatalf("Receive file: %v", err)
	}
	if serr := <-sendErrCh; serr != nil {
		t.Fatalf("Send file: %v", serr)
	}
	sendRes := <-sendResCh
	if sendRes.VerifiedFiles != 1 || recvRes.VerifiedFiles != 1 {
		t.Fatalf("expected 1 verified file, send=%+v recv=%+v", sendRes, recvRes)
	}
	if !offered.HasPassword || offered.FileCount != 1 {
		t.Fatalf("unexpected offer: %+v", offered)
	}
	got, err := os.ReadFile(filepath.Join(dstDir, "payload.bin"))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("received file mismatch: err=%v len=%d", err, len(got))
	}

	// Stream / text transfer to Sink
	textCodeCh := make(chan string, 1)
	textErrCh := make(chan error, 1)
	const wantText = "hello from pkg/fsend stream mode"
	go func() {
		_, serr := fsend.Send(ctx, fsend.SendOptions{
			Stream:         strings.NewReader(wantText),
			IsText:         true,
			Server:         srvURL,
			ServerPassword: srvPw,
			OnCode:         func(c string) { textCodeCh <- c },
		})
		textErrCh <- serr
	}()

	var sink bytes.Buffer
	if _, err := fsend.Receive(ctx, fsend.ReceiveOptions{
		Code:           <-textCodeCh,
		Sink:           &sink,
		Server:         srvURL,
		ServerPassword: srvPw,
	}); err != nil {
		t.Fatalf("Receive stream: %v", err)
	}
	if serr := <-textErrCh; serr != nil {
		t.Fatalf("Send stream: %v", serr)
	}
	if sink.String() != wantText {
		t.Fatalf("sink = %q, want %q", sink.String(), wantText)
	}
}

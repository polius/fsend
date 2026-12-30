package fsend_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/polius/fsend/internal/relay"
	"github.com/polius/fsend/internal/server"
	"github.com/polius/fsend/pkg/fsend"
)

func startTestServer(t *testing.T, serverPassword string) string {
	t.Helper()
	restoreLAN := fsend.SetTestDisableLAN(true)
	t.Cleanup(restoreLAN)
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

func TestSendReceiveText(t *testing.T) {
	const serverPw = "test-server-password-1234"
	const text = "hello from the fsend library\n"
	serverURL := startTestServer(t, serverPw)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	codeCh := make(chan string, 1)
	sendErr := make(chan error, 1)
	go func() {
		_, err := fsend.SendText(ctx, text, fsend.SendOptions{
			Server:         serverURL,
			ServerPassword: serverPw,
			DeviceName:     "headless-sender",
			OnCode:         func(c string) { codeCh <- c },
		})
		sendErr <- err
	}()

	var out bytes.Buffer
	var gotText string
	res, err := fsend.Receive(ctx, fsend.ReceiveOptions{
		Code:           <-codeCh,
		Server:         serverURL,
		ServerPassword: serverPw,
		DeviceName:     "headless-receiver",
		Sink:           &out,
		Accept: func(o fsend.Offer) bool {
			if !o.Text {
				t.Errorf("offer = %+v, want text", o)
			}
			return true
		},
		OnText: func(text string) { gotText = text },
	})
	if err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if err := <-sendErr; err != nil {
		t.Fatalf("Send: %v", err)
	}
	if out.String() != text || res.Text != text || gotText != text {
		t.Fatalf("text mismatch: sink=%q result=%q callback=%q", out.String(), res.Text, gotText)
	}
}

func TestSendReceiveSingleFile(t *testing.T) {
	serverURL := startTestServer(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	srcDir := t.TempDir()
	data := []byte("single file payload")
	src := filepath.Join(srcDir, "one.txt")
	if err := os.WriteFile(src, data, 0o644); err != nil {
		t.Fatal(err)
	}
	dstDir := t.TempDir()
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
	res, err := fsend.Receive(ctx, fsend.ReceiveOptions{Code: <-codeCh, Server: serverURL, TargetDir: dstDir})
	if err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if err := <-sendErr; err != nil {
		t.Fatalf("Send: %v", err)
	}
	if len(res.Files) != 1 || res.Files[0].Size != uint64(len(data)) {
		t.Fatalf("result = %+v", res)
	}
	got, err := os.ReadFile(filepath.Join(dstDir, "one.txt"))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("got %q, err=%v", got, err)
	}
}

func TestReceiveRejectsInvalidCode(t *testing.T) {
	_, err := fsend.Receive(context.Background(), fsend.ReceiveOptions{
		Code:      "not-a-code",
		TargetDir: t.TempDir(),
	})
	if !errors.Is(err, fsend.ErrInvalidCodeFormat) {
		t.Fatalf("invalid code error = %v, want ErrInvalidCodeFormat", err)
	}
}

func TestServerPasswordRequired(t *testing.T) {
	serverURL := startTestServer(t, "correct-server-password-1234")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	code, err := fsend.GenerateCode()
	if err != nil {
		t.Fatal(err)
	}
	_, err = fsend.Receive(ctx, fsend.ReceiveOptions{
		Code:           code,
		TargetDir:      t.TempDir(),
		Server:         serverURL,
		ServerPassword: "wrong-server-password-1234",
	})
	if !errors.Is(err, fsend.ErrServerAuthRequired) {
		t.Fatalf("Receive with wrong server password = %v, want ErrServerAuthRequired", err)
	}
	_, err = fsend.SendText(ctx, "x", fsend.SendOptions{
		Server:         serverURL,
		ServerPassword: "wrong-server-password-1234",
	})
	if !errors.Is(err, fsend.ErrServerAuthRequired) {
		t.Fatalf("SendText with wrong server password = %v, want ErrServerAuthRequired", err)
	}
}

func TestReceiverDecline(t *testing.T) {
	serverURL := startTestServer(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	codeCh := make(chan string, 1)
	sendErr := make(chan error, 1)
	go func() {
		_, err := fsend.SendText(ctx, "declined", fsend.SendOptions{
			Server: serverURL,
			OnCode: func(c string) { codeCh <- c },
		})
		sendErr <- err
	}()
	_, err := fsend.Receive(ctx, fsend.ReceiveOptions{
		Code:      <-codeCh,
		TargetDir: t.TempDir(),
		Server:    serverURL,
		Accept:    func(fsend.Offer) bool { return false },
	})
	if !errors.Is(err, fsend.ErrReceiverDeclined) {
		t.Fatalf("Receive declined = %v, want ErrReceiverDeclined", err)
	}
	if err := <-sendErr; !errors.Is(err, fsend.ErrReceiverDeclined) {
		t.Fatalf("Send = %v, want ErrReceiverDeclined", err)
	}
}

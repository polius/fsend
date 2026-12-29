package fsend_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/polius/fsend/internal/fserrors"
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

func TestSendReceiveOverWebSocketRelay(t *testing.T) {
	const (
		serverPw = "browser-test-server-password-1234"
		text     = "hello from the fsend library\n"
	)
	serverURL := startTestServer(t, serverPw)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	codeCh := make(chan string, 1)
	sendErr := make(chan error, 1)
	go func() {
		_, err := fsend.Send(ctx, fsend.SendOptions{
			Stream:         strings.NewReader(text),
			Name:           "notes.txt",
			IsText:         true,
			Server:         serverURL,
			ServerPassword: serverPw,
			DeviceName:     "browser-test",
			OnCode:         func(c string) { codeCh <- c },
			OnProgress:     func(uint64) {},
		})
		sendErr <- err
	}()

	var sink bytes.Buffer
	res, err := fsend.Receive(ctx, fsend.ReceiveOptions{
		Code:           <-codeCh,
		Sink:           &sink,
		Server:         serverURL,
		ServerPassword: serverPw,
		DeviceName:     "receiver-test",
		Accept: func(o fsend.Offer) bool {
			if o.Name != "notes.txt" || !o.IsText || o.FileCount != 1 {
				t.Errorf("offer = %+v", o)
			}
			return true
		},
		OnProgress: func(uint64) {},
	})
	if err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if err := <-sendErr; err != nil {
		t.Fatalf("Send: %v", err)
	}
	if sink.String() != text {
		t.Fatalf("received %q, want %q", sink.String(), text)
	}
	if res.Name != "notes.txt" || !res.IsText || res.FileCount != 1 || res.Size != uint64(len(text)) {
		t.Fatalf("result = %+v", res)
	}
}

func TestReceiveRejectsInvalidCode(t *testing.T) {
	_, err := fsend.Receive(context.Background(), fsend.ReceiveOptions{
		Code: "not-a-code",
		Sink: io.Discard,
	})
	if err == nil {
		t.Fatal("expected invalid code error")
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
		Sink:           io.Discard,
		Server:         serverURL,
		ServerPassword: "wrong-server-password-1234",
	})
	if !errors.Is(err, fserrors.ErrServerAuthRequired) {
		t.Fatalf("Receive with wrong server password = %v, want ErrServerAuthRequired", err)
	}
	_, err = fsend.Send(ctx, fsend.SendOptions{
		Stream:         strings.NewReader("x"),
		Server:         serverURL,
		ServerPassword: "wrong-server-password-1234",
	})
	if !errors.Is(err, fserrors.ErrServerAuthRequired) {
		t.Fatalf("Send with wrong server password = %v, want ErrServerAuthRequired", err)
	}
}

func TestReceiverDecline(t *testing.T) {
	serverURL := startTestServer(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	codeCh := make(chan string, 1)
	sendErr := make(chan error, 1)
	go func() {
		_, err := fsend.Send(ctx, fsend.SendOptions{
			Stream: strings.NewReader("declined"),
			Server: serverURL,
			OnCode: func(c string) { codeCh <- c },
		})
		sendErr <- err
	}()
	_, err := fsend.Receive(ctx, fsend.ReceiveOptions{
		Code:   <-codeCh,
		Sink:   io.Discard,
		Server: serverURL,
		Accept: func(fsend.Offer) bool { return false },
	})
	if !errors.Is(err, fserrors.ErrReceiverDeclined) {
		t.Fatalf("Receive declined = %v, want ErrReceiverDeclined", err)
	}
	if err := <-sendErr; !errors.Is(err, fserrors.ErrReceiverDeclined) {
		t.Fatalf("Send = %v, want ErrReceiverDeclined", err)
	}
}

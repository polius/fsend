package fsend_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"sync"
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

type memSource struct{ *bytes.Reader }

func (memSource) Close() error { return nil }

func fileSource(path string, data []byte) fsend.FileSource {
	return fsend.FileSource{
		Path:    path,
		Size:    uint64(len(data)),
		ModTime: 1_700_000_000,
		Open: func() (fsend.SourceReader, error) {
			return memSource{bytes.NewReader(data)}, nil
		},
	}
}

type memSink struct {
	mu       sync.Mutex
	dirs     map[string]bool
	files    map[string][]byte
	finished bool
	aborted  bool
}

type memWriter struct {
	sink *memSink
	path string
	buf  bytes.Buffer
}

func newMemSink() *memSink {
	return &memSink{dirs: make(map[string]bool), files: make(map[string][]byte)}
}

func (s *memSink) OpenDir(path string) error {
	s.mu.Lock()
	s.dirs[path] = true
	s.mu.Unlock()
	return nil
}

func (s *memSink) OpenFile(path string, _ uint64, _ int64) (fsend.FileWriter, error) {
	return &memWriter{sink: s, path: path}, nil
}

func (w *memWriter) Write(p []byte) error {
	_, err := w.buf.Write(p)
	return err
}

func (w *memWriter) Close() error {
	w.sink.mu.Lock()
	w.sink.files[w.path] = append([]byte(nil), w.buf.Bytes()...)
	w.sink.mu.Unlock()
	return nil
}

func (w *memWriter) Abort() error { return nil }

func (s *memSink) Finish() error {
	s.mu.Lock()
	s.finished = true
	s.mu.Unlock()
	return nil
}

func (s *memSink) Abort(error) error {
	s.mu.Lock()
	s.aborted = true
	s.mu.Unlock()
	return nil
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
			DeviceName:     "browser-test",
			OnCode:         func(c string) { codeCh <- c },
		})
		sendErr <- err
	}()

	sink := newMemSink()
	res, err := fsend.Receive(ctx, fsend.ReceiveOptions{
		Code:           <-codeCh,
		Server:         serverURL,
		ServerPassword: serverPw,
		DeviceName:     "receiver-test",
		FileSink:       sink,
		Accept: func(o fsend.Offer) bool {
			if !o.Text {
				t.Errorf("offer = %+v, want text", o)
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
	if res.Text != text {
		t.Fatalf("text = %q, want %q", res.Text, text)
	}
}

func TestSendReceiveFilesAndFolders(t *testing.T) {
	serverURL := startTestServer(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	dataA := bytes.Repeat([]byte("alpha"), 1000)
	dataB := bytes.Repeat([]byte("bravo"), 2000)
	dataC := []byte("top level file\n")

	codeCh := make(chan string, 1)
	sendErr := make(chan error, 1)
	go func() {
		_, err := fsend.SendFiles(ctx, []fsend.FileSource{
			fileSource("folder/a.txt", dataA),
			fileSource("folder/sub/b.bin", dataB),
			fileSource("top.txt", dataC),
		}, fsend.SendOptions{
			Server: serverURL,
			OnCode: func(c string) { codeCh <- c },
		})
		sendErr <- err
	}()

	sink := newMemSink()
	var offered fsend.Offer
	res, err := fsend.Receive(ctx, fsend.ReceiveOptions{
		Code:     <-codeCh,
		Server:   serverURL,
		FileSink: sink,
		Accept: func(o fsend.Offer) bool {
			offered = o
			return true
		},
	})
	if err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if err := <-sendErr; err != nil {
		t.Fatalf("Send: %v", err)
	}
	if offered.Text || len(offered.Entries) != 3 {
		t.Fatalf("offer = %+v", offered)
	}
	want := map[string][]byte{
		"folder/a.txt":     dataA,
		"folder/sub/b.bin": dataB,
		"top.txt":          dataC,
	}
	if len(res.Files) != len(want) {
		t.Fatalf("received files = %+v", res.Files)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	for path, data := range want {
		got, ok := sink.files[path]
		if !ok || !bytes.Equal(got, data) {
			t.Fatalf("file %s: ok=%v len=%d want %d", path, ok, len(got), len(data))
		}
	}
	if !sink.dirs["folder"] || !sink.dirs["folder/sub"] {
		t.Fatalf("dirs = %v", sink.dirs)
	}
}

func TestSendReceiveSingleFile(t *testing.T) {
	serverURL := startTestServer(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	data := []byte("single file payload")
	codeCh := make(chan string, 1)
	sendErr := make(chan error, 1)
	go func() {
		_, err := fsend.SendFiles(ctx, []fsend.FileSource{fileSource("one.txt", data)}, fsend.SendOptions{
			Server: serverURL,
			OnCode: func(c string) { codeCh <- c },
		})
		sendErr <- err
	}()
	sink := newMemSink()
	res, err := fsend.Receive(ctx, fsend.ReceiveOptions{Code: <-codeCh, Server: serverURL, FileSink: sink})
	if err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if err := <-sendErr; err != nil {
		t.Fatalf("Send: %v", err)
	}
	if len(res.Files) != 1 || res.Files[0].Path != "one.txt" || res.Files[0].Size != uint64(len(data)) {
		t.Fatalf("result = %+v", res)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if !bytes.Equal(sink.files["one.txt"], data) {
		t.Fatalf("got %q, want %q", sink.files["one.txt"], data)
	}
}

func TestReceiveRejectsInvalidCode(t *testing.T) {
	_, err := fsend.Receive(context.Background(), fsend.ReceiveOptions{
		Code:     "not-a-code",
		FileSink: newMemSink(),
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
		FileSink:       newMemSink(),
		Server:         serverURL,
		ServerPassword: "wrong-server-password-1234",
	})
	if !errors.Is(err, fserrors.ErrServerAuthRequired) {
		t.Fatalf("Receive with wrong server password = %v, want ErrServerAuthRequired", err)
	}
	_, err = fsend.SendText(ctx, "x", fsend.SendOptions{
		Server:         serverURL,
		ServerPassword: "wrong-server-password-1234",
	})
	if !errors.Is(err, fserrors.ErrServerAuthRequired) {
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
		Code:     <-codeCh,
		FileSink: newMemSink(),
		Server:   serverURL,
		Accept:   func(fsend.Offer) bool { return false },
	})
	if !errors.Is(err, fserrors.ErrReceiverDeclined) {
		t.Fatalf("Receive declined = %v, want ErrReceiverDeclined", err)
	}
	if err := <-sendErr; !errors.Is(err, fserrors.ErrReceiverDeclined) {
		t.Fatalf("Send = %v, want ErrReceiverDeclined", err)
	}
}

//go:build v5 && (amd64 || arm64 || v5all)

package quicconn

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/polius/fsend/internal/fserrors"
)

// The v5 handshake uses real TLS and QUIC via ListenAddr/Dial, so this
// exercises the sequential wire flow end to end.
func TestHandshakeV5_Agrees(t *testing.T) {
	ln, err := ListenAddr("127.0.0.1:0", "abc-defg-hjk")
	if err != nil {
		t.Fatalf("ListenAddr: %v", err)
	}
	defer ln.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var sendRes, recvRes *AcceptResult
	var sendErr, recvErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		sendRes, sendErr = ln.Accept(ctx)
	}()
	go func() {
		defer wg.Done()
		time.Sleep(50 * time.Millisecond)
		recvRes, recvErr = Dial(ctx, ln.ln.Addr().String(), "abc-defg-hjk")
	}()
	wg.Wait()
	if sendErr != nil {
		t.Fatalf("sender: %v", sendErr)
	}
	if recvErr != nil {
		t.Fatalf("receiver: %v", recvErr)
	}
	defer sendRes.Close()
	defer recvRes.Close()
	if len(sendRes.Streams.Binding) == 0 {
		t.Fatal("empty session binding")
	}
	if !bytes.Equal(sendRes.Streams.Binding, recvRes.Streams.Binding) {
		t.Fatal("session bindings differ")
	}
}

func TestHandshakeV5_WrongCodeRejected(t *testing.T) {
	ln, err := ListenAddr("127.0.0.1:0", "abc-defg-hjk")
	if err != nil {
		t.Fatalf("ListenAddr: %v", err)
	}
	defer ln.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var sendErr, recvErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, sendErr = ln.Accept(ctx)
	}()
	go func() {
		defer wg.Done()
		time.Sleep(50 * time.Millisecond)
		_, recvErr = Dial(ctx, ln.ln.Addr().String(), "xyz-pqrs-tuv")
	}()
	wg.Wait()
	if !errors.Is(sendErr, fserrors.ErrPeerAuthFailed) {
		t.Errorf("sender: got %v, want ErrPeerAuthFailed", sendErr)
	}
	if !errors.Is(recvErr, fserrors.ErrPeerAuthFailed) && !errors.Is(recvErr, ErrUnconfirmed) {
		t.Errorf("receiver: got %v, want ErrPeerAuthFailed or ErrUnconfirmed", recvErr)
	}
}

func TestCheckV5Header(t *testing.T) {
	share := make([]byte, 32)
	cases := []struct {
		name      string
		msg       []byte
		want      error
		malformed bool
	}{
		{"v2", append([]byte{'S'}, share...), fserrors.ErrIncompatibleVersion, false},
		{"v3", append([]byte{'C', 1}, share...), fserrors.ErrIncompatibleVersion, false},
		{"future suite version", append([]byte{'Q', 9}, make([]byte, v5Msg1Len-2)...), fserrors.ErrIncompatibleVersion, false},
		{"short", []byte{'Q'}, fserrors.ErrPeerAuthFailed, true},
		{"bad suite", append([]byte{'X', 1}, make([]byte, v5Msg1Len-2)...), fserrors.ErrPeerAuthFailed, true},
		{"wrong length", append([]byte{'Q', 1}, make([]byte, v5Msg1Len-3)...), fserrors.ErrPeerAuthFailed, true},
		{"empty", nil, fserrors.ErrPeerAuthFailed, true},
	}
	for _, c := range cases {
		err := checkV5Header(c.msg, v5Msg1Len)
		if !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
		}
		if malformed := errors.Is(err, ErrMalformedPake); malformed != c.malformed {
			t.Errorf("%s: malformed = %v, want %v (%v)", c.name, malformed, c.malformed, err)
		}
	}
	valid := append([]byte{'Q', 1}, make([]byte, v5Msg1Len-2)...)
	if err := checkV5Header(valid, v5Msg1Len); err != nil {
		t.Errorf("valid msg1 rejected: %v", err)
	}
	if err := checkV5Header(valid, v5Msg2Len); !errors.Is(err, fserrors.ErrPeerAuthFailed) {
		t.Errorf("msg1 accepted as msg2: %v", err)
	}
}

func TestEncodePublicContext(t *testing.T) {
	got := encodePublicContext([]byte{1, 2}, []byte("u"), []byte("ss"))
	want := []byte{
		0, 0, 0, 2, 1, 2,
		0, 0, 0, 1, 'u',
		0, 0, 0, 2, 's', 's',
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("got %x, want %x", got, want)
	}
}

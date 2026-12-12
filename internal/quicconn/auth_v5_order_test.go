//go:build v5

package quicconn

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/polius/fsend/internal/cpaceoquake"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/pqkdf"
)

func failsRunV5(l *Listener) (n int, penalised bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.failsRun, !l.nextStart.IsZero()
}

type rawV5Peer struct {
	conn     *quic.Conn
	ctrl     *quic.Stream
	state    *cpaceoquake.State
	exporter []byte
	wire1    []byte
	wire2    []byte
	msg2     []byte
}

// dialRawV5 connects as a hand-rolled v5 receiver, learns the sender's
// exporter, and completes CPaceOQUAKE up to msg2.
func dialRawV5(t *testing.T, addr, code string) *rawV5Peer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := quic.DialAddr(ctx, addr, ReceiverTLSConfig(), QuicConfig())
	if err != nil {
		t.Fatal(err)
	}
	p := &rawV5Peer{conn: c}
	t.Cleanup(func() {
		_ = c.CloseWithError(0, "")
		if p.state != nil {
			p.state.Destroy()
		}
	})
	ctrl, err := c.AcceptStream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p.ctrl = ctrl
	// The sender primes the control stream before reading msg1.
	var prelude [1]byte
	if _, err := io.ReadFull(ctrl, prelude[:]); err != nil {
		t.Fatalf("read prelude: %v", err)
	}
	tlsState := c.ConnectionState().TLS
	p.exporter, err = tlsState.ExportKeyingMaterial(exporterLabelV5, nil, exporterLen)
	if err != nil {
		t.Fatalf("exporter: %v", err)
	}
	publicContext := encodePublicContext(p.exporter, publicContextU, publicContextS)
	p.state, p.wire1, err = cpaceoquake.Init(cpaceOQUAKEDST, []byte(code), publicContext, nil, rand.Reader)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	p.wire1 = append([]byte{suiteOQUAKE, suiteVersion}, p.wire1[2:]...)
	if err := writeFramed(ctrl, p.wire1); err != nil {
		t.Fatalf("send msg1: %v", err)
	}
	p.wire2, err = readFramed(ctrl, maxPakeMsgLen)
	if err != nil {
		t.Fatalf("recv msg2: %v", err)
	}
	p.msg2 = pqkdf.Concat(pqkdf.LV(p.wire2[2:34]), p.wire2[34:])
	return p
}

func (p *rawV5Peer) sendMsg3(t *testing.T) (key, msg3 []byte) {
	t.Helper()
	key, msg3, _, err := cpaceoquake.InitiatorFinish(p.state, p.msg2)
	if err != nil {
		t.Fatalf("InitiatorFinish: %v", err)
	}
	if err := writeFramed(p.ctrl, msg3); err != nil {
		t.Fatalf("send msg3: %v", err)
	}
	return key, msg3
}

// A peer that withholds msg3 gets no msg4 and is not counted.
func TestV5Sender_NoMsg4WithoutMsg3(t *testing.T) {
	ln, err := ListenAddr("127.0.0.1:0", "abc-defg-hjk")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	p := dialRawV5(t, ln.ln.Addr().String(), "xyz-pqrs-tuv")
	_ = p.conn.CloseWithError(0, "")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = ln.Accept(ctx)
	if errors.Is(err, fserrors.ErrPeerAuthFailed) {
		t.Fatalf("a peer that withheld msg3 counted as a failed PAKE: %v", err)
	}
	if n, pen := failsRunV5(ln); n != 0 || pen {
		t.Fatalf("failsRun = %d, penalised = %v; want none", n, pen)
	}
}

// A wrong h is a failed PAKE: counted, and the sender closes without
// sending msg4.
func TestV5Sender_WrongHCountsAndNoMsg4(t *testing.T) {
	ln, err := ListenAddr("127.0.0.1:0", "abc-defg-hjk")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	p := dialRawV5(t, ln.ln.Addr().String(), "xyz-pqrs-tuv")
	_, msg3 := p.sendMsg3(t)
	_ = msg3

	_ = p.ctrl.SetReadDeadline(time.Now().Add(5 * time.Second))
	var b [1]byte
	n, err := p.ctrl.Read(b[:])
	if n != 0 || !peerRejected(err) {
		t.Fatalf("after a wrong h: read %d byte(s), err %v; want the handshake-failed close and no msg4", n, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := ln.Accept(ctx); !errors.Is(err, fserrors.ErrPeerAuthFailed) {
		t.Fatalf("got %v, want ErrPeerAuthFailed", err)
	}
	if n, pen := failsRunV5(ln); n != 1 || !pen {
		t.Fatalf("failsRun = %d, penalised = %v; want 1 and a penalty", n, pen)
	}
}

// A correct h gets msg4, and the tag matches the expected transcript.
func TestV5Sender_RightHSendsMsg4(t *testing.T) {
	ln, err := ListenAddr("127.0.0.1:0", "abc-defg-hjk")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	p := dialRawV5(t, ln.ln.Addr().String(), "abc-defg-hjk")
	key, msg3 := p.sendMsg3(t)

	_ = p.ctrl.SetReadDeadline(time.Now().Add(5 * time.Second))
	tag := make([]byte, tagLen)
	if _, err := io.ReadFull(p.ctrl, tag); err != nil {
		t.Fatalf("read msg4: %v", err)
	}
	want := confirmTagV5(key, p.exporter, p.wire1, p.wire2, msg3)
	if !bytes.Equal(tag, want) {
		t.Fatalf("msg4 mismatch\n got %x\nwant %x", tag, want)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := ln.Accept(ctx)
	if err != nil {
		t.Fatalf("Accept: %v", err)
	}
	defer res.Close()
	if n, pen := failsRunV5(ln); n != 0 || pen {
		t.Fatalf("failsRun = %d, penalised = %v; want none", n, pen)
	}
}

// A v3 peer is rejected before it can consume a guess.
func TestV5Sender_V3PeerNoPenalty(t *testing.T) {
	ln, err := ListenAddr("127.0.0.1:0", "abc-defg-hjk")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := quic.DialAddr(ctx, ln.ln.Addr().String(), ReceiverTLSConfig(), QuicConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseWithError(0, "")
	ctrl, err := c.AcceptStream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var prelude [1]byte
	if _, err := io.ReadFull(ctrl, prelude[:]); err != nil {
		t.Fatalf("read prelude: %v", err)
	}
	// A v3 CPace message: suite 'C', version 1, 32-byte share.
	v3 := append([]byte{suiteCPace, suiteVersion}, make([]byte, 32)...)
	if err := writeFramed(ctrl, v3); err != nil {
		t.Fatal(err)
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	if _, err := ln.Accept(ctx2); !errors.Is(err, fserrors.ErrIncompatibleVersion) {
		t.Fatalf("got %v, want ErrIncompatibleVersion", err)
	}
	if n, pen := failsRunV5(ln); n != 0 || pen {
		t.Fatalf("failsRun = %d, penalised = %v; a version mismatch must not count", n, pen)
	}
}

func FuzzCheckV5Header(f *testing.F) {
	f.Add(append([]byte{'Q', suiteVersion}, make([]byte, v5Msg1Len-2)...))
	f.Add(append([]byte{'C', suiteVersion}, make([]byte, 32)...))
	f.Add(append([]byte{'S'}, make([]byte, 32)...))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, msg []byte) {
		_ = checkV5Header(msg, v5Msg1Len)
	})
}

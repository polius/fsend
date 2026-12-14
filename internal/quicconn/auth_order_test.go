package quicconn

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/polius/fsend/internal/cpaceoquake"
	"github.com/polius/fsend/internal/fserrors"
)

func failsRun(l *Listener) (n int, penalised bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.failsRun, !l.nextStart.IsZero()
}

type rawPakePeer struct {
	conn     *quic.Conn
	ctrl     *quic.Stream
	state    *cpaceoquake.State
	exporter []byte
	wire1    []byte
	wire2    []byte
	msg2     []byte
}

// dialRawPake connects as a hand-rolled CPaceOQUAKE receiver, learns the sender's
// exporter, and completes CPaceOQUAKE up to msg2.
func dialRawPake(t *testing.T, addr, code string) *rawPakePeer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := quic.DialAddr(ctx, addr, ReceiverTLSConfig(), QuicConfig())
	if err != nil {
		t.Fatal(err)
	}
	p := &rawPakePeer{conn: c}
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
	p.exporter, err = tlsState.ExportKeyingMaterial(exporterLabel, nil, exporterLen)
	if err != nil {
		t.Fatalf("exporter: %v", err)
	}
	publicContext := cpaceoquake.EncodePublicContext(p.exporter, publicContextU, publicContextS)
	p.state, p.wire1, err = cpaceoquake.Init(cpaceoquake.DST(), []byte(code), publicContext, nil, rand.Reader)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	share, err := cpaceoquake.Msg1Share(p.wire1)
	if err != nil {
		t.Fatalf("Msg1Share: %v", err)
	}
	p.wire1 = append([]byte{suiteOQUAKE, suiteVersion}, share...)
	if err := writeFramed(ctrl, p.wire1); err != nil {
		t.Fatalf("send msg1: %v", err)
	}
	p.wire2, err = readFramed(ctrl, maxPakeMsgLen)
	if err != nil {
		t.Fatalf("recv msg2: %v", err)
	}
	body := p.wire2[pakeHeaderLen:]
	p.msg2, err = cpaceoquake.Msg2FromParts(body[:cpaceoquake.ShareSize], body[cpaceoquake.ShareSize:])
	if err != nil {
		t.Fatalf("Msg2FromParts: %v", err)
	}
	return p
}

func (p *rawPakePeer) sendMsg3(t *testing.T) (key, msg3 []byte) {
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
func TestSender_NoMsg4WithoutMsg3(t *testing.T) {
	ln, err := ListenAddr("127.0.0.1:0", "abc-defg-hjk")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	p := dialRawPake(t, ln.ln.Addr().String(), "xyz-pqrs-tuv")
	_ = p.conn.CloseWithError(0, "")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = ln.Accept(ctx)
	if errors.Is(err, fserrors.ErrPeerAuthFailed) {
		t.Fatalf("a peer that withheld msg3 counted as a failed PAKE: %v", err)
	}
	if n, pen := failsRun(ln); n != 0 || pen {
		t.Fatalf("failsRun = %d, penalised = %v; want none", n, pen)
	}
}

// A wrong h is a failed PAKE: counted, and the sender closes without
// sending msg4.
func TestSender_WrongHCountsAndNoMsg4(t *testing.T) {
	ln, err := ListenAddr("127.0.0.1:0", "abc-defg-hjk")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	p := dialRawPake(t, ln.ln.Addr().String(), "xyz-pqrs-tuv")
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
	if n, pen := failsRun(ln); n != 1 || !pen {
		t.Fatalf("failsRun = %d, penalised = %v; want 1 and a penalty", n, pen)
	}
}

// A correct h gets msg4, and the tag matches the expected transcript.
func TestSender_RightHSendsMsg4(t *testing.T) {
	ln, err := ListenAddr("127.0.0.1:0", "abc-defg-hjk")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	p := dialRawPake(t, ln.ln.Addr().String(), "abc-defg-hjk")
	key, msg3 := p.sendMsg3(t)

	_ = p.ctrl.SetReadDeadline(time.Now().Add(5 * time.Second))
	tag := make([]byte, tagLen)
	if _, err := io.ReadFull(p.ctrl, tag); err != nil {
		t.Fatalf("read msg4: %v", err)
	}
	want := independentConfirmTag(key, p.exporter, p.wire1, p.wire2, msg3)
	if !bytes.Equal(tag, want) {
		t.Fatalf("msg4 mismatch\n got %x\nwant %x", tag, want)
	}
	// The tag must bind each transcript field and the exporter.
	for _, c := range []struct {
		name string
		mut  []byte
	}{
		{"msg1", p.wire1},
		{"msg2", p.wire2},
		{"msg3", msg3},
		{"exporter", p.exporter},
	} {
		changed := append([]byte(nil), c.mut...)
		changed[0] ^= 1
		var got []byte
		switch c.name {
		case "msg1":
			got = independentConfirmTag(key, p.exporter, changed, p.wire2, msg3)
		case "msg2":
			got = independentConfirmTag(key, p.exporter, p.wire1, changed, msg3)
		case "msg3":
			got = independentConfirmTag(key, p.exporter, p.wire1, p.wire2, changed)
		case "exporter":
			got = independentConfirmTag(key, changed, p.wire1, p.wire2, msg3)
		}
		if bytes.Equal(got, tag) {
			t.Fatalf("msg4 did not bind %s", c.name)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := ln.Accept(ctx)
	if err != nil {
		t.Fatalf("Accept: %v", err)
	}
	defer res.Close()
	if n, pen := failsRun(ln); n != 0 || pen {
		t.Fatalf("failsRun = %d, penalised = %v; want none", n, pen)
	}
}

// A v3 peer is rejected before it can consume a guess.
func TestSender_OldPeerNoPenalty(t *testing.T) {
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
	if n, pen := failsRun(ln); n != 0 || pen {
		t.Fatalf("failsRun = %d, penalised = %v; a version mismatch must not count", n, pen)
	}
}

func FuzzCheckPakeHeader(f *testing.F) {
	f.Add(append([]byte{'Q', suiteVersion}, make([]byte, pakeMsg1Len-2)...))
	f.Add(append([]byte{'C', suiteVersion}, make([]byte, 32)...))
	f.Add(append([]byte{'S'}, make([]byte, 32)...))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, msg []byte) {
		_ = checkPakeHeader(msg, pakeMsg1Len)
	})
}

// independentConfirmTag constructs msg4 without using confirmTag, so a
// missing or reordered transcript field is caught.
func independentConfirmTag(key, exporter, msg1, msg2, msg3 []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(exporter)
	mac.Write([]byte(dirSenderToReceiver))
	for _, m := range [][]byte{msg1, msg2, msg3} {
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], uint32(len(m)))
		mac.Write(hdr[:])
		mac.Write(m)
	}
	return mac.Sum(nil)
}

func wireFrame(body []byte) []byte {
	out := make([]byte, 2+len(body))
	binary.BigEndian.PutUint16(out, uint16(len(body)))
	copy(out[2:], body)
	return out
}

func TestSender_MalformedNoPenalty(t *testing.T) {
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
	// A well-framed message with an unknown suite never reaches the PAKE.
	bad := append([]byte{'X', suiteVersion}, make([]byte, 32)...)
	if err := writeFramed(ctrl, bad); err != nil {
		t.Fatal(err)
	}

	if _, err := ln.Accept(ctx); !errors.Is(err, fserrors.ErrPeerAuthFailed) || !errors.Is(err, ErrMalformedPake) {
		t.Fatalf("got %v, want ErrPeerAuthFailed+ErrMalformedPake", err)
	}
	if n, pen := failsRun(ln); n != 0 || pen {
		t.Fatalf("failsRun = %d, penalised = %v; malformed framing must not penalise", n, pen)
	}
}

// A neutral/low-order CPace share fails independently of the code. It must
// be classified as malformed before the PAKE, not charged as a guess.
func TestSender_InvalidShareNoPenalty(t *testing.T) {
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
	// Well-framed CPaceOQUAKE msg1 whose share is the neutral element.
	zero := append([]byte{suiteOQUAKE, suiteVersion}, make([]byte, cpaceoquake.ShareSize)...)
	if err := writeFramed(ctrl, zero); err != nil {
		t.Fatal(err)
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	if _, err := ln.Accept(ctx2); !errors.Is(err, fserrors.ErrPeerAuthFailed) || !errors.Is(err, ErrMalformedPake) {
		t.Fatalf("got %v, want ErrPeerAuthFailed+ErrMalformedPake", err)
	}
	if n, pen := failsRun(ln); n != 0 || pen {
		t.Fatalf("failsRun = %d, penalised = %v; an invalid share must not spend a guess", n, pen)
	}
}

// A malformed msg3 that never reached OQUAKE confirmation must not spend a
// guess either.
func TestSender_MalformedMsg3NoPenalty(t *testing.T) {
	ln, err := ListenAddr("127.0.0.1:0", "abc-defg-hjk")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	p := dialRawPake(t, ln.ln.Addr().String(), "abc-defg-hjk")
	if err := writeFramed(p.ctrl, make([]byte, pakeMsg3Len-1)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := ln.Accept(ctx); !errors.Is(err, fserrors.ErrPeerAuthFailed) || !errors.Is(err, ErrMalformedPake) {
		t.Fatalf("got %v, want ErrPeerAuthFailed+ErrMalformedPake", err)
	}
	if n, pen := failsRun(ln); n != 0 || pen {
		t.Fatalf("failsRun = %d, penalised = %v; malformed msg3 must not spend a guess", n, pen)
	}
}

func TestReadFramedPake(t *testing.T) {
	if _, err := readFramed(bytes.NewReader([]byte{0, 0}), maxPakeMsgLen); !errors.Is(err, ErrMalformedPake) {
		t.Fatalf("empty: %v", err)
	}
	if _, err := readFramed(bytes.NewReader([]byte{0x08, 0x01}), maxPakeMsgLen); !errors.Is(err, ErrMalformedPake) {
		t.Fatalf("oversized: %v", err)
	}
	if _, err := readFramed(bytes.NewReader([]byte{0, 4, 1, 2}), maxPakeMsgLen); err == nil {
		t.Fatal("truncated frame accepted")
	}
	if b, err := readFramed(bytes.NewReader([]byte{0, 2, 9, 9}), maxPakeMsgLen); err != nil || !bytes.Equal(b, []byte{9, 9}) {
		t.Fatalf("valid frame: %x %v", b, err)
	}
}

func TestReadPakePrelude(t *testing.T) {
	if err := readPakePrelude(bytes.NewReader([]byte{pakePrelude})); err != nil {
		t.Fatalf("prelude: %v", err)
	}
	v3 := wireFrame(append([]byte{'C', suiteVersion}, make([]byte, 32)...))
	if err := readPakePrelude(bytes.NewReader(v3)); !errors.Is(err, fserrors.ErrIncompatibleVersion) {
		t.Fatalf("v3: %v", err)
	}
	v2 := wireFrame(append([]byte{'S'}, make([]byte, 32)...))
	if err := readPakePrelude(bytes.NewReader(v2)); !errors.Is(err, fserrors.ErrIncompatibleVersion) {
		t.Fatalf("v2: %v", err)
	}
	cur := wireFrame(append([]byte{'Q', suiteVersion}, make([]byte, 32)...))
	if err := readPakePrelude(bytes.NewReader(cur)); !errors.Is(err, ErrMalformedPake) {
		t.Fatalf("message before prelude: %v", err)
	}
	if err := readPakePrelude(bytes.NewReader([]byte{0, 0})); !errors.Is(err, ErrMalformedPake) {
		t.Fatalf("empty legacy frame: %v", err)
	}
}

package quicconn

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/polius/fsend/internal/cpaceoquake"
	"github.com/polius/fsend/internal/fserrors"
)

// rawPakeSender is a hand-rolled CPaceOQUAKE sender. It lets the tests drive the
// real receiver's msg4 acceptance/rejection path.
func rawPakeSender(t *testing.T, code, mode string) (string, func()) {
	t.Helper()
	tlsSrv, err := SenderTLSConfig()
	if err != nil {
		t.Fatalf("SenderTLSConfig: %v", err)
	}
	ln, err := quic.ListenAddr("127.0.0.1:0", tlsSrv, QuicConfig())
	if err != nil {
		t.Fatalf("ListenAddr: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	done := make(chan struct{})
	var once sync.Once
	stop := func() { once.Do(func() { close(done) }) }

	go func() {
		c, err := ln.Accept(ctx)
		if err != nil {
			return
		}
		defer c.CloseWithError(0, "")
		ctrl, err := c.OpenStreamSync(ctx)
		if err != nil {
			return
		}
		if _, err := ctrl.Write([]byte{pakePrelude}); err != nil {
			return
		}
		wire1, err := readFramed(ctrl, maxPakeMsgLen)
		if err != nil {
			return
		}
		if err := checkPakeHeader(wire1, pakeMsg1Len); err != nil {
			return
		}
		msg1, err := cpaceoquake.Msg1FromShare(wire1[pakeHeaderLen:])
		if err != nil {
			return
		}
		tlsState := c.ConnectionState().TLS
		exp, err := tlsState.ExportKeyingMaterial(exporterLabel, nil, exporterLen)
		if err != nil {
			return
		}
		pub := cpaceoquake.EncodePublicContext(exp, publicContextU, publicContextS)
		st, msg2, err := cpaceoquake.Respond(cpaceoquake.DST(), []byte(code), pub, nil, msg1, rand.Reader)
		if err != nil {
			return
		}
		defer st.Destroy()
		share, oqInit, err := cpaceoquake.Msg2Parts(msg2)
		if err != nil {
			return
		}
		wire2 := append([]byte{suiteOQUAKE, suiteVersion}, share...)
		wire2 = append(wire2, oqInit...)
		if err := writeFramed(ctrl, wire2); err != nil {
			return
		}
		wire3, err := readFramed(ctrl, maxPakeMsgLen)
		if err != nil {
			return
		}
		key, _, ok, err := cpaceoquake.ResponderFinish(st, wire3)
		if err != nil || !ok {
			_ = c.CloseWithError(closeHandshakeFailed, "bad confirm")
			return
		}
		tag := confirmTag(key, exp, wire1, wire2, wire3)
		switch mode {
		case "bad":
			tag[0] ^= 1
			_, _ = ctrl.Write(tag)
			<-done
		case "reflect":
			// Reflect the receiver's own confirmation bytes (msg3's h)
			// back as msg4. The direction label and transcript must make
			// this fail; a reflection must not authenticate the sender.
			_, _ = ctrl.Write(wire3[len(wire3)-tagLen:])
			<-done
		case "good":
			_, _ = ctrl.Write(tag)
			// senderHandshake opens the data stream and primes it after
			// the PAKE; the real receiver waits for that byte.
			if data, err := c.OpenUniStreamSync(ctx); err == nil {
				_, _ = data.Write([]byte{0})
			}
			<-done
		case "missing":
			// Close without msg4.
		}
	}()
	return ln.Addr().String(), stop
}

func TestReceiver_BadMsg4Rejected(t *testing.T) {
	addr, stop := rawPakeSender(t, "abc-defg-hjk", "bad")
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := Dial(ctx, addr, "abc-defg-hjk")
	if err == nil {
		res.Close()
		t.Fatal("receiver accepted a bad msg4")
	}
	if !errors.Is(err, fserrors.ErrPeerAuthFailed) {
		t.Fatalf("got %v, want ErrPeerAuthFailed", err)
	}
}

func TestReceiver_ReflectedHRejected(t *testing.T) {
	addr, stop := rawPakeSender(t, "abc-defg-hjk", "reflect")
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := Dial(ctx, addr, "abc-defg-hjk")
	if err == nil {
		res.Close()
		t.Fatal("receiver accepted a reflected h as msg4")
	}
	if !errors.Is(err, fserrors.ErrPeerAuthFailed) {
		t.Fatalf("got %v, want ErrPeerAuthFailed", err)
	}
}

func TestReceiver_MissingMsg4Unconfirmed(t *testing.T) {
	addr, stop := rawPakeSender(t, "abc-defg-hjk", "missing")
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := Dial(ctx, addr, "abc-defg-hjk")
	if err == nil {
		res.Close()
		t.Fatal("receiver accepted a missing msg4")
	}
	if !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("got %v, want ErrUnconfirmed", err)
	}
}

func TestReceiver_GoodMsg4Accepted(t *testing.T) {
	addr, stop := rawPakeSender(t, "abc-defg-hjk", "good")
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := Dial(ctx, addr, "abc-defg-hjk")
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer res.Close()
	if len(res.Streams.Binding) == 0 {
		t.Fatal("empty binding")
	}
}

func TestPakeWriteErrorClassification(t *testing.T) {
	rejected := &quic.ApplicationError{Remote: true, ErrorCode: closeHandshakeFailed}
	if err := pakeWriteError(rejected); !errors.Is(err, fserrors.ErrPeerAuthFailed) {
		t.Fatalf("remote close: %v", err)
	}
	if err := pakeWriteError(io.ErrClosedPipe); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("generic error: %v", err)
	}
}

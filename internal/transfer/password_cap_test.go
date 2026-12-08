package transfer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/wire"
)

// An old sender's password handshake (no CapPasswordPSK) cannot be used by
// a new receiver: fail closed with an update message, never fall back.
func TestEngine_OldSenderPasswordRejected(t *testing.T) {
	for _, mode := range []wire.TransferMode{wire.ModeFiles, wire.ModeStream} {
		ctrlA, ctrlB := net.Pipe()
		dataA, dataB := net.Pipe()
		sender := &Streams{Control: ctrlA, Data: dataA}
		receiver := &Streams{Control: ctrlB, Data: dataB}

		go func() {
			defer sender.Close()
			_ = wire.WriteControl(sender.Control, wire.TypeHello, &wire.SenderHello{
				MinVersion: wire.MinProtocolVersion, MaxVersion: wire.ProtocolVersion,
				HasPassword: true, Mode: mode,
			})
			_, _ = io.Copy(io.Discard, sender.Control)
		}()

		err := Recv(context.Background(), receiver, RecvOptions{TargetDir: t.TempDir(), Password: "secret"})
		receiver.Close()
		if !errors.Is(err, fserrors.ErrIncompatibleVersion) {
			t.Errorf("mode %v: recv = %v, want ErrIncompatibleVersion", mode, err)
		}
	}
}

// If the receiver was given a password, a sender that claims no password
// is exactly the downgrade a code-knowing impersonator would try. Abort,
// and tell the sender a password is required.
func TestEngine_SenderWithoutPasswordRejectedWhenReceiverHasOne(t *testing.T) {
	for _, mode := range []wire.TransferMode{wire.ModeFiles, wire.ModeStream} {
		ctrlA, ctrlB := net.Pipe()
		dataA, dataB := net.Pipe()
		sender := &Streams{Control: ctrlA, Data: dataA}
		receiver := &Streams{Control: ctrlB, Data: dataB}

		errCh := make(chan wire.ErrorCode, 1)
		go func() {
			defer sender.Close()
			_ = wire.WriteControl(sender.Control, wire.TypeHello, &wire.SenderHello{
				MinVersion: wire.MinProtocolVersion, MaxVersion: wire.ProtocolVersion,
				Caps: wire.CapsSupported, HasPassword: false, Mode: mode,
			})
			var ef wire.ErrorFrame
			if ft, err := wire.ReadControl(sender.Control, &ef); err == nil && ft == wire.TypeError {
				errCh <- ef.Code
			}
			_, _ = io.Copy(io.Discard, sender.Control)
		}()

		err := Recv(context.Background(), receiver, RecvOptions{TargetDir: t.TempDir(), Password: "secret"})
		receiver.Close()
		if !errors.Is(err, fserrors.ErrPeerAuthFailed) {
			t.Errorf("mode %v: recv = %v, want ErrPeerAuthFailed", mode, err)
		}
		select {
		case got := <-errCh:
			if got != wire.ErrCodePasswordRequired {
				t.Errorf("mode %v: sender saw code %v, want ErrCodePasswordRequired", mode, got)
			}
		case <-time.After(time.Second):
			t.Errorf("mode %v: sender saw no error frame", mode)
		}
	}
}

// The receiver's "you did not offer the password I expected" frame reaches
// the sender as ErrPasswordRequired, so its user knows what to fix.
func TestEngine_ReceiverPasswordRequiredPropagates(t *testing.T) {
	ctrlA, ctrlB := net.Pipe()
	dataA, dataB := net.Pipe()
	sender := &Streams{Control: ctrlA, Data: dataA}
	receiver := &Streams{Control: ctrlB, Data: dataB}

	go func() {
		defer receiver.Close()
		var hello wire.SenderHello
		if ft, err := wire.ReadControl(receiver.Control, &hello); err != nil || ft != wire.TypeHello {
			return
		}
		_ = wire.WriteControl(receiver.Control, wire.TypeError, &wire.ErrorFrame{
			Code: wire.ErrCodePasswordRequired, Message: "the receiver expected a password",
		})
	}()

	err := Send(context.Background(), sender, SendOptions{
		Mode: wire.ModeStream, Stream: strings.NewReader("hi"), IsText: true, DisplayName: "text",
	})
	sender.Close()
	if !errors.Is(err, fserrors.ErrPasswordRequired) {
		t.Fatalf("send = %v, want ErrPasswordRequired", err)
	}
}

// A new sender with a password requires the receiver's CapPasswordPSK;
// an old receiver's ACK without it is a hard failure, not a CPace retry.
func TestEngine_OldReceiverPasswordRejected(t *testing.T) {
	ctrlA, ctrlB := net.Pipe()
	dataA, dataB := net.Pipe()
	sender := &Streams{Control: ctrlA, Data: dataA}
	receiver := &Streams{Control: ctrlB, Data: dataB}

	go func() {
		defer receiver.Close()
		var hello wire.SenderHello
		if ft, err := wire.ReadControl(receiver.Control, &hello); err != nil || ft != wire.TypeHello {
			return
		}
		_ = wire.WriteControl(receiver.Control, wire.TypeHelloAck, &wire.ReceiverHello{
			MinVersion: wire.MinProtocolVersion, MaxVersion: wire.ProtocolVersion,
			Caps: wire.CapsSupported &^ wire.CapPasswordPSK, Accepts: true,
		})
		_, _ = io.Copy(io.Discard, receiver.Control)
	}()

	err := Send(context.Background(), sender, SendOptions{
		Mode: wire.ModeStream, Stream: strings.NewReader("hi"), IsText: true,
		DisplayName: "text", Password: "secret",
	})
	sender.Close()
	if !errors.Is(err, fserrors.ErrIncompatibleVersion) {
		t.Fatalf("send = %v, want ErrIncompatibleVersion", err)
	}
}

// The password key is bound to the password, session and nonce, and the
// two confirmation tags are direction-separated.
func TestPasswordKeyAndTagAreBound(t *testing.T) {
	binding := bytes.Repeat([]byte{1}, 32)
	nonce := bytes.Repeat([]byte{2}, 32)

	k := passwordKey("secret", binding, nonce)
	if !bytes.Equal(k, passwordKey("secret", binding, nonce)) {
		t.Fatal("passwordKey is not deterministic")
	}
	if bytes.Equal(k, passwordKey("other", binding, nonce)) {
		t.Fatal("passwordKey ignores the password")
	}
	if bytes.Equal(k, passwordKey("secret", bytes.Repeat([]byte{3}, 32), nonce)) {
		t.Fatal("passwordKey ignores the session binding")
	}
	if bytes.Equal(k, passwordKey("secret", binding, bytes.Repeat([]byte{4}, 32))) {
		t.Fatal("passwordKey ignores the nonce")
	}

	senderTag := passwordTag(k, adPwSender, binding, nonce)
	receiverTag := passwordTag(k, adPwReceiver, binding, nonce)
	if bytes.Equal(senderTag, receiverTag) {
		t.Fatal("sender and receiver tags must differ")
	}
}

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

// A receiver that leaves the password prompt without answering must tell
// the sender: the sender is blocked reading the response to its challenge,
// and with no frame the whole retry waits out the connection timeouts.
func TestReceiverPasswordHandshake_PromptAbandonedPostsError(t *testing.T) {
	recvCtl, peerCtl := net.Pipe()
	recv := &Streams{Control: recvCtl}
	peer := &Streams{Control: peerCtl}

	codes := make(chan wire.ErrorCode, 1)
	go func() {
		_ = wire.WriteControl(peer.Control, wire.TypePasswordChallenge, &wire.PasswordChallenge{})
		var ef wire.ErrorFrame
		if ft, err := wire.ReadControl(peer.Control, &ef); err == nil && ft == wire.TypeError {
			codes <- ef.Code
		}
		_ = peer.Control.Close()
	}()

	promptErr := errors.New("no password supplied")
	err := receiverPasswordHandshake(recv, RecvOptions{
		PromptPass: func(int) (string, error) { return "", promptErr },
	})
	_ = recv.Control.Close()
	if !errors.Is(err, promptErr) {
		t.Fatalf("handshake = %v, want the prompt error", err)
	}
	select {
	case got := <-codes:
		if got != wire.ErrCodePasswordRequired {
			t.Errorf("sender saw code %v, want ErrCodePasswordRequired", got)
		}
	case <-time.After(time.Second):
		t.Fatal("sender saw no error frame: it stays blocked until a timeout")
	}
}

// End to end: a receiver whose prompt errors unblocks the sender at once
// with ErrPasswordRequired (a retryable password miss), instead of leaving
// it parked on a control read until the connection times out.
func TestEngine_ReceiverPasswordPromptAbandonedUnblocksSender(t *testing.T) {
	ctrlA, ctrlB := net.Pipe()
	dataA, dataB := net.Pipe()
	sender := &Streams{Control: ctrlA, Data: dataA}
	receiver := &Streams{Control: ctrlB, Data: dataB}

	sendDone := make(chan error, 1)
	go func() {
		sendDone <- Send(context.Background(), sender, SendOptions{
			Mode: wire.ModeStream, Stream: strings.NewReader("hi"), IsText: true,
			DisplayName: "text", Password: "secret",
		})
	}()

	promptErr := errors.New("no input")
	recvErr := Recv(context.Background(), receiver, RecvOptions{
		TargetDir:  t.TempDir(),
		PromptPass: func(int) (string, error) { return "", promptErr },
	})
	sender.Close()
	receiver.Close()
	if !errors.Is(recvErr, promptErr) {
		t.Fatalf("recv = %v, want the prompt error", recvErr)
	}
	select {
	case err := <-sendDone:
		if !errors.Is(err, fserrors.ErrPasswordRequired) {
			t.Fatalf("send = %v, want ErrPasswordRequired", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("sender stayed blocked after the receiver abandoned the prompt")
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

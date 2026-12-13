package quicconn

import (
	"context"
	"crypto/tls"
	"errors"
	"testing"
	"time"

	quic "github.com/quic-go/quic-go"

	"github.com/polius/fsend/internal/fserrors"
)

// TestCurvePreferenceMatchesRequiredGroup pins the preference list to
// the post-handshake check. If someone edits one without the other,
// either every connection fails or enforcement is bypassed.
func TestCurvePreferenceMatchesRequiredGroup(t *testing.T) {
	if len(pqCurvePreferences) != 1 || pqCurvePreferences[0] != requiredGroup {
		t.Fatalf("pqCurvePreferences = %v, requiredGroup = %v: they must name exactly the same single group",
			pqCurvePreferences, requiredGroup)
	}
}

// TestCheckGroupRejectsClassicalGroup is the enforcement test: a session
// that negotiated X25519 must be refused before the PAKE, as a version
// error, never as a failed code guess.
func TestCheckGroupRejectsClassicalGroup(t *testing.T) {
	err := checkGroup(tls.ConnectionState{CurveID: tls.X25519})
	if !errors.Is(err, fserrors.ErrIncompatibleVersion) {
		t.Fatalf("checkGroup(X25519) = %v, want ErrIncompatibleVersion", err)
	}
	if errors.Is(err, fserrors.ErrPeerAuthFailed) {
		t.Fatal("a group mismatch must not be a failed PAKE: it would burn a code guess")
	}
}

// TestCheckGroupRejectsOtherPostQuantumGroup keeps the cut hard: a
// different hybrid (even a strong one) is not the group the CPaceOQUAKE
// exporter claim is made over.
func TestCheckGroupRejectsOtherPostQuantumGroup(t *testing.T) {
	if tls.X25519MLKEM768 == requiredGroup {
		t.Skip("required group is X25519MLKEM768")
	}
	err := checkGroup(tls.ConnectionState{CurveID: tls.X25519MLKEM768})
	if !errors.Is(err, fserrors.ErrIncompatibleVersion) {
		t.Fatalf("checkGroup(X25519MLKEM768) = %v, want ErrIncompatibleVersion", err)
	}
}

func TestCheckGroupAcceptsRequiredGroup(t *testing.T) {
	if err := checkGroup(tls.ConnectionState{CurveID: requiredGroup}); err != nil {
		t.Fatalf("checkGroup(requiredGroup) = %v, want nil", err)
	}
}

// TestOldGroupPeerFailsBeforePAKE is the old-peer compatibility line: a
// v3 peer that offers only X25519MLKEM768 has no group in common, so the
// TLS handshake fails and the peer never reaches the PAKE. Nothing is
// charged to the code's three guesses, because no guess was made.
func TestOldGroupPeerFailsBeforePAKE(t *testing.T) {
	const code = "abc-defg-jkm"
	ln, err := ListenAddr("127.0.0.1:0", code)
	if err != nil {
		t.Fatalf("ListenAddr: %v", err)
	}
	defer ln.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	old := ReceiverTLSConfig()
	old.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
	c, err := quic.DialAddr(ctx, ln.Addr().String(), old, QuicConfig())
	if err == nil {
		_ = c.CloseWithError(0, "test")
		t.Fatal("a peer offering only the old group completed the handshake")
	}

	// The listener must not report this as a failed PAKE: it never got
	// that far, and a version mismatch must not spend a guess.
	actx, acancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer acancel()
	if _, aerr := ln.Accept(actx); errors.Is(aerr, fserrors.ErrPeerAuthFailed) {
		t.Fatalf("an old-group peer was counted as a failed guess: %v", aerr)
	}
}

package quicconn

import (
	"crypto/tls"
	"errors"
	"testing"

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
// different hybrid (even a strong one) is not the group v5's exporter
// claim is made over.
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

package quicconn

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/polius/fsend/internal/fserrors"
)

const (
	exporterLen = 32
	// exporterLabel is the TLS 1.3 RFC 5705 keying-material exporter label
	// used to bind the PAKE run and the data/lane paths to their TLS sessions.
	exporterLabel = "EXPORTER-fsend-channel-binding-v4"
	tagLen        = 32 // HMAC-SHA256
	maxPakeMsgLen = 2048
	// suiteCPace tags the PAKE message so an older peer (protocol v2 sent
	// 'S' + a 32-byte SPAKE2 element) is recognised instead of failing auth.
	// The wire protocol version is negotiated later, in the authenticated
	// HELLO; suiteVersion changes only if the PAKE itself does.
	suiteCPace   = 'C'
	suiteOQUAKE  = 'Q'
	suiteVersion = 1
	suiteSPAKE2  = 'S'
)

// role identifies which end of the transfer is authenticating. It is
// folded into the confirmation tag so the two directions carry distinct
// values — see authenticatePeer.
type role uint8

const (
	roleSender role = iota
	roleReceiver
)

// Direction labels mixed into the confirmation HMAC. Distinct per
// direction so a tag one side sends can never be replayed back as the
// tag the other side expects.
const (
	dirSenderToReceiver = "fsend-confirm-sender"
	dirReceiverToSender = "fsend-confirm-receiver"
)

// checkGroup rejects any TLS session that did not negotiate the one
// group fsend requires. Group negotiation completes before the PAKE, so
// this is the point that makes the preference list binding: a session
// that somehow settled on a classical or weaker group never reaches the
// exporter, the PAKE, or the confirmation tags.
//
// A mismatch returns ErrIncompatibleVersion, not ErrPeerAuthFailed: the
// peer did not test a guess, and the sender's per-code budget must not
// be burned by a version or configuration mismatch.
func checkGroup(st tls.ConnectionState) error {
	if st.CurveID != requiredGroup {
		return fmt.Errorf("%w: negotiated group %v", fserrors.ErrIncompatibleVersion, st.CurveID)
	}
	return nil
}

// ErrUnconfirmed marks a receiver-side handshake that sent its
// confirmation tag and got no answer: the peer vanished, stalled, or took
// the tag to test a guess of the code and left. The cause is wrapped too.
var ErrUnconfirmed = errors.New("quicconn: the peer did not confirm the code")

// ErrMalformedPake marks a malformed PAKE frame that never reached the
// PAKE. It is returned alongside fserrors.ErrPeerAuthFailed so callers
// keep the auth-failure class, but the sender's per-code budget and the
// listener penalty must not charge it: it contains no code guess.
var ErrMalformedPake = errors.New("quicconn: malformed PAKE message")

// readPeerTag reads the peer's confirmation tag and compares it with want.
// A wrong tag is a failed PAKE (fserrors.ErrPeerAuthFailed); a read error
// is returned as it is.
func readPeerTag(control io.Reader, want []byte) error {
	var got [tagLen]byte
	if _, err := io.ReadFull(control, got[:]); err != nil {
		return fmt.Errorf("auth: recv tag: %w", err)
	}
	if subtle.ConstantTimeCompare(want, got[:]) != 1 {
		return fserrors.ErrPeerAuthFailed
	}
	return nil
}

func otherRole(r role) role {
	if r == roleSender {
		return roleReceiver
	}
	return roleSender
}

// sessionBinding derives a per-session secret from the PAKE key, distinct
// from the confirmation tags.
func sessionBinding(key, exporter []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("fsend-session-binding"))
	mac.Write(exporter)
	return mac.Sum(nil)
}

func writeLenPrefixed(w io.Writer, b []byte) {
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(b))) //nolint:gosec // transcript parts: PAKE messages and exporters, a few dozen bytes
	_, _ = w.Write(hdr[:])                             // hash.Hash.Write never errors
	_, _ = w.Write(b)
}

func writeFramed(w io.Writer, msg []byte) error {
	if len(msg) > maxPakeMsgLen {
		return fmt.Errorf("auth: pake msg too large: %d", len(msg))
	}
	var hdr [2]byte
	binary.BigEndian.PutUint16(hdr[:], uint16(len(msg))) //nolint:gosec // ≤ maxPakeMsgLen, checked above
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(msg)
	return err
}

func readFramed(r io.Reader, max int) ([]byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint16(hdr[:]))
	if n == 0 {
		return nil, fmt.Errorf("%w: %w: empty pake msg", fserrors.ErrPeerAuthFailed, ErrMalformedPake)
	}
	if n > max {
		return nil, fmt.Errorf("%w: %w: pake msg too large: %d", fserrors.ErrPeerAuthFailed, ErrMalformedPake, n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

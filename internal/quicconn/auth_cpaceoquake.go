package quicconn

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"

	"github.com/polius/fsend/internal/cpaceoquake"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/pake"
)

const (
	pakeHeaderLen = 2 // suite tag and suite version
	pakeMsg1Len   = cpaceoquake.Msg1Size
	pakeMsg2Len   = cpaceoquake.Msg2Size
	pakeMsg3Len   = cpaceoquake.Msg3Size

	// pakePrelude announces the control stream before the first PAKE
	// message. It is not a PAKE message. A non-zero value lets a
	// CPaceOQUAKE receiver distinguish a protocol 2/3 framed message
	// (whose first byte is the high length byte, 0x00) and return
	// ErrIncompatibleVersion instead of desynchronising.
	pakePrelude = 0xA5
)

// U is the receiver (CPace client); S is the sender (CPace server).
var (
	publicContextU = []byte("fsend receiver")
	publicContextS = []byte("fsend sender")
)

// authenticatePeer runs CPaceOQUAKE sequentially over the control
// stream. The receiver is the CPace initiator; the sender is the CPace
// responder. OQUAKE's h in msg3 is the first wire-visible confirmation;
// the sender answers with msg4 only after verifying it.
func authenticatePeer(tlsState tls.ConnectionState, control io.ReadWriter, code string, r role, guard func() bool) (binding []byte, err error) {
	defer func() {
		if p := recover(); p != nil {
			binding, err = nil, fmt.Errorf("%w: internal error: %v", fserrors.ErrPeerAuthFailed, p)
		}
	}()

	if err := checkGroup(tlsState); err != nil {
		return nil, err
	}
	exporter, err := tlsState.ExportKeyingMaterial(exporterLabel, nil, exporterLen)
	if err != nil {
		return nil, fmt.Errorf("auth: tls exporter: %w", err)
	}
	publicContext := cpaceoquake.EncodePublicContext(exporter, publicContextU, publicContextS)
	prs := []byte(code)

	// The sender opens the control stream, but QUIC does not announce a
	// stream to the peer until it carries data. The PAKE reads before writing
	// any PAKE message, so the sender writes one prelude byte and the
	// receiver consumes it. It is not part of any PAKE message.
	if r == roleSender {
		if _, err := control.Write([]byte{pakePrelude}); err != nil {
			return nil, fmt.Errorf("auth: prime control: %w", err)
		}
	} else if err := readPakePrelude(control); err != nil {
		return nil, err
	}

	if r == roleReceiver {
		st, msg1, err := cpaceoquake.Init(cpaceoquake.DST(), prs, publicContext, nil, rand.Reader)
		if err != nil {
			return nil, fmt.Errorf("auth: %w", err)
		}
		defer st.Destroy()
		share, err := cpaceoquake.Msg1Share(msg1)
		if err != nil {
			return nil, fmt.Errorf("auth: internal msg1: %w", err)
		}
		wire1 := append([]byte{suiteOQUAKE, suiteVersion}, share...)
		if err := writeFramed(control, wire1); err != nil {
			return nil, fmt.Errorf("auth: send msg1: %w", err)
		}

		wire2, err := readFramed(control, maxPakeMsgLen)
		if err != nil {
			return nil, fmt.Errorf("auth: recv msg2: %w", err)
		}
		if err := checkPakeHeader(wire2, pakeMsg2Len); err != nil {
			return nil, err
		}
		// The wire header replaces lv_encode(Yb); rebuild the draft
		// message for the CPaceOQUAKE decoder.
		body := wire2[pakeHeaderLen:]
		msg2, err := cpaceoquake.Msg2FromParts(body[:cpaceoquake.ShareSize], body[cpaceoquake.ShareSize:])
		if err != nil {
			return nil, fmt.Errorf("%w: %v", fserrors.ErrPeerAuthFailed, err)
		}

		key, msg3, _, err := cpaceoquake.InitiatorFinish(st, msg2)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", fserrors.ErrPeerAuthFailed, err)
		}
		if err := writeFramed(control, msg3); err != nil {
			return nil, pakeWriteError(err)
		}

		want := confirmTag(key, exporter, wire1, wire2, msg3)
		if err := readPeerTag(control, want); err != nil {
			switch {
			case errors.Is(err, fserrors.ErrPeerAuthFailed):
				return nil, err
			case peerRejected(err):
				return nil, fmt.Errorf("%w: %v", fserrors.ErrPeerAuthFailed, err)
			}
			return nil, fmt.Errorf("%w: %w", ErrUnconfirmed, err)
		}
		return sessionBinding(key, exporter), nil
	}

	// Sender: read msg1 before committing to anything.
	wire1, err := readFramed(control, maxPakeMsgLen)
	if err != nil {
		return nil, fmt.Errorf("auth: recv msg1: %w", err)
	}
	if err := checkPakeHeader(wire1, pakeMsg1Len); err != nil {
		return nil, err
	}
	msg1, err := cpaceoquake.Msg1FromShare(wire1[pakeHeaderLen:])
	if err != nil {
		return nil, fmt.Errorf("%w: %v", fserrors.ErrPeerAuthFailed, err)
	}
	st, msg2, err := cpaceoquake.Respond(cpaceoquake.DST(), prs, publicContext, nil, msg1, rand.Reader)
	if err != nil {
		if errors.Is(err, pake.ErrInvalidShare) {
			// A low-order / neutral CPace share fails independently of the
			// code. It never reaches a code guess, so do not charge it to
			// the sender's guess budget.
			return nil, fmt.Errorf("%w: %w: %v", fserrors.ErrPeerAuthFailed, ErrMalformedPake, err)
		}
		return nil, fmt.Errorf("%w: %v", fserrors.ErrPeerAuthFailed, err)
	}
	defer st.Destroy()
	share, oqInit, err := cpaceoquake.Msg2Parts(msg2)
	if err != nil {
		return nil, fmt.Errorf("auth: internal msg2: %w", err)
	}
	wire2 := append([]byte{suiteOQUAKE, suiteVersion}, share...)
	wire2 = append(wire2, oqInit...)
	if err := writeFramed(control, wire2); err != nil {
		return nil, fmt.Errorf("auth: send msg2: %w", err)
	}

	wire3, err := readFramed(control, maxPakeMsgLen)
	if err != nil {
		return nil, fmt.Errorf("auth: recv msg3: %w", err)
	}
	if len(wire3) != pakeMsg3Len {
		return nil, fmt.Errorf("%w: %w: malformed msg3 (%d bytes)", fserrors.ErrPeerAuthFailed, ErrMalformedPake, len(wire3))
	}
	if guard != nil && !guard() {
		return nil, fserrors.ErrTooManyPairingFailures
	}
	key, _, ok, err := cpaceoquake.ResponderFinish(st, wire3)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", fserrors.ErrPeerAuthFailed, err)
	}
	if !ok {
		// Wrong h: no msg4. The sender counts one failed attempt.
		return nil, fmt.Errorf("%w: oquake confirmation", fserrors.ErrPeerAuthFailed)
	}
	tag := confirmTag(key, exporter, wire1, wire2, wire3)
	if _, err := control.Write(tag); err != nil {
		return nil, fmt.Errorf("auth: send tag: %w", err)
	}
	return sessionBinding(key, exporter), nil
}

// pakeWriteError classifies a failed msg3 write. A sender that read msg3
// and rejected h closes with the handshake-failed code; that is a failed
// PAKE. Anything else means we cannot know whether msg3 arrived.
func pakeWriteError(err error) error {
	if peerRejected(err) {
		return fmt.Errorf("%w: %v", fserrors.ErrPeerAuthFailed, err)
	}
	return fmt.Errorf("%w: %w", ErrUnconfirmed, err)
}

// readPakePrelude consumes the sender's stream prelude. If the peer is
// instead a protocol 2 or 3 sender, it has written a framed PAKE message first;
// classify that message and return ErrIncompatibleVersion before sending
// msg1, so the receiver does not desynchronise or charge a guess.
func readPakePrelude(r io.Reader) error {
	var first [1]byte
	if _, err := io.ReadFull(r, first[:]); err != nil {
		return fmt.Errorf("auth: read control prelude: %w", err)
	}
	if first[0] == pakePrelude {
		return nil
	}
	var second [1]byte
	if _, err := io.ReadFull(r, second[:]); err != nil {
		return fmt.Errorf("auth: read control prelude: %w", err)
	}
	n := int(first[0])<<8 | int(second[0])
	if n == 0 || n > maxPakeMsgLen {
		return fmt.Errorf("%w: %w: malformed legacy frame", fserrors.ErrPeerAuthFailed, ErrMalformedPake)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return fmt.Errorf("auth: read control prelude: %w", err)
	}
	if err := checkPakeHeader(body, n); err != nil {
		return err
	}
	// A valid PAKE message before the prelude is a protocol violation.
	return fmt.Errorf("%w: %w: pake message before prelude", fserrors.ErrPeerAuthFailed, ErrMalformedPake)
}

// checkPakeHeader rejects protocol 2/3 peers before they can consume a guess, and
// validates the suite/version and total length.
func checkPakeHeader(msg []byte, wantLen int) error {
	switch {
	case len(msg) == 1+32 && msg[0] == suiteSPAKE2:
		return fmt.Errorf("%w: peer speaks protocol v2", fserrors.ErrIncompatibleVersion)
	case len(msg) >= 2 && msg[0] == suiteCPace:
		return fmt.Errorf("%w: peer speaks protocol v3", fserrors.ErrIncompatibleVersion)
	case len(msg) < 2:
		return fmt.Errorf("%w: %w: malformed pake message (%d bytes)", fserrors.ErrPeerAuthFailed, ErrMalformedPake, len(msg))
	case msg[0] != suiteOQUAKE:
		return fmt.Errorf("%w: %w: unknown pake suite %q", fserrors.ErrPeerAuthFailed, ErrMalformedPake, msg[0])
	case msg[1] != suiteVersion:
		return fmt.Errorf("%w: peer uses PAKE suite version %d", fserrors.ErrIncompatibleVersion, msg[1])
	case len(msg) != wantLen:
		return fmt.Errorf("%w: %w: malformed pake message (%d bytes)", fserrors.ErrPeerAuthFailed, ErrMalformedPake, len(msg))
	}
	return nil
}

// confirmTag is the sender's msg4: HMAC over the final key, the TLS
// session, the direction, and all three messages.
func confirmTag(key, exporter, msg1, msg2, msg3 []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(exporter)
	mac.Write([]byte(dirSenderToReceiver))
	writeLenPrefixed(mac, msg1)
	writeLenPrefixed(mac, msg2)
	writeLenPrefixed(mac, msg3)
	return mac.Sum(nil)
}

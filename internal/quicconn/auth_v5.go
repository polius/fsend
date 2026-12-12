//go:build v5

package quicconn

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"github.com/polius/fsend/internal/cpaceoquake"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/pqkdf"
)

// exporterLabelV5 binds the v5 PAKE to the TLS session. The binding input
// changed (public_context includes the role identifiers), so the label is
// distinct from v3's.
const exporterLabelV5 = "EXPORTER-fsend-channel-binding-v4"

const (
	v5Msg1Len = cpaceoquake.Msg1Size // 34
	v5Msg2Len = cpaceoquake.Msg2Size // 1694
	v5Msg3Len = cpaceoquake.Msg3Size // 1600
)

// U is the receiver (CPace client); S is the sender (CPace server).
var (
	publicContextU = []byte("fsend receiver")
	publicContextS = []byte("fsend sender")
)

var cpaceOQUAKEDST = func() []byte {
	b, err := hex.DecodeString("443e3089985f0f8dddfb20cc5e8618f447bdcfe6dd39abb23911cd784c075120")
	if err != nil {
		panic("auth: bad CPaceOQUAKE DST: " + err.Error())
	}
	return b
}()

// authenticatePeerV5 runs CPaceOQUAKE sequentially over the control
// stream. The receiver is the CPace initiator; the sender is the CPace
// responder. OQUAKE's h in msg3 is the first wire-visible confirmation;
// the sender answers with msg4 only after verifying it.
func authenticatePeerV5(tlsState tls.ConnectionState, control io.ReadWriter, code string, r role) (binding []byte, err error) {
	defer func() {
		if p := recover(); p != nil {
			binding, err = nil, fmt.Errorf("%w: internal error: %v", fserrors.ErrPeerAuthFailed, p)
		}
	}()

	if err := checkGroup(tlsState); err != nil {
		return nil, err
	}
	exporter, err := tlsState.ExportKeyingMaterial(exporterLabelV5, nil, exporterLen)
	if err != nil {
		return nil, fmt.Errorf("auth: tls exporter: %w", err)
	}
	publicContext := encodePublicContext(exporter, publicContextU, publicContextS)
	prs := []byte(code)

	// The sender opens the control stream, but QUIC does not announce a
	// stream to the peer until it carries data. v5 reads before writing
	// any PAKE message, so the sender writes one prelude byte and the
	// receiver consumes it. It is not part of any PAKE message.
	if r == roleSender {
		if _, err := control.Write([]byte{0}); err != nil {
			return nil, fmt.Errorf("auth: prime control: %w", err)
		}
	} else {
		var prelude [1]byte
		if _, err := io.ReadFull(control, prelude[:]); err != nil {
			return nil, fmt.Errorf("auth: read control prelude: %w", err)
		}
	}

	if r == roleReceiver {
		st, msg1, err := cpaceoquake.Init(cpaceOQUAKEDST, prs, publicContext, nil, rand.Reader)
		if err != nil {
			return nil, fmt.Errorf("auth: %w", err)
		}
		defer st.Destroy()
		wire1 := append([]byte{suiteOQUAKE, suiteVersion}, msg1[2:]...)
		if err := writeFramed(control, wire1); err != nil {
			return nil, fmt.Errorf("auth: send msg1: %w", err)
		}

		wire2, err := readFramed(control, maxPakeMsgLen)
		if err != nil {
			return nil, fmt.Errorf("auth: recv msg2: %w", err)
		}
		if err := checkV5Header(wire2, v5Msg2Len); err != nil {
			return nil, err
		}
		// The wire header replaces lv_encode(Yb); rebuild it for the
		// CPaceOQUAKE decoder.
		yb := wire2[2 : 2+32]
		oqInit := wire2[2+32:]
		msg2 := pqkdf.Concat(pqkdf.LV(yb), oqInit)

		key, msg3, _, err := cpaceoquake.InitiatorFinish(st, msg2)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", fserrors.ErrPeerAuthFailed, err)
		}
		if err := writeFramed(control, msg3); err != nil {
			return nil, fmt.Errorf("auth: send msg3: %w", err)
		}

		want := confirmTagV5(key, exporter, wire1, wire2, msg3)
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
	if err := checkV5Header(wire1, v5Msg1Len); err != nil {
		return nil, err
	}
	msg1 := pqkdf.LV(wire1[2:])
	st, msg2, err := cpaceoquake.Respond(cpaceOQUAKEDST, prs, publicContext, nil, msg1, rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", fserrors.ErrPeerAuthFailed, err)
	}
	defer st.Destroy()
	wire2 := append([]byte{suiteOQUAKE, suiteVersion}, msg2[2:]...)
	if err := writeFramed(control, wire2); err != nil {
		return nil, fmt.Errorf("auth: send msg2: %w", err)
	}

	wire3, err := readFramed(control, maxPakeMsgLen)
	if err != nil {
		return nil, fmt.Errorf("auth: recv msg3: %w", err)
	}
	if len(wire3) != v5Msg3Len {
		return nil, fmt.Errorf("%w: malformed msg3 (%d bytes)", fserrors.ErrPeerAuthFailed, len(wire3))
	}
	key, _, ok, err := cpaceoquake.ResponderFinish(st, wire3)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", fserrors.ErrPeerAuthFailed, err)
	}
	if !ok {
		// Wrong h: no msg4. The sender counts one failed attempt.
		return nil, fmt.Errorf("%w: oquake confirmation", fserrors.ErrPeerAuthFailed)
	}
	tag := confirmTagV5(key, exporter, wire1, wire2, wire3)
	if _, err := control.Write(tag); err != nil {
		return nil, fmt.Errorf("auth: send tag: %w", err)
	}
	return sessionBinding(key, exporter), nil
}

// checkV5Header rejects v2/v3 peers before they can consume a guess, and
// validates the suite/version and total length.
func checkV5Header(msg []byte, wantLen int) error {
	switch {
	case len(msg) == 1+32 && msg[0] == suiteSPAKE2:
		return fmt.Errorf("%w: peer speaks protocol v2", fserrors.ErrIncompatibleVersion)
	case len(msg) >= 2 && msg[0] == suiteCPace:
		return fmt.Errorf("%w: peer speaks protocol v3", fserrors.ErrIncompatibleVersion)
	case len(msg) < 2:
		return fmt.Errorf("%w: malformed pake message (%d bytes)", fserrors.ErrPeerAuthFailed, len(msg))
	case msg[0] != suiteOQUAKE:
		return fmt.Errorf("%w: unknown pake suite %q", fserrors.ErrPeerAuthFailed, msg[0])
	case msg[1] != suiteVersion:
		return fmt.Errorf("%w: peer uses PAKE suite version %d", fserrors.ErrIncompatibleVersion, msg[1])
	case len(msg) != wantLen:
		return fmt.Errorf("%w: malformed pake message (%d bytes)", fserrors.ErrPeerAuthFailed, len(msg))
	}
	return nil
}

// encodePublicContext is Appendix C.1: four-byte big-endian lengths
// around sid, U, and S.
func encodePublicContext(sid, u, s []byte) []byte {
	out := make([]byte, 0, 12+len(sid)+len(u)+len(s))
	for _, b := range [][]byte{sid, u, s} {
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], uint32(len(b))) //nolint:gosec // fixed small identifiers
		out = append(out, hdr[:]...)
		out = append(out, b...)
	}
	return out
}

// confirmTagV5 is the sender's msg4: HMAC over the final key, the TLS
// session, the direction, and all three messages.
func confirmTagV5(key, exporter, msg1, msg2, msg3 []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(exporter)
	mac.Write([]byte(dirSenderToReceiver))
	writeLenPrefixed(mac, msg1)
	writeLenPrefixed(mac, msg2)
	writeLenPrefixed(mac, msg3)
	return mac.Sum(nil)
}

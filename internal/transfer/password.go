package transfer

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"io"

	"golang.org/x/crypto/argon2"

	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/wire"
)

// PasswordAttempts is how many password tries the sender allows per session
// before aborting the transfer. A typo at the receiver's no-echo prompt
// shouldn't burn the code.
const PasswordAttempts = 3

var (
	adPwSender   = []byte("fsend-pw-v2-sender")
	adPwReceiver = []byte("fsend-pw-v2-receiver")
)

// The --password gate is a symmetric PSK exchange inside the authenticated
// session. The sender draws a fresh nonce; both sides derive the same key
// with Argon2id over the password and the session binding, then exchange
// role-separated HMAC tags. The password itself never crosses the wire.
// An attacker who knows the code can attack a custom password offline, so
// its entropy is the limit; the generated --password default carries 256
// bits, which makes that search infeasible.
const (
	passwordSaltPrefix = "fsend-pw-v2" //nolint:gosec // G101: domain-separation label, not a credential
	passwordMemKiB     = 64 * 1024
	passwordPasses     = 3
	passwordLanes      = 1
	passwordKeyLen     = 32
)

// senderPasswordHandshake runs up to PasswordAttempts password exchanges.
// Each mismatch below the cap answers with a WrongPassword error and a
// fresh challenge; the final mismatch closes the stream. charge, when set,
// is told of each mismatch and reports whether the sender's password budget
// is now spent; when it is, the handshake ends with
// ErrTooManyPairingFailures.
func senderPasswordHandshake(s *Streams, password string, charge func() bool) error {
	for attempt := 1; ; attempt++ {
		var nonce [32]byte
		if _, err := io.ReadFull(rand.Reader, nonce[:]); err != nil {
			return fmt.Errorf("send: password nonce: %w", err)
		}
		ch := wire.PasswordChallenge{Nonce: nonce}
		if err := wire.WriteControl(s.Control, wire.TypePasswordChallenge, &ch); err != nil {
			// A receiver with a fixed password hangs up after its mismatch;
			// the honest error is still the password.
			if attempt > 1 {
				return fserrors.ErrWrongPassword
			}
			return fmt.Errorf("send: password challenge: %w", err)
		}
		ft, body, err := wire.ReadControlRaw(s.Control)
		if err != nil {
			if attempt > 1 {
				return fserrors.ErrWrongPassword
			}
			return fmt.Errorf("send: read password response: %w", err)
		}
		if ft == wire.TypeError {
			return peerError(body)
		}
		if ft != wire.TypePasswordResponse {
			return fmt.Errorf("%w: expected PASSWORD_RESPONSE, got %v", fserrors.ErrProtocolError, ft)
		}
		var resp wire.PasswordResponse
		if err := wire.Decode(body, &resp); err != nil {
			return fmt.Errorf("send: decode password response: %w", err)
		}
		key := passwordKey(password, s.Binding, nonce[:])
		want := passwordTag(key, adPwReceiver, s.Binding, nonce[:])
		if subtle.ConstantTimeCompare(want, resp.Tag[:]) == 1 {
			var v wire.PasswordVerified
			copy(v.Tag[:], passwordTag(key, adPwSender, s.Binding, nonce[:]))
			if err := wire.WriteControl(s.Control, wire.TypePasswordVerified, &v); err != nil {
				return fmt.Errorf("send: password verified: %w", err)
			}
			return nil
		}
		// Charge the KDF before answering: a receiver that hangs up mid-write
		// still cost this attempt.
		exhausted := charge != nil && charge()
		_ = wire.WriteControl(s.Control, wire.TypeError, &wire.ErrorFrame{
			Code: wire.ErrCodeWrongPassword, Message: "wrong password",
		})
		if exhausted {
			_ = s.Control.Close()
			_, _ = io.Copy(io.Discard, s.Control)
			return fserrors.ErrTooManyPairingFailures
		}
		if attempt == PasswordAttempts {
			_ = s.Control.Close()
			_, _ = io.Copy(io.Discard, s.Control)
			return fserrors.ErrWrongPassword
		}
	}
}

// receiverPasswordHandshake answers the sender's password challenges. A
// fixed password (--password / FSEND_PASSWORD) gets one try — resending the
// same value can't succeed; a prompted one gets up to PasswordAttempts. The
// loop is bounded by the same cap the sender enforces, so a hostile sender
// can't hold the receiver in an endless prompt.
func receiverPasswordHandshake(s *Streams, opts RecvOptions) error {
	for attempt := 1; attempt <= PasswordAttempts; attempt++ {
		var ch wire.PasswordChallenge
		ft, err := wire.ReadControl(s.Control, &ch)
		if err != nil {
			if attempt > 1 {
				return fserrors.ErrWrongPassword
			}
			return fmt.Errorf("recv: read password challenge: %w", err)
		}
		if ft != wire.TypePasswordChallenge {
			return fmt.Errorf("%w: expected PASSWORD_CHALLENGE, got %v", fserrors.ErrProtocolError, ft)
		}
		password := opts.Password
		if password == "" {
			if opts.PromptPass == nil {
				declineTransfer(s, wire.ErrCodePasswordRequired, "receiver has no password to offer")
				return fserrors.ErrPasswordRequired
			}
			password, err = opts.PromptPass(attempt)
			if err != nil {
				// The sender is blocked reading this attempt's response: with
				// no frame it waits out the connection timeouts before the
				// next round can start. Say the prompt went unanswered, as
				// the no-prompt branch above does.
				declineTransfer(s, wire.ErrCodePasswordRequired, "the receiver did not enter a password")
				return fmt.Errorf("recv: read password: %w", err)
			}
		}
		key := passwordKey(password, s.Binding, ch.Nonce[:])
		var resp wire.PasswordResponse
		copy(resp.Tag[:], passwordTag(key, adPwReceiver, s.Binding, ch.Nonce[:]))
		if err := wire.WriteControl(s.Control, wire.TypePasswordResponse, &resp); err != nil {
			return fmt.Errorf("recv: write password response: %w", err)
		}
		ft, body, err := wire.ReadControlRaw(s.Control)
		if err != nil {
			return fmt.Errorf("recv: read password verdict: %w", err)
		}
		switch ft {
		case wire.TypePasswordVerified:
			var v wire.PasswordVerified
			if err := wire.Decode(body, &v); err != nil {
				return fmt.Errorf("recv: decode password verdict: %w", err)
			}
			want := passwordTag(key, adPwSender, s.Binding, ch.Nonce[:])
			if subtle.ConstantTimeCompare(want, v.Tag[:]) != 1 {
				// The sender claimed success without knowing the password.
				return fserrors.ErrPeerAuthFailed
			}
			return nil
		case wire.TypeError:
			var ef wire.ErrorFrame
			_ = wire.Decode(body, &ef)
			if ef.Code != wire.ErrCodeWrongPassword {
				return mapPeerError(ef)
			}
			if opts.Password == "" && opts.PromptPass != nil {
				continue // loop back for the sender's next challenge
			}
			return fserrors.ErrWrongPassword
		default:
			return fmt.Errorf("%w: expected PASSWORD_VERIFIED, got %v", fserrors.ErrProtocolError, ft)
		}
	}
	return fserrors.ErrWrongPassword
}

// passwordKey derives the per-attempt PSK from the password, the session
// binding and the sender's nonce. Argon2id keeps a custom password
// expensive to test offline; the generated default is already high-entropy.
func passwordKey(password string, binding, nonce []byte) []byte {
	salt := make([]byte, 0, len(passwordSaltPrefix)+len(binding)+len(nonce))
	salt = append(salt, passwordSaltPrefix...)
	salt = append(salt, binding...)
	salt = append(salt, nonce...)
	return argon2.IDKey([]byte(password), salt, passwordPasses, passwordMemKiB, passwordLanes, passwordKeyLen)
}

// passwordTag is one side's key-confirmation tag for a password attempt.
func passwordTag(key, who, binding, nonce []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(who)
	m.Write(binding)
	m.Write(nonce)
	return m.Sum(nil)
}

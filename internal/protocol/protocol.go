// Package protocol defines the fsend v5 authentication and signed-signaling
// encoding. Every signature is over a canonical length-prefixed byte string;
// JSON is only a transport for those bytes.
package protocol

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"filippo.io/edwards25519"
)

const (
	// CreateLabel domain-separates sender Create signatures.
	CreateLabel = "fsend-create-v1"
	// JoinLabel domain-separates receiver Join signatures.
	JoinLabel = "fsend-join-v1"
	// SignalLabel domain-separates signaling-envelope signatures.
	SignalLabel = "fsend-signal-v1"

	// SlotSize is the raw Ed25519 public key size in bytes.
	SlotSize = ed25519.PublicKeySize
	// NonceSize is the size of random nonces in bytes.
	NonceSize = 32
	// ChallengeSize is the size of a Join challenge in bytes.
	ChallengeSize = 32
	// SignatureSize is the raw Ed25519 signature size in bytes.
	SignatureSize = ed25519.SignatureSize

	// MaxFieldBytes bounds every length-prefixed field. Control/join fields
	// are tiny and signaling blobs are capped at 12 KiB on the wire; keeping
	// the guard here makes LP's allocation overflow impossible by construction.
	MaxFieldBytes = 32 << 10
	// MaxSignalingBlobBytes is the wire cap for signed signaling payloads
	// (ICE credentials, candidates, control bodies).
	MaxSignalingBlobBytes = 12 << 10
)

// ErrInvalidField marks a malformed wire field (bad length or encoding).
var ErrInvalidField = errors.New("protocol: invalid field")

// LP returns uint32_be(len(x)) || x, rejecting fields larger than
// MaxFieldBytes instead of overflowing the allocation.
func LP(x []byte) ([]byte, error) {
	if len(x) > MaxFieldBytes {
		return nil, fmt.Errorf("%w: field too large (%d bytes, max %d)", ErrInvalidField, len(x), MaxFieldBytes)
	}
	out := make([]byte, 4)
	binary.BigEndian.PutUint32(out, uint32(len(x))) //nolint:gosec // guarded by MaxFieldBytes
	return append(out, x...), nil
}

// inputBuilder appends canonical fields, deferring the first field error.
type inputBuilder struct {
	buf []byte
	err error
}

func newInputBuilder(capacity int) *inputBuilder {
	return &inputBuilder{buf: make([]byte, 0, capacity)}
}

func (b *inputBuilder) lp(x []byte) *inputBuilder {
	if b.err != nil {
		return b
	}
	if len(x) > MaxFieldBytes {
		b.err = fmt.Errorf("%w: field too large (%d bytes, max %d)", ErrInvalidField, len(x), MaxFieldBytes)
		return b
	}
	b.buf = binary.BigEndian.AppendUint32(b.buf, uint32(len(x))) //nolint:gosec // guarded by MaxFieldBytes
	b.buf = append(b.buf, x...)
	return b
}

func (b *inputBuilder) u64(n uint64) *inputBuilder {
	if b.err == nil {
		b.buf = binary.BigEndian.AppendUint64(b.buf, n)
	}
	return b
}

func (b *inputBuilder) result() ([]byte, error) {
	if b.err != nil {
		return nil, b.err
	}
	return b.buf, nil
}

// CreateInput is the canonical Create signature input.
func CreateInput(slot, senderNonce, senderSignaling []byte) ([]byte, error) {
	return newInputBuilder(4 + len(slot) + len(senderNonce) + len(senderSignaling) + 20).
		lp([]byte(CreateLabel)).
		lp(slot).
		lp(senderNonce).
		lp(senderSignaling).
		result()
}

// JoinInput is the canonical Join signature input.
func JoinInput(slot []byte, sessionID string, epoch uint64, challenge, receiverNonce, receiverSignaling []byte) ([]byte, error) {
	return newInputBuilder(8 + len(slot) + len(sessionID) + len(challenge) + len(receiverNonce) + len(receiverSignaling) + 32).
		lp([]byte(JoinLabel)).
		lp(slot).
		lp([]byte(sessionID)).
		u64(epoch).
		lp(challenge).
		lp(receiverNonce).
		lp(receiverSignaling).
		result()
}

// SignalInput is the canonical signaling-envelope signature input.
func SignalInput(slot []byte, sessionID string, epoch uint64, role string, seq uint64, kind string, body []byte) ([]byte, error) {
	return newInputBuilder(8 + len(slot) + len(sessionID) + len(role) + len(kind) + len(body) + 40).
		lp([]byte(SignalLabel)).
		lp(slot).
		lp([]byte(sessionID)).
		u64(epoch).
		lp([]byte(role)).
		u64(seq).
		lp([]byte(kind)).
		lp(body).
		result()
}

// Verify reports whether sig is a valid Ed25519 signature over input by pub.
// The public key must be a canonical prime-order point: Go's ed25519.Verify
// accepts small-order keys (e.g. the identity) with forged signatures.
func Verify(pub, input, sig []byte) bool {
	if len(pub) != ed25519.PublicKeySize || len(sig) != ed25519.SignatureSize {
		return false
	}
	if _, err := parsePoint(pub); err != nil {
		return false
	}
	return ed25519.Verify(ed25519.PublicKey(pub), input, sig)
}

// Hex encodes b as canonical lowercase hex.
func Hex(b []byte) string { return hex.EncodeToString(b) }

// ParseHex decodes exactly n bytes of canonical lowercase hex.
func ParseHex(s string, n int) ([]byte, error) {
	if len(s) != 2*n || s != strings.ToLower(s) {
		return nil, fmt.Errorf("%w: want %d lowercase hex characters", ErrInvalidField, 2*n)
	}
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != n {
		return nil, fmt.Errorf("%w: invalid hex", ErrInvalidField)
	}
	return b, nil
}

// Random32 returns 32 bytes from crypto/rand.
func Random32() ([]byte, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("protocol: random: %w", err)
	}
	return b, nil
}

// parsePoint parses a canonical compressed Ed25519 point and rejects
// non-canonical encodings and small-order points (including the identity).
func parsePoint(b []byte) (*edwards25519.Point, error) {
	p, err := new(edwards25519.Point).SetBytes(b)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(p.Bytes(), b) {
		return nil, errors.New("non-canonical point encoding")
	}
	if new(edwards25519.Point).MultByCofactor(p).Equal(edwards25519.NewIdentityPoint()) == 1 {
		return nil, errors.New("small-order point")
	}
	return p, nil
}

// ParseSlot parses a canonical 64-char lowercase hex Ed25519 public key and
// checks that it is a canonical prime-order compressed Edwards point.
func ParseSlot(s string) (ed25519.PublicKey, error) {
	b, err := ParseHex(s, SlotSize)
	if err != nil {
		return nil, fmt.Errorf("slot: %w", err)
	}
	if _, err := parsePoint(b); err != nil {
		return nil, fmt.Errorf("slot: %w: %v", ErrInvalidField, err)
	}
	return ed25519.PublicKey(b), nil
}

// ParseSignature parses a canonical 128-char lowercase hex signature.
func ParseSignature(s string) ([]byte, error) {
	return ParseHex(s, SignatureSize)
}

// ParseNonce parses a canonical 64-char lowercase hex 32-byte nonce,
// challenge, or hash.
func ParseNonce(s string) ([]byte, error) {
	return ParseHex(s, NonceSize)
}

// EncodeBlob encodes raw signaling/signature bytes for JSON transport.
func EncodeBlob(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeBlob decodes canonical unpadded base64url.
func DecodeBlob(s string) ([]byte, error) {
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid base64url", ErrInvalidField)
	}
	return b, nil
}

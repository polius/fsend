// Package protocol defines the fsend v5 authentication and signed-signaling
// encoding. Every signature is over a canonical length-prefixed byte string;
// JSON is only a transport for those bytes.
package protocol

import (
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

const (
	// CreateLabel domain-separates sender Create signatures.
	CreateLabel = "fsend-create-v1"
	// JoinLabel domain-separates receiver Join signatures.
	JoinLabel = "fsend-join-v1"
	// SignalLabel domain-separates signaling-envelope signatures.
	SignalLabel = "fsend-signal-v1"
	// SlotLabel domain-separates the server slot hash from other hashes of
	// the signing public key.
	SlotLabel = "fsend-slot-v1"

	// SlotSize is the size of the opaque server slot, a SHA-256 hash of the
	// code-derived ML-DSA-87 public key.
	SlotSize = 32
	// NonceSize is the size of random nonces in bytes.
	NonceSize = 32
	// ChallengeSize is the size of a Join challenge in bytes.
	ChallengeSize = 32
	// PublicKeySize is the raw ML-DSA-87 public key size in bytes.
	PublicKeySize = mldsa.MLDSA87PublicKeySize
	// SignatureSize is the raw ML-DSA-87 signature size in bytes.
	SignatureSize = mldsa.MLDSA87SignatureSize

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

// Sign signs input with an ML-DSA-87 private key using the deterministic
// FIPS 204 variant, so a retried envelope is byte-identical.
func Sign(priv *mldsa.PrivateKey, input []byte) ([]byte, error) {
	if priv == nil {
		return nil, errors.New("protocol: nil private key")
	}
	return priv.SignDeterministic(input, nil)
}

// Verify reports whether sig is a valid ML-DSA-87 signature over input by pub.
func Verify(pub, input, sig []byte) bool {
	if len(pub) != PublicKeySize || len(sig) != SignatureSize {
		return false
	}
	pk, err := mldsa.NewPublicKey(mldsa.MLDSA87(), pub)
	if err != nil {
		return false
	}
	return mldsa.Verify(pk, input, sig, nil) == nil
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

// SlotForPublicKey returns the 32-byte server slot for an ML-DSA-87 public
// key: SHA-256("fsend-slot-v1" || public key).
func SlotForPublicKey(pub []byte) ([]byte, error) {
	if len(pub) != PublicKeySize {
		return nil, fmt.Errorf("%w: want %d-byte ML-DSA-87 public key", ErrInvalidField, PublicKeySize)
	}
	h := sha256.New()
	h.Write([]byte(SlotLabel))
	h.Write(pub)
	return h.Sum(nil), nil
}

// ParsePublicKey parses a canonical hex-encoded ML-DSA-87 public key.
func ParsePublicKey(s string) ([]byte, error) {
	b, err := ParseHex(s, PublicKeySize)
	if err != nil {
		return nil, fmt.Errorf("public key: %w", err)
	}
	if _, err := mldsa.NewPublicKey(mldsa.MLDSA87(), b); err != nil {
		return nil, fmt.Errorf("public key: %w: %v", ErrInvalidField, err)
	}
	return b, nil
}

// ParseSlot parses a canonical 64-char lowercase hex opaque slot hash.
func ParseSlot(s string) ([]byte, error) {
	b, err := ParseHex(s, SlotSize)
	if err != nil {
		return nil, fmt.Errorf("slot: %w", err)
	}
	return b, nil
}

// ParseSignature parses a canonical lowercase hex ML-DSA-87 signature.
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

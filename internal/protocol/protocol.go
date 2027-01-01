// Package protocol defines the fsend v5 authentication and signed-signaling
// encoding. Every signature is over a canonical length-prefixed byte string;
// JSON is only a transport for those bytes.
package protocol

import (
	"crypto/ed25519"
	"crypto/rand"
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

// LP returns uint32_be(len(x)) || x. Fields larger than MaxFieldBytes are
// rejected by callers before signing; panicking here catches internal API
// misuse rather than overflowing the allocation.
func LP(x []byte) []byte {
	if len(x) > MaxFieldBytes {
		panic(fmt.Sprintf("protocol: length-prefixed field too large: %d bytes", len(x)))
	}
	out := make([]byte, 4+len(x))
	binary.BigEndian.PutUint32(out[:4], uint32(len(x))) //nolint:gosec // guarded by MaxFieldBytes
	copy(out[4:], x)
	return out
}

// U64 returns uint64_be(n).
func U64(n uint64) []byte {
	var out [8]byte
	binary.BigEndian.PutUint64(out[:], n)
	return out[:]
}

func join(parts ...[]byte) []byte {
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	out := make([]byte, 0, n)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// CreateInput is the canonical Create signature input.
func CreateInput(slot, senderNonce, senderSignaling []byte) []byte {
	return join(
		LP([]byte(CreateLabel)),
		LP(slot),
		LP(senderNonce),
		LP(senderSignaling),
	)
}

// JoinInput is the canonical Join signature input.
func JoinInput(slot []byte, sessionID string, epoch uint64, challenge, receiverNonce, receiverSignaling []byte) []byte {
	return join(
		LP([]byte(JoinLabel)),
		LP(slot),
		LP([]byte(sessionID)),
		U64(epoch),
		LP(challenge),
		LP(receiverNonce),
		LP(receiverSignaling),
	)
}

// SignalInput is the canonical signaling-envelope signature input.
func SignalInput(slot []byte, sessionID string, epoch uint64, role string, seq uint64, kind string, body []byte) []byte {
	return join(
		LP([]byte(SignalLabel)),
		LP(slot),
		LP([]byte(sessionID)),
		U64(epoch),
		LP([]byte(role)),
		U64(seq),
		LP([]byte(kind)),
		LP(body),
	)
}

// Verify reports whether sig is a valid Ed25519 signature over input by pub.
func Verify(pub, input, sig []byte) bool {
	if len(pub) != ed25519.PublicKeySize || len(sig) != ed25519.SignatureSize {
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

// ParseSlot parses a canonical 64-char lowercase hex Ed25519 public key.
func ParseSlot(s string) (ed25519.PublicKey, error) {
	b, err := ParseHex(s, SlotSize)
	if err != nil {
		return nil, fmt.Errorf("slot: %w", err)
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

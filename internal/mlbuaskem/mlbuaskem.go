// Package mlbuaskem implements ML-BUA-sKEM-1024 as specified in
// draft-vos-cfrg-pqpake-04, Section 4.2.1: ML-KEM with a uniform
// public key produced by Kemeleon.
//
// KeyGen runs ML-KEM key generation and then Kemeleon-encodes the
// encapsulation key. Encaps decodes the uniform key and runs ML-KEM
// encapsulation. Decaps is ML-KEM decapsulation. Split and Combine
// separate the first 1564 bytes (ut) from the 32-byte rho.
//
// The Kemeleon coins are secret randomness. They MUST come from a
// cryptographically secure source and MUST NOT be reused.
//
// This package is not audited. It is part of the default CPaceOQUAKE auth path.
// The public audit remains recommended.
package mlbuaskem

import (
	"crypto/mlkem"
	"errors"
	"io"

	"github.com/polius/fsend/internal/kemeleon"
)

const (
	// SeedSize is the ML-KEM-1024 key-generation seed (d || z).
	SeedSize = mlkem.SeedSize // 64
	// CoinsSize is the secret Kemeleon randomness for four polynomials.
	CoinsSize = kemeleon.CoinBytes // 144
	// PublicKeySize is the ML-BUA-sKEM uniform public key size.
	PublicKeySize = kemeleon.EncodedKeyBytes // 1596
	// SplitSize is the length of ut, the secret-dependent part.
	SplitSize = kemeleon.PolynomialBytes * kemeleon.ParamK // 1564
	// RhoSize is the length of the public seed.
	RhoSize = 32
	// CiphertextSize is the ML-KEM-1024 ciphertext size.
	CiphertextSize = mlkem.CiphertextSize1024 // 1568
	// SharedKeySize is the encapsulated key size.
	SharedKeySize = mlkem.SharedKeySize // 32
)

// ErrSize reports an input of the wrong length.
var ErrSize = errors.New("mlbuaskem: wrong input size")

// KeyPair is an ML-BUA-sKEM key pair. SK is the 64-byte ML-KEM seed;
// Upk is the Kemeleon-encoded encapsulation key.
type KeyPair struct {
	SK  []byte
	Upk []byte
	dk  *mlkem.DecapsulationKey1024
}

// NewKey derives a key pair from an ML-KEM seed and Kemeleon coins.
// Both inputs must be uniformly random; coins must never be reused.
func NewKey(seed, coins []byte) (*KeyPair, error) {
	if len(seed) != SeedSize || len(coins) != CoinsSize {
		return nil, ErrSize
	}
	dk, err := mlkem.NewDecapsulationKey1024(seed)
	if err != nil {
		return nil, err
	}
	upk := make([]byte, PublicKeySize)
	if err := kemeleon.EncodeEk(upk, dk.EncapsulationKey().Bytes(), coins); err != nil {
		return nil, err
	}
	return &KeyPair{SK: dk.Bytes(), Upk: upk, dk: dk}, nil
}

// Destroy clears the seed and drops the expanded key reference. The
// expanded key cannot be zeroized through the standard library.
func (kp *KeyPair) Destroy() {
	if kp == nil {
		return
	}
	clear(kp.SK)
	kp.SK = nil
	kp.dk = nil
}

// DecapsulationKey returns the expanded decapsulation key. Expanding a
// seed is relatively expensive and, in Go 1.27.5, its timing follows the
// public matrix seed rho (sampleNTT's rejection loop), so callers that
// decapsulate repeatedly should reuse this key instead of calling Decaps
// with the seed each time.
func (kp *KeyPair) DecapsulationKey() *mlkem.DecapsulationKey1024 {
	if kp.dk == nil && len(kp.SK) == SeedSize {
		dk, err := mlkem.NewDecapsulationKey1024(kp.SK)
		if err == nil {
			kp.dk = dk
		}
	}
	return kp.dk
}

// Decapsulate uses the cached expanded key. It is equivalent to Decaps
// with kp.SK but avoids re-expanding the seed.
func (kp *KeyPair) Decapsulate(ct []byte) ([]byte, error) {
	dk := kp.DecapsulationKey()
	if dk == nil {
		return nil, ErrSize
	}
	if len(ct) != CiphertextSize {
		return nil, ErrSize
	}
	return dk.Decapsulate(ct)
}

// GenerateKey draws a seed and Kemeleon coins from r and derives a key
// pair. It reads SeedSize + CoinsSize bytes.
func GenerateKey(r io.Reader) (*KeyPair, error) {
	seed := make([]byte, SeedSize)
	if _, err := io.ReadFull(r, seed); err != nil {
		return nil, err
	}
	defer clear(seed)
	coins := make([]byte, CoinsSize)
	if _, err := io.ReadFull(r, coins); err != nil {
		return nil, err
	}
	defer clear(coins)
	return NewKey(seed, coins)
}

// Split returns ut and rho. The returned slices alias upk.
func Split(upk []byte) (ut, rho []byte, err error) {
	if len(upk) != PublicKeySize {
		return nil, nil, ErrSize
	}
	return upk[:SplitSize], upk[SplitSize:], nil
}

// Combine returns ut || rho in a new slice.
func Combine(ut, rho []byte) ([]byte, error) {
	if len(ut) != SplitSize || len(rho) != RhoSize {
		return nil, ErrSize
	}
	upk := make([]byte, 0, PublicKeySize)
	upk = append(upk, ut...)
	upk = append(upk, rho...)
	return upk, nil
}

// Encaps decapsulates the uniform public key and runs ML-KEM
// encapsulation. It returns the shared key and the anonymous ciphertext.
func Encaps(upk []byte) (k, ct []byte, err error) {
	if len(upk) != PublicKeySize {
		return nil, nil, ErrSize
	}
	ekBytes := make([]byte, kemeleon.EncapsulationKeyBytes)
	if err := kemeleon.DecodeEk(ekBytes, upk); err != nil {
		return nil, nil, err
	}
	ek, err := mlkem.NewEncapsulationKey1024(ekBytes)
	if err != nil {
		return nil, nil, err
	}
	k, ct = ek.Encapsulate()
	return k, ct, nil
}

// Decaps runs ML-KEM decapsulation. sk is the 64-byte seed from KeyPair.
// It expands the seed on every call; callers that reuse a KeyPair should
// use DecapsulationKey or Decapsulate instead. In Go 1.27.5, expansion
// timing follows the public matrix seed rho, so the cached form avoids
// repeating that work inside a measured Finish.
func Decaps(ct, sk []byte) ([]byte, error) {
	if len(ct) != CiphertextSize || len(sk) != SeedSize {
		return nil, ErrSize
	}
	dk, err := mlkem.NewDecapsulationKey1024(sk)
	if err != nil {
		return nil, err
	}
	return dk.Decapsulate(ct)
}

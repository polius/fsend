//go:build kemeleon || v5

package kemeleon

import (
	"bytes"
	"crypto/mlkem"
	crand "crypto/rand"
	"encoding/hex"
	"math/rand"
	"os"
	"strings"
	"testing"
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("bad fixture: %v", err)
	}
	return b
}

// TestAppendixE12 is the anchor: the ML-BUA-sKEM-1024 vector must match
// byte for byte in both directions.
func TestAppendixE12(t *testing.T) {
	upk := mustHex(t, e12Upk)
	ek := mustHex(t, e12Ek)
	coins := mustHex(t, e12Coins)
	if len(upk) != EncodedKeyBytes || len(ek) != EncapsulationKeyBytes || len(coins) != CoinBytes {
		t.Fatalf("fixture sizes: upk %d, ek %d, coins %d", len(upk), len(ek), len(coins))
	}

	got := make([]byte, EncodedKeyBytes)
	if err := EncodeEk(got, ek, coins); err != nil {
		t.Fatalf("EncodeEk: %v", err)
	}
	if !bytes.Equal(got, upk) {
		t.Fatalf("EncodeEk does not match E.1.2\n got %x\nwant %x", got, upk)
	}

	back := make([]byte, EncapsulationKeyBytes)
	if err := DecodeEk(back, upk); err != nil {
		t.Fatalf("DecodeEk: %v", err)
	}
	if !bytes.Equal(back, ek) {
		t.Fatalf("DecodeEk does not match E.1.2\n got %x\nwant %x", back, ek)
	}
}

// testCorpus compares against outputs produced by an independent
// implementation on deterministic random keys and coins. Each line is
// "ek coins eek".
func testCorpus(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read corpus: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) < 8 {
		t.Fatalf("corpus has %d lines, want at least 8", len(lines))
	}
	for n, line := range lines {
		f := strings.Fields(line)
		if len(f) != 3 {
			t.Fatalf("line %d: %d fields, want 3", n+1, len(f))
		}
		ek, coins, want := mustHex(t, f[0]), mustHex(t, f[1]), mustHex(t, f[2])
		got := make([]byte, EncodedKeyBytes)
		if err := EncodeEk(got, ek, coins); err != nil {
			t.Fatalf("line %d: EncodeEk: %v", n+1, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("line %d: EncodeEk differs from the %s oracle", n+1, path)
		}
		back := make([]byte, EncapsulationKeyBytes)
		if err := DecodeEk(back, want); err != nil {
			t.Fatalf("line %d: DecodeEk: %v", n+1, err)
		}
		if !bytes.Equal(back, ek) {
			t.Fatalf("line %d: DecodeEk differs from the %s oracle", n+1, path)
		}
	}
}

// TestDifferentialCorpus checks 30 random keys plus all-zero and all-q-1
// coefficients against three independent implementations. The fixture
// records the Python draft PoC's output; the C reference
// (afonsoarriaga/kemeleon, 98 x 32-bit limbs) and the Zig reference
// (neudinger/CpaceOQUAKEplus, 49 x 64-bit limbs and a 576-bit padding
// sample) were each run over the same 32 inputs and reproduced every
// byte before this file was checked in. See GATE1.md for the commands
// and hashes. The C port shares this package's structure and catches
// translation bugs; the Python and Zig implementations use unrelated
// arithmetic and are the independent oracles.
func TestDifferentialCorpus(t *testing.T) {
	testCorpus(t, "testdata/differential.txt")
}

// TestDifferentialExtended runs a larger corpus generated the same way as
// testdata/differential.txt. It is skipped unless KEMELEON_DIFFERENTIAL
// names a corpus file, so the checked-in suite stays small.
func TestDifferentialExtended(t *testing.T) {
	path := os.Getenv("KEMELEON_DIFFERENTIAL")
	if path == "" {
		t.Skip("set KEMELEON_DIFFERENTIAL to a corpus file")
	}
	testCorpus(t, path)
}

// keyWith builds a coefficient region from a repeated value: 0 and q-1
// exercise the mask boundaries in the padding draw.
func keyWith(t *testing.T, value uint16, rng *rand.Rand) []byte {
	t.Helper()
	ek := make([]byte, EncapsulationKeyBytes)
	for j := 0; j < ParamK*128; j++ {
		ek[3*j] = byte(value)
		ek[3*j+1] = byte((value >> 8) | (value&0x0f)<<4)
		ek[3*j+2] = byte(value >> 4)
	}
	for i := 384 * ParamK; i < EncapsulationKeyBytes; i++ {
		ek[i] = byte(rng.Intn(256))
	}
	return ek
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewSource(20261212))
	keys := map[string][]byte{
		"random": keyWith(t, 1, rng), // overwritten below with real random coefficients
		"zero":   keyWith(t, 0, rng),
		"q-1":    keyWith(t, modulus-1, rng),
	}
	for j := 0; j < ParamK*128; j++ {
		c0, c1 := uint16(rng.Intn(modulus)), uint16(rng.Intn(modulus))
		keys["random"][3*j] = byte(c0)
		keys["random"][3*j+1] = byte(c0>>8 | c1<<4)
		keys["random"][3*j+2] = byte(c1 >> 4)
	}
	coinModes := map[string]func([]byte){
		"random": func(b []byte) {
			for i := range b {
				b[i] = byte(rng.Intn(256))
			}
		},
		"zero": func(b []byte) { clear(b) },
		"ones": func(b []byte) {
			for i := range b {
				b[i] = 0xff
			}
		},
	}
	for kn, ek := range keys {
		for cn, fill := range coinModes {
			t.Run(kn+"/"+cn, func(t *testing.T) {
				coins := make([]byte, CoinBytes)
				fill(coins)
				enc := make([]byte, EncodedKeyBytes)
				if err := EncodeEk(enc, ek, coins); err != nil {
					t.Fatalf("EncodeEk: %v", err)
				}
				back := make([]byte, EncapsulationKeyBytes)
				if err := DecodeEk(back, enc); err != nil {
					t.Fatalf("DecodeEk: %v", err)
				}
				if !bytes.Equal(back, ek) {
					t.Fatal("round trip changed the key")
				}
			})
		}
	}
}

// TestInvalidCoefficient checks the mask: a 12-bit coefficient of q or
// above is rejected, and q-1 is not.
func TestInvalidCoefficient(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	ek := keyWith(t, 0, rng)
	coins := make([]byte, CoinBytes)
	enc := make([]byte, EncodedKeyBytes)

	// Coefficient 0 = q - 1 is valid.
	ek[0] = byte((modulus - 1) & 0xff)
	ek[1] = (ek[1] & 0xf0) | byte((modulus-1)>>8)
	if err := EncodeEk(enc, ek, coins); err != nil {
		t.Fatalf("q-1 was rejected: %v", err)
	}

	// Coefficient 0 = q is not.
	ek[0] = byte(modulus & 0xff)
	ek[1] = (ek[1] & 0xf0) | byte(modulus>>8)
	if err := EncodeEk(enc, ek, coins); err != ErrInvalidKey {
		t.Fatalf("q was accepted: %v", err)
	}
}

func TestSizeErrors(t *testing.T) {
	enc := make([]byte, EncodedKeyBytes)
	ek := make([]byte, EncapsulationKeyBytes)
	coins := make([]byte, CoinBytes)
	if err := EncodeEk(enc[:len(enc)-1], ek, coins); err != ErrSize {
		t.Fatalf("short out: %v", err)
	}
	if err := EncodeEk(enc, ek[:len(ek)-1], coins); err != ErrSize {
		t.Fatalf("short ek: %v", err)
	}
	if err := EncodeEk(enc, ek, coins[:len(coins)-1]); err != ErrSize {
		t.Fatalf("short coins: %v", err)
	}
	if err := DecodeEk(ek[:len(ek)-1], enc); err != ErrSize {
		t.Fatalf("short decode out: %v", err)
	}
	if err := DecodeEk(ek, enc[:len(enc)-1]); err != ErrSize {
		t.Fatalf("short encoded: %v", err)
	}
}

// TestDecodeArbitraryBytes: every byte string of the right length is a
// valid encoding, and what it decodes to can be re-encoded. This is the
// property that stops the wire format from being a validity oracle.
func TestDecodeArbitraryBytes(t *testing.T) {
	rng := rand.New(rand.NewSource(99))
	enc := make([]byte, EncodedKeyBytes)
	ek := make([]byte, EncapsulationKeyBytes)
	coins := make([]byte, CoinBytes)
	for i := 0; i < 32; i++ {
		for j := range enc {
			enc[j] = byte(rng.Intn(256))
		}
		if err := DecodeEk(ek, enc); err != nil {
			t.Fatalf("DecodeEk on random bytes: %v", err)
		}
		for j := range coins {
			coins[j] = byte(rng.Intn(256))
		}
		if err := EncodeEk(enc, ek, coins); err != nil {
			t.Fatalf("re-EncodeEk: %v", err)
		}
		back := make([]byte, EncapsulationKeyBytes)
		if err := DecodeEk(back, enc); err != nil {
			t.Fatalf("DecodeEk on re-encoded bytes: %v", err)
		}
		if !bytes.Equal(back, ek) {
			t.Fatal("re-encoded value did not decode back to the same key")
		}
	}
}

// TestRealMLKEMKey encodes keys produced by the standard library rather
// than synthetic coefficient arrays, and checks that the decoded bytes
// are still accepted as an ML-KEM-1024 key.
func TestRealMLKEMKey(t *testing.T) {
	if mlkem.EncapsulationKeySize1024 != EncapsulationKeyBytes {
		t.Fatalf("crypto/mlkem key size %d, package expects %d",
			mlkem.EncapsulationKeySize1024, EncapsulationKeyBytes)
	}
	for i := 0; i < 8; i++ {
		dk, err := mlkem.GenerateKey1024()
		if err != nil {
			t.Fatalf("GenerateKey1024: %v", err)
		}
		ek := dk.EncapsulationKey().Bytes()
		if len(ek) != EncapsulationKeyBytes {
			t.Fatalf("generated key is %d bytes", len(ek))
		}
		coins := make([]byte, CoinBytes)
		if _, err := crand.Read(coins); err != nil {
			t.Fatalf("read coins: %v", err)
		}
		enc := make([]byte, EncodedKeyBytes)
		if err := EncodeEk(enc, ek, coins); err != nil {
			t.Fatalf("EncodeEk: %v", err)
		}
		back := make([]byte, EncapsulationKeyBytes)
		if err := DecodeEk(back, enc); err != nil {
			t.Fatalf("DecodeEk: %v", err)
		}
		if !bytes.Equal(back, ek) {
			t.Fatal("real ML-KEM key changed across the encoding")
		}
		if _, err := mlkem.NewEncapsulationKey1024(back); err != nil {
			t.Fatalf("decoded key rejected by crypto/mlkem: %v", err)
		}
	}
}

// TestDecodeBoundaries covers the two ends of the encoded range. Zero
// decodes to the zero key (and zero rho); all-0xff is the largest
// 3128-bit value.
func TestDecodeBoundaries(t *testing.T) {
	ek := make([]byte, EncapsulationKeyBytes)
	enc := make([]byte, EncodedKeyBytes)

	if err := DecodeEk(ek, enc); err != nil {
		t.Fatalf("decode zero: %v", err)
	}
	if !bytes.Equal(ek, make([]byte, EncapsulationKeyBytes)) {
		t.Fatal("all-zero encoding did not decode to the all-zero key")
	}

	for i := range enc {
		enc[i] = 0xff
	}
	if err := DecodeEk(ek, enc); err != nil {
		t.Fatalf("decode max: %v", err)
	}
	out := make([]byte, EncodedKeyBytes)
	coins := make([]byte, CoinBytes)
	if err := EncodeEk(out, ek, coins); err != nil {
		t.Fatalf("re-encode max: %v", err)
	}
	back := make([]byte, EncapsulationKeyBytes)
	if err := DecodeEk(back, out); err != nil {
		t.Fatalf("decode re-encoded max: %v", err)
	}
	if !bytes.Equal(back, ek) {
		t.Fatal("max encoding did not round-trip")
	}
}

// canonicalEK reduces every 12-bit coefficient modulo q, keeping rho. It
// lets FuzzEncodeEk exercise the encoder even when the raw fuzz bytes are
// not a valid ML-KEM key.
func canonicalEK(src []byte) []byte {
	ek := make([]byte, EncapsulationKeyBytes)
	copy(ek[384*ParamK:], src[384*ParamK:])
	for j := 0; j < ParamK*Degree/2; j++ {
		b := src[3*j:]
		c0 := (uint16(b[0]) | uint16(b[1]&0x0f)<<8) % modulus
		c1 := (uint16(b[1])>>4 | uint16(b[2])<<4) % modulus
		ek[3*j] = byte(c0)
		ek[3*j+1] = byte(c0>>8) | byte(c1<<4)
		ek[3*j+2] = byte(c1 >> 4)
	}
	return ek
}

func FuzzEncodeEk(f *testing.F) {
	seed, err := hex.DecodeString(e12Ek)
	if err != nil {
		f.Fatalf("bad E.1.2 fixture: %v", err)
	}
	f.Add(seed, make([]byte, CoinBytes))
	f.Add(make([]byte, EncapsulationKeyBytes), bytes.Repeat([]byte{0xff}, CoinBytes))
	f.Fuzz(func(t *testing.T, ek, coins []byte) {
		if len(ek) != EncapsulationKeyBytes || len(coins) != CoinBytes {
			return
		}
		out := make([]byte, EncodedKeyBytes)
		err := EncodeEk(out, ek, coins)
		if err == ErrInvalidKey {
			ek = canonicalEK(ek)
			err = EncodeEk(out, ek, coins)
		}
		if err != nil {
			t.Fatalf("EncodeEk: %v", err)
		}
		back := make([]byte, EncapsulationKeyBytes)
		if err := DecodeEk(back, out); err != nil {
			t.Fatalf("DecodeEk: %v", err)
		}
		if !bytes.Equal(back, ek) {
			t.Fatal("round trip changed the key")
		}
	})
}

func FuzzDecodeEk(f *testing.F) {
	seed, err := hex.DecodeString(e12Upk)
	if err != nil {
		f.Fatalf("bad E.1.2 fixture: %v", err)
	}
	f.Add(seed)
	f.Add(make([]byte, EncodedKeyBytes))
	all := bytes.Repeat([]byte{0xff}, EncodedKeyBytes)
	f.Add(all)
	ek := make([]byte, EncapsulationKeyBytes)
	coins := make([]byte, CoinBytes)
	f.Fuzz(func(t *testing.T, enc []byte) {
		if len(enc) != EncodedKeyBytes {
			return
		}
		if err := DecodeEk(ek, enc); err != nil {
			t.Fatalf("DecodeEk: %v", err)
		}
		if err := EncodeEk(make([]byte, EncodedKeyBytes), ek, coins); err != nil {
			t.Fatalf("re-EncodeEk: %v", err)
		}
	})
}

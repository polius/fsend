package protocol_test

import (
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/protocol"
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSignatureVectors(t *testing.T) {
	id, err := code.Derive("7K3M9Q2X4V8BR5TZ")
	if err != nil {
		t.Fatal(err)
	}
	if id.Slot != "275379df2a655c8af51a55a48c2a2da4de890f1f56b5058391693a5530dae53a" {
		t.Fatalf("slot = %s", id.Slot)
	}

	t.Run("create", func(t *testing.T) {
		nonce := mustHex(t, "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f")
		signaling := []byte(`{"ice":"poc"}`)
		input, err := protocol.CreateInput(id.Public, nonce, signaling)
		if err != nil {
			t.Fatal(err)
		}
		sig := ed25519.Sign(id.Private, input)
		const wantSig = "12fc8bf8e95f8f8e832e33e0e528f76e1e6bff6057e5a4b61c5f6f4190d8cf6d9297510cff4147bc82720ea8faadb30a45ef89dd2c5c903627b453c1d1e66d06"
		if got := hex.EncodeToString(sig); got != wantSig {
			t.Errorf("create sig = %s, want %s", got, wantSig)
		}
		if !protocol.Verify(id.Public, input, sig) {
			t.Error("create signature did not verify")
		}
		tampered := append([]byte(nil), input...)
		tampered[len(tampered)-1] ^= 1
		if protocol.Verify(id.Public, tampered, sig) {
			t.Error("tampered create input verified")
		}
	})

	t.Run("join", func(t *testing.T) {
		const sessionID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
		challenge := mustHex(t, "202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f")
		nonce := mustHex(t, "404142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f")
		signaling := []byte(`{"ice":"poc"}`)
		input, err := protocol.JoinInput(id.Public, sessionID, 1, challenge, nonce, signaling)
		if err != nil {
			t.Fatal(err)
		}
		sig := ed25519.Sign(id.Private, input)
		const wantSig = "4d2d1512e996b135091630e4b78d1b1e3bb4a858aeccf671ae0c2fc3c083b4f90e7f93d0a98e8fc9f2f75f6073ba4373367d896ea2e496e0814c47be849afe08"
		if got := hex.EncodeToString(sig); got != wantSig {
			t.Errorf("join sig = %s, want %s", got, wantSig)
		}
		if !protocol.Verify(id.Public, input, sig) {
			t.Error("join signature did not verify")
		}
	})

	t.Run("signal", func(t *testing.T) {
		const sessionID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
		body := []byte(`{"candidate":"poc"}`)
		input, err := protocol.SignalInput(id.Public, sessionID, 1, "sender", 1, "candidate", body)
		if err != nil {
			t.Fatal(err)
		}
		sig := ed25519.Sign(id.Private, input)
		const wantSig = "bd59facc9ff2e50327ea8e0012ec7eb8319f9eb64e323dadb5656f1ef4ae52eead9b20cbd489b3c430ebb0a4aeb57c993830445cf73fcf4a56695769dbfa890a"
		if got := hex.EncodeToString(sig); got != wantSig {
			t.Errorf("signal sig = %s, want %s", got, wantSig)
		}
		if !protocol.Verify(id.Public, input, sig) {
			t.Error("signal signature did not verify")
		}
	})
}

func TestParseFields(t *testing.T) {
	id, err := code.Derive("7K3M9Q2X4V8BR5TZ")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := protocol.ParseSlot(id.Slot); err != nil {
		t.Errorf("ParseSlot(valid) = %v", err)
	}
	for _, s := range []string{
		"",
		"0123456789abcdef",
		"0123456789ABCDEF0123456789abcdef0123456789abcdef0123456789abcdef",
		"g123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"0200000000000000000000000000000000000000000000000000000000000000",
		"0100000000000000000000000000000000000000000000000000000000000000", // identity (small order)
		"edffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f", // non-canonical
	} {
		if _, err := protocol.ParseSlot(s); err == nil {
			t.Errorf("ParseSlot(%q) succeeded", s)
		}
	}
	if got, err := protocol.DecodeBlob(protocol.EncodeBlob([]byte("hello"))); err != nil || string(got) != "hello" {
		t.Errorf("blob roundtrip = %q, %v", got, err)
	}
	if _, err := protocol.DecodeBlob("aGVsbG8="); err == nil {
		t.Error("padded base64url accepted")
	}
}

func TestLPRejectsOversizedField(t *testing.T) {
	if _, err := protocol.LP(make([]byte, protocol.MaxFieldBytes+1)); !errors.Is(err, protocol.ErrInvalidField) {
		t.Fatalf("LP oversized field = %v, want ErrInvalidField", err)
	}
	if _, err := protocol.SignalInput(make([]byte, 32), "01ARZ3NDEKTSV4RRFFQ69G5FAV", 1, "sender", 1, "candidate", make([]byte, protocol.MaxFieldBytes+1)); !errors.Is(err, protocol.ErrInvalidField) {
		t.Fatalf("SignalInput oversized body = %v, want ErrInvalidField", err)
	}
}

func TestVerifyRejectsSmallOrderIdentityForgery(t *testing.T) {
	pub, _ := hex.DecodeString("0100000000000000000000000000000000000000000000000000000000000000")
	// For A = identity, [S]B = R + [k]A reduces to [S]B = R. With S=1,
	// R = basepoint encoding, this verifies under raw crypto/ed25519.Verify.
	R, _ := hex.DecodeString("5866666666666666666666666666666666666666666666666666666666666666")
	sig := append(R, append([]byte{1}, make([]byte, 31)...)...)
	if !ed25519.Verify(ed25519.PublicKey(pub), []byte("hello"), sig) {
		t.Fatal("test setup: standard Verify should accept the identity forgery")
	}
	if protocol.Verify(pub, []byte("hello"), sig) {
		t.Fatal("protocol.Verify accepted an identity-key forgery")
	}
}

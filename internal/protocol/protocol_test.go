package protocol_test

import (
	"crypto/sha256"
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
	if id.Slot != "35365369c198afb32993e283b68a8ec1ff9d38b3236cfabcbe101c46a577c5d6" {
		t.Fatalf("slot = %s", id.Slot)
	}
	if len(id.Public) != protocol.PublicKeySize {
		t.Fatalf("public key length = %d, want %d", len(id.Public), protocol.PublicKeySize)
	}
	if got := hex.EncodeToString(id.SlotBytes); got != id.Slot {
		t.Fatalf("SlotBytes = %s, want %s", got, id.Slot)
	}

	t.Run("create", func(t *testing.T) {
		nonce := mustHex(t, "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f")
		signaling := []byte(`{"ice":"poc"}`)
		input, err := protocol.CreateInput(id.SlotBytes, nonce, signaling)
		if err != nil {
			t.Fatal(err)
		}
		sig, err := protocol.Sign(id.Private, input)
		if err != nil {
			t.Fatal(err)
		}
		const wantHash = "9c3d2437bca93f1b6d7ebfa21cc8cae0c460afe2fcf34c176899de273ce19b95"
		if got := sha256.Sum256(sig); hex.EncodeToString(got[:]) != wantHash {
			t.Errorf("create sig hash = %x, want %s", got, wantHash)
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
		input, err := protocol.JoinInput(id.SlotBytes, sessionID, 1, challenge, nonce, signaling)
		if err != nil {
			t.Fatal(err)
		}
		sig, err := protocol.Sign(id.Private, input)
		if err != nil {
			t.Fatal(err)
		}
		const wantHash = "de04ad910a4db9cfd8f38e93b72b4e2c0575896a67366e6011a277a4bc794aa9"
		if got := sha256.Sum256(sig); hex.EncodeToString(got[:]) != wantHash {
			t.Errorf("join sig hash = %x, want %s", got, wantHash)
		}
		if !protocol.Verify(id.Public, input, sig) {
			t.Error("join signature did not verify")
		}
	})

	t.Run("signal", func(t *testing.T) {
		const sessionID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
		body := []byte(`{"candidate":"poc"}`)
		input, err := protocol.SignalInput(id.SlotBytes, sessionID, 1, "sender", 1, "candidate", body)
		if err != nil {
			t.Fatal(err)
		}
		sig, err := protocol.Sign(id.Private, input)
		if err != nil {
			t.Fatal(err)
		}
		const wantHash = "d609dd648a872c92e883e70938feb2fc41ecdaeab73fb6421856c51a630db929"
		if got := sha256.Sum256(sig); hex.EncodeToString(got[:]) != wantHash {
			t.Errorf("signal sig hash = %x, want %s", got, wantHash)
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
	if _, err := protocol.ParsePublicKey(protocol.Hex(id.Public)); err != nil {
		t.Errorf("ParsePublicKey(valid) = %v", err)
	}
	for _, s := range []string{
		"",
		"0123456789abcdef",
		"0123456789ABCDEF0123456789abcdef0123456789abcdef0123456789abcdef",
		"g123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	} {
		if _, err := protocol.ParseSlot(s); err == nil {
			t.Errorf("ParseSlot(%q) succeeded", s)
		}
	}
	for _, s := range []string{
		"",
		"0123456789abcdef",
		protocol.Hex(id.Public[:64]),
		protocol.Hex(id.Public[:len(id.Public)-1]),
		"zz" + protocol.Hex(id.Public)[2:],
	} {
		if _, err := protocol.ParsePublicKey(s); err == nil {
			t.Errorf("ParsePublicKey(%.32q...) succeeded", s)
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

func TestVerifyRejectsMalformed(t *testing.T) {
	id, err := code.Derive("7K3M9Q2X4V8BR5TZ")
	if err != nil {
		t.Fatal(err)
	}
	input, err := protocol.CreateInput(id.SlotBytes, make([]byte, 32), []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	sig, err := protocol.Sign(id.Private, input)
	if err != nil {
		t.Fatal(err)
	}
	if !protocol.Verify(id.Public, input, sig) {
		t.Fatal("baseline signature did not verify")
	}
	if protocol.Verify(id.Public[:len(id.Public)-1], input, sig) {
		t.Error("truncated public key verified")
	}
	if protocol.Verify(id.Public, input, sig[:len(sig)-1]) {
		t.Error("truncated signature verified")
	}
	badPub := append([]byte(nil), id.Public...)
	badPub[0] ^= 0xff
	if protocol.Verify(badPub, input, sig) {
		t.Error("different public key verified")
	}
	if _, err := protocol.Sign(nil, input); err == nil {
		t.Error("Sign(nil) succeeded")
	}
	if _, err := protocol.SlotForPublicKey(id.Public[:32]); err == nil {
		t.Error("SlotForPublicKey(short) succeeded")
	}
}

//go:build v5

// Package oquake implements the OQUAKE post-quantum symmetric PAKE
// from draft-vos-cfrg-pqpake-04, Section 6, with ML-BUA-sKEM-1024 and
// HKDF-SHA-256.
//
// OQUAKE is a two-message PAKE. Init produces (s, T, rho); Respond
// produces (ct, h); Finish checks h in constant time and returns a
// random key on any failure. The caller MUST NOT treat a failure as a
// password oracle: the random key is the only signal, and h is the
// first wire-visible confirmation.
//
// This package is not audited. It is behind the v5 build tag.
package oquake

import (
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"io"

	"github.com/polius/fsend/internal/mlbuaskem"
)

const (
	// Nkey is the session-key size.
	Nkey = 32
	// Nkc is the confirmation-tag size.
	Nkc = 32
	// Nr is the size of the random Feistel seed.
	Nr = 64
	// Nx is the KDF extract output size (SHA-256).
	Nx = 32
	// InitMsgSize is s || T || rho.
	InitMsgSize = Nr + mlbuaskem.SplitSize + mlbuaskem.RhoSize // 1660
	// RespMsgSize is ct || h.
	RespMsgSize = mlbuaskem.CiphertextSize + Nkc // 1600
)

// ErrSize reports a message of the wrong length.
var ErrSize = errors.New("oquake: wrong message size")

// State is the initiator's state between Init and Finish.
type State struct {
	eprs          []byte
	sk            []byte
	pk            []byte
	rho           []byte
	s             []byte
	t             []byte
	publicContext []byte
	dst           []byte
}

// Destroy clears the secret fields. It is safe to call more than once.
func (s *State) Destroy() {
	clear(s.eprs)
	clear(s.sk)
	clear(s.s)
}

// Init generates a key pair and the initiator message. dst is the
// protocol's domain-separation tag. rnd supplies the ML-BUA-sKEM seed,
// its Kemeleon coins, and the 64-byte OQUAKE seed, in that order.
func Init(dst, prs, publicContext, secretContext []byte, rnd io.Reader) (*State, []byte, error) {
	if rnd == nil {
		return nil, nil, errors.New("oquake: nil randomness")
	}
	kp, err := mlbuaskem.GenerateKey(rnd)
	if err != nil {
		return nil, nil, err
	}
	r := make([]byte, Nr)
	if _, err := io.ReadFull(rnd, r); err != nil {
		return nil, nil, err
	}
	return initWith(dst, prs, publicContext, secretContext, r, kp)
}

func initWith(dst, prs, publicContext, secretContext, r []byte, kp *mlbuaskem.KeyPair) (*State, []byte, error) {
	if len(r) != Nr || kp == nil || len(kp.SK) != mlbuaskem.SeedSize || len(kp.Upk) != mlbuaskem.PublicKeySize {
		return nil, nil, ErrSize
	}
	eprs := effectivePRS(dst, prs, publicContext, secretContext)
	ut, rho, err := mlbuaskem.Split(kp.Upk)
	if err != nil {
		return nil, nil, err
	}
	tPad := expand(extract(eprs, concat(dst, []byte("OQUAKE"), rho, r)), concat(dst, []byte("T_pad")), mlbuaskem.SplitSize)
	t := xor(ut, tPad)
	sPad := expand(extract(eprs, concat(dst, []byte("OQUAKE"), rho, t)), concat(dst, []byte("s_pad")), Nr)
	s := xor(r, sPad)

	msg := concat(s, t, rho)
	st := &State{
		eprs:          clone(eprs),
		sk:            clone(kp.SK),
		pk:            clone(kp.Upk),
		rho:           clone(rho),
		s:             clone(s),
		t:             clone(t),
		publicContext: clone(publicContext),
		dst:           clone(dst),
	}
	return st, msg, nil
}

// EncapsFunc is the ML-BUA-sKEM encapsulation step. Production callers
// use mlbuaskem.Encaps; tests inject a deterministic function.
type EncapsFunc func(upk []byte) (k, ct []byte, err error)

// Respond processes the initiator message and returns the responder
// message, the session key, and the transcript hash.
func Respond(dst, prs, publicContext, secretContext, initMsg []byte) (respMsg, key, th []byte, err error) {
	return respond(dst, prs, publicContext, secretContext, initMsg, mlbuaskem.Encaps)
}

func respond(dst, prs, publicContext, secretContext, initMsg []byte, encaps EncapsFunc) (respMsg, key, th []byte, err error) {
	if len(initMsg) != InitMsgSize {
		return nil, nil, nil, ErrSize
	}
	s := initMsg[:Nr]
	t := initMsg[Nr : Nr+mlbuaskem.SplitSize]
	rho := initMsg[Nr+mlbuaskem.SplitSize:]

	eprs := effectivePRS(dst, prs, publicContext, secretContext)
	sPad := expand(extract(eprs, concat(dst, []byte("OQUAKE"), rho, t)), concat(dst, []byte("s_pad")), Nr)
	r := xor(s, sPad)
	tPad := expand(extract(eprs, concat(dst, []byte("OQUAKE"), rho, r)), concat(dst, []byte("T_pad")), mlbuaskem.SplitSize)
	ut := xor(t, tPad)
	pk, err := mlbuaskem.Combine(ut, rho)
	if err != nil {
		return nil, nil, nil, err
	}
	k, ct, err := encaps(pk)
	if err != nil {
		return nil, nil, nil, err
	}
	prk := extract(eprs, concat(dst, []byte("OQUAKE"), s, t, rho, pk, ct, k))
	h := expand(prk, concat(dst, []byte("confirm")), Nkc)
	key = expand(prk, concat(dst, []byte("key")), Nkey)
	th = transcript(dst, "OQUAKE", publicContext, s, t, rho, ct, h)
	return concat(ct, h), key, th, nil
}

// Finish checks the responder message. On any failure it returns a
// fresh random key and ok=false. th is computed over the received
// message in either case.
func Finish(st *State, respMsg []byte) (key, th []byte, ok bool, err error) {
	if st == nil || len(respMsg) != RespMsgSize {
		return nil, nil, false, ErrSize
	}
	ct := respMsg[:mlbuaskem.CiphertextSize]
	h := respMsg[mlbuaskem.CiphertextSize:]
	th = transcript(st.dst, "OQUAKE", st.publicContext, st.s, st.t, st.rho, ct, h)
	k, derr := mlbuaskem.Decaps(ct, st.sk)
	if derr != nil {
		key, err = randomKey()
		return key, th, false, err
	}
	prk := extract(st.eprs, concat(st.dst, []byte("OQUAKE"), st.s, st.t, st.rho, st.pk, ct, k))
	hExpected := expand(prk, concat(st.dst, []byte("confirm")), Nkc)
	if subtle.ConstantTimeCompare(h, hExpected) != 1 {
		key, err = randomKey()
		return key, th, false, err
	}
	key = expand(prk, concat(st.dst, []byte("key")), Nkey)
	return key, th, true, nil
}

func randomKey() ([]byte, error) {
	k := make([]byte, Nkey)
	if _, err := rand.Read(k); err != nil {
		return nil, err
	}
	return k, nil
}

func effectivePRS(dst, prs, publicContext, secretContext []byte) []byte {
	ikm := concat(dst, []byte("OQUAKE-context"), lvEncode(publicContext), lvEncode(secretContext))
	prk := extract(prs, ikm)
	return expand(prk, concat(dst, []byte("effective_PRS")), Nkey)
}

func transcript(dst []byte, label string, fields ...[]byte) []byte {
	salt := concat(dst, []byte("TH-"), []byte(label))
	return extract(salt, lvCat(fields...))
}

// extract is KDF.Extract with salt and input keying material.
func extract(salt, ikm []byte) []byte {
	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		panic("oquake: hkdf extract: " + err.Error())
	}
	return prk
}

func expand(prk, info []byte, n int) []byte {
	out, err := hkdf.Expand(sha256.New, prk, string(info), n)
	if err != nil {
		panic("oquake: hkdf expand: " + err.Error())
	}
	return out
}

func lvEncode(b []byte) []byte {
	if len(b) > 0xffff {
		panic("oquake: field too long")
	}
	out := make([]byte, 2+len(b))
	binary.BigEndian.PutUint16(out, uint16(len(b)))
	copy(out[2:], b)
	return out
}

func lvCat(fields ...[]byte) []byte {
	var out []byte
	for _, f := range fields {
		out = append(out, lvEncode(f)...)
	}
	return out
}

func concat(parts ...[]byte) []byte {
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

func xor(a, b []byte) []byte {
	if len(a) != len(b) {
		panic("oquake: xor length mismatch")
	}
	out := make([]byte, len(a))
	for i := range a {
		out[i] = a[i] ^ b[i]
	}
	return out
}

func clone(b []byte) []byte {
	return append([]byte(nil), b...)
}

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
// This package is not audited. It is part of the default CPaceOQUAKE auth path.
package oquake

import (
	"crypto/mlkem"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"io"

	"github.com/polius/fsend/internal/mlbuaskem"
	"github.com/polius/fsend/internal/pqkdf"
)

const (
	// Nkey is the session-key size.
	Nkey = 32
	// Nkc is the confirmation-tag size.
	Nkc = 32
	// Nr is the size of the random Feistel seed.
	Nr = 64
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
	dk            *mlkem.DecapsulationKey1024
	pk            []byte
	rho           []byte
	s             []byte
	t             []byte
	publicContext []byte
	dst           []byte
}

// Destroy clears the secret fields. It is safe to call more than once.
func (s *State) Destroy() {
	if s == nil {
		return
	}
	clear(s.eprs)
	clear(s.s)
	s.dk = nil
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
	defer kp.Destroy()
	r := make([]byte, Nr)
	if _, err := io.ReadFull(rnd, r); err != nil {
		return nil, nil, err
	}
	defer clear(r)
	return initWith(dst, prs, publicContext, secretContext, r, kp)
}

func initWith(dst, prs, publicContext, secretContext, r []byte, kp *mlbuaskem.KeyPair) (*State, []byte, error) {
	if len(r) != Nr || kp == nil || len(kp.SK) != mlbuaskem.SeedSize || len(kp.Upk) != mlbuaskem.PublicKeySize {
		return nil, nil, ErrSize
	}
	eprs := effectivePRS(dst, prs, publicContext, secretContext)
	dk := kp.DecapsulationKey()
	if dk == nil {
		clear(eprs)
		return nil, nil, ErrSize
	}
	ut, rho, err := mlbuaskem.Split(kp.Upk)
	if err != nil {
		return nil, nil, err
	}
	tPad := pqkdf.Expand(pqkdf.Extract(eprs, pqkdf.Concat(dst, []byte("OQUAKE"), rho, r)), pqkdf.Concat(dst, []byte("T_pad")), mlbuaskem.SplitSize)
	t := xor(ut, tPad)
	sPad := pqkdf.Expand(pqkdf.Extract(eprs, pqkdf.Concat(dst, []byte("OQUAKE"), rho, t)), pqkdf.Concat(dst, []byte("s_pad")), Nr)
	s := xor(r, sPad)
	defer func() {
		clear(eprs)
		clear(tPad)
		clear(sPad)
	}()

	msg := pqkdf.Concat(s, t, rho)
	st := &State{
		eprs:          clone(eprs),
		dk:            dk,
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

// RespondWithEncaps is Respond with a caller-supplied encapsulation
// function. It is for known-answer tests; production callers use Respond.
func RespondWithEncaps(dst, prs, publicContext, secretContext, initMsg []byte, encaps EncapsFunc) (respMsg, key, th []byte, err error) {
	return respond(dst, prs, publicContext, secretContext, initMsg, encaps)
}

func respond(dst, prs, publicContext, secretContext, initMsg []byte, encaps EncapsFunc) (respMsg, key, th []byte, err error) {
	if len(initMsg) != InitMsgSize {
		return nil, nil, nil, ErrSize
	}
	s := initMsg[:Nr]
	t := initMsg[Nr : Nr+mlbuaskem.SplitSize]
	rho := initMsg[Nr+mlbuaskem.SplitSize:]

	eprs := effectivePRS(dst, prs, publicContext, secretContext)
	defer clear(eprs)
	sPad := pqkdf.Expand(pqkdf.Extract(eprs, pqkdf.Concat(dst, []byte("OQUAKE"), rho, t)), pqkdf.Concat(dst, []byte("s_pad")), Nr)
	defer clear(sPad)
	r := xor(s, sPad)
	defer clear(r)
	tPad := pqkdf.Expand(pqkdf.Extract(eprs, pqkdf.Concat(dst, []byte("OQUAKE"), rho, r)), pqkdf.Concat(dst, []byte("T_pad")), mlbuaskem.SplitSize)
	defer clear(tPad)
	ut := xor(t, tPad)
	defer clear(ut)
	pk, err := mlbuaskem.Combine(ut, rho)
	if err != nil {
		return nil, nil, nil, err
	}
	defer clear(pk)
	k, ct, err := encaps(pk)
	if err != nil {
		return nil, nil, nil, err
	}
	prk := pqkdf.Extract(eprs, pqkdf.Concat(dst, []byte("OQUAKE"), s, t, rho, pk, ct, k))
	defer clear(prk)
	h := pqkdf.Expand(prk, pqkdf.Concat(dst, []byte("confirm")), Nkc)
	defer clear(h)
	key = pqkdf.Expand(prk, pqkdf.Concat(dst, []byte("key")), Nkey)
	th = pqkdf.TH(dst, "OQUAKE", publicContext, s, t, rho, ct, h)
	return pqkdf.Concat(ct, h), key, th, nil
}

// Finish checks the responder message. On any failure it returns a
// fresh random key and ok=false. th is computed over the received
// message in either case. ok is the responder's internal msg4 decision
// bit; callers must never expose it to the peer or treat it as a
// password oracle.
func Finish(st *State, respMsg []byte) (key, th []byte, ok bool, err error) {
	if st == nil || st.dk == nil || len(respMsg) != RespMsgSize {
		return nil, nil, false, ErrSize
	}
	ct := respMsg[:mlbuaskem.CiphertextSize]
	h := respMsg[mlbuaskem.CiphertextSize:]
	th = pqkdf.TH(st.dst, "OQUAKE", st.publicContext, st.s, st.t, st.rho, ct, h)
	k, derr := st.dk.Decapsulate(ct)
	if derr != nil {
		key, err = randomKey()
		return key, th, false, err
	}
	defer clear(k)
	prk := pqkdf.Extract(st.eprs, pqkdf.Concat(st.dst, []byte("OQUAKE"), st.s, st.t, st.rho, st.pk, ct, k))
	defer clear(prk)
	hExpected := pqkdf.Expand(prk, pqkdf.Concat(st.dst, []byte("confirm")), Nkc)
	defer clear(hExpected)
	if subtle.ConstantTimeCompare(h, hExpected) != 1 {
		key, err = randomKey()
		return key, th, false, err
	}
	key = pqkdf.Expand(prk, pqkdf.Concat(st.dst, []byte("key")), Nkey)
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
	ikm := pqkdf.Concat(dst, []byte("OQUAKE-context"), pqkdf.LV(publicContext), pqkdf.LV(secretContext))
	prk := pqkdf.Extract(prs, ikm)
	return pqkdf.Expand(prk, pqkdf.Concat(dst, []byte("effective_PRS")), Nkey)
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

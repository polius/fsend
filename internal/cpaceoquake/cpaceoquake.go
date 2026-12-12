//go:build v5

// Package cpaceoquake implements the CPaceOQUAKE hybrid PAKE from
// draft-vos-cfrg-pqpake-04, Section 7, with CPace over X25519/SHA-512
// (Appendix B) as Stage 1 and OQUAKE over ML-BUA-sKEM-1024 as Stage 2.
//
// The receiver is the CPace initiator; the sender is the CPace
// responder. Stage 2 uses Stage 1's transcript hash as its public
// context and its ISK as its secret context. The final key is derived
// from OQUAKE's key, OQUAKE's transcript hash, and CPace's ISK; key1 is
// never confirmed or used alone.
//
// This package is not audited. It is behind the v5 build tag.
package cpaceoquake

import (
	"encoding/binary"
	"errors"
	"io"

	"github.com/polius/fsend/internal/oquake"
	"github.com/polius/fsend/internal/pake"
	"github.com/polius/fsend/internal/pqkdf"
)

const (
	// Nkey is the final session-key size.
	Nkey = 32
	// Msg1Size is lv_encode(Ya).
	Msg1Size = 2 + pake.ShareSize // 34
	// Msg2Size is lv_encode(Yb) || oquake_init.
	Msg2Size = 2 + pake.ShareSize + oquake.InitMsgSize // 1694
	// Msg3Size is the OQUAKE responder message.
	Msg3Size = oquake.RespMsgSize // 1600
)

// ErrSize reports a message of the wrong length.
var ErrSize = errors.New("cpaceoquake: wrong message size")

// State is one CPaceOQUAKE run. The client uses the state from Init
// with InitiatorFinish; the server uses the state from Respond with
// ResponderFinish.
type State struct {
	cp            *pake.State
	oq            *oquake.State
	prs           []byte
	publicContext []byte
	secretContext []byte
	dst           []byte
	ya            []byte
	key1          []byte
}

// Destroy clears the secret fields it owns. The CPace private scalar is
// held by crypto/ecdh and cannot be wiped through this API.
func (s *State) Destroy() {
	if s.oq != nil {
		s.oq.Destroy()
		s.oq = nil
	}
	clear(s.prs)
	clear(s.secretContext)
	clear(s.key1)
	s.cp = nil
}

// Init starts CPace on the client (receiver) side and returns msg1.
func Init(dst, prs, publicContext, secretContext []byte, rnd io.Reader) (*State, []byte, error) {
	if rnd == nil {
		return nil, nil, errors.New("cpaceoquake: nil randomness")
	}
	cp, err := pake.New(pake.Initiator, pake.Params{
		PRS:  prs,
		CI:   secretContext,
		SID:  publicContext,
		Rand: rnd,
	})
	if err != nil {
		return nil, nil, err
	}
	ya := cp.Share()
	st := &State{
		cp:            cp,
		prs:           clone(prs),
		publicContext: clone(publicContext),
		secretContext: clone(secretContext),
		dst:           clone(dst),
		ya:            clone(ya),
	}
	return st, pqkdf.LV(ya), nil
}

// Respond finishes CPace on the server (sender) side, starts OQUAKE,
// and returns msg2.
func Respond(dst, prs, publicContext, secretContext, msg1 []byte, rnd io.Reader) (*State, []byte, error) {
	if rnd == nil {
		return nil, nil, errors.New("cpaceoquake: nil randomness")
	}
	if len(msg1) != Msg1Size {
		return nil, nil, ErrSize
	}
	ya, rest, ok := lvDecode(msg1)
	if !ok || len(ya) != pake.ShareSize || len(rest) != 0 {
		return nil, nil, ErrSize
	}
	cp, err := pake.New(pake.Responder, pake.Params{
		PRS:  prs,
		CI:   secretContext,
		SID:  publicContext,
		Rand: rnd,
	})
	if err != nil {
		return nil, nil, err
	}
	yb := cp.Share()
	key1, err := cp.Finish(ya, nil)
	if err != nil {
		return nil, nil, err
	}
	th1 := pqkdf.TH(dst, "CPace", publicContext, ya, yb)
	oq, oqInit, err := oquake.Init(dst, prs, th1, key1, rnd)
	if err != nil {
		return nil, nil, err
	}
	st := &State{
		oq:            oq,
		prs:           clone(prs),
		publicContext: clone(publicContext),
		secretContext: clone(secretContext),
		dst:           clone(dst),
		key1:          clone(key1),
	}
	return st, pqkdf.Concat(pqkdf.LV(yb), oqInit), nil
}

// InitiatorFinish finishes CPace, responds to OQUAKE, and derives the
// client key. It returns msg3 for the server.
func InitiatorFinish(st *State, msg2 []byte) (key, msg3, th []byte, err error) {
	return initiatorFinish(st, msg2, oquake.Respond)
}

func initiatorFinish(st *State, msg2 []byte, respond oquakeRespondFunc) (key, msg3, th []byte, err error) {
	if st == nil || st.cp == nil || len(msg2) != Msg2Size {
		return nil, nil, nil, ErrSize
	}
	yb, rest, ok := lvDecode(msg2)
	if !ok || len(yb) != pake.ShareSize || len(rest) != oquake.InitMsgSize {
		return nil, nil, nil, ErrSize
	}
	key1, err := st.cp.Finish(yb, nil)
	if err != nil {
		return nil, nil, nil, err
	}
	th1 := pqkdf.TH(st.dst, "CPace", st.publicContext, st.ya, yb)
	msg3, key2, th, err := respond(st.dst, st.prs, th1, key1, rest)
	if err != nil {
		return nil, nil, nil, err
	}
	prk := pqkdf.Extract(key2, pqkdf.Concat(st.dst, []byte("CPaceOQUAKE"), th, key1))
	key = pqkdf.Expand(prk, pqkdf.Concat(st.dst, []byte("key")), Nkey)
	return key, msg3, th, nil
}

// ResponderFinish finishes OQUAKE and derives the server key. ok is false
// when the confirmation tag did not match; the key is then unrelated.
func ResponderFinish(st *State, msg3 []byte) (key, th []byte, ok bool, err error) {
	if st == nil || st.oq == nil || len(msg3) != Msg3Size {
		return nil, nil, false, ErrSize
	}
	key2, th, ok, err := oquake.Finish(st.oq, msg3)
	if err != nil {
		return nil, nil, false, err
	}
	prk := pqkdf.Extract(key2, pqkdf.Concat(st.dst, []byte("CPaceOQUAKE"), th, st.key1))
	key = pqkdf.Expand(prk, pqkdf.Concat(st.dst, []byte("key")), Nkey)
	return key, th, ok, nil
}

type oquakeRespondFunc func(dst, prs, publicContext, secretContext, initMsg []byte) (respMsg, key, th []byte, err error)

func lvDecode(b []byte) (val, rest []byte, ok bool) {
	if len(b) < 2 {
		return nil, nil, false
	}
	n := int(binary.BigEndian.Uint16(b[:2]))
	if len(b) < 2+n {
		return nil, nil, false
	}
	return b[2 : 2+n], b[2+n:], true
}

func clone(b []byte) []byte {
	return append([]byte(nil), b...)
}

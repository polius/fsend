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
// This package is not audited. It is part of the default CPaceOQUAKE auth path.
package cpaceoquake

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"

	"github.com/polius/fsend/internal/oquake"
	"github.com/polius/fsend/internal/pake"
	"github.com/polius/fsend/internal/pqkdf"
)

const (
	// Revision is the draft revision this package implements.
	Revision = "draft-vos-cfrg-pqpake-04"
	// Nkey is the final session-key size.
	Nkey = 32
	// ShareSize is the length of one CPace share.
	ShareSize = pake.ShareSize
	// Msg1Size is lv_encode(Ya).
	Msg1Size = 2 + ShareSize // 34
	// Msg2Size is lv_encode(Yb) || oquake_init.
	Msg2Size = 2 + ShareSize + oquake.InitMsgSize // 1694
	// Msg3Size is the OQUAKE responder message.
	Msg3Size = oquake.RespMsgSize // 1600
)

// dstTag is the CPaceOQUAKE domain-separation tag from the draft.
var dstTag = [32]byte{
	0x44, 0x3e, 0x30, 0x89, 0x98, 0x5f, 0x0f, 0x8d,
	0xdd, 0xfb, 0x20, 0xcc, 0x5e, 0x86, 0x18, 0xf4,
	0x47, 0xbd, 0xcf, 0xe6, 0xdd, 0x39, 0xab, 0xb2,
	0x39, 0x11, 0xcd, 0x78, 0x4c, 0x07, 0x51, 0x20,
}

// DST returns the 32-byte CPaceOQUAKE domain-separation tag. Init and
// Respond require it as their dst argument. The tag is copied so callers
// cannot modify the suite constant.
func DST() []byte { return bytes.Clone(dstTag[:]) }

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
	dst           []byte
	ya            []byte
	key1          []byte
}

// Destroy clears the secret fields it owns. The CPace private scalar is
// held by crypto/ecdh and cannot be wiped through this API.
func (s *State) Destroy() {
	if s == nil {
		return
	}
	if s.oq != nil {
		s.oq.Destroy()
		s.oq = nil
	}
	if s.cp != nil {
		s.cp.Destroy()
		s.cp = nil
	}
	clear(s.prs)
	clear(s.publicContext)
	clear(s.dst)
	clear(s.ya)
	clear(s.key1)
	s.prs, s.publicContext, s.dst, s.ya, s.key1 = nil, nil, nil, nil, nil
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
		dst:           clone(dst),
		ya:            clone(ya),
	}
	msg1, err := Msg1FromShare(ya)
	if err != nil {
		st.Destroy()
		return nil, nil, err
	}
	return st, msg1, nil
}

// Respond finishes CPace on the server (sender) side, starts OQUAKE,
// and returns msg2.
func Respond(dst, prs, publicContext, secretContext, msg1 []byte, rnd io.Reader) (*State, []byte, error) {
	if rnd == nil {
		return nil, nil, errors.New("cpaceoquake: nil randomness")
	}
	ya, err := Msg1Share(msg1)
	if err != nil {
		return nil, nil, err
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
	defer cp.Destroy()
	yb := cp.Share()
	key1, err := cp.Finish(ya, nil)
	if err != nil {
		return nil, nil, err
	}
	defer clear(key1)
	th1 := pqkdf.TH(dst, "CPace", publicContext, ya, yb)
	oq, oqInit, err := oquake.Init(dst, prs, th1, key1, rnd)
	if err != nil {
		return nil, nil, err
	}
	st := &State{
		oq:   oq,
		dst:  clone(dst),
		key1: clone(key1),
	}
	msg2, err := Msg2FromParts(yb, oqInit)
	if err != nil {
		st.Destroy()
		return nil, nil, err
	}
	return st, msg2, nil
}

// InitiatorFinish finishes CPace, responds to OQUAKE, and derives the
// client key. It returns msg3 for the server.
func InitiatorFinish(st *State, msg2 []byte) (key, msg3, th []byte, err error) {
	return initiatorFinish(st, msg2, oquake.Respond)
}

func initiatorFinish(st *State, msg2 []byte, respond oquakeRespondFunc) (key, msg3, th []byte, err error) {
	if st == nil || st.cp == nil {
		return nil, nil, nil, ErrSize
	}
	yb, oqInit, err := Msg2Parts(msg2)
	if err != nil {
		return nil, nil, nil, err
	}
	key1, err := st.cp.Finish(yb, nil)
	if err != nil {
		return nil, nil, nil, err
	}
	defer clear(key1)
	th1 := pqkdf.TH(st.dst, "CPace", st.publicContext, st.ya, yb)
	msg3, key2, th, err := respond(st.dst, st.prs, th1, key1, oqInit)
	if err != nil {
		return nil, nil, nil, err
	}
	defer clear(key2)
	prk := pqkdf.Extract(key2, pqkdf.Concat(st.dst, []byte("CPaceOQUAKE"), th, key1))
	defer clear(prk)
	key = pqkdf.Expand(prk, pqkdf.Concat(st.dst, []byte("key")), Nkey)
	return key, msg3, th, nil
}

// ResponderFinish finishes OQUAKE and derives the server key. ok is false
// when the confirmation tag did not match; key is nil in that case so a
// caller cannot accidentally use an unconfirmed key.
func ResponderFinish(st *State, msg3 []byte) (key, th []byte, ok bool, err error) {
	if st == nil || st.oq == nil || len(msg3) != Msg3Size {
		return nil, nil, false, ErrSize
	}
	key2, th, ok, err := oquake.Finish(st.oq, msg3)
	if err != nil {
		return nil, nil, false, err
	}
	defer clear(key2)
	if !ok {
		return nil, th, false, nil
	}
	prk := pqkdf.Extract(key2, pqkdf.Concat(st.dst, []byte("CPaceOQUAKE"), th, st.key1))
	defer clear(prk)
	key = pqkdf.Expand(prk, pqkdf.Concat(st.dst, []byte("key")), Nkey)
	return key, th, true, nil
}

type oquakeRespondFunc func(dst, prs, publicContext, secretContext, initMsg []byte) (respMsg, key, th []byte, err error)

// Msg1FromShare builds a draft msg1 from a CPace share.
func Msg1FromShare(share []byte) ([]byte, error) {
	if len(share) != ShareSize {
		return nil, ErrSize
	}
	return pqkdf.LV(share), nil
}

// Msg1Share returns the CPace share from a draft msg1.
func Msg1Share(msg1 []byte) ([]byte, error) {
	if len(msg1) != Msg1Size {
		return nil, ErrSize
	}
	share, rest, ok := lvDecode(msg1)
	if !ok || len(share) != ShareSize || len(rest) != 0 {
		return nil, ErrSize
	}
	return share, nil
}

// Msg2FromParts builds a draft msg2 from a CPace share and an OQUAKE
// init message.
func Msg2FromParts(share, oquakeInit []byte) ([]byte, error) {
	if len(share) != ShareSize || len(oquakeInit) != oquake.InitMsgSize {
		return nil, ErrSize
	}
	out := make([]byte, 0, Msg2Size)
	out = append(out, pqkdf.LV(share)...)
	out = append(out, oquakeInit...)
	return out, nil
}

// Msg2Parts splits a draft msg2 into the CPace share and the OQUAKE
// init message.
func Msg2Parts(msg2 []byte) ([]byte, []byte, error) {
	if len(msg2) != Msg2Size {
		return nil, nil, ErrSize
	}
	share, rest, ok := lvDecode(msg2)
	if !ok || len(share) != ShareSize || len(rest) != oquake.InitMsgSize {
		return nil, nil, ErrSize
	}
	return share, rest, nil
}

// EncodePublicContext is Appendix C.1: four-byte big-endian lengths
// around sid, the CPace initiator, and the CPace responder. fsend passes
// the TLS exporter as sid, the receiver as initiator, and the sender as
// responder. Each field must be at most 2^32-1 bytes.
func EncodePublicContext(sid, initiator, responder []byte) []byte {
	out := make([]byte, 0, 12+len(sid)+len(initiator)+len(responder))
	for _, b := range [][]byte{sid, initiator, responder} {
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], uint32(len(b))) //nolint:gosec // small identifiers and a 32-byte exporter
		out = append(out, hdr[:]...)
		out = append(out, b...)
	}
	return out
}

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

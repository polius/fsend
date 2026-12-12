//go:build v5

// Package pqkdf implements the KDF and transcript-hash primitives shared
// by the v5 PAKEs: HKDF-SHA-256 with the draft's lv_encode framing and
// TH construction.
//
// Every length in these protocols is a public constant, so the HKDF
// calls can only fail on a programming error; they panic rather than
// return an error that no caller can act on.
package pqkdf

import (
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/binary"
)

// Extract is HKDF-Extract with SHA-256. salt may be empty; ikm is the
// input keying material.
func Extract(salt, ikm []byte) []byte {
	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		panic("pqkdf: extract: " + err.Error())
	}
	return prk
}

// Expand is HKDF-Expand with SHA-256.
func Expand(prk, info []byte, n int) []byte {
	out, err := hkdf.Expand(sha256.New, prk, string(info), n)
	if err != nil {
		panic("pqkdf: expand: " + err.Error())
	}
	return out
}

// ExtractExpand is Extract followed by Expand.
func ExtractExpand(salt, ikm, info []byte, n int) []byte {
	return Expand(Extract(salt, ikm), info, n)
}

// LV encodes b with a two-byte big-endian length prefix.
func LV(b []byte) []byte {
	if len(b) > 0xffff {
		panic("pqkdf: field too long")
	}
	out := make([]byte, 2+len(b))
	binary.BigEndian.PutUint16(out, uint16(len(b)))
	copy(out[2:], b)
	return out
}

// LVCat concatenates lv_encode(f) for every field.
func LVCat(fields ...[]byte) []byte {
	var out []byte
	for _, f := range fields {
		out = append(out, LV(f)...)
	}
	return out
}

// Concat concatenates parts without framing.
func Concat(parts ...[]byte) []byte {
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

// TH is the draft's transcript hash:
//
//	Extract(DST || "TH-" || label, lv_encode(f1) || ... || lv_encode(fn))
func TH(dst []byte, label string, fields ...[]byte) []byte {
	salt := Concat(dst, []byte("TH-"), []byte(label))
	return Extract(salt, LVCat(fields...))
}

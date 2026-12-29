// Package resume derives the post-PAKE pairing key used to re-pair a
// dropped transfer. Both CLI and browser clients use the same derivation.
package resume

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"

	"github.com/polius/fsend/internal/code"
)

// Key names one pairing: rendezvous drives server discovery, secret is the
// PAKE secret. A fresh transfer uses the code for both.
type Key struct {
	Rendezvous string
	Secret     string
}

// CodeKey is the initial key for a share code.
func CodeKey(c string) Key { return Key{Rendezvous: c, Secret: c} }

// FromBinding derives the resume key from the PAKE session binding. Only
// the two original peers know the binding, so a code read over a shoulder
// cannot take over a dropped transfer.
func FromBinding(binding []byte) Key {
	mac := func(label string) []byte {
		h := hmac.New(sha256.New, binding)
		h.Write([]byte(label))
		return h.Sum(nil)
	}
	r := mac("fsend-resume-rendezvous-v1")
	letters := make([]byte, code.Length)
	for i := range letters {
		letters[i] = code.Alphabet[int(r[i])%len(code.Alphabet)]
	}
	l := string(letters)
	return Key{
		Rendezvous: l[:3] + "-" + l[3:7] + "-" + l[7:],
		Secret:     hex.EncodeToString(mac("fsend-resume-pake-v1")),
	}
}

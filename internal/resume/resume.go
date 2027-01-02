// Package resume derives the post-PAKE pairing key used to re-pair a
// dropped transfer. CLI and headless clients share the same derivation.
package resume

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"sync"

	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/protocol"
)

// Key names one pairing. A fresh transfer carries its canonical share code
// (16 or 32 Crockford characters); a resume carries the 16-character
// rendezvous and the 32-byte (64 lowercase hex) secret derived from the
// PAKE session binding.
type Key struct {
	Code       string `json:"code,omitempty"`
	Rendezvous string `json:"rendezvous,omitempty"`
	Secret     string `json:"secret,omitempty"`
}

// CodeKey is the initial key for a share code.
func CodeKey(c string) Key {
	canonical, ok := code.Normalize(c)
	if !ok {
		return Key{}
	}
	return Key{Code: canonical}
}

// IsResume reports whether k is a resume key rather than a fresh code.
func (k Key) IsResume() bool { return k.Code == "" }

// FromBinding derives the resume key from the PAKE session binding. Only
// the two original peers know the binding, so a code read over a shoulder
// cannot take over a dropped transfer.
func FromBinding(binding []byte) Key {
	mac := func(label string) []byte {
		h := hmac.New(sha256.New, binding)
		h.Write([]byte(label))
		return h.Sum(nil)
	}
	raw := mac("fsend-resume-rendezvous-v3")
	rendezvous := make([]byte, 16)
	for i := range rendezvous {
		rendezvous[i] = code.Alphabet[int(raw[i])%len(code.Alphabet)]
	}
	return Key{
		Rendezvous: string(rendezvous),
		Secret:     hex.EncodeToString(mac("fsend-resume-secret-v3")),
	}
}

// SecretBytes returns the raw 32-byte resume secret. It returns nil for
// fresh codes and malformed resume keys.
func (k Key) SecretBytes() []byte {
	if k.Code != "" || len(k.Secret) != 64 {
		return nil
	}
	b, err := hex.DecodeString(k.Secret)
	if err != nil || len(b) != 32 {
		return nil
	}
	return b
}

// PAKEBytes returns the CPace secret: the full canonical code for a fresh
// pairing, or the raw 32-byte secret for a resume.
func (k Key) PAKEBytes() []byte {
	if k.Code != "" {
		return []byte(k.Code)
	}
	return k.SecretBytes()
}

// PAKEString is PAKEBytes as the string interface quicconn uses.
func (k Key) PAKEString() string { return string(k.PAKEBytes()) }

var (
	cacheMu sync.Mutex
	cache   = map[string]*code.Identity{}
)

const cacheMax = 8

func (k Key) cacheKey() string { return k.Code + "|" + k.Rendezvous + "|" + k.Secret }

// Identity returns the code-derived or resume-derived ML-DSA-87 identity.
func (k Key) Identity() (*code.Identity, error) {
	if k.Code != "" {
		return code.Derive(k.Code)
	}
	if len(k.Rendezvous) != code.Length16 || k.SecretBytes() == nil {
		return nil, code.ErrInvalid
	}
	key := k.cacheKey()
	cacheMu.Lock()
	if id, ok := cache[key]; ok {
		cacheMu.Unlock()
		return id, nil
	}
	cacheMu.Unlock()

	label, err := protocol.LP([]byte("fsend-resume-master-v1"))
	if err != nil {
		return nil, err
	}
	rendezvous, err := protocol.LP([]byte(k.Rendezvous))
	if err != nil {
		return nil, err
	}
	secret, err := protocol.LP(k.SecretBytes())
	if err != nil {
		return nil, err
	}
	input := make([]byte, 0, len(label)+len(rendezvous)+len(secret))
	input = append(input, label...)
	input = append(input, rendezvous...)
	input = append(input, secret...)
	master := code.Argon2Master(input)
	id := code.IdentityFromMaster(master, "fsend-resume-sign-v1")

	cacheMu.Lock()
	if len(cache) >= cacheMax {
		clear(cache)
	}
	cache[key] = id
	cacheMu.Unlock()
	return id, nil
}

// Master returns the Argon2id master used for LAN discovery (and signing
// identity derivation). Invalid keys return nil.
func (k Key) Master() []byte {
	id, err := k.Identity()
	if err != nil {
		return nil
	}
	return id.Master
}

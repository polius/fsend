package code

import (
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/hex"
	"runtime/debug"
	"sync"

	"golang.org/x/crypto/argon2"
)

// Key derivation parameters are protocol-wide fixed: both peers and every
// resume derivation must agree exactly. No device tuning or fallback.
const (
	argonMemKiB = 32 * 1024
	argonPasses = 3
	argonLanes  = 4
	argonKeyLen = 32
)

var (
	masterSalt = sha256.Sum256([]byte("fsend-master-salt-v1"))
	kdfSalt    = sha256.Sum256([]byte("fsend-kdf-salt-v1"))
)

// Argon2Master runs the pinned Argon2id master derivation over input using
// the fixed master salt. Share codes use the canonical code bytes as input;
// resumes use the canonical resume input.
func Argon2Master(input []byte) []byte {
	out := argon2.IDKey(input, masterSalt[:16], argonPasses, argonMemKiB, argonLanes, argonKeyLen)
	// Return the Argon2 working pages promptly after the one-time derivation.
	debug.FreeOSMemory()
	return out
}

// HKDF derives n bytes from master with the pinned KDF salt and info label.
func HKDF(master []byte, info string, n int) []byte {
	out, err := hkdf.Key(sha256.New, master, kdfSalt[:], info, n)
	if err != nil {
		panic("code: hkdf: " + err.Error()) // only possible for an invalid length
	}
	return out
}

// Identity is the code-derived signing identity. Slot is the lowercase-hex
// Ed25519 public key used as the server lookup key.
type Identity struct {
	Master   []byte
	SignSeed []byte
	Private  ed25519.PrivateKey
	Public   ed25519.PublicKey
	Slot     string
}

// IdentityFromMaster derives an Ed25519 identity from a master key and
// domain-separating HKDF info label.
func IdentityFromMaster(master []byte, signInfo string) *Identity {
	m := append([]byte(nil), master...)
	seed := HKDF(m, signInfo, ed25519.SeedSize)
	priv := ed25519.NewKeyFromSeed(seed)
	pub := append(ed25519.PublicKey(nil), priv.Public().(ed25519.PublicKey)...)
	return &Identity{
		Master:   m,
		SignSeed: seed,
		Private:  priv,
		Public:   pub,
		Slot:     hex.EncodeToString(pub),
	}
}

type cacheKey string

var (
	identityMu    sync.Mutex
	identityCache = map[cacheKey]*Identity{}
)

// identityCacheMax bounds memoized derivations; a process handles a handful
// of codes (fresh plus resume) at a time.
const identityCacheMax = 8

// Derive returns the cached identity for a code. Argon2id costs ~12 ms on a
// fast machine, so the sender's repeated waits and the receiver's retries
// share one derivation.
func Derive(c string) (*Identity, error) {
	canonical, ok := Normalize(c)
	if !ok {
		return nil, ErrInvalid
	}
	key := cacheKey(canonical)
	identityMu.Lock()
	if id, ok := identityCache[key]; ok {
		identityMu.Unlock()
		return id, nil
	}
	identityMu.Unlock()

	master := Argon2Master([]byte(canonical))
	id := IdentityFromMaster(master, "fsend-sign-v1")

	identityMu.Lock()
	if len(identityCache) >= identityCacheMax {
		clear(identityCache)
	}
	identityCache[key] = id
	identityMu.Unlock()
	return id, nil
}

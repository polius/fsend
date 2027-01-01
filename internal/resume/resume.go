// Package resume derives the post-PAKE pairing key used to re-pair a
// dropped transfer. CLI and headless clients share the same derivation.
package resume

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strconv"

	"github.com/polius/fsend/internal/code"
)

// Key names one pairing: Rendezvous is the 4-letter room used for server
// discovery; the mDNS name/port derive from both Rendezvous and Secret.
// A fresh transfer uses the code's room and its six-letter secret.
type Key struct {
	Rendezvous string
	Secret     string
}

// CodeKey is the initial key for a share code: the first four letters are
// the rendezvous room, the remaining six are the PAKE secret.
func CodeKey(c string) Key {
	room, secret, err := code.Split(c)
	if err != nil {
		// Callers validate the code before pairing; keep invalid input from
		// silently turning into a valid-looking room.
		return Key{Rendezvous: "", Secret: ""}
	}
	return Key{Rendezvous: room, Secret: secret}
}

// FromBinding derives the resume key from the PAKE session binding. Only
// the two original peers know the binding, so a code read over a shoulder
// cannot take over a dropped transfer. The resume rendezvous is a derived
// 4-letter room; its PAKE secret is full-strength (256 bits), so room
// collisions are harmless and are resolved by candidate trials like any
// other room.
func FromBinding(binding []byte) Key {
	mac := func(label string) []byte {
		h := hmac.New(sha256.New, binding)
		h.Write([]byte(label))
		return h.Sum(nil)
	}
	r := mac("fsend-resume-room-v2")
	letters := make([]byte, code.RoomLength)
	// Rejection sampling keeps the 23-letter mapping uniform. Each
	// extension uses a fresh counter so a pathological block cannot loop
	// on the same bytes forever.
	ri := 0
	round := 0
	for i := range letters {
		for {
			if ri >= len(r) {
				round++
				r = mac("fsend-resume-room-v2-more-" + strconv.Itoa(round))
				ri = 0
			}
			b := int(r[ri])
			ri++
			if b < 253 { // 253 = 11*23, drop the biased tail
				letters[i] = code.Alphabet[b%len(code.Alphabet)]
				break
			}
		}
	}
	return Key{
		Rendezvous: string(letters),
		Secret:     hex.EncodeToString(mac("fsend-resume-pake-v2")),
	}
}

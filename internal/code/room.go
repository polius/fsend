package code

import (
	"errors"
	"regexp"
	"strings"
)

// The share code is split into two independent parts:
//
//   - Room: the first 4 letters. It is the rendezvous key sent to the
//     pairing server (mDNS uses a separate memory-hard full-code name, so
//     the room is not broadcast). 23^4 = 279,841 rooms (~18.1 bits).
//   - Secret: the remaining 6 letters. It is the PAKE secret and never
//     leaves the two devices. 23^6 = 148,035,889 secrets (~27.1 bits).
//
// The split removes the server-side offline verifier for the full code:
// the server learns only the room, which has no PAKE value on its own,
// and collisions in a room are resolved by trying candidates with the
// secret.
const (
	// RoomLength is the number of letters in a room key.
	RoomLength = 4
	// SecretLength is the number of letters in the PAKE secret.
	SecretLength = Length - RoomLength
	// RoomCount is the number of possible rooms (23^4).
	RoomCount = 279841
)

// roomPattern matches a canonical room key: 4 lowercase letters from Alphabet.
var roomPattern = regexp.MustCompile(`^[a-hjkmnp-z]{4}$`)

// ErrInvalidRoom is returned when a string is not a valid room key.
var ErrInvalidRoom = errors.New("invalid room format")

// ValidateRoom returns nil if s is a syntactically valid 4-letter room key,
// ErrInvalidRoom otherwise.
func ValidateRoom(s string) error {
	if !roomPattern.MatchString(s) {
		return ErrInvalidRoom
	}
	return nil
}

// IsRoom reports whether s looks like a canonical room key.
func IsRoom(s string) bool { return roomPattern.MatchString(s) }

// Split returns the room and PAKE secret of a canonical code. The secret is
// the six letters after the room, without hyphens.
func Split(c string) (room, secret string, err error) {
	if err := Validate(c); err != nil {
		return "", "", err
	}
	letters := strings.ReplaceAll(c, "-", "")
	return letters[:RoomLength], letters[RoomLength:], nil
}

// RoomOf returns the 4-letter room of a canonical code.
func RoomOf(c string) (string, error) {
	room, _, err := Split(c)
	return room, err
}

// SecretOf returns the 6-letter PAKE secret of a canonical code.
func SecretOf(c string) (string, error) {
	_, secret, err := Split(c)
	return secret, err
}

// RoomKey maps a 4-letter room to its dense index in [0, RoomCount).
// Encoding the key as a uint32 keeps the server's room map small and
// lets sharding hash an integer instead of a string.
func RoomKey(room string) (uint32, error) {
	if err := ValidateRoom(room); err != nil {
		return 0, err
	}
	var key uint32
	for i := 0; i < len(room); i++ {
		key = key*uint32(len(Alphabet)) + uint32(letterIndex(room[i])) //nolint:gosec // G115: letterIndex is 0..22, validated by ValidateRoom
	}
	return key, nil
}

// RoomLetters is the inverse of RoomKey.
func RoomLetters(key uint32) (string, error) {
	if key >= RoomCount {
		return "", ErrInvalidRoom
	}
	var b [RoomLength]byte
	k := key
	for i := RoomLength - 1; i >= 0; i-- {
		b[i] = Alphabet[k%uint32(len(Alphabet))]
		k /= uint32(len(Alphabet))
	}
	return string(b[:]), nil
}

// letterIndex returns the position of c in Alphabet. Callers validate the
// room first, so every byte is in the alphabet.
func letterIndex(c byte) int {
	return strings.IndexByte(Alphabet, c)
}

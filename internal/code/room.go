package code

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
)

// The share code is split into two independent parts:
//
//   - Room: the first 4 letters. The client sends the server an opaque
//     room ID derived from these letters (see RoomID), never the literal
//     room; mDNS uses a separate opaque room-derived name (also without
//     the secret), so neither the literal room nor a verifier for the
//     secret is broadcast. 23^4 = 279,841 rooms (~18.1 bits).
//   - Secret: the remaining 6 letters. It is the PAKE secret and never
//     leaves the two devices. 23^6 = 148,035,889 secrets (~27.1 bits).
//
// The split removes the offline verifier for the full code: the server and
// LAN observers learn only room-derived mailbox identifiers, which have no
// PAKE value on their own, and collisions in a room are resolved by trying
// candidates with the secret. Both room identifiers are log/prefix hygiene,
// not secrecy: their 18-bit preimage space is trivially enumerable.
const (
	// RoomLength is the number of letters in a room key.
	RoomLength = 4
	// SecretLength is the number of letters in the PAKE secret.
	SecretLength = Length - RoomLength
	// RoomCount is the number of possible rooms (23^4).
	RoomCount = 279841
	// RoomIDBytes is the truncated SHA-256 room ID length in bytes.
	RoomIDBytes = 16
	// RoomIDLength is the lowercase-hex room ID length.
	RoomIDLength = RoomIDBytes * 2
	roomIDDomain = "fsend-room-id"
)

// roomPattern matches a canonical room key: 4 lowercase letters from Alphabet.
var roomPattern = regexp.MustCompile(`^[a-hjkmnp-z]{4}$`)

// ErrInvalidRoom is returned when a string is not a valid room key.
var ErrInvalidRoom = errors.New("invalid room format")

// ErrInvalidRoomID is returned when a string is not a valid opaque room ID.
var ErrInvalidRoomID = errors.New("invalid room id format")

var roomIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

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

// RoomID maps a 4-letter room to the opaque identifier sent to the pairing
// server: the first 16 bytes of SHA-256("fsend-room-id" + room), lowercase
// hex. It keeps the literal code prefix out of signaling payloads and proxy
// logs. It is NOT secrecy: the room has only 18 bits, so the server (or an
// enumerator) can precompute every room ID cheaply. The domain label names
// this hash algorithm, not the wire protocol version; only change it if the
// room-ID derivation itself changes.
func RoomID(room string) (string, error) {
	if err := ValidateRoom(room); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(roomIDDomain + room))
	return hex.EncodeToString(sum[:RoomIDBytes]), nil
}

// ValidateRoomID returns nil if id is a canonical opaque room ID.
func ValidateRoomID(id string) error {
	if !roomIDPattern.MatchString(id) {
		return ErrInvalidRoomID
	}
	return nil
}

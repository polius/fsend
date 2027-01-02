// Package code implements fsend's 16/32-character Crockford Base32 share
// codes and their code-derived ML-DSA-87 identity.
package code

import (
	"crypto/rand"
	"errors"
	"strings"
)

// Alphabet is Crockford Base32: 32 symbols, five bits each, with I, L, O
// and U omitted to avoid transcription confusions.
const Alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

const (
	// DefaultLength is the default share-code length in characters (80 bits).
	DefaultLength = 16
	// Length16 is the default code length (80 bits).
	Length16 = 16
	// Length32 is the optional long code length (160 bits).
	Length32 = 32
)

var (
	// ErrInvalid is returned when a string is not a valid v5 share code.
	ErrInvalid = errors.New("invalid code format")
	// ErrInvalidLength is returned when a requested generation length is unsupported.
	ErrInvalidLength = errors.New("invalid code length")
)

// ValidLength reports whether n is a supported code length.
func ValidLength(n int) bool { return n == Length16 || n == Length32 }

// Generate returns a fresh random code of length (16 or 32) in canonical
// form: uppercase, no hyphens. Each 5-bit group of crypto/rand bytes maps to
// one alphabet symbol, so the distribution is uniform without modulo bias.
func Generate(length int) (string, error) {
	if !ValidLength(length) {
		return "", ErrInvalidLength
	}
	nbytes := length * 5 / 8
	raw := make([]byte, nbytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	out := make([]byte, length)
	for i := range length {
		bit := i * 5
		byteIdx := bit / 8
		shift := bit % 8
		v := uint16(raw[byteIdx]) << 8
		if byteIdx+1 < len(raw) {
			v |= uint16(raw[byteIdx+1])
		}
		idx := (v >> (11 - shift)) & 0x1f
		out[i] = Alphabet[idx]
	}
	return string(out), nil
}

// Normalize parses user input into the canonical uppercase, no-hyphen form.
// Leading/trailing whitespace is trimmed; ASCII spaces and hyphens are
// removed; letters are uppercased. Any other character is rejected. Only
// exact 16- or 32-character results are accepted.
func Normalize(s string) (string, bool) {
	s = strings.TrimSpace(s)
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '-' || c == ' ':
			continue
		case c >= 'a' && c <= 'z':
			c -= 'a' - 'A'
		}
		if !isAlphabet(c) {
			return "", false
		}
		b.WriteByte(c)
	}
	canonical := b.String()
	if !ValidLength(len(canonical)) {
		return "", false
	}
	return canonical, true
}

func isAlphabet(c byte) bool {
	for i := 0; i < len(Alphabet); i++ {
		if Alphabet[i] == c {
			return true
		}
	}
	return false
}

// Validate returns nil when s normalizes to a valid 16- or 32-character code.
func Validate(s string) error {
	if _, ok := Normalize(s); !ok {
		return ErrInvalid
	}
	return nil
}

// IsCode reports whether s is exactly a canonical or 4-character-grouped
// display code (case-insensitive). It is strict enough for CLI dispatch:
// paths and phrases never match.
func IsCode(s string) bool {
	canonical, ok := Normalize(s)
	if !ok {
		return false
	}
	if s == canonical {
		return true
	}
	return strings.EqualFold(s, Format(canonical))
}

// Format renders canonical code with hyphens every four characters:
// XXXX-XXXX-XXXX-XXXX or XXXX-XXXX-XXXX-XXXX-XXXX-XXXX-XXXX-XXXX.
func Format(c string) string {
	canonical, ok := Normalize(c)
	if !ok {
		canonical = c
	}
	if len(canonical) == 0 || len(canonical)%4 != 0 {
		return canonical
	}
	var b strings.Builder
	b.Grow(len(canonical) + len(canonical)/4 - 1)
	for i := 0; i < len(canonical); i += 4 {
		if i > 0 {
			b.WriteByte('-')
		}
		b.WriteString(canonical[i : i+4])
	}
	return b.String()
}

// LooksLikeCode reports whether s has a code-like hyphenated shape close
// enough to a 16- or 32-character code that a mistyped code is a plausible
// explanation. It only drives a hint, never parsing.
func LooksLikeCode(s string) bool {
	parts := strings.Split(s, "-")
	if len(parts) < 2 {
		return false
	}
	n := 0
	for _, p := range parts {
		if p == "" {
			return false
		}
		for i := 0; i < len(p); i++ {
			c := p[i]
			if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
				return false
			}
			n++
		}
	}
	return n >= 10 && n <= 34
}

// IsOldCode reports whether s has the pre-v5 10-letter shape
// (xxx-xxxx-xxx, including uppercase/spaced variants). It exists only so the
// CLI can reject old codes with E004 instead of treating them as paths.
func IsOldCode(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	parts := strings.FieldsFunc(s, func(r rune) bool { return r == '-' || r == ' ' })
	var letters string
	switch {
	case len(parts) == 1 && len(parts[0]) == 10:
		letters = parts[0]
	case len(parts) == 3 && len(parts[0]) == 3 && len(parts[1]) == 4 && len(parts[2]) == 3:
		letters = parts[0] + parts[1] + parts[2]
	default:
		return false
	}
	for i := 0; i < len(letters); i++ {
		c := letters[i]
		if c < 'a' || c > 'z' || c == 'i' || c == 'l' || c == 'o' {
			return false
		}
	}
	return true
}

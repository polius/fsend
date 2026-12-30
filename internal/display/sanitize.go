// Package display sanitizes peer-supplied text before it reaches a terminal,
// log, or host UI.
package display

import (
	"math"
	"unicode"
)

// Sanitize strips control characters, Unicode format and bidirectional
// overlap characters from s and caps it at maxLen runes. Over-long strings
// keep their tail (including any file extension) and get a visible ellipsis.
func Sanitize(s string, maxLen int) string {
	return sanitizeRunes(s, maxLen, false)
}

// SanitizeText is the TTY-mode filter for peer-supplied multi-line text: the
// same strip as Sanitize but keeps newlines and tabs readable.
func SanitizeText(s string) string {
	return sanitizeRunes(s, math.MaxInt, true)
}

func sanitizeRunes(s string, maxLen int, keepWhitespace bool) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if keepWhitespace && (r == '\n' || r == '\t') {
			out = append(out, r)
			continue
		}
		if IsUnsafeRune(r) {
			continue
		}
		out = append(out, r)
	}
	if len(out) <= maxLen {
		return string(out)
	}
	if maxLen <= 0 {
		return ""
	}
	if maxLen < 4 {
		return string(out[:maxLen])
	}
	// Truncate in the middle with a visible ellipsis: this name is what the
	// user consents to, so a cut must not masquerade as complete, and
	// keeping the tail leaves the real extension in view.
	tail := 16
	if maxLen-tail-1 < 1 {
		tail = maxLen / 2
	}
	return string(out[:maxLen-tail-1]) + "…" + string(out[len(out)-tail:])
}

// IsUnsafeRune reports a control or spoofing character that must never reach
// a terminal: C0, DEL, C1 controls (some terminals interpret U+0080–U+009F
// as 8-bit CSI/OSC), line/paragraph separators, bidi controls, and Unicode
// format characters.
func IsUnsafeRune(r rune) bool {
	switch {
	case r < 0x20, r == 0x7F, unicode.IsControl(r),
		r == 0x2028, r == 0x2029, IsBidi(r), unicode.Is(unicode.Cf, r):
		return true
	}
	return false
}

// IsBidi reports whether r is one of the bidirectional formatting codepoints
// that can be abused to spoof display order.
func IsBidi(r rune) bool {
	switch {
	case r >= 0x202A && r <= 0x202E: // LRE, RLE, PDF, LRO, RLO
		return true
	case r >= 0x2066 && r <= 0x2069: // LRI, RLI, FSI, PDI
		return true
	case r == 0x200E || r == 0x200F: // LRM, RLM
		return true
	}
	return false
}

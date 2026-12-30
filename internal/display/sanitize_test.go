package display

import (
	"strings"
	"testing"
)

func TestSanitizeStripsControlsAndBidi(t *testing.T) {
	in := "ok\u009b31m\u202ered\u200b\u0007\nnext\u2028line"
	got := Sanitize(in, 128)
	for _, bad := range []string{"\u009b", "\u202e", "\u200b", "\u0007", "\n", "\u2028"} {
		if strings.Contains(got, bad) {
			t.Errorf("Sanitize kept %q in %q", bad, got)
		}
	}
	if !strings.Contains(got, "31mred") || !strings.Contains(got, "next") {
		t.Errorf("Sanitize lost text: %q", got)
	}
}

func TestSanitizeTruncatesMiddle(t *testing.T) {
	long := strings.Repeat("a", 150) + ".tar.gz"
	got := Sanitize(long, 128)
	if n := len([]rune(got)); n != 128 {
		t.Errorf("truncated length = %d runes, want 128", n)
	}
	if !strings.Contains(got, "…") || !strings.HasSuffix(got, ".tar.gz") {
		t.Errorf("truncation must mark the cut and keep the extension: %q", got)
	}
}

func TestIsBidi(t *testing.T) {
	for _, r := range []rune{0x202A, 0x202B, 0x202C, 0x202D, 0x202E, 0x2066, 0x2067, 0x2068, 0x2069, 0x200E, 0x200F} {
		if !IsBidi(r) {
			t.Errorf("IsBidi(%U) = false, want true", r)
		}
	}
	for _, r := range []rune{'a', '0', ' ', 0x4E2D, 0x1F600} {
		if IsBidi(r) {
			t.Errorf("IsBidi(%U) = true, want false", r)
		}
	}
}

func TestSanitizeTextKeepsWhitespace(t *testing.T) {
	got := SanitizeText("a\nb\tc\x1b[31m\u202ed")
	if got != "a\nb\tc[31md" {
		t.Errorf("SanitizeText = %q", got)
	}
}

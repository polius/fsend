package code

import (
	"strings"
	"testing"
)

func TestGenerate_FormatAndAlphabet(t *testing.T) {
	for _, length := range []int{Length16, Length32} {
		for range 100 {
			c, err := Generate(length)
			if err != nil {
				t.Fatalf("Generate(%d): %v", length, err)
			}
			if len(c) != length {
				t.Fatalf("Generate(%d) length = %d, code %q", length, len(c), c)
			}
			if err := Validate(c); err != nil {
				t.Fatalf("Generate produced invalid code %q: %v", c, err)
			}
			for _, r := range c {
				if !strings.ContainsRune(Alphabet, r) {
					t.Fatalf("code %q contains forbidden rune %q", c, r)
				}
			}
			display := Format(c)
			if strings.ContainsAny(display, "ILOU") || (strings.Contains(c, "ILOU")) {
				t.Fatalf("code %q contains a Crockford-ambiguous letter", c)
			}
		}
	}
	if _, err := Generate(10); err != ErrInvalidLength {
		t.Fatalf("Generate(10) error = %v, want ErrInvalidLength", err)
	}
}

func TestGenerate_Uniqueness(t *testing.T) {
	seen := make(map[string]bool)
	for range 100 {
		c, err := Generate(Length16)
		if err != nil {
			t.Fatal(err)
		}
		if seen[c] {
			t.Fatalf("duplicate code generated: %q", c)
		}
		seen[c] = true
	}
}

func TestFormat(t *testing.T) {
	cases := map[string]string{
		"7K3M9Q2X4V8BR5TZ":                 "7K3M-9Q2X-4V8B-R5TZ",
		"7k3m9q2x4v8br5tz":                 "7K3M-9Q2X-4V8B-R5TZ",
		"7K3M9Q2X4V8BR5TZ2W6Y8C4FG3H5J7N9": "7K3M-9Q2X-4V8B-R5TZ-2W6Y-8C4F-G3H5-J7N9",
	}
	for in, want := range cases {
		if got := Format(in); got != want {
			t.Errorf("Format(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestValidate_RejectsOldAndInvalid(t *testing.T) {
	valid := []string{
		"7K3M9Q2X4V8BR5TZ",
		"7k3m-9q2x-4v8b-r5tz",
		"7K3M 9Q2X 4V8B R5TZ",
		"7K3M9Q2X4V8BR5TZ2W6Y8C4FG3H5J7N9",
		"7K3M-9Q2X-4V8B-R5TZ-2W6Y-8C4F-G3H5-J7N9",
	}
	for _, c := range valid {
		if err := Validate(c); err != nil {
			t.Errorf("Validate(%q) = %v, want nil", c, err)
		}
	}
	invalid := []string{
		"abc-defg-jkm", // old 10-letter code
		"ABC-DEFG-JKM",
		"7K3M9Q2X4V8BR5TI",                  // I rejected
		"7K3M9Q2X4V8BR5TL",                  // L rejected
		"7K3M9Q2X4V8BR5TO",                  // O rejected
		"7K3M9Q2X4V8BR5TU",                  // U rejected
		"7K3M9Q2X4V8BR5T",                   // 15 chars
		"7K3M9Q2X4V8BR5TZ0",                 // 17 chars
		"7K3M9Q2X4V8BR5TZ2W6Y8C4FG3H5J7N",   // 31 chars
		"7K3M9Q2X4V8BR5TZ2W6Y8C4FG3H5J7N99", // 33 chars
		"7K3M-9Q2X",                         // truncated display
		"7K3M9Q2X4V8BR5T!",                  // bad char
		"",
	}
	for _, c := range invalid {
		if err := Validate(c); err == nil {
			t.Errorf("Validate(%q) = nil, want ErrInvalid", c)
		}
	}
}

func TestNormalize(t *testing.T) {
	tests := []struct {
		in, want string
		ok       bool
	}{
		{"7K3M9Q2X4V8BR5TZ", "7K3M9Q2X4V8BR5TZ", true},
		{"7k3m-9q2x-4v8b-r5tz", "7K3M9Q2X4V8BR5TZ", true},
		{" 7K3M 9Q2X 4V8B R5TZ\r\n", "7K3M9Q2X4V8BR5TZ", true},
		{"7K3M--9Q2X--4V8B--R5TZ", "7K3M9Q2X4V8BR5TZ", true},
		{"7K3M9Q2X4V8BR5TZ", "7K3M9Q2X4V8BR5TZ", true},
		{"7K3M9Q2X4V8BR5TI", "", false},
		{"7K3M9Q2X4V8BR5TO", "", false},
		{"7K3M-9Q2X-4V8B", "", false},
		{"\"7K3M9Q2X4V8BR5TZ\"", "", false},
		{"abc-defg-jkm", "", false},
		{"", "", false},
	}
	for _, tt := range tests {
		got, ok := Normalize(tt.in)
		if got != tt.want || ok != tt.ok {
			t.Errorf("Normalize(%q) = (%q, %v), want (%q, %v)", tt.in, got, ok, tt.want, tt.ok)
		}
	}
}

func TestIsCode(t *testing.T) {
	for _, s := range []string{
		"7K3M9Q2X4V8BR5TZ",
		"7K3M-9Q2X-4V8B-R5TZ",
		"7k3m-9q2x-4v8b-r5tz",
		"7K3M9Q2X4V8BR5TZ2W6Y8C4FG3H5J7N9",
		"7K3M-9Q2X-4V8B-R5TZ-2W6Y-8C4F-G3H5-J7N9",
	} {
		if !IsCode(s) {
			t.Errorf("IsCode(%q) = false", s)
		}
	}
	for _, s := range []string{"report.pdf", "abc-defg-jkm", "7K3M 9Q2X 4V8B R5TZ", ""} {
		if IsCode(s) {
			t.Errorf("IsCode(%q) = true", s)
		}
	}
}

func TestLooksLikeCode(t *testing.T) {
	for _, s := range []string{
		"7K3M-9Q2X-4V8B", // dropped group
		"7K3M8-9Q2X-4V8B-R5TZ",
		"my-file-name-here",
		"abc-defg-jkm", // old format: hint, not accepted
	} {
		if !LooksLikeCode(s) {
			t.Errorf("LooksLikeCode(%q) = false", s)
		}
	}
	for _, s := range []string{"report.pdf", "a-b", "", "dir/7K3M-9Q2X-4V8B-R5TZ"} {
		if LooksLikeCode(s) {
			t.Errorf("LooksLikeCode(%q) = true", s)
		}
	}
}

func TestTruncatedLongCodeIsDifferent(t *testing.T) {
	const long = "7K3M9Q2X4V8BR5TZ2W6Y8C4FG3H5J7N9"
	short := long[:16]
	idLong, err := Derive(long)
	if err != nil {
		t.Fatal(err)
	}
	idShort, err := Derive(short)
	if err != nil {
		t.Fatal(err)
	}
	if idLong.Slot == idShort.Slot {
		t.Fatal("truncating a 32-char code reused the long code's slot")
	}
}

func TestIsOldCode(t *testing.T) {
	for _, s := range []string{"abc-defg-jkm", "ABC-DEFG-JKM", "abc defg jkm", "abcdefgjkm"} {
		if !IsOldCode(s) {
			t.Errorf("IsOldCode(%q) = false", s)
		}
	}
	for _, s := range []string{"7K3M-9Q2X-4V8B-R5TZ", "report.pdf", "abc-defg", "abc-defg-jkmi"} {
		if IsOldCode(s) {
			t.Errorf("IsOldCode(%q) = true", s)
		}
	}
}

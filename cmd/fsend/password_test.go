package main

import (
	"bufio"
	"encoding/base64"
	"strings"
	"testing"
)

func TestGeneratePassword(t *testing.T) {
	a, err := generatePassword()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(a)
	if err != nil || len(raw) != 32 {
		t.Fatalf("generatePassword() = %q (%d raw bytes, err %v), want 32 bytes base64url", a, len(raw), err)
	}
	if len(a) != 43 {
		t.Errorf("password length = %d, want 43", len(a))
	}
	b, _ := generatePassword()
	if a == b {
		t.Fatalf("two random draws collided: %q == %q", a, b)
	}
}

// The sender prompt must take typed input verbatim past the line
// terminator: every other password path (hidden read, --password=VALUE,
// FSEND_PASSWORD) preserves leading/trailing spaces, so trimming here
// made a pasted "secret " silently diverge into a wrong-password loop.
func TestPromptPasswordWithSuggestion_VerbatimInput(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"plain", "hunter2\n", "hunter2"},
		{"trailing_space_kept", "hunter2 \n", "hunter2 "},
		{"leading_space_kept", " hunter2\n", " hunter2"},
		{"crlf_trimmed", "hunter2\r\n", "hunter2"},
		{"spaces_only_is_a_password", "  \n", "  "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var pw string
			var err error
			captureStderr(t, func() {
				pw, err = promptPasswordWithSuggestion(bufio.NewReader(strings.NewReader(tc.in)))
			})
			if err != nil {
				t.Fatalf("promptPasswordWithSuggestion(%q): %v", tc.in, err)
			}
			if pw != tc.want {
				t.Errorf("password = %q, want %q", pw, tc.want)
			}
		})
	}
}

// Bare <enter> still accepts the printed suggestion.
func TestPromptPasswordWithSuggestion_EnterAcceptsSuggestion(t *testing.T) {
	var pw string
	var err error
	stderr := captureStderr(t, func() {
		pw, err = promptPasswordWithSuggestion(bufio.NewReader(strings.NewReader("\n")))
	})
	if err != nil {
		t.Fatal(err)
	}
	if pw == "" || !strings.Contains(stderr, pw) {
		t.Errorf("bare Enter must return the suggestion shown on stderr; got %q", pw)
	}
}

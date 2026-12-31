package code

import (
	"testing"
)

func TestSplit(t *testing.T) {
	room, secret, err := Split("abc-defg-jkm")
	if err != nil {
		t.Fatalf("Split: %v", err)
	}
	if room != "abcd" {
		t.Errorf("room = %q, want abcd", room)
	}
	if secret != "efgjkm" {
		t.Errorf("secret = %q, want efgjkm", secret)
	}
	if len(room) != RoomLength || len(secret) != SecretLength {
		t.Errorf("lengths = %d+%d, want %d+%d", len(room), len(secret), RoomLength, SecretLength)
	}
}

func TestSplit_RejectsInvalidCode(t *testing.T) {
	for _, c := range []string{"", "abcd", "abc-defg-jk", "abc-defg-jko", "ABCD-EFGJ-KM"} {
		if _, _, err := Split(c); err != ErrInvalid {
			t.Errorf("Split(%q) err = %v, want ErrInvalid", c, err)
		}
	}
}

func TestValidateRoom(t *testing.T) {
	cases := []struct {
		in string
		ok bool
	}{
		{"abcd", true},
		{"zzzz", true},
		{"", false},
		{"abc", false},
		{"abcde", false},
		{"ab-d", false},
		{"ABcd", false},
		{"abco", false}, // o is not in the alphabet
		{"abc1", false},
	}
	for _, tc := range cases {
		if got := ValidateRoom(tc.in); (got == nil) != tc.ok {
			t.Errorf("ValidateRoom(%q) = %v, want ok=%v", tc.in, got, tc.ok)
		}
		if IsRoom(tc.in) != tc.ok {
			t.Errorf("IsRoom(%q) = %v, want %v", tc.in, !tc.ok, tc.ok)
		}
	}
}

func TestRoomKey_RoundTrip(t *testing.T) {
	seen := make(map[uint32]bool)
	for k := uint32(0); k < RoomCount; k++ {
		room, err := RoomLetters(k)
		if err != nil {
			t.Fatalf("RoomLetters(%d): %v", k, err)
		}
		got, err := RoomKey(room)
		if err != nil {
			t.Fatalf("RoomKey(%q): %v", room, err)
		}
		if got != k {
			t.Fatalf("RoomKey(RoomLetters(%d)) = %d", k, got)
		}
		if seen[k] {
			t.Fatalf("duplicate room key %d", k)
		}
		seen[k] = true
	}
	if _, err := RoomLetters(RoomCount); err == nil {
		t.Fatal("RoomLetters(RoomCount) succeeded, want error")
	}
}

func TestRoomKey_KnownValues(t *testing.T) {
	for room, want := range map[string]uint32{
		"aaaa": 0,
		"aaab": 1,
		"zzzz": RoomCount - 1,
	} {
		got, err := RoomKey(room)
		if err != nil || got != want {
			t.Errorf("RoomKey(%q) = %d, %v; want %d", room, got, err, want)
		}
	}
	if _, err := RoomKey("abc"); err == nil {
		t.Error("RoomKey accepted a 3-letter room")
	}
	if _, err := RoomKey("abcd"); err != nil {
		t.Errorf("RoomKey(abcd): %v", err)
	}
}

func TestRoomOfAndSecretOf(t *testing.T) {
	const c = "abc-defg-jkm"
	room, err := RoomOf(c)
	if err != nil || room != "abcd" {
		t.Errorf("RoomOf = %q, %v", room, err)
	}
	secret, err := SecretOf(c)
	if err != nil || secret != "efgjkm" {
		t.Errorf("SecretOf = %q, %v", secret, err)
	}
}

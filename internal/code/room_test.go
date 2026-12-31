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

func TestRoomID_DeterministicAndValid(t *testing.T) {
	seen := map[string]bool{}
	for k := 0; k < RoomCount; k++ {
		var b [RoomLength]byte
		n := k
		for i := RoomLength - 1; i >= 0; i-- {
			b[i] = Alphabet[n%len(Alphabet)]
			n /= len(Alphabet)
		}
		room := string(b[:])
		id, err := RoomID(room)
		if err != nil {
			t.Fatalf("RoomID(%q): %v", room, err)
		}
		if err := ValidateRoomID(id); err != nil {
			t.Fatalf("ValidateRoomID(%q): %v", id, err)
		}
		if len(id) != RoomIDLength {
			t.Fatalf("RoomID(%q) length = %d, want %d", room, len(id), RoomIDLength)
		}
		again, _ := RoomID(room)
		if again != id {
			t.Fatalf("RoomID(%q) not deterministic: %q vs %q", room, id, again)
		}
		if seen[id] {
			t.Fatalf("duplicate room ID %q", id)
		}
		seen[id] = true
	}
}

func TestRoomID_KnownValue(t *testing.T) {
	got, err := RoomID("abcd")
	if err != nil {
		t.Fatal(err)
	}
	const want = "b140b39a6d6168f7111d1e3b0fbf0e44"
	// Verified against sha256("fsend-room-v5\x00abcd")[:16].
	if got != want {
		t.Fatalf("RoomID(abcd) = %q, want %q", got, want)
	}
}

func TestValidateRoomID(t *testing.T) {
	for _, tc := range []struct {
		id string
		ok bool
	}{
		{"b140b39a6d6168f7111d1e3b0fbf0e44", true},
		{"", false},
		{"abcd", false},
		{"abc-defg-jkm", false},
		{"F1C3C2CE4E3F7DB0BE1D50A612F04E32", false},
		{"f1c3c2ce4e3f7db0be1d50a612f04e3", false},
		{"f1c3c2ce4e3f7db0be1d50a612f04e3z", false},
	} {
		if got := ValidateRoomID(tc.id); (got == nil) != tc.ok {
			t.Errorf("ValidateRoomID(%q) = %v, want ok=%v", tc.id, got, tc.ok)
		}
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

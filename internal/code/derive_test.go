package code

import (
	"encoding/hex"
	"testing"
)

func TestDerive_Vectors(t *testing.T) {
	cases := []struct {
		name, code, master, seed, slot, landisc18 string
	}{
		{
			name:      "16",
			code:      "7K3M9Q2X4V8BR5TZ",
			master:    "caff742006411c800d0ae2b8002209a7538425ce6cba046c2b6e67f9df46ae28",
			seed:      "6c98072c06c061621283b0a2f00ab8d7fac67cd1ce38761de4302f85c5e85d19",
			slot:      "35365369c198afb32993e283b68a8ec1ff9d38b3236cfabcbe101c46a577c5d6",
			landisc18: "10555879f94f8de413b311a9d0b4bc0e63d0",
		},
		{
			name:      "32",
			code:      "7K3M9Q2X4V8BR5TZ2W6Y8C4FG3H5J7N9",
			master:    "a5498329a68049914668390f83d994b48f22ebfab9b9fedda49f6d311acf9f99",
			seed:      "4faeb5cde72dd81bc0752bae9f7f8d345c95a101ec33e0ab7e3fb56e6bda2988",
			slot:      "61474dda57ff1c8e4527fcdac13b52cae6245b585b6ede967643f13119602b26",
			landisc18: "3e007d4a9b2dee0a38e7c003ae3a6f4d3591",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, err := Derive(tc.code)
			if err != nil {
				t.Fatal(err)
			}
			if got := hex.EncodeToString(id.Master); got != tc.master {
				t.Errorf("master = %s, want %s", got, tc.master)
			}
			if got := hex.EncodeToString(id.SignSeed); got != tc.seed {
				t.Errorf("sign_seed = %s, want %s", got, tc.seed)
			}
			if id.Slot != tc.slot {
				t.Errorf("pk/slot = %s, want %s", id.Slot, tc.slot)
			}
			if got := hex.EncodeToString(HKDF(id.Master, "fsend-landisc-v1", 18)); got != tc.landisc18 {
				t.Errorf("landisc18 = %s, want %s", got, tc.landisc18)
			}
		})
	}
}

func TestDerive_AcceptsFormattedAndLowercase(t *testing.T) {
	a, err := Derive("7K3M-9Q2X-4V8B-R5TZ")
	if err != nil {
		t.Fatal(err)
	}
	b, err := Derive("7k3m 9q2x 4v8b r5tz")
	if err != nil {
		t.Fatal(err)
	}
	if a.Slot != b.Slot || a.Slot != "35365369c198afb32993e283b68a8ec1ff9d38b3236cfabcbe101c46a577c5d6" {
		t.Fatalf("normalization changed derivation: %s vs %s", a.Slot, b.Slot)
	}
}

func TestDerive_Invalid(t *testing.T) {
	if _, err := Derive("abc-defg-jkm"); err != ErrInvalid {
		t.Fatalf("old code format error = %v, want ErrInvalid", err)
	}
}

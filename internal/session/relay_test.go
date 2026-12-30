package session

import "testing"

func TestValidatedSTUNAddr(t *testing.T) {
	cases := []struct {
		name, addr, server, want string
	}{
		{"empty", "", "fsend.alzina.dev", ""},
		{"same server host", "fsend.alzina.dev:443", "fsend.alzina.dev", "fsend.alzina.dev:443"},
		{"other hostname", "evil.example:443", "fsend.alzina.dev", ""},
		{"loopback", "127.0.0.1:3478", "fsend.alzina.dev", ""},
		{"private", "10.0.0.5:3478", "fsend.alzina.dev", ""},
		{"link-local metadata", "169.254.169.254:80", "fsend.alzina.dev", ""},
		{"public ip", "203.0.113.10:3478", "fsend.alzina.dev", "203.0.113.10:3478"},
	}
	for _, c := range cases {
		if got := ValidatedSTUNAddr(c.addr, c.server); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

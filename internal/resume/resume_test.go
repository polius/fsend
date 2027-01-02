package resume

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"testing"

	"github.com/polius/fsend/internal/code"
)

func TestResumeKey_DerivedFromBinding(t *testing.T) {
	a := FromBinding(bytes.Repeat([]byte{1}, 32))
	b := FromBinding(bytes.Repeat([]byte{2}, 32))
	if a == b {
		t.Fatal("different bindings gave the same resume key")
	}
	if a != FromBinding(bytes.Repeat([]byte{1}, 32)) {
		t.Fatal("FromBinding is not deterministic")
	}
	if len(a.Rendezvous) != 16 {
		t.Fatalf("rendezvous length = %d, want 16", len(a.Rendezvous))
	}
	for _, r := range a.Rendezvous {
		if !bytes.ContainsRune([]byte(code.Alphabet), r) {
			t.Fatalf("rendezvous %q contains non-alphabet rune %q", a.Rendezvous, r)
		}
	}
	if len(a.SecretBytes()) != 32 || a.Secret == a.Rendezvous {
		t.Fatalf("secret %q must encode 32 full-strength bytes", a.Secret)
	}
}

func TestResumeKey_PinnedDerivation(t *testing.T) {
	binding := bytes.Repeat([]byte{7}, 32)
	key := FromBinding(binding)
	mac := func(label string) []byte {
		h := hmac.New(sha256.New, binding)
		h.Write([]byte(label))
		return h.Sum(nil)
	}
	raw := mac("fsend-resume-rendezvous-v3")
	wantRendezvous := make([]byte, 16)
	for i := range wantRendezvous {
		wantRendezvous[i] = code.Alphabet[int(raw[i])%len(code.Alphabet)]
	}
	if key.Rendezvous != string(wantRendezvous) {
		t.Errorf("rendezvous = %q, want %q", key.Rendezvous, wantRendezvous)
	}
	if key.Secret != hexString(mac("fsend-resume-secret-v3")) {
		t.Errorf("secret = %q", key.Secret)
	}
	if !bytes.Equal(key.PAKEBytes(), mac("fsend-resume-secret-v3")) {
		t.Error("PAKE secret is not the raw resume secret")
	}
	id1, err := key.Identity()
	if err != nil {
		t.Fatal(err)
	}
	if id1.Slot == "" || len(id1.Master) != 32 {
		t.Fatalf("derived identity malformed: slot=%q master=%d", id1.Slot, len(id1.Master))
	}
	id2, err := key.Identity()
	if err != nil || id1 != id2 {
		t.Fatal("resume identity is not cached/deterministic")
	}
}

func hexString(b []byte) string {
	const hexdigits = "0123456789abcdef"
	out := make([]byte, len(b)*2)
	for i, v := range b {
		out[i*2] = hexdigits[v>>4]
		out[i*2+1] = hexdigits[v&0xf]
	}
	return string(out)
}

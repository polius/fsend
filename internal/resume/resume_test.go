package resume

import (
	"bytes"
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
	if err := code.Validate(a.Rendezvous); err != nil {
		t.Fatalf("rendezvous %q is not code-shaped: %v", a.Rendezvous, err)
	}
	if a.Secret == a.Rendezvous || len(a.Secret) != 64 {
		t.Fatalf("secret %q must be a full-strength value distinct from the rendezvous", a.Secret)
	}
}

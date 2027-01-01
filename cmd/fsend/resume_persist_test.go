package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/polius/fsend/internal/config"
)

func useTempConfig(t *testing.T) {
	t.Helper()
	config.SetPathForTesting(filepath.Join(t.TempDir(), "config.json"))
	t.Cleanup(func() { config.SetPathForTesting("") })
}

func TestResumeKey_SaveLoadForget(t *testing.T) {
	useTempConfig(t)
	const c = "abc-defg-jkm"
	if _, ok := loadResumeKey(c); ok {
		t.Fatal("found a key before saving one")
	}
	k := pairKey{rendezvous: "abcd", secret: strings.Repeat("a", 64)}
	saveResumeKey(c, k)
	got, ok := loadResumeKey(c)
	if !ok || got != k {
		t.Fatalf("loadResumeKey = %v, %v; want %v", got, ok, k)
	}
	p, _ := resumePath(c)
	if fi, err := os.Stat(p); err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) {
		t.Fatalf("resume file mode: %v, %v", fi, err)
	}
	forgetResumeKey(c)
	if _, ok := loadResumeKey(c); ok {
		t.Fatal("key survived forgetResumeKey")
	}
}

func TestResumeKey_ExpiredIgnored(t *testing.T) {
	useTempConfig(t)
	const c = "abc-defg-jkm"
	p, err := resumePath(c)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	old := fmt.Sprintf(`{"version":2,"rendezvous":"abcd","secret":"00","saved":%q}`,
		time.Now().Add(-2*resumeTTL).Format(time.RFC3339))
	if err := os.WriteFile(p, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := loadResumeKey(c); ok {
		t.Fatal("an expired resume key was used")
	}
}

func TestResumeKey_RejectsLegacyRecord(t *testing.T) {
	useTempConfig(t)
	const c = "abc-defg-jkm"
	p, err := resumePath(c)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	// v1 stored a full code (no version field, no four-letter room). It is
	// incompatible with the v5 resume derivation and must be discarded, not
	// spent against an impossible rendezvous.
	legacy := fmt.Sprintf(`{"rendezvous":"abc-defg-hjk","secret":%q,"saved":%q}`,
		strings.Repeat("a", 64), time.Now().Format(time.RFC3339))
	if err := os.WriteFile(p, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := loadResumeKey(c); ok {
		t.Fatal("legacy resume key was accepted")
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("legacy resume key was not removed: %v", err)
	}
}

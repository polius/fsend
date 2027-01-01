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
	"github.com/polius/fsend/internal/resume"
)

func useTempConfig(t *testing.T) {
	t.Helper()
	config.SetPathForTesting(filepath.Join(t.TempDir(), "config.json"))
	t.Cleanup(func() { config.SetPathForTesting("") })
}

func TestResumeKey_SaveLoadForget(t *testing.T) {
	useTempConfig(t)
	const c = "7K3M9Q2X4V8BR5TZ"
	if _, ok := loadResumeKey(c); ok {
		t.Fatal("found a key before saving one")
	}
	k := resume.Key{Rendezvous: "7K3M9Q2X4V8BR5TZ", Secret: strings.Repeat("a", 64)}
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

func TestResumeKey_ExpiredOrOldVersionIgnored(t *testing.T) {
	useTempConfig(t)
	const c = "7K3M9Q2X4V8BR5TZ"
	p, err := resumePath(c)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(body string) {
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	secret := strings.Repeat("b", 64)
	write(fmt.Sprintf(`{"version":3,"rendezvous":"7K3M9Q2X4V8BR5TZ","secret":%q,"saved":%q}`,
		secret, time.Now().Add(-2*resumeTTL).Format(time.RFC3339)))
	if _, ok := loadResumeKey(c); ok {
		t.Fatal("an expired resume key was used")
	}
	write(fmt.Sprintf(`{"rendezvous":"7K3M9Q2X4V8BR5TZ","secret":%q,"saved":%q}`,
		secret, time.Now().Format(time.RFC3339)))
	if _, ok := loadResumeKey(c); ok {
		t.Fatal("an unversioned (pre-v5) resume key was used")
	}
	write(fmt.Sprintf(`{"version":2,"rendezvous":"7K3M9Q2X4V8BR5TZ","secret":%q,"saved":%q}`,
		secret, time.Now().Format(time.RFC3339)))
	if _, ok := loadResumeKey(c); ok {
		t.Fatal("a v2 resume key was used")
	}
	// A pre-v5 record under another code's hashed filename is pruned too.
	oldPath, err := resumePath("abc-defg-jkm")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldPath, []byte(fmt.Sprintf(`{"rendezvous":"abc-defg-jkm","secret":%q,"saved":%q}`,
		secret, time.Now().Format(time.RFC3339))), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := loadResumeKey(c); ok {
		t.Fatal("unexpected key")
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("old resume record was not pruned: %v", err)
	}
}

func TestPruneResumeDirLeavesTempAndStrayFiles(t *testing.T) {
	useTempConfig(t)
	const c = "7K3M9Q2X4V8BR5TZ"
	p, err := resumePath(c)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// A sibling's in-progress atomic tempfile and an unrelated file must
	// survive pruning triggered by another code's load.
	tmp := filepath.Join(dir, "."+strings.Repeat("a", 32)+".tmp-12345")
	stray := filepath.Join(dir, "notes")
	for _, f := range []string{tmp, stray} {
		if err := os.WriteFile(f, []byte("partial"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := loadResumeKey(c); ok {
		t.Fatal("unexpected resume key")
	}
	for _, f := range []string{tmp, stray} {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("pruning removed %s: %v", filepath.Base(f), err)
		}
	}
}

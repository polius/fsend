package e2e

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Both 16- and 32-character codes work across every path; the optional
// password gate stays independent of the code.
func TestCLI_CodeLength32Transfers(t *testing.T) {
	requireE2E(t)
	cases := []struct {
		name      string
		sendArgs  []string
		recvArgs  []string
		wantLocal bool
	}{
		{"local", []string{"--local", "--code-length=32"}, []string{"--local", "--yes"}, true},
		{"direct", []string{"--mode=direct", "--code-length=32"}, []string{"--yes"}, false},
		{"relay", []string{"--mode=relay", "--code-length=32"}, []string{"--yes"}, false},
		{"direct_password", []string{"--mode=direct", "--code-length=32", "--password=swordfish"}, []string{"--yes", "--password=swordfish"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src, dst := t.TempDir(), t.TempDir()
			payload := filepath.Join(src, "payload.bin")
			writeRandom(t, payload, 64*1024)
			r := h.runPair(t, append(tc.sendArgs, payload), dst, tc.recvArgs, "")
			r.requireSuccess(t)
			if got := len(strings.ReplaceAll(r.code, "-", "")); got != 32 {
				t.Fatalf("code %q has %d canonical chars, want 32", r.code, got)
			}
			assertFilesEqual(t, payload, filepath.Join(dst, "payload.bin"))
		})
	}
}

func TestCLI_CodeLengthValidationAndJSON(t *testing.T) {
	requireE2E(t)
	src := t.TempDir()
	payload := filepath.Join(src, "p.bin")
	writeRandom(t, payload, 1024)

	_, _, exit := h.runFsend(t, h.newXDG(t), "--code-length=10", payload)
	if exit != 24 {
		t.Fatalf("--code-length=10 exit = %d, want 24 (E024)", exit)
	}

	s := h.startSender(t, h.newXDG(t), "--json", "--quiet", "--code-length=32", payload)
	t.Cleanup(func() { _ = s.cmd.Process.Kill() })
	code := s.waitForCode(t, 5*time.Second)
	evs := jsonLines(t, s.stdout.String())
	if len(evs) == 0 || evs[0]["event"] != "code" {
		t.Fatalf("missing code event: %v", evs)
	}
	if evs[0]["code"] != code || evs[0]["code_length"] != float64(32) {
		t.Fatalf("code event = %v, want code %q and code_length 32", evs[0], code)
	}
}

func TestCLI_CodeLengthFromConfig(t *testing.T) {
	requireE2E(t)
	src, dst := t.TempDir(), t.TempDir()
	payload := filepath.Join(src, "p.bin")
	writeRandom(t, payload, 1024)
	xdg := h.newXDG(t)
	cfgPath := filepath.Join(xdg, "fsend", "config.json")
	cfg := `{"schema_version":1,"server":"127.0.0.1:` + strconv.Itoa(h.httpPort) + `","code_length":32}`
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	s := h.startSender(t, xdg, "--quiet", payload)
	t.Cleanup(func() { _ = s.cmd.Process.Kill() })
	code := s.waitForCode(t, 5*time.Second)
	if got := len(strings.ReplaceAll(code, "-", "")); got != 32 {
		t.Fatalf("config code_length generated %d chars, want 32", got)
	}
	_, rErr, exit := h.runFsendIn(t, h.newXDG(t), dst, "--yes", code)
	if exit != 0 {
		t.Fatalf("receiver exit %d\n%s", exit, rErr)
	}
	if exit := s.wait(t, 5*time.Second); exit != 0 {
		t.Fatalf("sender exit %d", exit)
	}
	assertFilesEqual(t, payload, filepath.Join(dst, "p.bin"))
}

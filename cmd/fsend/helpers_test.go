package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/polius/fsend/internal/config"
	"github.com/polius/fsend/internal/connpath"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/signaling"
	"github.com/polius/fsend/internal/transfer"
	"github.com/polius/fsend/internal/uxlog"
	"github.com/polius/fsend/internal/wire"
)

func mustLANInfo() connpath.Info { return connpath.FromLAN() }

// ---------------------------------------------------------------------------
// internet.go pure helpers
// ---------------------------------------------------------------------------

func TestIsLocalAddr(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"localhost:8080", true},
		{"127.0.0.1:8080", true},
		{"[::1]:8080", true},
		{"fsend.alzina.dev:443", false},
		{"10.0.0.1:443", false},
		{"", true}, // empty host short-circuits to "local"
	} {
		if got := isLocalAddr(tc.in); got != tc.want {
			t.Errorf("isLocalAddr(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestShortErr_TruncatesAndStripsNewlines(t *testing.T) {
	// shortErr caps to 60 display columns (59 + "…"), which is what the
	// caller cares about for layout.
	long := strings.Repeat("a", 100)
	got := shortErr(errors.New(long))
	if n := uxlog.Width(got); n > 60 {
		t.Errorf("columns = %d, want ≤ 60", n)
	}
	if !strings.HasSuffix(got, "…") {
		t.Errorf("expected ellipsis suffix on truncated err, got %q", got)
	}
	// A message in a wide script is cut by columns, on a character
	// boundary: the old byte slice could split one in two.
	wide := shortErr(errors.New(strings.Repeat("接続が切れました", 10)))
	if n := uxlog.Width(wide); n > 60 || !utf8.ValidString(wide) || !strings.HasSuffix(wide, "…") {
		t.Errorf("wide message: %d columns, valid=%v: %q", n, utf8.ValidString(wide), wide)
	}

	multi := errors.New("first line\nsecond line that should be dropped")
	if got := shortErr(multi); strings.Contains(got, "\n") {
		t.Errorf("expected newline stripped, got %q", got)
	}
}

// The retry notice rounds the jittered wait — "618.167744ms" is
// debugging noise on a user-facing line — and renders it like every other
// duration on screen: a space before the unit (V9).
func TestRetryNoticeFor_RoundsWait(t *testing.T) {
	notice := retryNoticeFor(&flags{})
	got := captureStderr(t, func() {
		notice(2, 618167744*time.Nanosecond, errors.New("idle timeout"))
	})
	if !strings.Contains(got, "retrying in 600 ms (attempt 2/3)") {
		t.Errorf("wait not rounded: %q", got)
	}
	got = captureStderr(t, func() {
		notice(3, 2822002555*time.Nanosecond, errors.New("idle timeout"))
	})
	if !strings.Contains(got, "retrying in 2.8 s (attempt 3/3)") {
		t.Errorf("wait not rounded: %q", got)
	}
}

func TestHostnameOrDefault(t *testing.T) {
	if got := hostnameOrDefault("override"); got != "override" {
		t.Errorf("override ignored: %q", got)
	}
	// Empty falls back to os.Hostname(); we don't assert the exact value
	// but it should be non-empty on a sane host.
	if got := hostnameOrDefault(""); got == "" {
		t.Errorf("empty fallback returned empty (os.Hostname misconfigured?)")
	}
}

// ---------------------------------------------------------------------------
// receive.go presentation helpers
// ---------------------------------------------------------------------------

func TestSanitizeRemote(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{"plain ASCII", "alice-mbp", "alice-mbp"},
		{"empty → placeholder", "", "peer"},
		{"only control → placeholder", "\x00\x01\x02", "peer"},
		{"strips bidi override", "abc\u202edef", "abcdef"},
		{"strips zero-width", "ab\u200bc\u200dd", "abcd"},
		{"caps at 64 runes, cut marked", strings.Repeat("x", 200), strings.Repeat("x", 47) + "…" + strings.Repeat("x", 16)},
		{"tabs and DEL dropped", "ab\tc\x7Fd", "abcd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeRemote(tc.in); got != tc.want {
				t.Errorf("sanitizeRemote(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestIsBidi(t *testing.T) {
	bidi := []rune{0x202A, 0x202B, 0x202C, 0x202D, 0x202E, 0x2066, 0x2067, 0x2068, 0x2069, 0x200E, 0x200F}
	for _, r := range bidi {
		if !isBidi(r) {
			t.Errorf("isBidi(%U) = false, want true", r)
		}
	}
	safe := []rune{'a', '0', ' ', 0x4E2D /* CJK */, 0x1F600 /* emoji */}
	for _, r := range safe {
		if isBidi(r) {
			t.Errorf("isBidi(%U) = true, want false", r)
		}
	}
}

// Over-long peer names truncate in the middle with a visible ellipsis:
// the name is what the accept prompt asks consent for, so a cut must be
// marked and the extension must stay in view.
func TestSanitizeForDisplay_TruncatesMiddleKeepingExtension(t *testing.T) {
	long := strings.Repeat("a", 150) + ".tar.gz"
	got := sanitizeForDisplay(long, 128)
	if n := len([]rune(got)); n != 128 {
		t.Errorf("truncated length = %d runes, want 128", n)
	}
	if !strings.Contains(got, "…") {
		t.Errorf("truncation must be visible: %q", got)
	}
	if !strings.HasSuffix(got, ".tar.gz") {
		t.Errorf("extension must survive truncation: %q", got)
	}
	// Short names stay byte-exact.
	if got := sanitizeForDisplay("report.pdf", 128); got != "report.pdf" {
		t.Errorf("short name changed: %q", got)
	}
}

func TestSaveTargetLabel(t *testing.T) {
	dst, err := filepath.Abs(filepath.Join(string(filepath.Separator)+"tmp", "dst"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := saveTargetLabel(dst), dst+string(filepath.Separator); got != want {
		t.Errorf("explicit out = %q, want %q", got, want)
	}
}

func TestShortRand(t *testing.T) {
	a, b := shortRand(), shortRand()
	if len(a) != 8 || len(b) != 8 {
		t.Errorf("shortRand length: %d, %d", len(a), len(b))
	}
	if a == b {
		t.Errorf("shortRand returned identical values twice: %q", a)
	}
	for _, c := range a {
		digit := c >= '0' && c <= '9'
		letter := c >= 'a' && c <= 'z'
		if !digit && !letter {
			t.Errorf("shortRand emitted out-of-alphabet rune %q in %q", c, a)
		}
	}
}

func TestCollectPlan_Text(t *testing.T) {
	plan, err := collectPlan(&flags{textArg: "hello"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if plan.mode != wire.ModeStream || !plan.isText || plan.totalBytes != 5 {
		t.Errorf("plan = %+v", plan)
	}
	got, err := io.ReadAll(plan.stream)
	if err != nil || string(got) != "hello" {
		t.Errorf("stream content = %q err=%v", got, err)
	}
	if !strings.HasPrefix(plan.displayName, "fsend-text-") {
		t.Errorf("name = %q", plan.displayName)
	}
}

func TestCollectPlan_Stdin(t *testing.T) {
	plan, err := collectPlan(&flags{}, []string{"-"})
	if err != nil {
		t.Fatal(err)
	}
	if plan.mode != wire.ModeStream || plan.isText {
		t.Errorf("expected non-text stream mode, got %+v", plan)
	}
	if plan.stream != os.Stdin {
		t.Error("expected stream backed by os.Stdin")
	}
}

// containsDirectory: tested through the real filesystem.
func TestContainsDirectory(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(filePath, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	if hasDir, err := containsDirectory([]string{filePath}); err != nil || hasDir {
		t.Errorf("files-only: hasDir=%v err=%v", hasDir, err)
	}
	if hasDir, err := containsDirectory([]string{filePath, dir}); err != nil || !hasDir {
		t.Errorf("mixed: hasDir=%v err=%v", hasDir, err)
	}
	_, err := containsDirectory([]string{filepath.Join(dir, "does-not-exist")})
	if !errors.Is(err, fserrors.ErrSourceNotFound) {
		t.Errorf("missing path → want ErrSourceNotFound, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// connect.go pure helpers
// ---------------------------------------------------------------------------

func TestNormalizeServer(t *testing.T) {
	// Explicit port preserved; bare host gets the port of the scheme it
	// is dialled with (HTTPS/443, HTTP/80 for loopback). An explicit
	// scheme is kept whenever it differs from that inferred one.
	for _, tc := range []struct {
		in, want string
	}{
		{"fs.example.com:443", "fs.example.com:443"},
		{"fs.example.com:8443", "fs.example.com:8443"},
		{"127.0.0.1:8080", "127.0.0.1:8080"},
		{"[::1]:443", "[::1]:443"},
		{"fs.example.com", "fs.example.com:443"},
		{"relay.example.com", "relay.example.com:443"},
		{"localhost", "localhost:80"},
		{"127.0.0.1", "127.0.0.1:80"},
		{"10.0.0.1", "10.0.0.1:443"}, // dialled over HTTPS, so 443
		{"::1", "[::1]:80"},
		{"[::1]", "[::1]:80"},
		{"  fs.example.com  ", "fs.example.com:443"},
		// URL form: the scheme matching the inferred one is dropped; a
		// different one is kept so `--connect http://10.0.0.5` dials plain
		// HTTP (a LAN-only self-hosted server) instead of HTTPS on :80.
		{"http://localhost:8080", "localhost:8080"},
		{"https://fs.example.com:443", "fs.example.com:443"},
		{"https://fs.example.com", "fs.example.com:443"},
		{"http://127.0.0.1:8080", "127.0.0.1:8080"},
		{"http://localhost:8080/", "localhost:8080"},
		{"http://10.0.0.5", "http://10.0.0.5:80"},
		{"http://10.0.0.5:8080", "http://10.0.0.5:8080"},
		{"http://fs.lan", "http://fs.lan:80"},
		{"https://localhost:8443", "https://localhost:8443"},
	} {
		got, err := normalizeServer(tc.in)
		if err != nil {
			t.Errorf("normalizeServer(%q) unexpected err: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("normalizeServer(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	for _, bad := range []string{
		"", "   ", ":443", "host:0", "host:99999", "host:abc", "http://", "https://",
		// Syntactically impossible hostnames must be rejected, not
		// persisted with a resolve warning.
		"not a host!", "host!", "a b.example.com", "host..double", "-lead.example.com", "trail-.example.com", "héllo.example.com",
	} {
		if _, err := normalizeServer(bad); err == nil {
			t.Errorf("normalizeServer(%q) accepted bad input", bad)
		}
	}
	// Unusual-but-real shapes stay accepted.
	for _, ok := range []string{"my_host", "fs.example.com.", "xn--nxasmq6b.example"} {
		if _, err := normalizeServer(ok); err != nil {
			t.Errorf("normalizeServer(%q) rejected valid host: %v", ok, err)
		}
	}
	// What is stored is what is dialled.
	for in, want := range map[string]string{
		"10.0.0.5":        "https://10.0.0.5:443",
		"http://10.0.0.5": "http://10.0.0.5:80",
		"localhost:8080":  "http://localhost:8080",
	} {
		s, _ := normalizeServer(in)
		if got := serverBaseURL(s); got != want {
			t.Errorf("serverBaseURL(normalizeServer(%q)) = %q, want %q", in, got, want)
		}
	}
}

// --server / FSEND_SERVER apply to one run: the saved config is untouched
// and its password (which belongs to the saved server) is not sent.
func TestServerOverride(t *testing.T) {
	t.Cleanup(func() { serverOverride = "" })
	saved := &config.Config{Server: "saved.example.com:443", ServerPassword: "pw"}

	t.Setenv("FSEND_SERVER", "env.example.com")
	if err := setServerOverride(""); err != nil {
		t.Fatal(err)
	}
	got := withServerOverride(saved)
	if got.EffectiveServer() != "env.example.com:443" || got.ServerPassword != "" {
		t.Errorf("FSEND_SERVER: got %+v", got)
	}
	if saved.Server != "saved.example.com:443" {
		t.Error("override mutated the saved config")
	}
	// The flag beats the env var.
	if err := setServerOverride("http://flag.lan:8080"); err != nil {
		t.Fatal(err)
	}
	if s := withServerOverride(saved).EffectiveServer(); s != "http://flag.lan:8080" {
		t.Errorf("--server: got %q", s)
	}
	t.Setenv("FSEND_SERVER", "")
	if err := setServerOverride(""); err != nil || withServerOverride(saved) != saved {
		t.Errorf("no override must return the saved config (err %v)", err)
	}
	if err := setServerOverride("not a host!"); !errors.Is(err, fserrors.ErrUsage) {
		t.Errorf("bad --server: got %v, want E024", err)
	}
}

func TestRunConnect_PersistsServerAndPassword(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.json")
	config.SetPathForTesting(cfgPath)
	t.Cleanup(func() { config.SetPathForTesting("") })

	// Set host:port (no pw).
	f := &flags{connectArgsRaw: []string{"relay.example.com:443"}}
	if err := runConnect(f); err != nil {
		t.Fatalf("runConnect set: %v", err)
	}
	c, err := config.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if c.Server != "relay.example.com:443" || c.ServerPassword != "" {
		t.Errorf("set: server=%q pw=%q", c.Server, c.ServerPassword)
	}

	// Set host:port + password.
	f = &flags{connectArgsRaw: []string{"relay.example.com:443", "swordfish"}}
	if err := runConnect(f); err != nil {
		t.Fatalf("runConnect set+pw: %v", err)
	}
	c, _ = config.Load()
	if c.ServerPassword != "swordfish" {
		t.Errorf("pw not persisted: %q", c.ServerPassword)
	}

	// Default clears both.
	f = &flags{connectArgsRaw: []string{"default"}}
	if err := runConnect(f); err != nil {
		t.Fatalf("runConnect default: %v", err)
	}
	c, _ = config.Load()
	if c.Server != "" || c.ServerPassword != "" {
		t.Errorf("default did not clear: server=%q pw=%q", c.Server, c.ServerPassword)
	}
}

// `--connect default` is E016's suggested fix, so it must rewrite a corrupt
// config file — not short-circuit on "already default" (a corrupt file loads
// as the zero-value config) and leave the warning to recur forever.
func TestRunConnect_DefaultRewritesCorruptConfig(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.json")
	config.SetPathForTesting(cfgPath)
	t.Cleanup(func() { config.SetPathForTesting("") })
	if err := os.WriteFile(cfgPath, []byte("{garbage"), 0o600); err != nil {
		t.Fatal(err)
	}

	stderr := captureStderr(t, func() {
		if err := runConnect(&flags{connectArgsRaw: []string{"default"}}); err != nil {
			t.Fatalf("runConnect default: %v", err)
		}
	})
	if !strings.Contains(stderr, "Reverted to default server") {
		t.Errorf("expected revert message, got:\n%s", stderr)
	}
	if _, err := config.Load(); err != nil {
		t.Errorf("config still unusable after --connect default: %v", err)
	}
}

// The show screen names the config file, and a corrupt file's warning says
// which file was rejected and why.
func TestRunConnect_ShowPrintsPathAndCorruptionDetail(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.json")
	config.SetPathForTesting(cfgPath)
	t.Cleanup(func() { config.SetPathForTesting("") })

	stderr := captureStderr(t, func() {
		if err := runConnect(&flags{connectArgsRaw: []string{connectShowSentinel}}); err != nil {
			t.Fatalf("runConnect show: %v", err)
		}
	})
	if !strings.Contains(stderr, "Config file: "+cfgPath) {
		t.Errorf("show screen missing config path:\n%s", stderr)
	}

	if err := os.WriteFile(cfgPath, []byte("{garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	stderr = captureStderr(t, func() {
		if err := runConnect(&flags{connectArgsRaw: []string{connectShowSentinel}}); err != nil {
			t.Fatalf("runConnect show: %v", err)
		}
	})
	if !strings.Contains(stderr, "E016") || !strings.Contains(stderr, cfgPath+": not valid JSON") {
		t.Errorf("corruption warning missing file/cause detail:\n%s", stderr)
	}
}

func TestRunConnect_RejectsBadHostPort(t *testing.T) {
	tmp := t.TempDir()
	config.SetPathForTesting(filepath.Join(tmp, "config.json"))
	t.Cleanup(func() { config.SetPathForTesting("") })

	// Bare hostname is now valid (defaults to :443) — use an input that
	// stays invalid: empty host with a port.
	f := &flags{connectArgsRaw: []string{":443"}}
	err := runConnect(f)
	if !errors.Is(err, fserrors.ErrUsage) {
		t.Errorf("bad input: got %v, want ErrUsage", err)
	}
}

// ---------------------------------------------------------------------------
// root.go small helpers
// ---------------------------------------------------------------------------

func TestValidMode(t *testing.T) {
	for _, ok := range []string{"", "local", "direct", "relay"} {
		if !validMode(ok) {
			t.Errorf("validMode(%q) = false, want true", ok)
		}
	}
	// The old colloquial names "stun"/"turn" must NOT be accepted now —
	// they were path-selection labels masquerading as protocol names and
	// were renamed for clarity. Catching them here keeps anyone who
	// re-adds them in the future from doing so silently.
	for _, bad := range []string{"udp", "lan", "internet", "anything", "stun", "turn"} {
		if validMode(bad) {
			t.Errorf("validMode(%q) = true, want false", bad)
		}
	}
}

// ---------------------------------------------------------------------------
// main.go renderError + extractDetail
// ---------------------------------------------------------------------------

func TestExtractDetail(t *testing.T) {
	if got := extractDetail("usage error: bad flag"); got != "bad flag" {
		t.Errorf("got %q", got)
	}
	if got := extractDetail("no colon here"); got != "" {
		t.Errorf("got %q, want \"\"", got)
	}
}

func TestRenderError_MapsCancelledToUserCancelled(t *testing.T) {
	got := captureStderr(t, func() {
		_ = renderError(fmt.Errorf("wrapped: %w", io.EOF), false)
	})
	// Unknown wrap → catalog E099.
	if !strings.Contains(got, "E099") {
		t.Errorf("expected E099 catchall for unknown error, got: %s", got)
	}
}

// E013 after a summary that already named the kept files and the remedy:
// nothing more is printed, and the exit stays 13.
func TestRenderError_KeptAlreadyReported(t *testing.T) {
	keptReported = true
	t.Cleanup(func() { keptReported = false })
	var code int
	got := captureStderr(t, func() { code = renderError(fserrors.ErrTargetExists, false) })
	if got != "" || code != 13 {
		t.Errorf("renderError = %d, %q; want 13 and nothing printed", code, got)
	}
}

// An unsendable symlink renders as a dedicated E036 with the offending path
// inlined and the --exclude hint, and exits 36.
func TestRenderError_UnsendableSymlink(t *testing.T) {
	err := fmt.Errorf("%w: broken link proj/dangling → ../gone (target does not exist)", fserrors.ErrUnsendableSymlink)
	var code int
	got := captureStderr(t, func() { code = renderError(err, false) })
	for _, want := range []string{
		"Cannot follow this symlink: broken link proj/dangling → ../gone (target does not exist) [E036]",
		"Fix the link, or skip it with --exclude.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if code != 36 {
		t.Errorf("exit code = %d, want 36", code)
	}
}

// A Homebrew-managed refusal renders as E039 with the brew command on the
// detail line and no contradictory "remove by hand"/"reinstall" boilerplate.
func TestRenderError_HomebrewManaged(t *testing.T) {
	err := fmt.Errorf("%w: uninstall it with: brew uninstall fsend", fserrors.ErrHomebrewManaged)
	var code int
	got := captureStderr(t, func() { code = renderError(err, false) })
	if code != 39 {
		t.Errorf("exit code = %d, want 39", code)
	}
	for _, want := range []string{
		"This fsend is managed by a package manager. [E039]",
		"uninstall it with: brew uninstall fsend",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"Remove the binary by hand", "reinstall", "path is printed above"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("contradictory boilerplate %q leaked in:\n%s", unwanted, got)
		}
	}
}

// The root refusal renders as E040 with the opt-in command as a block at
// the bottom, mirroring the installer's refusal — and without E033's
// "check your internet connection" advice, which would be wrong here.
func TestRenderError_UpdateRootRefused(t *testing.T) {
	var code int
	got := captureStderr(t, func() { code = renderError(fserrors.ErrUpdateRootRefused, false) })
	if code != 40 {
		t.Errorf("exit code = %d, want 40", code)
	}
	for _, want := range []string{
		"Refusing to update as root — fsend installs per-user. [E040]",
		"to update anyway, run:",
		"FSEND_ALLOW_ROOT=1 fsend --update",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"internet connection", "reinstall"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("E033 boilerplate %q leaked in:\n%s", unwanted, got)
		}
	}
}

// A broken pipe on a stdout payload path (`--preview | head`, `--out - | ...`)
// exits silently with the shell convention 128+SIGPIPE.
func TestRenderError_BrokenPipeExitsSilently141(t *testing.T) {
	err := fmt.Errorf("write /dev/stdout: %w", syscall.EPIPE)
	var code int
	got := captureStderr(t, func() { code = renderError(err, true) })
	if code != 141 {
		t.Errorf("exit code = %d, want 141", code)
	}
	if got != "" {
		t.Errorf("expected silent exit, got:\n%s", got)
	}
}

// Usage errors never get a DEBUG wrap chain: the debug detail for a parse
// failure is the parse error itself, and debugRequested scans raw os.Args —
// possibly the very flag cobra just rejected (`fsend server --debug`).
func TestRenderError_UsageSuppressesDebugChain(t *testing.T) {
	err := fmt.Errorf("%w: unknown flag: --bogus", fserrors.ErrUsage)
	got := captureStderr(t, func() { _ = renderError(err, true) })
	if strings.Contains(got, "DEBUG:") {
		t.Errorf("usage error must not print a DEBUG chain, got:\n%s", got)
	}
}

// The DEBUG chain can carry a peer's ErrorFrame message, so it goes through
// sanitizeForDisplay like every other displayed peer string.
func TestRenderError_DebugChainSanitized(t *testing.T) {
	err := fmt.Errorf("%w: peer says \x1b[31mred\u202ehidden", fserrors.ErrProtocolError)
	got := captureStderr(t, func() { _ = renderError(err, true) })
	if !strings.Contains(got, "DEBUG:") {
		t.Fatalf("expected a DEBUG chain, got:\n%s", got)
	}
	if strings.Contains(got, "\x1b") || strings.Contains(got, "\u202e") {
		t.Errorf("DEBUG chain leaked control/bidi characters:\n%q", got)
	}
}

// captureStderr redirects os.Stderr to a pipe for the duration of fn,
// then returns whatever was written. Used by tests of helpers that
// print to stderr (printPath, printCurrentServer, retryNoticeFor, ...).
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	done := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	fn()
	_ = w.Close()
	os.Stderr = old
	return <-done
}

// captureStdout is the stdout twin of captureStderr, for helpers whose
// output is a query answer (printCurrentServer's data lines).
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	fn()
	_ = w.Close()
	os.Stdout = old
	return <-done
}

// ---------------------------------------------------------------------------
// main.go debugRequested
// ---------------------------------------------------------------------------

func TestDebugRequested(t *testing.T) {
	savedArgs := os.Args
	savedEnv, hadEnv := os.LookupEnv("FSEND_DEBUG")
	t.Cleanup(func() {
		os.Args = savedArgs
		if hadEnv {
			_ = os.Setenv("FSEND_DEBUG", savedEnv)
		} else {
			_ = os.Unsetenv("FSEND_DEBUG")
		}
	})

	for _, tc := range []struct {
		name string
		env  string
		args []string
		want bool
	}{
		{"none", "", []string{"fsend"}, false},
		{"env 1", "1", []string{"fsend"}, true},
		{"env true", "true", []string{"fsend"}, true},
		{"env 0", "0", []string{"fsend"}, false},
		{"env false", "false", []string{"fsend"}, false},
		{"flag", "", []string{"fsend", "--debug", "file.txt"}, true},
		{"flag past --", "", []string{"fsend", "--", "--debug"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.env == "" {
				_ = os.Unsetenv("FSEND_DEBUG")
			} else {
				_ = os.Setenv("FSEND_DEBUG", tc.env)
			}
			os.Args = tc.args
			if got := debugRequested(); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// argsHaveFlag honours the bare and valued (--json=true) spellings, stops at
// --, and — like pflag — lets the last occurrence win when a flag repeats.
func TestArgsHaveFlag(t *testing.T) {
	savedArgs := os.Args
	t.Cleanup(func() { os.Args = savedArgs })

	for _, tc := range []struct {
		name string
		args []string
		want bool
	}{
		{"absent", []string{"fsend", "file.txt"}, false},
		{"bare", []string{"fsend", "--json"}, true},
		{"valued true", []string{"fsend", "--json=true"}, true},
		{"valued 1", []string{"fsend", "--json=1"}, true},
		{"valued false", []string{"fsend", "--json=false"}, false},
		{"valued garbage", []string{"fsend", "--json=maybe"}, false},
		{"past --", []string{"fsend", "--", "--json"}, false},
		{"last wins false", []string{"fsend", "--json", "--json=false"}, false},
		{"last wins true", []string{"fsend", "--json=false", "--json"}, true},
		{"not a prefix match", []string{"fsend", "--jsonx"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			os.Args = tc.args
			if got := argsHaveFlag("--json"); got != tc.want {
				t.Errorf("argsHaveFlag(--json) with %v = %v, want %v", tc.args, got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// root.go applyEnvFallbacks
// ---------------------------------------------------------------------------

func TestApplyEnvFallbacks_FSEND_PASSWORD(t *testing.T) {
	saved, had := os.LookupEnv("FSEND_PASSWORD")
	t.Cleanup(func() {
		if had {
			_ = os.Setenv("FSEND_PASSWORD", saved)
		} else {
			_ = os.Unsetenv("FSEND_PASSWORD")
		}
	})

	c := rootCmd()
	_ = os.Setenv("FSEND_PASSWORD", "from-env")
	f := &flags{}
	_ = applyEnvFallbacks(f, c)
	if f.passArg != "from-env" {
		t.Errorf("env not applied: %q", f.passArg)
	}

	// When the flag is already "changed", env is ignored — sender's
	// explicit --password must win.
	c2 := rootCmd()
	if err := c2.Flags().Set("password", "from-flag"); err != nil {
		t.Fatal(err)
	}
	f2 := &flags{passArg: "from-flag"}
	_ = applyEnvFallbacks(f2, c2)
	if f2.passArg != "from-flag" {
		t.Errorf("flag should win: %q", f2.passArg)
	}
}

// ---------------------------------------------------------------------------
// internet.go signalingClient builder
// ---------------------------------------------------------------------------

func TestSignalingClient_SchemeSelection(t *testing.T) {
	// localhost → http://.
	cfg := &config.Config{Server: "127.0.0.1:8080"}
	c, addr, err := signalingClient(cfg)
	if err != nil || c == nil || addr != "127.0.0.1:8080" {
		t.Fatalf("loopback: c=%v addr=%q err=%v", c, addr, err)
	}

	// Non-local → https://.
	cfg = &config.Config{Server: "fs.example.com:443"}
	if _, addr, _ := signalingClient(cfg); addr != "fs.example.com:443" {
		t.Errorf("remote addr: %q", addr)
	}

	// Pre-prefixed URL is kept verbatim.
	cfg = &config.Config{Server: "https://fs.example.com:443"}
	_, addr, _ = signalingClient(cfg)
	if addr != "https://fs.example.com:443" {
		t.Errorf("prefixed addr should be preserved: %q", addr)
	}
}

// ---------------------------------------------------------------------------
// connect.go printCurrentServer
// ---------------------------------------------------------------------------

func TestPrintCurrentServer_DefaultAndCustom(t *testing.T) {
	// The query's answer rides stdout (scriptable, `fsend --connect |
	// grep`); the guidance lines stay on stderr. Lock the split in.
	var guidance string
	answer := captureStdout(t, func() {
		guidance = captureStderr(t, func() {
			printCurrentServer(&config.Config{})
		})
	})
	if !strings.Contains(answer, "default") || !strings.Contains(answer, config.DefaultServer) {
		t.Errorf("default rendering missing markers on stdout:\n%s", answer)
	}
	if !strings.Contains(guidance, "Set a custom server") {
		t.Errorf("guidance missing from stderr:\n%s", guidance)
	}

	answer = captureStdout(t, func() {
		guidance = captureStderr(t, func() {
			printCurrentServer(&config.Config{Server: "relay.example.com:443", ServerPassword: "x"})
		})
	})
	if !strings.Contains(answer, "relay.example.com:443") || !strings.Contains(answer, "password set") {
		t.Errorf("custom rendering missing markers on stdout:\n%s", answer)
	}
	if !strings.Contains(guidance, "Revert to the default") {
		t.Errorf("guidance missing from stderr:\n%s", guidance)
	}
}

// ---------------------------------------------------------------------------
// internet.go retryNoticeFor
// ---------------------------------------------------------------------------

func TestRetryNoticeFor_QuietReturnsNil(t *testing.T) {
	if fn := retryNoticeFor(&flags{quiet: true}); fn != nil {
		t.Errorf("quiet mode should disable retry notice, got non-nil callback %p", fn)
	}
}

func TestRetryNoticeFor_PrintsAttempt(t *testing.T) {
	fn := retryNoticeFor(&flags{})
	if fn == nil {
		t.Fatal("non-quiet must return a callback")
	}
	got := captureStderr(t, func() {
		fn(2, time.Second, errors.New("transient: idle timeout"))
	})
	if !strings.Contains(got, "interrupted") || !strings.Contains(got, "2/") {
		t.Errorf("notice missing markers:\n%s", got)
	}
	// --debug mode includes the wrapped error in parentheses.
	debugGot := captureStderr(t, func() {
		retryNoticeFor(&flags{debug: true})(2, time.Second, errors.New("transient: idle timeout"))
	})
	if !strings.Contains(debugGot, "idle timeout") {
		t.Errorf("debug should expose underlying error:\n%s", debugGot)
	}
}

// ---------------------------------------------------------------------------
// send.go collectPlan
// ---------------------------------------------------------------------------

func TestCollectPlan_SingleFile(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(fp, []byte("body"), 0o644); err != nil {
		t.Fatal(err)
	}
	plan, err := collectPlan(&flags{}, []string{fp})
	if err != nil {
		t.Fatal(err)
	}
	if plan.mode != wire.ModeFiles || plan.label != "f.txt" || plan.totalBytes != 4 {
		t.Errorf("plan = %+v", plan)
	}
	if plan.totalFiles != 1 {
		t.Errorf("totalFiles = %d, want 1", plan.totalFiles)
	}
}

func TestCollectPlan_Directory(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "proj")
	if err := os.MkdirAll(filepath.Join(sub, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "nested", "g.txt"), []byte("yy"), 0o644); err != nil {
		t.Fatal(err)
	}
	plan, err := collectPlan(&flags{}, []string{sub})
	if err != nil {
		t.Fatal(err)
	}
	if plan.mode != wire.ModeFiles || plan.label != "proj/" {
		t.Errorf("plan = %+v", plan)
	}
	if plan.totalFiles != 2 { // two regular files; dirs not counted
		t.Errorf("totalFiles = %d, want 2", plan.totalFiles)
	}
}

// Sending the contents of an empty folder is a no-op; fail fast rather than
// generate a code and wait on a receiver for nothing.
func TestCollectPlan_EmptyContentsErrors(t *testing.T) {
	dir := t.TempDir() // empty
	// Literal "<dir>/." (not filepath.Join, which would clean the "." away) —
	// this is what a shell passes for a contents send.
	_, err := collectPlan(&flags{}, []string{dir + "/."})
	if !errors.Is(err, fserrors.ErrUsage) {
		t.Fatalf("empty contents send: err = %v, want ErrUsage", err)
	}
	// But sending the empty folder itself (wrapped) is allowed — it recreates
	// the directory on the receiver.
	if _, err := collectPlan(&flags{}, []string{dir}); err != nil {
		t.Fatalf("sending an empty folder (wrapped) should be allowed: %v", err)
	}
}

// --exclude only applies when a directory is among the inputs.
func TestCollectPlan_ExcludeWithoutDirectory(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(fp, []byte("body"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		f     *flags
		paths []string
	}{
		{"plain_file", &flags{excludes: []string{"*.log"}}, []string{fp}},
		{"text", &flags{excludes: []string{"*.log"}, textArg: "hi"}, nil},
		{"stdin", &flags{excludes: []string{"*.log"}}, []string{"-"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := collectPlan(tc.f, tc.paths)
			if !errors.Is(err, fserrors.ErrUsage) {
				t.Fatalf("err = %v, want ErrUsage", err)
			}
		})
	}
	if _, err := collectPlan(&flags{excludes: []string{"*.log"}}, []string{dir}); err != nil {
		t.Fatalf("directory with --exclude must not error: %v", err)
	}
}

// ---------------------------------------------------------------------------
// prompts.go readLine
// ---------------------------------------------------------------------------

func TestReadLine_BasicCases(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		eof      bool
	}{
		{"yes\n", "yes", false},
		{"  Y \n", "y", false},
		{"NO\r\n", "no", false},
		{"n", "n", false}, // unterminated final line is still an answer
		{"", "", true},    // closed stdin must be distinguishable from bare Enter
	} {
		got, eof := readLine(strings.NewReader(tc.in))
		if got != tc.want || eof != tc.eof {
			t.Errorf("readLine(%q) = (%q, %v), want (%q, %v)", tc.in, got, eof, tc.want, tc.eof)
		}
	}
}

// ---------------------------------------------------------------------------
// receive.go promptAccept under --yes / --quiet
// ---------------------------------------------------------------------------

func filesHello() wire.SenderHello {
	return wire.SenderHello{Mode: wire.ModeFiles, DisplayName: "proj/"}
}

// oneFileSummary is a realistic single-file classification for prompt tests
// that only care about chips/wording, not the file list (one file shows no
// preview rows). Carries OfferedBytes/Files so the headline renders sanely.
func oneFileSummary() transfer.ClassifySummary {
	const size = 1024
	return transfer.ClassifySummary{
		Total: 1, NewItems: 1, BytesToRecv: size, OfferedBytes: size,
		Files: []transfer.SummaryEntry{{RelativePath: "file.bin", Size: size, Status: "new", Type: wire.EntryFile}},
	}
}

func TestPromptAccept_QuietRequiresYes(t *testing.T) {
	h := filesHello()
	sum := transfer.ClassifySummary{Total: 1, NewItems: 1, BytesToRecv: 1}
	ui := newReceiverUI(context.Background(), &flags{quiet: true}, "/tmp", false, mustLANInfo())
	if ui.promptAccept(h, sum) {
		t.Error("quiet without --yes must decline")
	}
	ui = newReceiverUI(context.Background(), &flags{quiet: true, yes: true}, "/tmp", false, mustLANInfo())
	if !ui.promptAccept(h, sum) {
		t.Error("quiet + --yes must accept")
	}
}

func TestPromptAccept_YesAccepts(t *testing.T) {
	for _, h := range []wire.SenderHello{
		filesHello(),
		{Mode: wire.ModeStream, IsText: true, DisplayName: "msg.txt"},
		{Mode: wire.ModeStream, DisplayName: "stdin"},
	} {
		got := captureStderr(t, func() {
			ui := newReceiverUI(context.Background(), &flags{yes: true}, "/tmp", false, mustLANInfo())
			if !ui.promptAccept(h, oneFileSummary()) {
				t.Errorf("--yes must accept hello %+v", h)
			}
		})
		if !strings.Contains(got, "Incoming") {
			t.Errorf("prompt block missing:\n%s", got)
		}
	}
}

// The headline reconciles the offered total (agrees with the sender) with
// what will actually transfer ("X of Y") and surfaces the conflict count,
// which must survive even when the differing files are too small to appear in
// the size-ranked preview rows.
func TestPromptAccept_HeadlineReconcilesOfferedAndNet(t *testing.T) {
	got := captureStderr(t, func() {
		ui := newReceiverUI(context.Background(), &flags{yes: true}, "/tmp", false, mustLANInfo())
		_ = ui.promptAccept(filesHello(), transfer.ClassifySummary{
			Total: 10, NewItems: 3, Identical: 6, Differing: 1,
			OfferedBytes: 1_200_000_000, BytesToRecv: 307_000_000, DifferingBytes: 5,
			Files: []transfer.SummaryEntry{
				{RelativePath: "a.bin", Size: 900_000_000, Status: "new", Type: wire.EntryFile},
				{RelativePath: "b.bin", Size: 307_000_000, Status: "new", Type: wire.EntryFile},
			},
		})
	})
	for _, want := range []string{"307 MB left of 1.2 GB", "1 differs"} {
		if !strings.Contains(got, want) {
			t.Errorf("headline missing %q:\n%s", want, got)
		}
	}
	// The old stacked breakdown line must be gone.
	if strings.Contains(got, "3 new") || strings.Contains(got, "6 up to date") {
		t.Errorf("stacked breakdown line should be removed:\n%s", got)
	}
}

// A summary with kept-back files must not read as an unqualified success:
// warn glyph, and the headline counts what was written, not what was offered.
func TestFinishReceive_KeptFilesGetHonestSummary(t *testing.T) {
	ui := newReceiverUI(context.Background(), &flags{}, "/tmp", false, mustLANInfo())
	h := wire.SenderHello{Mode: wire.ModeFiles, DisplayName: "2 files"}
	ui.hello = &h
	ui.kept = 1
	ui.skippedSame = 1
	got := captureStderr(t, func() {
		if err := finishReceive(ui.f, ui, time.Second); !errors.Is(err, fserrors.ErrTargetExists) {
			t.Errorf("finishReceive error = %v, want ErrTargetExists", err)
		}
	})
	if want := uxlog.Warn() + " Kept 1 file of yours that differs · 1 up to date · nothing saved"; !strings.Contains(got, want) {
		t.Errorf("summary missing %q:\n%s", want, got)
	}
	if strings.Contains(got, uxlog.Check()) {
		t.Errorf("kept-back summary must not carry the success glyph:\n%s", got)
	}
}

// Choosing "skip" at the existing-files prompt is a decision: the summary is
// informational and the exit is 0, not E013.
func TestFinishReceive_SkipByChoiceExitsZero(t *testing.T) {
	ui := newReceiverUI(context.Background(), &flags{}, "/tmp", false, mustLANInfo())
	h := wire.SenderHello{Mode: wire.ModeFiles, DisplayName: "2 files"}
	ui.hello = &h
	ui.kept = 1
	ui.keptByChoice = true
	ui.onFileDone("/tmp/a.bin", "")
	got := captureStderr(t, func() {
		if err := finishReceive(ui.f, ui, time.Second); err != nil {
			t.Errorf("finishReceive error = %v, want nil after a deliberate skip", err)
		}
	})
	if !strings.Contains(got, uxlog.Info()+" Saved 1 of 2 files") {
		t.Errorf("deliberate skip should render as info:\n%s", got)
	}
}

// Entries the engine couldn't save (unreadable at the sender, unplaceable
// here) are listed and make the exit E050.
func TestFinishReceive_NotSavedListedAndE050(t *testing.T) {
	ui := newReceiverUI(context.Background(), &flags{}, "/tmp", false, mustLANInfo())
	h := wire.SenderHello{Mode: wire.ModeFiles, DisplayName: "2 files"}
	ui.hello = &h
	ui.onFileDone("/tmp/a.bin", "")
	ui.onEntrySkipped("Readme.md", "same name as \"README.md\" on this filesystem")
	got := captureStderr(t, func() {
		if err := finishReceive(ui.f, ui, time.Second); !errors.Is(err, fserrors.ErrFilesSkipped) {
			t.Errorf("finishReceive error = %v, want ErrFilesSkipped", err)
		}
	})
	for _, want := range []string{"Saved 1 of 2 files", "Readme.md — same name as"} {
		if !strings.Contains(got, want) {
			t.Errorf("summary missing %q:\n%s", want, got)
		}
	}
}

// A transient drop mid-transfer retries with the same receiverUI. The retry
// reclassifies against disk and re-fires the tally callbacks, so without a
// reset the counts accumulate across attempts and the headline lies ("Saved 3
// of 7" for a 4-file offer). resetAttemptCounts must leave the final attempt's
// view as the whole truth.
func TestFinishReceive_CountsResetAcrossRetry(t *testing.T) {
	ui := newReceiverUI(context.Background(), &flags{}, "/tmp", false, mustLANInfo())
	h := wire.SenderHello{Mode: wire.ModeFiles, DisplayName: "4 files"}
	ui.hello = &h

	// Attempt 1: two files land, one differing file kept, then a drop.
	ui.onFileDone("a.bin", "aa")
	ui.onFileDone("e.txt", "ee")
	ui.onConflictKept("c.bin")

	// Retry: the loop resets before re-running the transfer.
	ui.resetAttemptCounts()

	// Attempt 2 (succeeds): the two already-landed files are now identical, the
	// interrupted one lands, the differing one is kept again.
	ui.onSkip(0)
	ui.onSkip(1)
	ui.onFileDone("zz.bin", "zz")
	ui.onConflictKept("c.bin")

	got := captureStderr(t, func() {
		if err := finishReceive(ui.f, ui, time.Second); !errors.Is(err, fserrors.ErrTargetExists) {
			t.Errorf("finishReceive error = %v, want ErrTargetExists", err)
		}
	})
	// 1 saved this attempt, of 4 total (1 saved + 2 identical + 1 kept) — not
	// the accumulated "1 of 7".
	if want := "Saved 1 of 4 files"; !strings.Contains(got, want) {
		t.Errorf("summary missing %q:\n%s", want, got)
	}
}

func TestDifferVerb(t *testing.T) {
	if got := differVerb(1); got != "differs" {
		t.Errorf("differVerb(1) = %q", got)
	}
	if got := differVerb(2); got != "differ" {
		t.Errorf("differVerb(2) = %q", got)
	}
}

// --yes answers the accept prompt only: differing files are still kept, and
// the summary says so once with the remedy, so the accept line stays quiet.
func TestPromptAccept_YesWarnsOnlyInSummary(t *testing.T) {
	differ := transfer.ClassifySummary{
		Total: 2, Identical: 1, Differing: 1,
		OfferedBytes: 2048, DifferingBytes: 1024,
		Files: []transfer.SummaryEntry{
			{RelativePath: "a.bin", Size: 1024, Status: "identical", Type: wire.EntryFile},
			{RelativePath: "b.bin", Size: 1024, Status: "differs", Type: wire.EntryFile},
		},
	}
	got := captureStderr(t, func() {
		ui := newReceiverUI(context.Background(), &flags{yes: true}, "/tmp", false, mustLANInfo())
		_ = ui.promptAccept(filesHello(), differ)
	})
	if strings.Contains(got, uxlog.Warn()) || strings.Contains(got, "--overwrite") {
		t.Errorf("--yes accept must not warn ahead of the summary:\n%s", got)
	}
}

// A text payload with no trailing newline must not let the stderr summary
// butt against it when both streams share a sink (2>&1, CI logs) — the line
// break goes to stderr, keeping the piped stdout bytes exact. When stderr is
// a different sink (the terminal), that break would only render as a stray
// blank line before the summary, so it must stay away.
func TestPrintTextPayload_BreaksLineForSharedSinkOnly(t *testing.T) {
	// Separate sinks: exact stdout bytes, silent stderr. Real files, not
	// os.Pipe: Windows pipes carry no file IDs, so two distinct pipes
	// compare as the same sink (see the sameSink comment).
	dir := t.TempDir()
	outF, err := os.Create(filepath.Join(dir, "out"))
	if err != nil {
		t.Fatal(err)
	}
	errF, err := os.Create(filepath.Join(dir, "err"))
	if err != nil {
		t.Fatal(err)
	}
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = outF, errF
	perr := printTextPayload("no-newline")
	os.Stdout, os.Stderr = oldOut, oldErr
	_ = outF.Close()
	_ = errF.Close()
	if perr != nil {
		t.Fatalf("printTextPayload: %v", perr)
	}
	if b, _ := os.ReadFile(outF.Name()); string(b) != "no-newline" {
		t.Errorf("piped stdout must carry the exact bytes, got %q", string(b))
	}
	if b, _ := os.ReadFile(errF.Name()); string(b) != "" {
		t.Errorf("separate stderr must stay silent, got %q", string(b))
	}

	// Shared sink (2>&1): the break lands after the payload.
	shared := filepath.Join(t.TempDir(), "sink")
	f, err := os.OpenFile(shared, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	oldOut, oldErr = os.Stdout, os.Stderr
	os.Stdout, os.Stderr = f, f
	perr = printTextPayload("no-newline")
	os.Stdout, os.Stderr = oldOut, oldErr
	_ = f.Close()
	if perr != nil {
		t.Fatalf("printTextPayload: %v", perr)
	}
	b, err := os.ReadFile(shared)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "no-newline\n" {
		t.Errorf("shared sink must get the break, got %q", string(b))
	}

	// A newline-terminated payload needs no break anywhere.
	stderr := captureStderr(t, func() {
		_ = captureStdout(t, func() { _ = printTextPayload("clean\n") })
	})
	if stderr != "" {
		t.Errorf("newline-terminated payload must not emit a break, got %q", stderr)
	}
}

// The cancel record is kept only when bytes actually landed — a Ctrl-C at
// the accept prompt has no partial to speak of — and stays out of --quiet;
// renderError prints it under "Cancelled at N%".
func TestPrintCancelKeptHint(t *testing.T) {
	t.Cleanup(func() { cancelKept, errorRole, receiveResume = nil, "", "" })
	moved := newReceiverUI(context.Background(), &flags{}, "/tmp", false, mustLANInfo())
	moved.total, moved.bytesHint = 1024, 4096
	cancelKept = nil
	printCancelKeptHint(moved.f, moved)
	if cancelKept == nil || cancelKept.pct != 25 {
		t.Fatalf("expected a cancel record at 25%%, got %+v", cancelKept)
	}
	errorRole, receiveResume = "receiver", "fsend abc-defg-jkm"
	got := captureStderr(t, func() { renderError(fserrors.ErrUserCancelled, false) })
	for _, want := range []string{"Cancelled at 25%", "Partial data kept in", "Resume while the sender waits: fsend abc-defg-jkm"} {
		if !strings.Contains(got, want) {
			t.Errorf("cancel block missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "[E026]") {
		t.Errorf("a Ctrl-C carries no code:\n%s", got)
	}

	for _, ui := range []*receiverUI{
		newReceiverUI(context.Background(), &flags{}, "/tmp", false, mustLANInfo()),
		newReceiverUI(context.Background(), &flags{quiet: true}, "/tmp", false, mustLANInfo()),
	} {
		if ui.f.quiet {
			ui.total = 1024
		}
		cancelKept = nil
		printCancelKeptHint(ui.f, ui)
		if cancelKept != nil {
			t.Errorf("quiet=%v moved=%d: no record expected", ui.f.quiet, ui.total)
		}
	}
}

func TestSummaryDetail_ResumeShowsMovedAndHonestRate(t *testing.T) {
	// 200 MB total, 50 MB moved in 1s → size annotated with the moved
	// clause and the rate computed from moved, not total.
	total, moved := int64(200_000_000), int64(50_000_000)
	line := summaryDetail(total, moved, "sent", time.Second, mustLANInfo())
	if !strings.Contains(line, "50 MB of 200 MB sent") {
		t.Errorf("missing moved clause: %s", line)
	}
	if !strings.Contains(line, "50.0 MB/s") {
		t.Errorf("rate must derive from moved bytes: %s", line)
	}
	// Non-resumed: no annotation, rate from the full size.
	line = summaryDetail(total, total, "sent", time.Second, mustLANInfo())
	if strings.Contains(line, "sent") || !strings.Contains(line, "200.0 MB/s") {
		t.Errorf("non-resumed summary changed shape: %s", line)
	}
}

func TestPromptAccept_PasswordChipRendered(t *testing.T) {
	got := captureStderr(t, func() {
		h := wire.SenderHello{Mode: wire.ModeFiles, DisplayName: "proj/", HasPassword: true}
		ui := newReceiverUI(context.Background(), &flags{yes: true}, "/tmp", false, mustLANInfo())
		_ = ui.promptAccept(h, oneFileSummary())
	})
	if !strings.Contains(got, "password required") {
		t.Errorf("expected password chip, got:\n%s", got)
	}
}

// ---------------------------------------------------------------------------
// internet.go printPath
// ---------------------------------------------------------------------------

func TestPrintPath_QuietSuppressed(t *testing.T) {
	// Build a minimal connpath.Info via the public constructor.
	got := captureStderr(t, func() {
		printPath(&flags{quiet: true}, mustLANInfo())
	})
	if got != "" {
		t.Errorf("--quiet should suppress, got %q", got)
	}
}

// The path now rides inline on the connected/incoming lines, so the
// standalone headline is --debug only — even for relay.
func TestPrintPath_DebugOnly(t *testing.T) {
	relay := connpath.FromRelay("relay.example.com:443")
	if got := captureStderr(t, func() { printPath(&flags{}, relay) }); got != "" {
		t.Errorf("non-debug should print nothing, got %q", got)
	}
	got := captureStderr(t, func() { printPath(&flags{debug: true}, relay) })
	if !strings.Contains(got, "relay via relay.example.com:443") {
		t.Errorf("debug headline missing:\n%s", got)
	}
	got = captureStderr(t, func() { printPath(&flags{debug: true}, connpath.FromICE("srflx", "host")) })
	if !strings.Contains(got, "ICE candidate pair: srflx → host") {
		t.Errorf("debug ICE detail missing:\n%s", got)
	}
}

// Route transparency: the accept prompt names the path for every kind.
func TestPromptAccept_PathChipShown(t *testing.T) {
	cases := []struct {
		info connpath.Info
		want string
	}{
		{connpath.FromLAN(), "local network"},
		{connpath.FromICE("srflx", "host"), "direct"},
		{connpath.FromRelay("relay.example.com:443"), "relay via relay.example.com:443"},
	}
	for _, c := range cases {
		got := captureStderr(t, func() {
			ui := newReceiverUI(context.Background(), &flags{yes: true}, "/tmp", false, c.info)
			_ = ui.promptAccept(filesHello(), oneFileSummary())
		})
		if !strings.Contains(got, "Incoming ") || !strings.Contains(got, c.want) {
			t.Errorf("prompt missing path chip %q:\n%s", c.want, got)
		}
	}
}

// resolveOutDir creates a missing --out directory (mkdir -p), accepts an
// existing one, and rejects a path that exists but isn't a directory.
func TestResolveOutDir(t *testing.T) {
	base := t.TempDir()

	t.Run("creates_missing_nested", func(t *testing.T) {
		want := filepath.Join(base, "a", "b", "c")
		dir, sink, err := resolveOutDir(&flags{outDir: want})
		if err != nil || sink {
			t.Fatalf("got (%q, sink=%v, %v), want created dir", dir, sink, err)
		}
		if st, statErr := os.Stat(want); statErr != nil || !st.IsDir() {
			t.Fatalf("--out dir was not created: %v", statErr)
		}
	})

	t.Run("accepts_existing", func(t *testing.T) {
		if _, _, err := resolveOutDir(&flags{outDir: base}); err != nil {
			t.Fatalf("existing dir rejected: %v", err)
		}
	})

	t.Run("rejects_file", func(t *testing.T) {
		file := filepath.Join(base, "file.txt")
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, _, err := resolveOutDir(&flags{outDir: file})
		if !errors.Is(err, fserrors.ErrUsage) || !strings.Contains(err.Error(), "not a directory") {
			t.Fatalf("got %v, want ErrUsage 'not a directory'", err)
		}
	})

	t.Run("stdout_sink", func(t *testing.T) {
		_, sink, err := resolveOutDir(&flags{outDir: "-"})
		if err != nil || !sink {
			t.Fatalf("got (sink=%v, %v), want sink=true", sink, err)
		}
	})
}

// With zero bytes moved the elapsed figure is prompt dwell or connection
// wall time, not a transfer duration — it must not render. The moved
// clause is likewise noise at 0 B ("(0 B sent)" after "Sent").
func TestSummaryDetail_ZeroMovedOmitsDuration(t *testing.T) {
	line := summaryDetail(4096, 0, "sent", 5800*time.Millisecond, mustLANInfo())
	if strings.Contains(line, "5.8 s") {
		t.Errorf("0 B moved must not show a duration: %s", line)
	}
	if strings.Contains(line, "sent") {
		t.Errorf("0 B moved must not show a moved clause: %s", line)
	}
	if !strings.Contains(line, "4.1 KB") {
		t.Errorf("size clause changed shape: %s", line)
	}
}

// An all-skipped send (receiver already had everything) must mirror the
// receiver's "Already up to date", not the self-contradictory
// "Sent · (0 B sent)". Kept files still win over the up-to-date headline.
func TestPrintSendSummary_AllSkippedReadsUpToDate(t *testing.T) {
	got := captureStderr(t, func() {
		printSendSummary(&flags{}, "f.txt", 4096, senderStats{skippedFiles: 1}, time.Millisecond, mustLANInfo())
	})
	if !strings.Contains(got, "Already up to date") || strings.Contains(got, "unchanged") {
		t.Errorf("all-skipped summary must read up to date, and say it once: %q", got)
	}
	if strings.Contains(got, "Sent") || strings.Contains(got, "0 B") {
		t.Errorf("no byte counter on an up-to-date no-op: %q", got)
	}

	// Kept files: still the "Nothing sent" warning path.
	got = captureStderr(t, func() {
		printSendSummary(&flags{}, "f.txt", 4096, senderStats{skippedFiles: 1, keptFiles: 1}, time.Millisecond, mustLANInfo())
	})
	if !strings.Contains(got, "Nothing sent") || !strings.Contains(got, "1 kept by the receiver") {
		t.Errorf("kept-file summary changed shape: %q", got)
	}
}

// Files kept without asking (--yes) get the remedy once, in the summary,
// with E013; after the user's own "skip" it must not appear at all. The glyph tracks who
// decided: warn for the silent auto-keep, info for the user's own "n".
func TestPrintRecvSummary_KeptCarriesNoFlagAdvice(t *testing.T) {
	keptReported = false
	t.Cleanup(func() { keptReported = false })
	autoKept := captureStderr(t, func() {
		printRecvSummary(&flags{}, "", 0, 0, 0, false, 1, 0, false, time.Second, mustLANInfo())
	})
	if strings.Count(autoKept, "--overwrite") != 1 || strings.Count(autoKept, "[E013]") != 1 {
		t.Errorf("auto-kept summary must give the remedy and E013 once: %q", autoKept)
	}
	if strings.Count(autoKept, uxlog.Warn()) != 1 || strings.Contains(autoKept, uxlog.Cross()) {
		t.Errorf("auto-kept summary must carry one warning and no failure: %q", autoKept)
	}
	if !keptReported {
		t.Error("renderError must learn that the summary covered E013")
	}

	byChoice := captureStderr(t, func() {
		printRecvSummary(&flags{}, "Saved 0 of 1 file to /tmp", 0, 0, 0, false, 1, 0, true, time.Second, mustLANInfo())
	})
	if strings.Contains(byChoice, "--overwrite") || !strings.Contains(byChoice, uxlog.Info()) {
		t.Errorf("kept-by-choice must render as the user's decision: %q", byChoice)
	}
	// Prompt dwell must not masquerade as a transfer duration.
	if strings.Contains(byChoice, "1.0 s") {
		t.Errorf("0 B moved must not show a duration: %q", byChoice)
	}
}

// A stream's total is 0 until EOF; the summary must report the moved
// bytes as the size, not "0 B".
func TestSummaryDetail_UnknownTotalUsesMoved(t *testing.T) {
	line := summaryDetail(0, 15_000_000, "sent", 3*time.Second, mustLANInfo())
	if !strings.Contains(line, "15 MB") || strings.Contains(line, "0 B") {
		t.Errorf("stream summary should carry the moved size: %s", line)
	}
	if strings.Contains(line, "sent") {
		t.Errorf("no resume clause expected for a stream: %s", line)
	}
}

// The summary is an outcome line plus faint detail lines, each short: with
// a 16-character device name no line passes 60 columns, and a moved figure
// that rounds like the total is not repeated ("300 MB (300 MB sent)").
func TestPrintSendSummary_TwoShortLines(t *testing.T) {
	t.Cleanup(func() { sendState = sessionState{} })
	sendState.setPeer("Pols-MacBook-Pro")
	got := captureStderr(t, func() {
		printSendSummary(&flags{}, "backup.zip", 300_000_000,
			senderStats{moved: 299_990_000, skippedFiles: 11, keptFiles: 3}, 4900*time.Millisecond, mustLANInfo())
	})
	want := []string{
		"[OK] Sent backup.zip to Pols-MacBook-Pro",
		"  300 MB · 4.9 s · 61.2 MB/s · local network",
		"  8 already there · 3 kept by the receiver",
	}
	lines := strings.Split(strings.TrimRight(got, "\n"), "\n")
	for i, w := range want {
		if i >= len(lines) || lines[i] != w {
			t.Fatalf("summary =\n%s\nwant line %d = %q", got, i, w)
		}
	}
	for _, l := range lines {
		if n := utf8.RuneCountInString(l); n > 60 {
			t.Errorf("line is %d columns: %q", n, l)
		}
	}
}

// The summaries say what was actually checked and, for a clean transfer,
// state plainly that everything arrived. A partial transfer keeps the
// count without claiming all.
func TestSummaries_ReportVerifiedFiles(t *testing.T) {
	sent := captureStderr(t, func() {
		printSendSummary(&flags{}, "f.txt", 4096,
			senderStats{moved: 4096, verified: 1, allTransferred: true}, time.Second, mustLANInfo())
	})
	if !strings.Contains(sent, "All files transferred · 1 file verified (BLAKE3)") {
		t.Errorf("sender summary missing the all-files confirmation: %q", sent)
	}

	received := captureStderr(t, func() {
		printRecvSummary(&flags{}, "Saved f.txt to ./out", 4096, 4096, 1, true, 0, 0, false, time.Second, mustLANInfo())
	})
	if !strings.Contains(received, "All files received · 1 file verified (BLAKE3)") {
		t.Errorf("receiver summary missing the all-files confirmation: %q", received)
	}

	// Partial transfer: the count is still there, but no "all files" claim.
	partial := captureStderr(t, func() {
		printSendSummary(&flags{}, "f.txt", 4096,
			senderStats{moved: 4096, verified: 1, skippedFiles: 2}, time.Second, mustLANInfo())
	})
	if strings.Contains(partial, "All files transferred") || !strings.Contains(partial, "1 file verified (BLAKE3)") {
		t.Errorf("partial summary must count without claiming all: %q", partial)
	}

	// No count from an old receiver: say nothing rather than "0 files
	// verified", which would read like a failure.
	old := captureStderr(t, func() {
		printSendSummary(&flags{}, "f.txt", 4096, senderStats{moved: 4096}, time.Second, mustLANInfo())
	})
	if strings.Contains(old, "verified") {
		t.Errorf("summary invented a verification line without a count: %q", old)
	}
}

// "No sender" from a device with a wrong clock names the clock, keeping
// E002's exit code.
func TestRenderError_ClockSkew(t *testing.T) {
	err := fmt.Errorf("join: %w", &signaling.ClockSkewError{Skew: 30 * time.Hour, Err: fserrors.ErrCodeNotFound})
	var code int
	got := captureStderr(t, func() { code = renderError(err, false) })
	if code != 2 || !strings.Contains(got, "E002") || !strings.Contains(got, "clock is 30 h behind") {
		t.Fatalf("exit %d, output:\n%s", code, got)
	}
}

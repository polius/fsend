// Command fsend is the user-facing CLI for peer-to-peer file transfers.
//
// Dispatch rules (see root.go for the implementation):
//   - fsend                  → help (when stdin is a TTY)
//   - fsend                  → send from stdin (when stdin is piped/redirected)
//   - fsend <code>           → receive (when <code> matches the code regex
//     and no file with that name is in CWD)
//   - fsend <path>           → send
//   - fsend --send / --receive force mode (skip auto-detect)
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/config"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/signaling"
	"github.com/polius/fsend/internal/uxlog"
)

// errorRole is set by runSend ("sender") / runReceive ("receiver") so
// renderError can pick sender-side wording for errors mirrored from the
// receiver (E009, E013, E021) and stamp the --json done event. Empty until
// a transfer path is entered — a flag-parse failure has no role.
var errorRole string

// runStart is when this process started; a transfer's notification fires
// only after a run long enough that the user may have looked away.
var runStart = time.Now()

func main() {
	tightenGC()

	// Normalise --connect arguments before cobra parses. We use
	// NoOptDefVal so bare `fsend --connect` prints the current server,
	// but that turns the natural `fsend --connect default` into
	// "show + leftover positional". Re-glue the value with `=` here so
	// both spellings work as users expect:
	//
	//   fsend --connect                       → show
	//   fsend --connect default               → set to default
	//   fsend --connect host:port [password]  → set custom
	os.Args = normalizeConnectArgs(os.Args)

	// Raw-args scan (like debugRequested): flag parsing itself can fail,
	// and a script that asked for --json still deserves a JSON failure.
	if argsHaveFlag("--json") {
		jsonEnable()
	}

	// Without this the runtime kills us mid-write when a consumer closes
	// our stdout (`--preview | head`, `--out - | ...`) — no deferred
	// cleanup, and on some platforms an E099 render for routine SIGPIPE.
	// Ignoring it makes the write return EPIPE, which renderError turns
	// into a silent exit 141.
	signal.Ignore(syscall.SIGPIPE)

	// Settle the background theme before any prompt, help render, or
	// spinner. SIGINT/SIGTERM are ignored only for this bounded probe so a
	// Ctrl-C during the terminal's termios switch cannot kill the process
	// before the switch is restored. Resetting restores the default
	// disposition; signalContext installs its own handler later.
	signal.Ignore(os.Interrupt, syscall.SIGTERM)
	uxlog.DetectTheme()
	signal.Reset(os.Interrupt, syscall.SIGTERM)

	// A paused terminal (Ctrl-S) must not stall the transfer: every
	// stderr write holds one lock, so a blocked write would hold up the
	// protocol goroutines that print. Restored on every exit below and on
	// a force-quit (signalContext).
	uxlog.StopFlowControl()

	var err error
	if jsonEnabled() && (argsHaveFlag("--help") || argsHaveFlag("-h") || argsHaveFlag("--version") || argsHaveFlag("-v")) {
		err = fmt.Errorf("%w: --json cannot be combined with --help or --version", fserrors.ErrUsage)
	} else {
		root := rootCmd()
		args, resolveErr := resolveSubcommandCollision(root.Flags(), os.Args, stdinIsTTY, stdinReader)
		if resolveErr == nil {
			os.Args = args
			err = root.Execute()
		} else {
			err = resolveErr
		}
	}
	code := 0
	if err != nil {
		code = renderError(err, debugRequested())
	}
	uxlog.RestoreFlowControl()
	if code != 0 {
		os.Exit(code)
	}
}

// normalizeConnectArgs rewrites `--connect VALUE` to `--connect=VALUE` so
// the value rides with the flag instead of falling through as a
// positional. Anything that looks like a flag boundary (next token
// starts with "-", or there's no next token) is left alone so bare
// `fsend --connect` keeps triggering the "show current server" path
// via NoOptDefVal.
//
// We deliberately do NOT glue a second positional onto the flag. The
// previous greedy form silently swallowed a file path as the password
// (e.g. `fsend --connect host:port file.pdf` saved "file.pdf" as the
// password). For the host+password form use comma-separated:
// `--connect host:port,password` (StringSliceVar splits natively).
func normalizeConnectArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			out = append(out, args[i:]...)
			break
		}
		if a != "--connect" {
			out = append(out, a)
			continue
		}
		if i+1 >= len(args) {
			out = append(out, a)
			continue
		}
		next := args[i+1]
		if len(next) > 0 && next[0] == '-' {
			out = append(out, a)
			continue
		}
		out = append(out, a+"="+next)
		i++
	}
	return out
}

// renderError prints the catalog rendering of err to stderr and returns
// the exit code the process should use. When debug is set, the wrap
// chain is appended after the user-facing message so bug reports
// include the underlying technical details.
func renderError(err error, debug bool) int {
	// A consumer closing our stdout mid-payload (`fsend ... --preview |
	// head`, `--out - | ...`) is routine SIGPIPE, not a failure worth
	// narrating: exit silently with the shell convention 128+SIGPIPE.
	if errors.Is(err, syscall.EPIPE) {
		return 141
	}
	// The update prompt already told the user what to do (update ran, or
	// the package manager's command was printed). The transfer was not
	// started by the user's own choice, so there is nothing to render.
	if errors.Is(err, errUpdateDone) {
		return 0
	}
	// Treat Ctrl-C / SIGTERM as a clean user cancel, not an "unexpected
	// error". The signal handler in signalContext() cancels ctx, which
	// propagates as context.Canceled through the call stack. Doing the
	// remap here means both the rendered message *and* the exit code
	// come from ErrUserCancelled's catalog entry.
	if errors.Is(err, context.Canceled) {
		err = fserrors.ErrUserCancelled
	}
	entry, known := fserrors.Lookup(err)
	if known && errorRole == "sender" {
		entry = entry.ForSender()
	}
	if known {
		switch {
		case errors.Is(err, fserrors.ErrClientTooOld):
			entry.Action = updateAction(false)
		case errors.Is(err, fserrors.ErrIncompatibleVersion):
			entry.Action = updateAction(true)
		}
	}

	// Surface wrap context as a second line so users see WHY without
	// having to enable --debug. Used for:
	//   - usage / source-not-found: the missing path or bad flag.
	//   - relay-limit hits: the server's configured limit ("100 MB").
	detail := ""
	// E001 and E018 name the server it tried so a stale --connect entry
	// is self-diagnosing instead of reading as a network outage.
	if errors.Is(err, fserrors.ErrServerUnreachable) || errors.Is(err, fserrors.ErrServerRetired) {
		if cfg, cfgErr := config.Load(); cfgErr == nil || serverOverride != "" {
			detail = "Server: " + withServerOverride(cfg).EffectiveServer()
		}
		// Name the failure class ("DNS lookup failed", "connection refused").
		var ne *signaling.NetError
		if detail != "" && errors.As(err, &ne) {
			detail += " (" + ne.Reason + ")"
		}
	}
	if known && (errors.Is(err, fserrors.ErrUsage) ||
		errors.Is(err, fserrors.ErrSourceNotFound) ||
		errors.Is(err, fserrors.ErrCodeNotFound) ||
		errors.Is(err, fserrors.ErrReadFailed) ||
		errors.Is(err, fserrors.ErrWriteFailed) ||
		errors.Is(err, fserrors.ErrUnsendableSymlink) ||
		errors.Is(err, fserrors.ErrConnectFailed) ||
		errors.Is(err, fserrors.ErrRelayCapHit) ||
		errors.Is(err, fserrors.ErrRelayIdleTimeout) ||
		errors.Is(err, fserrors.ErrUDPBlocked) ||
		errors.Is(err, fserrors.ErrServerStartup) ||
		errors.Is(err, fserrors.ErrUpdateFailed) ||
		errors.Is(err, fserrors.ErrUninstallFailed) ||
		errors.Is(err, fserrors.ErrHomebrewManaged) ||
		errors.Is(err, fserrors.ErrManifestWriteFailed) ||
		errors.Is(err, fserrors.ErrTooManyEntries) ||
		errors.Is(err, fserrors.ErrConfigWriteFailed)) {
		if extra := extractDetail(err.Error()); extra != "" {
			detail = extra
		}
	}
	if detail != "" {
		detail = sanitizeForDisplay(strings.ReplaceAll(detail, "\n", " "), 512)
	}

	// Pick the leading glyph based on severity: warnings (Exit==0, e.g.
	// ErrConfigCorrupted) get ⚠, real failures get ✗. Without this,
	// every catalog entry — including "this is fine, falling back to
	// defaults" — would be flagged with a red cross. Deliberate user
	// actions (Ctrl-C, the receiver's own decline) aren't failures
	// either, so they get the neutral info glyph.
	glyph := uxlog.Cross()
	exit := entry.Exit
	switch {
	case entry.Exit == 0:
		glyph = uxlog.Warn()
	case deliberateChoice(err):
		// The user's own answer at a prompt is not a failure: exit 0, so
		// scripts don't treat "no thanks" as an error.
		glyph, exit = uxlog.Info(), 0
	case errors.Is(err, fserrors.ErrUserCancelled):
		glyph = uxlog.Info()
	case errors.Is(err, fserrors.ErrReceiverDeclined):
		// The sender's view of someone else's choice: not a fault, but
		// still exit 6 so scripts see the file was not delivered.
		glyph = uxlog.Info()
	}

	// The receiver's summary already named the kept files and the remedy.
	if keptReported && errors.Is(err, fserrors.ErrTargetExists) {
		jsonEmitDone(jsonDoneFromErr(err, exit, errorRole))
		return exit
	}

	// The sentence leads and the catalog code follows it, where support
	// and scripts still find it without it being the first thing read —
	// on the opening line, never glued to a command the user will copy. A
	// line the user caused (Ctrl-C, their own "n") carries no code: the
	// exit status still records it, but a number makes a choice look like
	// a fault.
	var lines []string
	add := func(l string) { lines = append(lines, l) }
	switch {
	case errors.Is(err, fserrors.ErrUserCancelled) && errorRole == "receiver" && cancelKept != nil:
		// Ctrl-C with partial data on disk: say where it stopped, where
		// the data is, and the command that picks it up again.
		glyph = uxlog.Warn()
		add(fmt.Sprintf("Cancelled at %d%%", cancelKept.pct))
		add(uxlog.Detail("Partial data kept in " + cancelKept.partial))
		add(uxlog.Detail("Resume while the sender waits: ") + uxlog.Code(receiveResume))
	case errors.Is(err, errKeptByChoice):
		// The user answered "n" at the overwrite prompt — narrate their
		// decision, not a failure, and skip the "Use --overwrite" advice
		// they just declined.
		add("Kept your local copies — nothing was overwritten.")
	case errors.Is(err, errReceivingHere):
		// E003's "another receiver" and "ask for a fresh code" would both
		// mislead: the other receiver is this device, and its transfer is
		// under way.
		add("That code is already being received on this device.")
		add(uxlog.Row("Wait for the other fsend to finish, or stop it and run this again."))
	case errorRole == "sender" && errors.Is(err, fserrors.ErrReceiverDeclined):
		// Not a fault on either side: the receiver said no. Name who.
		who := sendState.peerName()
		if who == "" {
			who = "The receiver"
		}
		add(who + " declined the transfer.")
	case detail != "" && errors.Is(err, fserrors.ErrUsage):
		// The specific reason is the headline; the generic "Invalid
		// usage" + "see --help" pair would only bury it.
		add(withCommandAccent(capitalize(detail)))
	case detail != "" && errors.Is(err, fserrors.ErrSourceNotFound):
		// Inline the missing path into the message: the catalog message
		// ends in "." which we strip so it reads as one sentence —
		// "No such file or directory: hola".
		add(strings.TrimSuffix(entry.Message, ".") + ": " + detail)
		// A mistyped receive code falls through dispatch to the send
		// path and lands here — by far the most common failure when
		// codes are relayed verbally. Without the hint, the bare "no
		// such file" sends those users hunting for a file problem.
		// Suppressed under an explicit --send: the user already told us
		// the argument is a path.
		switch {
		case code.LooksLikeCode(detail) && !argsHaveFlag("--send"):
			add(uxlog.Row("If this was a receive code, check it with the sender — codes look like " +
				uxlog.Code("7K3M-9Q2X-4V8B-R5TZ") + "."))
		// Muscle-memory from other tools: there are no subcommands.
		case detail == "version":
			add(uxlog.Row("For the fsend version, run: fsend --version"))
		default:
			if hint := subcommandHint(detail); hint != "" {
				add(uxlog.Row(hint))
			}
		}
		if entry.Action != "" {
			add(uxlog.Row(entry.Action))
		}
	case detail != "" && errors.Is(err, fserrors.ErrCodeNotFound) && strings.Contains(detail, "--local"):
		// Under --local the generic "check the code / update" advice hides
		// the real constraint; say what --local can and cannot find.
		add(entry.Message)
		add(uxlog.Row(withCommandAccent(detail)))
		add(uxlog.Row("Only local-network discovery is enabled with --local; check both devices are on the same network and run: fsend doctor"))
	case detail != "" && errors.Is(err, fserrors.ErrUnsendableSymlink):
		// Inline the offending link into the message (period stripped, as
		// for E025) — "Cannot follow this symlink: broken link foo →
		// ../gone (target does not exist)".
		add(strings.TrimSuffix(entry.Message, ".") + ": " + detail)
		if entry.Action != "" {
			add(uxlog.Row(entry.Action))
		}
	case detail != "":
		add(entry.Message)
		add(uxlog.Row(withCommandAccent(detail)))
		if entry.Action != "" {
			add(uxlog.Row(entry.Action))
		}
	default:
		for _, l := range strings.Split(entry.Format(), "\n") {
			add(l)
		}
	}
	if entry.Code != "" && !userCaused(err) {
		lines[0] += " " + uxlog.Muted("["+entry.Code+"]")
	}
	// After a Ctrl-C the terminal has echoed "^C", leaving the cursor two
	// columns in; the block belongs in column 0.
	if block := strings.Join(lines, "\n"); errors.Is(err, fserrors.ErrUserCancelled) {
		uxlog.StatusAfterInterrupt(glyph, block)
	} else {
		uxlog.Status(glyph, block)
	}
	// The interrupted receiver's partial resumes with the very same code
	// while the sender waits; spell it out rather than "<code>".
	if errorRole == "receiver" && receiveResume != "" {
		switch {
		case errors.Is(err, fserrors.ErrTransientFailure):
			uxlog.LineCommand("Resume with:", receiveResume)
		case errors.Is(err, fserrors.ErrWrongPassword), errors.Is(err, fserrors.ErrPasswordRequired):
			uxlog.LineCommand("Try again with:", receiveResume+" --password")
		}
	}

	// No chain for usage errors: the debug detail for a parse failure is
	// the parse error itself — and debugRequested scans raw os.Args, so it
	// can be reacting to the very flag cobra just rejected.
	if debug && !errors.Is(err, fserrors.ErrUsage) {
		for _, c := range fserrors.Chain(err) {
			// Sanitized: a peer's ErrorFrame message rides the chain, and
			// untrusted text must not reach the terminal with ANSI/bidi.
			uxlog.Debug(sanitizeForDisplay(c, 512))
		}
	}
	// No-op if the summary already emitted the rich done event.
	jsonEmitDone(jsonDoneFromErr(err, exit, errorRole))
	return exit
}

// userCaused reports errors that only record what the user did — Ctrl-C,
// or their own answer at a prompt. Their lines carry no catalog code.
func userCaused(err error) bool {
	return deliberateChoice(err) || errors.Is(err, fserrors.ErrUserCancelled)
}

// deliberateChoice reports errors that only record the user's own answer
// at a prompt — declining a transfer, keeping local copies. They exit 0.
func deliberateChoice(err error) bool {
	return errors.Is(err, errKeptByChoice) ||
		errorRole == "receiver" && errors.Is(err, fserrors.ErrReceiverDeclined)
}

// subcommandHint answers muscle memory from tools with subcommands
// ("fsend send x", "fsend recieve"): fsend has none besides server,
// doctor and completion. Close misspellings count, so "did you mean"
// works without the typo being exact. "" when nothing is close.
func subcommandHint(word string) string {
	best := closest(strings.ToLower(word),
		[]string{"send", "receive", "version", "update", "uninstall", "help", "server", "doctor", "completion"})
	w := strings.ToLower(word)
	switch best {
	case "":
		return ""
	case "send", "receive":
		return fmt.Sprintf("fsend has no %q subcommand — `fsend <file>` sends, `fsend <code>` receives.", best)
	case "version":
		return "For the fsend version, run: fsend --version"
	case "update", "uninstall":
		return fmt.Sprintf("To %s fsend, run: fsend --%s", best, best)
	case "help":
		return "For help, run: fsend --help"
	}
	if best == w {
		return "" // a real subcommand can't reach this path
	}
	return fmt.Sprintf("Did you mean: fsend %s", best)
}

// closest returns the candidate nearest to w by edit distance, or "" when
// none is close enough to be a plausible typo: one edit for short words,
// two from eight letters up.
func closest(w string, cands []string) string {
	best, bestD := "", 1<<30
	for _, c := range cands {
		if d := editDistance(w, c); d < bestD && d <= max(1, len(c)/4) {
			best, bestD = c, d
		}
	}
	return best
}

// editDistance is the optimal-string-alignment distance between a and b:
// Levenshtein plus adjacent transpositions, so "recieve" is one edit from
// "receive". Bytes — the candidates are ASCII.
func editDistance(a, b string) int {
	d := make([][]int, len(a)+1)
	for i := range d {
		d[i] = make([]int, len(b)+1)
		d[i][0] = i
	}
	for j := range d[0] {
		d[0][j] = j
	}
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			d[i][j] = min(d[i-1][j]+1, d[i][j-1]+1, d[i-1][j-1]+cost)
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				d[i][j] = min(d[i][j], d[i-2][j-2]+1)
			}
		}
	}
	return d[len(a)][len(b)]
}

// capitalize upper-cases a usage detail's first letter so it reads as a
// headline ("nothing to send" → "Nothing to send"). Flags stay as typed.
func capitalize(s string) string {
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		return s
	}
	return string(s[0]-'a'+'A') + s[1:]
}

// withCommandAccent colors a detail line's command tail — the text after
// " with: " ("update it with: brew update && brew upgrade polius/tap/fsend") — with the accent
// treatment share codes get. The lead-in stays plain. Plain-text
// degradation is handled by the color layer (uxlog.Code).
func withCommandAccent(s string) string {
	if lead, cmd, ok := strings.Cut(s, " with: "); ok && cmd != "" {
		return lead + " with: " + uxlog.Code(cmd)
	}
	return s
}

// extractDetail pulls the wrapper context out of a wrapped sentinel's
// Error() string. For `fmt.Errorf("%w: <ctx>", sentinel)`, .Error() is
// "<sentinel-msg>: <ctx>" — we strip the leading sentinel text so the
// user sees just the contextual part. Returns "" when there is no
// wrapper context, so callers can omit the detail line cleanly.
func extractDetail(full string) string {
	for i := 0; i+1 < len(full); i++ {
		if full[i] == ':' && full[i+1] == ' ' {
			return full[i+2:]
		}
	}
	return ""
}

// debugRequested reports whether the user asked for debug output via
// the FSEND_DEBUG env var. The --debug flag is read here too via os.Args
// scanning so we don't need to re-parse cobra state after an error.
func debugRequested() bool {
	if v := os.Getenv("FSEND_DEBUG"); v != "" && v != "0" && v != "false" {
		return true
	}
	return argsHaveFlag("--debug")
}

// argsHaveFlag reports whether a boolean flag is present and truthy on the
// command line, honouring both the bare (--json) and valued (--json=true)
// spellings. Used by the error renderer, which runs after cobra state is gone.
// Last occurrence wins, matching pflag when a flag is repeated.
func argsHaveFlag(name string) bool {
	found := false
	for _, a := range os.Args[1:] {
		if a == "--" {
			break
		}
		switch {
		case a == name:
			found = true
		case strings.HasPrefix(a, name+"="):
			b, err := strconv.ParseBool(a[len(name)+1:])
			found = err == nil && b
		}
	}
	return found
}

// tightenGC collects at half the default heap growth unless GOGC is set.
// A transfer's big buffers are recycled, not garbage, so what grows the
// heap between collections is per-file bookkeeping: with the default the
// heap of a folder transfer ran at about twice what it held. The extra
// collections cost little, as the recycled buffers hold no pointers to scan.
func tightenGC() {
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(gcPercent)
	}
}

const gcPercent = 50

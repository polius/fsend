package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"golang.org/x/term"

	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/uxlog"
)

// terminalRestore is the restore hook of a hidden-input read in progress,
// called by the signal path before a force-quit so the terminal is never
// left with echo off.
var (
	terminalRestoreMu sync.Mutex
	terminalRestore   func()
)

func setTerminalRestore(fn func()) {
	terminalRestoreMu.Lock()
	terminalRestore = fn
	terminalRestoreMu.Unlock()
}

func restoreTerminalState() {
	terminalRestoreMu.Lock()
	fn := terminalRestore
	terminalRestoreMu.Unlock()
	if fn != nil {
		fn()
	}
}

// stdinIsTTY reports whether stdin is an interactive terminal. A var (not
// a plain call) so it can be swapped out in tests without faking fds.
var stdinIsTTY = func() bool { return term.IsTerminal(int(os.Stdin.Fd())) }

// readPasswordHidden prompts on stderr (label, as a uxlog.Entry line) and
// reads a single line from the controlling terminal without echo. Falls
// back to plain stdin when stdin is not a TTY (e.g. inside a pipeline) —
// callers that need true no-echo should require the env var instead.
//
// Empty input gets one re-prompt with a hint, then surfaces as a usage
// error (mapped to E024) so the user sees a clean message instead of
// the E099 catchall.
func readPasswordHidden(ctx context.Context, label string) (string, error) {
	for attempt := 0; attempt < 2; attempt++ {
		pw, err := readPasswordOnce(ctx, label)
		if err != nil {
			// EOF on a piped stdin (or a closed terminal) means the
			// caller can't supply input — surface as a usage error,
			// not the E099 catchall.
			if errors.Is(err, io.EOF) {
				return "", fmt.Errorf("%w: no password supplied (stdin closed)", fserrors.ErrUsage)
			}
			return "", err
		}
		if pw != "" {
			return pw, nil
		}
		if attempt == 0 {
			uxlog.Line("Password cannot be empty — try again.")
		}
	}
	return "", fmt.Errorf("%w: password cannot be empty", fserrors.ErrUsage)
}

// readPasswordHiddenCtx is readPasswordHidden that also aborts on ctx
// cancellation (Ctrl-C at the prompt), returning context.Canceled. The
// abandoned ReadPassword goroutine cannot run its own deferred terminal
// restore, so we capture the terminal state up front and restore it here.
func readPasswordHiddenCtx(ctx context.Context, label string, quiet bool) (string, error) {
	fd := int(os.Stdin.Fd())
	var oldState *term.State
	if term.IsTerminal(fd) {
		oldState, _ = term.GetState(fd)
		if oldState != nil {
			setTerminalRestore(func() { _ = term.Restore(fd, oldState) })
			defer setTerminalRestore(nil)
		}
	}
	type result struct {
		pw  string
		err error
	}
	ch := make(chan result, 1)
	go func() {
		pw, err := readPasswordHidden(ctx, label)
		ch <- result{pw, err}
	}()
	select {
	case <-ctx.Done():
		if oldState != nil {
			_ = term.Restore(fd, oldState)
		}
		// signalContext's Cancelling notice already broke the prompt line;
		// another newline here showed up as a stray blank line. --quiet
		// suppresses that notice, so break the line ourselves then.
		if quiet {
			uxlog.Blank()
		}
		return "", context.Canceled
	case r := <-ch:
		return r.pw, r.err
	}
}

// resolvePassword expands the bare --password sentinel into a concrete
// password. No-op when --password wasn't given bare.
//
// Sender side: shows a freshly-generated 32-byte suggestion the user can
// accept with <enter> (or override by typing one). The suggestion is
// echoed in cleartext — the sender needs to read it back to share with
// the receiver, and the input it shadows is shown in plaintext anyway.
//
// Receiver side: hidden no-echo prompt. The receiver must type whatever
// the sender configured, so a "random default" makes no sense; we just
// reuse the standard hidden-password reader.
//
// ctx must come from signalContext(): once the handler is installed,
// SIGINT only cancels the context, so a prompt that doesn't select on
// ctx would leave Ctrl-C dead — and for the hidden prompt, the terminal
// stuck with echo off.
func resolvePassword(ctx context.Context, f *flags, sender bool) error {
	if f.passArg != passPromptSentinel {
		return nil
	}
	// Bare --password needs a TTY: the sender prompt echoes a suggestion the
	// user accepts with Enter; the receiver prompt reads no-echo. Either
	// way, doing it on a piped stdin reads the file's first line as the
	// password and breaks the transfer. FSEND_PASSWORD is the documented
	// non-interactive path.
	if !stdinIsTTY() {
		return fmt.Errorf("%w: bare --password needs a terminal; use --password=<value> or FSEND_PASSWORD", fserrors.ErrUsage)
	}
	if sender {
		pw, err := promptPasswordWithSuggestionCtx(ctx, f.quiet)
		if err != nil {
			return err
		}
		f.passArg = pw
		return nil
	}
	pw, err := readPasswordHiddenCtx(ctx, "Enter the password the sender shared:", f.quiet)
	if err != nil {
		return err
	}
	f.passArg = pw
	return nil
}

// promptPasswordWithSuggestionCtx is promptPasswordWithSuggestion that
// aborts on ctx cancellation (Ctrl-C at the prompt). The prompt echoes
// normally, so unlike the hidden reader there is no terminal state to
// restore — just move off the prompt line.
func promptPasswordWithSuggestionCtx(ctx context.Context, quiet bool) (string, error) {
	type result struct {
		pw  string
		err error
	}
	ch := make(chan result, 1)
	go func() {
		pw, err := promptPasswordWithSuggestion(stdinReader())
		ch <- result{pw, err}
	}()
	select {
	case <-ctx.Done():
		// As in readPasswordHiddenCtx: signalContext already broke the
		// line unless --quiet suppressed its notice.
		if quiet {
			uxlog.Blank()
		}
		return "", context.Canceled
	case r := <-ch:
		return r.pw, r.err
	}
}

// promptPasswordWithSuggestion offers a freshly-generated random password
// as the default. The suggestion is printed visibly (the sender needs to
// see it to share it out-of-band) and a bare <enter> accepts it. Any
// non-empty typed input replaces the suggestion.
func promptPasswordWithSuggestion(br *bufio.Reader) (string, error) {
	suggested, err := generatePassword()
	if err != nil {
		return "", fmt.Errorf("generating suggested password: %w", err)
	}
	uxlog.Line("Suggested password: " + suggested)
	uxlog.Entry("Press Enter to use it, or type your own:")

	line, err := br.ReadString('\n')
	if err != nil && line == "" {
		// EOF on a piped stdin with no data: the caller can't interact.
		// Be explicit rather than silently accepting the suggested
		// value — a script that pipes nothing into fsend would never
		// know what password was chosen.
		if errors.Is(err, io.EOF) {
			return "", fmt.Errorf("%w: no password supplied (stdin closed)", fserrors.ErrUsage)
		}
		return "", err
	}
	// Trim only the line terminator: every other password path (hidden
	// read, --password=VALUE, FSEND_PASSWORD) takes the value verbatim,
	// so a trailing space typed here must stay part of the secret too.
	typed := strings.TrimRight(line, "\r\n")
	if typed == "" {
		return suggested, nil
	}
	return typed, nil
}

// generatePassword returns a fresh 32-byte password as base64url
// (43 characters, 256 bits). The code PAKE is classical: a quantum
// attacker can break it, but the password then remains the security
// boundary, and 256 bits leaves no feasible offline guess even with
// Grover's square-root speedup. A random string stays on one terminal
// line and is copy-pasteable; it is not meant to be typed from memory.
func generatePassword() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// readPasswordPending reads a hidden password when some bytes were already
// typed during the background-colour query. It keeps echo off until the
// line ends, then restores the terminal state.
func readPasswordPending(ctx context.Context, fd int, pending []byte) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	old, err := term.GetState(fd)
	if err == nil {
		setTerminalRestore(func() { _ = term.Restore(fd, old) })
		defer setTerminalRestore(nil)
		if _, err := term.MakeRaw(fd); err != nil {
			return "", err
		}
		defer func() { _ = term.Restore(fd, old) }()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var buf []byte
	var one [1]byte
	// Read any complete line from pending bytes first, then wait for more
	// only if the paste/typeahead did not include its terminator.
	pr := bytes.NewReader(pending)
	preserve := func() {
		if pr.Len() > 0 {
			rest := make([]byte, pr.Len())
			_, _ = pr.Read(rest)
			uxlog.StashPendingInput(rest)
		}
	}
	r := io.MultiReader(pr, os.Stdin)
	for {
		n, rerr := r.Read(one[:])
		if n == 1 {
			c := one[0]
			switch c {
			case '\r', '\n':
				if c == '\r' && pr.Len() > 0 {
					if next, _ := pr.ReadByte(); next != '\n' {
						_ = pr.UnreadByte()
					}
				}
				preserve()
				return strings.TrimRight(string(buf), "\r\n"), nil
			case 0x03:
				preserve()
				return "", context.Canceled
			case 0x7f, 0x08:
				if len(buf) > 0 {
					buf = buf[:len(buf)-1]
				}
			default:
				buf = append(buf, c)
			}
		}
		if rerr != nil {
			preserve()
			if rerr == io.EOF && len(buf) > 0 {
				return strings.TrimRight(string(buf), "\r\n"), nil
			}
			return "", rerr
		}
	}
}

// readPasswordOnce performs a single hidden-input read. Returns "" with
// no error on empty input so the caller can re-prompt without conflating
// "empty" with "I/O failure".
func readPasswordOnce(ctx context.Context, label string) (string, error) {
	uxlog.Entry(label)
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		if pending := uxlog.TakePendingInput(); len(pending) > 0 {
			pw, err := readPasswordPending(ctx, fd, pending)
			uxlog.Blank()
			return pw, err
		}
		// Last gate before raw mode: past this point the read owns the
		// terminal, and a cancel racing it would leave echo off at exit.
		if err := ctx.Err(); err != nil {
			return "", err
		}
		b, err := term.ReadPassword(fd)
		uxlog.Blank()
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
	// Non-TTY: read one line (no echo possible). Use the package-level
	// shared bufio.Reader on os.Stdin so an earlier readLine() call
	// hasn't left buffered bytes in a now-discarded reader.
	line, err := stdinReader().ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	// Trim trailing newline / CRLF.
	for len(line) > 0 && (line[len(line)-1] == '\n' || line[len(line)-1] == '\r') {
		line = line[:len(line)-1]
	}
	return line, nil
}

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/conv"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/quicconn"
	"github.com/polius/fsend/internal/retry"
	"github.com/polius/fsend/internal/transfer"
	"github.com/polius/fsend/internal/uxlog"
	"github.com/polius/fsend/internal/wire"
)

// lanQueryWindow bounds how long the receiver asks for a same-LAN sender;
// lanHeadStart is how long it waits on that alone before also trying the
// pairing server. An mDNS answer that arrives after the server path
// started still wins until the join succeeds, so an offline LAN transfer
// survives a slow first answer (Wi-Fi power save).
const (
	lanQueryWindow = 1500 * time.Millisecond
	lanHeadStart   = 300 * time.Millisecond
)

// lanFirstDialTimeout bounds the QUIC connect to an mDNS-discovered
// sender. A failure means mDNS responded but the listener is unreachable
// — a stale announce, or a firewall silently dropping the port (Windows
// Defender blocks the listener by default while its built-in 5353 rule
// lets discovery work) — so we fall through to the server. RTT-scale: a
// real same-LAN connect takes milliseconds. The PAKE that follows gets
// the full HandshakeTimeout (see quicconn.DialTimeout).
const lanFirstDialTimeout = 2 * time.Second

const tcpConnectTimeout = 300 * time.Millisecond

// maxRepairRounds caps how often a receiver re-discovers the sender after
// its in-place retries run out (network change, laptop sleep).
const maxRepairRounds = 2

// peerCancelGrace is how long a failed attempt waits for the sender's
// close to say whether it was a deliberate cancel.
const peerCancelGrace = time.Second

// runReceive executes the receive-side flow: find the sender (same-LAN
// mDNS, else the pairing server with ICE/relay), then transfer with
// in-place retries. If those run out after a network change or sleep, it
// finds the sender again on fresh sockets — the sender re-pairs on the
// same resume key.
func runReceive(f *flags, c string) error {
	if err := code.Validate(c); err != nil {
		return fserrors.ErrInvalidCodeFormat
	}
	// --quiet suppresses the accept prompt. Without --yes there's no way
	// for the user to answer it, and the receive engine would silently
	// decline. Fail fast with a clear hint instead.
	if f.quiet && !f.yes {
		return fmt.Errorf("%w: --quiet on receive requires --yes (no prompt to answer otherwise)", fserrors.ErrUsage)
	}
	// Sink mode writes no files, so --overwrite/--rename can only be a mistake.
	if f.outDir == "-" && (f.overwrite || f.rename) {
		return fmt.Errorf("%w: --overwrite and --rename have no effect with --out -", fserrors.ErrUsage)
	}
	if f.overwrite && f.rename {
		return fmt.Errorf("%w: --overwrite and --rename are mutually exclusive (replace, or keep both)", fserrors.ErrUsage)
	}
	// --manifest records files written to disk; there are none with --out -.
	if f.outDir == "-" && f.manifest != "" {
		return fmt.Errorf("%w: --manifest has no effect with --out -", fserrors.ErrUsage)
	}
	// Sink mode gives stdout to the file bytes; NDJSON would corrupt them.
	if f.outDir == "-" && f.json {
		return fmt.Errorf("%w: --json cannot be combined with --out - (stdout carries the received bytes)", fserrors.ErrUsage)
	}
	// Validate --out before any network work: a missing directory would
	// otherwise only fail at write time, after the sender's one-shot code
	// has been consumed.
	outDir, sink, err := resolveOutDir(f)
	if err != nil {
		return err
	}

	// One fsend per code on this device: a second would read the first
	// one's resume key and wait for a sender that is busy (see
	// errReceivingHere). Taken before any prompt or network work.
	unlock, err := lockReceive(c)
	if err != nil {
		return err
	}
	defer unlock()

	// The signal handler must be installed before any interactive prompt:
	// resolvePassword reads with echo off, and a default-disposition
	// SIGINT inside that read would kill the process without restoring
	// the terminal.
	ctx, cancel := signalContext(f.quiet)
	defer cancel()

	// Settle the terminal's background before the prompt draws (and
	// before its read), as every other drawing path does.
	if !f.quiet {
		uxlog.DetectTheme()
	}
	// Offer a newer release before joining and before the password prompt:
	// a "yes" ends the run so the user can update and re-run the same
	// command (the sender's unpaired session stays valid for an hour).
	if err := promptUpdate(ctx, f, "receiving"); err != nil {
		return err
	}

	// Bare --password: hidden no-echo prompt. We're not the password's
	// author — we have to type what the sender configured — so there's
	// no point offering a random default here.
	if err := resolvePassword(ctx, f, false); err != nil {
		return err
	}

	start := time.Now()
	a := newCLIRecvAdapter(ctx, f, outDir, sink)
	defer a.close()
	err = runReceiveEngine(ctx, f, c, a)
	if err == nil {
		if a.ui == nil {
			return fserrors.ErrSessionExpired
		}
		return finishReceive(f, a.ui, time.Since(start))
	}
	// A Ctrl-C at an interactive prompt cancels ctx but surfaces as a
	// decline/target-exists error from the engine; report it as a
	// cancellation (E026) rather than that incidental error.
	if ctx.Err() != nil {
		printCancelKeptHint(f, a.ui)
		return ctx.Err()
	}
	return err
}

// recvOnce runs the receive engine on one authenticated connection.
//
// The attempt is bound to the connection: a sender that goes away while
// the user sits at a prompt ends the prompt instead of hanging it. A
// sender that closed with the cancel code is reported as E032 at once.
func recvOnce(ctx context.Context, f *flags, ui *receiverUI, res *quicconn.AcceptResult) error {
	connCtx, stop := context.WithCancel(ctx)
	defer stop()
	defer context.AfterFunc(res.Conn.Context(), stop)()
	ui.ctx = connCtx
	defer func() { ui.ctx = ctx }()

	opts := ui.recvOptions(hostnameOrDefault(f.hostname))
	// A "no" that comes back after the connection died is the prompt being
	// aborted, not the user's answer.
	var promptAborted atomic.Bool
	accept := opts.Accept
	opts.Accept = func(h wire.SenderHello, s transfer.ClassifySummary) bool {
		ok := accept(h, s)
		if !ok && connCtx.Err() != nil {
			promptAborted.Store(true)
		}
		return ok
	}
	err := transfer.Recv(connCtx, &res.Streams, opts)
	if err == nil || ctx.Err() != nil {
		return err
	}
	connLost := promptAborted.Load() || (connCtx.Err() != nil && errors.Is(err, context.Canceled))
	// Only a drop-shaped error can hide a cancel; terminal answers (a
	// decline, a hash mismatch) need no wait.
	if quicconn.IsCancelClose(err) || (connLost || retry.IsTransient(err)) && res.PeerCancelled(peerCancelGrace) {
		return fserrors.ErrPeerCancelled
	}
	if connLost {
		// The connection died under us (a decline or cancel here is the
		// aborted prompt, not the user's answer): retry it like any drop.
		return fmt.Errorf("%w: connection lost: %v", fserrors.ErrConnectFailed, context.Cause(res.Conn.Context()))
	}
	return err
}

// receiverPasswordPrompt returns a callback that reads a password from
// stdin when the sender requires --password but the receiver didn't supply
// one via --password / FSEND_PASSWORD. Returns nil under --quiet so the transfer
// engine immediately fails with ErrWrongPassword instead of blocking on
// a prompt that nobody will see.
//
// Input is read with no echo when stdin is a TTY (golang.org/x/term).
// Non-interactive callers should pass --password or FSEND_PASSWORD so the
// prompt never fires.
//
// Timing: the progress bar is constructed lazily on first byte (see
// newReceiverProgress), so this prompt fires before any bar exists —
// no risk of mpb rendering on top of the password input line.
func receiverPasswordPrompt(ctx context.Context, f *flags) func(attempt int) (string, error) {
	if f.quiet {
		return nil
	}
	return func(attempt int) (string, error) {
		uxlog.Blank()
		if attempt > 1 {
			return readPasswordHiddenCtx(ctx,
				fmt.Sprintf("Wrong password — try again (%d/%d):", attempt, transfer.PasswordAttempts), f.quiet)
		}
		// One line of context. The password is protocol-required before the
		// peer's HELLO can be decrypted, so the ordering is forced — but the
		// prompt can still say why it is asking.
		uxlog.Status(uxlog.Warn(), "This transfer is password-protected.")
		return readPasswordHiddenCtx(ctx, "Enter the password the sender shared:", f.quiet)
	}
}

// renderArtifact prints the incoming block: the arrow and the subject on
// the first line, the facts as faint detail beneath, then the file list.
// The breakdown is how the user learns, before consenting, that most files
// are already up to date and only a few will move. peer is the sanitized
// device name; route the connection chip ("" when unknown).
//
//	← Incoming myproj/ from bobs-laptop
//	  12 files · 300 MB · 3 differ · local network
func renderArtifact(w io.Writer, h wire.SenderHello, summary transfer.ClassifySummary, sink bool, peer, route string) {
	pw := ""
	if h.HasPassword {
		pw = uxlog.PasswordChip()
	}
	from := ""
	if peer != "" {
		from = " from " + peer
	}
	if h.Mode == wire.ModeStream {
		var head, detail string
		switch {
		case h.IsText:
			head = "Incoming text" + from
		case sink:
			head, detail = "Incoming stdin stream"+from, "size unknown"
		default:
			// The name is peer-supplied; show exactly what will land on disk
			// (same derivation as the engine) so consent covers the filename.
			name := sanitizeForDisplay(transfer.StreamFileName(h.DisplayName), 128)
			head, detail = "Incoming "+uxlog.Subject(name)+from, uxlog.Join("stdin stream", "size unknown")
		}
		uxlog.On(w).Status(uxlog.RecvArrow(), head)
		writeDetail(w, uxlog.Join(detail, route), pw)
		return
	}
	// DisplayName is peer-supplied; sanitize so a crafted name can't inject
	// ANSI/bidi into the prompt.
	name := sanitizeForDisplay(h.DisplayName, 128)
	// File count (not summary.Total) so it matches the sender and the rows
	// below — Total includes directories, which neither shows. For a contents
	// or multi-path send the peer's display name *is* the count (e.g.
	// "2 files"), so don't print it twice.
	fileCount := uxlog.CountNoun(len(summary.Files), "file")
	head := "Incoming " + fileCount + from
	if name != "" && name != fileCount {
		head = "Incoming " + uxlog.Subject(name) + from
	}
	diff := ""
	if summary.Differing > 0 {
		diff = fmt.Sprintf("%d %s", summary.Differing, differVerb(summary.Differing))
	}
	resume := ""
	for _, f := range summary.Files {
		if f.Status == "resume" {
			resume = "resuming"
			break
		}
	}
	uxlog.On(w).Status(uxlog.RecvArrow(), head)
	writeDetail(w, uxlog.Join(fileCount, receiverSizeClause(summary), diff, resume, route), pw)
	renderPreview(w, receiverPreview(summary.Files))
}

// writeDetail prints a faint detail line, with the (coloured) password chip
// after it when there is one.
func writeDetail(w io.Writer, detail, chip string) {
	switch {
	case detail == "" && chip == "":
	case chip == "":
		uxlog.On(w).Note(detail)
	case detail == "":
		uxlog.On(w).Line(chip)
	default:
		uxlog.On(w).Line(uxlog.Muted(detail+uxlog.Sep) + chip)
	}
}

// differVerb conjugates the "N differ(s)" clauses used by the incoming
// header and the overwrite prompt.
func differVerb(n int) string {
	if n == 1 {
		return "differs"
	}
	return "differ"
}

// receiverSizeClause renders the headline's size figure. The offered total
// always agrees with the sender (both derive it from the same listing); when
// the receiver will skip part of it, the clause reads "X of Y" so it also
// agrees with the progress bar, which fills to X. When nothing transfers and
// nothing conflicts it says so outright rather than printing a bare "0 B".
func receiverSizeClause(s transfer.ClassifySummary) string {
	offered := uxlog.HumanBytes(conv.Int64(s.OfferedBytes))
	if s.BytesToRecv == 0 {
		// Nothing auto-downloads. Distinguish "you already have it all" from
		// "everything here conflicts" (the latter keeps the offered size, and
		// the · N differ clause explains it).
		if s.Differing == 0 && s.Identical > 0 {
			return "already up to date"
		}
		return offered
	}
	net := uxlog.HumanBytes(conv.Int64(s.BytesToRecv))
	if net == offered {
		return offered // any skipping is negligible at display resolution
	}
	return net + " left of " + offered
}

// receiverPreview projects the classified files into preview rows. Names and
// symlink targets are peer-supplied, so each is sanitized like every other
// untrusted string we print. The status annotates only the consent-relevant
// or partial rows; fresh files — the common case — stay unmarked.
func receiverPreview(files []transfer.SummaryEntry) []previewItem {
	items := make([]previewItem, 0, len(files))
	for _, f := range files {
		note := ""
		// kept: an earlier keep-both copy already holds this version, so
		// keep-both makes no new copy.
		kept := ""
		if f.KeptAs != "" {
			kept = "kept earlier as " + sanitizeForDisplay(path.Base(f.KeptAs), 128)
		}
		switch {
		case f.Status == "identical" && kept != "":
			note = kept
		case f.Status == "identical":
			note = "up to date"
		case f.Status == "differs" && kept != "":
			note = "differs, " + kept
		case f.Status == "differs":
			note = "differs"
		case f.Status == "resume":
			note = "resume"
		}
		it := previewItem{
			name: sanitizeForDisplay(f.RelativePath, 128),
			size: f.Size,
			note: note,
		}
		items = append(items, it)
	}
	return items
}

// saveTargetLabel renders the receive destination for the accept prompt
// and the summary: the real folder, even when it is the current one ("./"
// names no place). The trailing slash says "a folder, not a file".
func saveTargetLabel(outDir string) string {
	p := placePath(outDir)
	if strings.HasSuffix(p, string(filepath.Separator)) {
		return p
	}
	return p + string(filepath.Separator)
}

// placeMax is the most columns placePath spends on a path.
const placeMax = 50

// placePath names a file or folder by where it really is: under the home
// folder from "~", anywhere else in full. Past placeMax columns the middle
// folders fold into "…", keeping the first folder and as much of the end,
// which says the most, as fits.
func placePath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	sep := string(filepath.Separator)
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		switch {
		case p == home:
			return "~"
		case strings.HasPrefix(p, home+sep):
			p = "~" + p[len(home):]
		}
	}
	if uxlog.Width(p) <= placeMax {
		return p
	}
	parts := strings.Split(p, sep)
	head, first := parts[0]+sep, 1 // "~/", or a volume ("C:\")
	if parts[0] == "" && len(parts) > 2 {
		head, first = sep+parts[1]+sep, 2 // "/var/"
	}
	if len(parts)-1 <= first {
		return p
	}
	tail := parts[len(parts)-1]
	for i := len(parts) - 2; i >= first; i-- {
		next := parts[i] + sep + tail
		if uxlog.Width(head+"…"+sep+next) > placeMax {
			break
		}
		tail = next
	}
	if head+"…"+sep+tail == p || strings.HasPrefix(p, head+tail) {
		return p
	}
	return head + "…" + sep + tail
}

// sanitizeForDisplay strips control characters, Unicode format and
// bidirectional-override characters from peer-supplied text and caps it at
// maxLen runes. Shared guard for any untrusted string we print: without
// the bidi filter a peer can spoof display order with U+202E "RIGHT-TO-
// LEFT OVERRIDE" and friends — the textbook display-spoofing trick.
func sanitizeForDisplay(s string, maxLen int) string {
	return sanitizeRunes(s, maxLen, false)
}

// sanitizeTextPayload is the TTY-mode filter for peer-supplied --text:
// same strip as sanitizeForDisplay but keeps \n and \t so multi-line
// text stays readable. Piped stdout bypasses it — bytes must stay exact.
func sanitizeTextPayload(s string) string {
	return sanitizeRunes(s, math.MaxInt, true)
}

func sanitizeRunes(s string, maxLen int, keepWhitespace bool) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if keepWhitespace && (r == '\n' || r == '\t') {
			out = append(out, r)
			continue
		}
		if unsafeDisplayRune(r) {
			continue
		}
		out = append(out, r)
	}
	if len(out) <= maxLen {
		return string(out)
	}
	if maxLen <= 0 {
		return ""
	}
	if maxLen < 4 {
		return string(out[:maxLen])
	}
	// Truncate in the middle with a visible ellipsis: this name is what
	// the user consents to, so a cut must not masquerade as complete, and
	// keeping the tail leaves the real extension in view.
	tail := 16
	if maxLen-tail-1 < 1 {
		tail = maxLen / 2
	}
	return string(out[:maxLen-tail-1]) + "…" + string(out[len(out)-tail:])
}

// unsafeDisplayRune reports a control or spoofing character that must never
// reach a terminal: C0, DEL, C1 controls (some terminals interpret U+0080–
// U+009F as 8-bit CSI/OSC), line/paragraph separators, bidi controls, and
// Unicode format characters.
func unsafeDisplayRune(r rune) bool {
	switch {
	case r < 0x20, r == 0x7F, unicode.IsControl(r),
		r == 0x2028, r == 0x2029, isBidi(r), unicode.Is(unicode.Cf, r):
		return true
	}
	return false
}

// sanitizeRemote sanitizes a peer-supplied hostname for display, then
// strips the mDNS ".local" suffix that macOS / many Linuxes tack onto
// Bonjour hostnames, falling back to a neutral placeholder when empty.
func sanitizeRemote(s string) string {
	clean := strings.TrimSuffix(sanitizeForDisplay(s, 64), ".local")
	if clean == "" {
		// "peer" reads as a neutral placeholder instead of "(unknown)",
		// which can scan as "fsend failed to detect something". The
		// transfer is fine; we just don't have a hostname to display.
		return "peer"
	}
	return clean
}

// isBidi reports whether r is one of the bidirectional formatting
// codepoints that can be abused to spoof display order.
func isBidi(r rune) bool {
	switch {
	case r >= 0x202A && r <= 0x202E: // LRE, RLE, PDF, LRO, RLO
		return true
	case r >= 0x2066 && r <= 0x2069: // LRI, RLI, FSI, PDI
		return true
	case r == 0x200E || r == 0x200F: // LRM, RLM
		return true
	}
	return false
}

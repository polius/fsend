package main

import (
	"context"
	"crypto/rand"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/connpath"
	"github.com/polius/fsend/internal/conv"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/qrcode"
	"github.com/polius/fsend/internal/transfer"
	"github.com/polius/fsend/internal/uxlog"
	"github.com/polius/fsend/internal/wire"
)

// sendPlan is everything the transfer phase needs about what to send. It
// replaces the old (items, kind, totalFiles, label) tuple threaded through
// the pair coordinator.
type sendPlan struct {
	mode        wire.TransferMode
	sources     []transfer.Source // ModeFiles
	stream      io.Reader         // ModeStream
	isText      bool
	displayName string // peer-facing label (single filename, "myproj/", "N items")
	label       string // local UX label for the "Sending …" line
	totalFiles  int
	totalBytes  uint64
	// walkSkips are entries the walk left out (a broken link inside a
	// folder): warned about before the code, listed with the files that
	// could not be read at the end, and the exit is E050.
	walkSkips []transfer.WalkSkip
}

func (p *sendPlan) consumable() bool { return p.mode == wire.ModeStream }

// runSend executes the send-side flow.
func runSend(f *flags, paths []string) error {
	errorRole = "sender"
	if f.textArg != "" && len(paths) > 0 {
		return fmt.Errorf("%w: --text cannot be combined with positional arguments", fserrors.ErrUsage)
	}
	if f.textArg == "" && len(paths) == 0 {
		return fmt.Errorf("%w: nothing to send (provide a file, a directory, or --text)", fserrors.ErrUsage)
	}
	for _, rf := range []struct {
		name string
		set  bool
	}{{"--out", f.outDir != ""}, {"--yes", f.yes}, {"--overwrite", f.overwrite}, {"--rename", f.rename}, {"--checksum", f.checksum}, {"--manifest", f.manifest != ""}} {
		if rf.set {
			return fmt.Errorf("%w: %s is a receive-side flag and has no effect when sending", fserrors.ErrUsage, rf.name)
		}
	}

	ctx, cancel := signalContext(f.quiet)
	defer cancel()

	plan, err := collectPlan(f, paths)
	if err != nil {
		return err
	}

	// --preview lists what would be sent and stops — no code, no pairing,
	// and no password prompt.
	if f.preview {
		if plan.mode != wire.ModeFiles {
			return fmt.Errorf("%w: --preview only applies to file or folder sends", fserrors.ErrUsage)
		}
		if f.json {
			return fmt.Errorf("%w: --json does not apply to --preview (its CSV is already machine-readable)", fserrors.ErrUsage)
		}
		return writeSendPreview(os.Stdout, plan.sources)
	}

	// Settle the terminal's background before any prompt draws (and before
	// its read), as every other drawing path does.
	if !f.quiet {
		uxlog.DetectTheme()
	}
	// Offer a newer release before a code exists: a "yes" ends the run
	// (errUpdateDone) so nothing has been shown or shared yet.
	if err := promptUpdate(ctx, f, "sending"); err != nil {
		return err
	}
	if err := resolvePassword(ctx, f, true); err != nil {
		return err
	}

	c, err := code.Generate()
	if err != nil {
		return fmt.Errorf("generating code: %w", err)
	}
	cfg := loadConfig(f.quiet)

	if !f.quiet {
		for _, sk := range plan.walkSkips {
			uxlog.Status(uxlog.Warn(), fmt.Sprintf("Skipping %s: %s",
				sanitizeForDisplay(sk.Path, 160), sanitizeForDisplay(sk.Reason, 160)))
		}
	}
	// A receiver that installs fresh pairs through the default server, so
	// the install-and-receive hint only holds when this send uses it too.
	waitSpin := printSendArtifact(f, c, plan, withServerOverride(cfg).IsDefault())
	return runSendParallel(ctx, f, plan, c, cfg, waitSpin)
}

// collectPlan resolves CLI args into a sendPlan. Directories are walked
// recursively into per-file entries (no tar); a single dir/file or multiple
// paths all flow through the one listing-based path.
func collectPlan(f *flags, paths []string) (*sendPlan, error) {
	stdinSend := len(paths) == 1 && paths[0] == "-"
	streamMisuse := f.textArg != "" || stdinSend
	if len(f.excludes) > 0 && streamMisuse {
		return nil, errExcludeMisuse()
	}
	if f.as != "" {
		// Files keep their own names; text is printed, not saved.
		if !stdinSend {
			return nil, fmt.Errorf("%w: --as names a piped stream (cat db.sql | fsend --as db.sql); files keep their own names", fserrors.ErrUsage)
		}
		if b := filepath.Base(f.as); b != f.as || b == "." || b == ".." || strings.ContainsAny(f.as, `/\`) {
			return nil, fmt.Errorf("%w: --as takes a file name, not a path: %q", fserrors.ErrUsage, f.as)
		}
		if strings.EqualFold(f.as, ".fsend") {
			return nil, fmt.Errorf("%w: --as cannot be .fsend (reserved for partial downloads)", fserrors.ErrUsage)
		}
		for _, r := range f.as {
			if unsafeDisplayRune(r) {
				return nil, fmt.Errorf("%w: --as cannot contain control or invisible characters", fserrors.ErrUsage)
			}
		}
	}

	if f.textArg != "" {
		name := "fsend-text-" + shortRand() + ".txt"
		return &sendPlan{
			mode: wire.ModeStream, isText: true, stream: strings.NewReader(f.textArg),
			displayName: name, label: "text", totalBytes: uint64(len(f.textArg)),
		}, nil
	}
	if stdinSend {
		name := f.as
		if name == "" {
			name = "fsend-stdin-" + shortRand()
		}
		return &sendPlan{
			mode: wire.ModeStream, stream: os.Stdin,
			displayName: name, label: "stdin stream",
		}, nil
	}

	hasDir, err := containsDirectory(paths)
	if err != nil {
		return nil, err
	}
	if !hasDir && len(f.excludes) > 0 {
		return nil, errExcludeMisuse()
	}

	links, err := parseLinkPolicy(f.links)
	if err != nil {
		return nil, err
	}
	sources, skips, err := transfer.WalkReport(paths, f.excludes, links)
	if err != nil {
		return nil, mapLocalReadErr(err)
	}
	// Check the per-transfer entry cap now, before a code is issued, rather
	// than after the receiver has accepted.
	if len(sources) > transfer.MaxEntries {
		return nil, fmt.Errorf("%w: %d files and folders, the limit is %d", fserrors.ErrTooManyEntries, len(sources), transfer.MaxEntries)
	}
	plan := &sendPlan{
		mode:       wire.ModeFiles,
		walkSkips:  skips,
		sources:    sources,
		totalFiles: transfer.CountFiles(sources),
		totalBytes: transfer.TotalBytes(sources),
	}
	switch {
	case len(paths) == 1 && !transfer.IsContentsRef(paths[0]):
		// A single named file/dir arrives wrapped under its own name. Use the
		// resolved basename so it matches where files land (Walk roots at the
		// absolute base) — e.g. `fsend myproj` / `fsend ../myproj`.
		name := resolvedBase(paths[0])
		if hasDir {
			name += "/"
		}
		plan.displayName = name
		plan.label = sanitizeForDisplay(name, 128) // shown as "Sending <name> · N files · …"
	default:
		// Multiple paths, or a contents send (`fsend .`): no single wrapper
		// name — describe it by count, like a multi-file transfer. label stays
		// empty so the "Sending" line reads "Sending N files · …".
		plan.displayName = uxlog.CountNoun(plan.totalFiles, "file")
	}
	// Nothing at all to send (empty folder, or everything excluded): fail fast
	// instead of generating a code and waiting on a receiver for a no-op.
	if len(sources) == 0 {
		msg := "nothing to send — the folder is empty"
		switch {
		case len(skips) > 0:
			msg = "nothing to send — the folder holds only broken links"
		case len(f.excludes) > 0:
			msg = "nothing to send — every file matched --exclude"
		}
		return nil, fmt.Errorf("%w: %s", fserrors.ErrUsage, msg)
	}
	return plan, nil
}

// resolvedBase returns the basename of p after resolving it to an absolute
// path, so "." and "foo/." and "foo/" all yield the real directory name (the
// same root Walk assigns). Falls back to the lexical base on error.
func resolvedBase(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return filepath.Base(abs)
	}
	return filepath.Base(p)
}

// parseLinkPolicy maps --links to the walk's policy.
func parseLinkPolicy(s string) (transfer.LinkPolicy, error) {
	switch s {
	case "", "preserve":
		return transfer.LinkPreserve, nil
	case "follow":
		return transfer.LinkFollow, nil
	case "skip":
		return transfer.LinkSkip, nil
	}
	return 0, fmt.Errorf("%w: invalid --links %q (expected preserve, follow or skip)", fserrors.ErrUsage, s)
}

func errExcludeMisuse() error {
	return fmt.Errorf("%w: --exclude only applies when sending a directory", fserrors.ErrUsage)
}

func mapLocalReadErr(err error) error {
	if errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("%w: %v", fserrors.ErrReadFailed, err)
	}
	return err
}

// containsDirectory reports whether any path is a directory, surfacing a
// precise error for a missing path.
func containsDirectory(paths []string) (bool, error) {
	hasDir := false
	for _, p := range paths {
		st, err := os.Stat(p)
		if err != nil {
			if os.IsNotExist(err) {
				// Stat follows symlinks, so a dangling link lands here even
				// though the path exists. Leave it for Walk, which reports
				// E036 with the link's target — not a false "no such file".
				if _, lerr := os.Lstat(p); lerr == nil {
					continue
				}
				return false, fmt.Errorf("%w: %s", fserrors.ErrSourceNotFound, p)
			}
			return false, fmt.Errorf("%w: %s: %v", fserrors.ErrReadFailed, p, err)
		}
		if st.IsDir() {
			hasDir = true
		}
	}
	return hasDir, nil
}

// shortRand returns an 8-char crypto-random alphanumeric string used only to
// make default display names distinct.
func shortRand() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failing is effectively impossible, but the old constant
		// "00000000" would let two runs share a default name; a timestamp at
		// least keeps them distinct. Display-name only — never security-bearing.
		return fmt.Sprintf("%08x", uint32(time.Now().UnixNano())) //nolint:gosec // truncation intended: an 8-hex-digit name suffix
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b[:])
}

// installCommand is the one line that installs fsend and receives with
// the code (scripts/install.sh takes the code as its argument and runs
// the fresh binary with it). It rides only in the JSON code event now;
// the human output is just the code block.
func installCommand(c string) string {
	return "curl -fsSL https://getfsend.alzina.dev | sh -s -- " + c
}

// installCommandPowerShell is installCommand for a Windows receiver, run
// in PowerShell: scripts/install.ps1 takes the code as -Code. The plain
// one-liner (irm … | iex) cannot pass a parameter, so the script is run as
// a block that can. This spelling fits 80 columns under the list indent
// with any code; `& ([scriptblock]::Create((irm …))) -Code …` is the same
// call and does not. scripts/smoke-install.ps1 runs both.
func installCommandPowerShell(c string) string {
	return `iex "& {$(irm https://getfsend.alzina.dev/windows)} -Code ` + c + `"`
}

// printSendArtifact renders the receive-command block and starts the
// "Waiting for receiver" spinner. --quiet emits just the code on stdout.
// installHint adds the install-and-receive commands to the JSON code
// event (only meaningful on the default server); the human output stays
// limited to the code block.
func printSendArtifact(f *flags, c string, plan *sendPlan, installHint bool) *uxlog.Spinner {
	// Under --json the code event replaces --quiet's bare-code line —
	// stdout must carry exactly one machine format.
	install, installPS := "", ""
	if installHint {
		install, installPS = installCommand(c), installCommandPowerShell(c)
	}
	jsonEmitCode(c, install, installPS)
	if f.quiet {
		if !jsonEnabled() {
			printBareCode(c)
		}
		return nil
	}
	// Piped or redirected stdout (`fsend f | pbcopy`, `code=$(fsend f)`)
	// gets the bare code too, so scripts needn't know about --quiet. Not
	// when stdout and stderr share a sink (2>&1): the code is already there.
	if !jsonEnabled() && !stdoutIsTTY() && !sameSink(os.Stdout, os.Stderr) {
		printBareCode(c)
	}
	// The grid: the arrow in the gutter, the subject in bold, the counts
	// and size as faint detail beneath it.
	uxlog.Blank()
	head, detail := "Sending text", uxlog.HumanBytes(conv.Int64(plan.totalBytes))
	switch {
	case plan.mode == wire.ModeStream && plan.isText:
	case plan.mode == wire.ModeStream && f.as != "":
		head, detail = "Sending stdin as "+uxlog.Subject(sanitizeForDisplay(f.as, 128)), "size unknown"
	case plan.mode == wire.ModeStream:
		head, detail = "Sending stdin", "size unknown"
	default:
		head = "Sending " + uxlog.CountNoun(plan.totalFiles, "file")
		if plan.label != "" {
			head = "Sending " + uxlog.Subject(plan.label)
		}
		detail = uxlog.Join(uxlog.CountNoun(plan.totalFiles, "file"), uxlog.HumanBytes(conv.Int64(plan.totalBytes)))
	}
	uxlog.Status(uxlog.SendArrow(), head)
	uxlog.Note(detail)
	if plan.mode == wire.ModeFiles {
		// Directory-only sends (an empty folder) survive collectPlan's
		// nothing-to-send guard because the dir entry itself is a source.
		// Sending it is legitimate — but "0 files" is usually a mistake,
		// so say what will actually happen.
		if plan.totalFiles == 0 {
			uxlog.Status(uxlog.Warn(), "No files here — only the empty directory will be created on the other side.")
		}
		renderPreview(os.Stderr, senderPreview(plan.sources))
	}
	uxlog.Blank()
	copied := copyCommand(f, "fsend "+c)
	renderCodeBlock(os.Stderr, c, f.passArg != "", copied)
	renderSendQRBlock(os.Stderr, f, c)
	uxlog.Blank()
	return uxlog.StartSpinner("Waiting for receiver", uxlog.HintCancel)
}

// printBareCode writes the share code alone on stdout, the machine channel
// (--quiet, or a piped stdout).
func printBareCode(c string) {
	_, _ = fmt.Fprintln(os.Stdout, c)
}

// renderCodeBlock prints the "run this on the other machine" block: the
// command alone on its line, set off by indentation and blank lines rather
// than a frame, so a triple-click copies a runnable command and one layout
// works at every width. "fsend" is bold default and the code the one orange
// thing on screen: the part the user reads back or dictates. The faint
// line under it says what the code is good for, and that it is on the
// clipboard when a helper confirmed the copy.
func renderCodeBlock(w io.Writer, c string, password, copied bool) {
	out := uxlog.On(w)
	out.Line("On the other machine, run")
	out.Blank()
	out.Command(uxlog.Subject("fsend") + " " + uxlog.Code(c))
	out.Blank()
	valid := "valid for " + codeLifetime(pairTTL)
	note := uxlog.Join("One receiver", valid)
	if copied {
		note = uxlog.Join("Copied to clipboard", "one receiver", valid)
	}
	if password {
		note = uxlog.Join(note, "they need the password too")
	}
	// Wrapped at word boundaries: a narrow pane must not break it mid-word.
	out.NoteWrapped(note)
}

// senderPreview projects the walked sources into preview rows, dropping
// directory entries so the count matches the "N files" headline. Names are
// the user's own local paths, so no display sanitization is needed.
func senderPreview(sources []transfer.Source) []previewItem {
	items := make([]previewItem, 0, len(sources))
	for _, s := range sources {
		if s.Entry.Type == wire.EntryDir {
			continue
		}
		// Followed symlinks travel as regular files; annotate the row with the
		// origin link so the user sees it was a symlink — and so a size that
		// repeats (link + its target both in the set) reads as intentional.
		items = append(items, previewItem{
			name: sanitizeForDisplay(s.Entry.RelativePath, 128),
			size: s.Entry.Size,
			from: sanitizeForDisplay(s.LinkTarget, 128),
		})
	}
	return items
}

// writeSendPreview writes a CSV (path,size) of the files that would be sent,
// for --preview. Directories are structural and omitted so the rows match the
// "N files" count; encoding/csv quotes any path containing a comma or quote.
func writeSendPreview(w io.Writer, sources []transfer.Source) error {
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"path", "size"})
	for _, s := range sources {
		if s.Entry.Type == wire.EntryDir {
			continue
		}
		_ = cw.Write([]string{csvSafe(s.Entry.RelativePath), strconv.FormatUint(s.Entry.Size, 10)})
	}
	cw.Flush()
	return cw.Error()
}

// senderStats reports a finished send's tallies. skippedFiles counts entries
// the receiver already had (declined via DecisionSkip) — the signal that
// distinguishes an "already up to date" no-op from a real transfer. The
// summary's size is the offered total (plan.totalBytes); moved is what
// actually crossed the wire, so a partial send reads "Y (X sent)".
type senderStats struct {
	moved        int64 // bytes pushed on the wire this run
	skippedFiles int   // whole files (non-dir) the receiver declined, keptFiles included
	keptFiles    int   // subset of skippedFiles the receiver kept as differing copies
	verified     int   // files the receiver checked against our BLAKE3 roots
	// allTransferred is set when every file crossed and the receiver
	// confirmed it: no skips, keeps, refusals or unreadable sources. The
	// summary then says so instead of leaving the user to infer it.
	allTransferred bool
}

// newSenderProgress builds the progress callbacks driving a single overall
// bar. Returns close, progress, onResume, onSkip, a stats getter, and
// onStreamingEOF (latches the bar total once a stream EOFs). All callbacks
// run on the single send-loop goroutine, so the counters need no locking.
func newSenderProgress(f *flags, plan *sendPlan) (closeFn func(), progressFn func(uint32, uint64), onResume func(uint32, uint64, uint64), onSkip func(uint32, bool), stats func() senderStats, onStreamingEOF func(uint32, uint64), resetCounts func()) {
	prev := make(map[uint32]uint64)
	var s senderStats
	var bar *uxlog.Progress
	// Current-file chip: multi-file transfers only — a single file's name is
	// already in the pre-transfer block. Names are our own local paths, so no
	// display sanitization is needed (matches senderPreview).
	var names map[uint32]string
	var ordinal map[uint32]int
	if plan.mode == wire.ModeFiles && plan.totalFiles > 1 {
		// Same projection the preview list uses, trimmed by the same shared
		// root the headline already names — otherwise every chip row repeats
		// "myproject/" and spends columns on the one part of the path that
		// never changes.
		items := senderPreview(plan.sources)
		stripCommonDir(items)
		names = make(map[uint32]string, len(items))
		ordinal = make(map[uint32]int, len(items))
		k := 0
		for _, src := range plan.sources {
			if src.Entry.Type == wire.EntryDir {
				continue
			}
			names[src.Entry.Index] = items[k].name
			ordinal[src.Entry.Index] = k + 1
			k++
		}
	}
	curFile := ^uint32(0)
	setLabel := func(fi uint32) {
		if names == nil || fi == curFile {
			return
		}
		curFile = fi
		bar.SetLabel(names[fi])
		// The "file i/N" counter is the honest progress signal for a folder
		// of many small files, where the byte bar barely moves.
		bar.SetFilePos(ordinal[fi], plan.totalFiles)
	}
	ensureBar := func() {
		if bar == nil && !f.quiet && wantsBar(conv.Int64(plan.totalBytes), plan.mode == wire.ModeStream && !plan.isText) {
			bar = uxlog.New(conv.Int64(plan.totalBytes), names != nil)
		}
	}
	// pos is the bar's position (resumed prefixes included), for the
	// "stopped at 52%" line a dropped receiver gets.
	var pos int64
	var jp jsonProgress
	advance := func(d int64) {
		pos += d
		if plan.totalBytes > 0 {
			sendState.setPct(uxlog.Percent(pos, conv.Int64(plan.totalBytes)))
		}
		file := ""
		if names != nil && curFile != ^uint32(0) {
			file = names[curFile]
		}
		jp.emit(pos, conv.Int64(plan.totalBytes), file)
	}
	return func() { bar.Done() },
		func(fi uint32, b uint64) {
			ensureBar()
			setLabel(fi)
			// Never move the mark back: on a retry the sender can report a
			// byte count below the prior attempt's high-water mark (a file
			// restarted from 0, or resumed below what an earlier attempt
			// sent). Those bytes were already counted, and counting them
			// again pushed the bar and the summary's moved total past the
			// file size.
			if b <= prev[fi] {
				return
			}
			d := b - prev[fi]
			prev[fi] = b
			// d is a byte delta bounded by the file size, and the listing
			// caps every size and the total at MaxInt64 (validateListing).
			step := int64(d) //nolint:gosec // G115: bounded by the listing's MaxInt64 cap
			bar.Add(step)
			advance(step)
			s.moved += step
		},
		func(fi uint32, offset, total uint64) {
			if offset > prev[fi] {
				// Reflect the resumed prefix in the bar so it shows true
				// progress; the summary's total comes from the offered size,
				// so no separate byte counter is needed here.
				d := conv.Int64(offset - prev[fi])
				prev[fi] = offset
				ensureBar()
				bar.Add(d)
				advance(d)
			}
			if !f.quiet {
				uxlog.Note(resumeNotice(offset, total))
			}
		},
		func(_ uint32, kept bool) {
			s.skippedFiles++
			if kept {
				s.keptFiles++
			}
		},
		func() senderStats { return s },
		func(_ uint32, finalBytes uint64) { bar.SetTotal(conv.Int64(finalBytes), true) },
		func() {
			// A retry reclassifies against the receiver and re-fires onSkip, so
			// the file tallies must start fresh; moved bytes are keyed per file
			// (prev map) and only ever count upward, so they persist without
			// being counted twice.
			s.skippedFiles = 0
			s.keptFiles = 0
		}
}

// resumeNotice renders the "Resuming from 141 MB (71%)" clause.
func resumeNotice(offset, total uint64) string {
	s := "Resuming from " + uxlog.HumanBytes(conv.Int64(offset))
	if total > 0 {
		s += fmt.Sprintf(" (%d%%)", uxlog.Percent(conv.Int64(offset), conv.Int64(total)))
	}
	return s
}

// printSendSummary renders the post-transfer outcome: the outcome line,
// then the numbers, then the exceptions, each detail line faint and short
// enough for 60 columns whatever the device name —
//
//	✓ Sent report.pdf to bobs-laptop
//	  2.4 MB · 0.3 s · 7.0 MB/s
//	  8 already there · 3 kept by the receiver
//
// subject names what was sent when there is a single path (plan.label), so
// the summary mirrors the receiver's "Saved X to Y" shape. Files the
// receiver kept are its choice, not a fault of the send: the tick stays
// when anything arrived, and "Nothing sent" carries no glyph at all.
// Partial skips without the kept flag stay neutral: an old receiver
// doesn't report the distinction (wire.Decision.Kept).
func printSendSummary(f *flags, subject string, total int64, s senderStats, elapsed time.Duration) {
	if f.quiet {
		return
	}
	// Everything skipped, nothing kept: the receiver already had it all and
	// says "Already up to date" — "Sent · (0 B sent)" would contradict
	// itself. Mirror the receiver's headline.
	if s.moved == 0 && s.keptFiles == 0 && s.skippedFiles > 0 {
		// The listing above already counted the files; the receiver's
		// screen ends the same way.
		uxlog.Status(uxlog.Check(), "Already up to date")
		return
	}
	glyph, headline := uxlog.Check(), "Sent"
	if subject != "" {
		headline += " " + subject
	}
	if peer := sendState.peerName(); peer != "" {
		headline += " to " + peer
	}
	if s.keptFiles > 0 && s.moved == 0 {
		// "Sent — 2.1 MB" would contradict itself; name the outcome.
		glyph, headline = uxlog.Info(), "Nothing sent"
	}
	uxlog.Status(glyph, headline)
	uxlog.Note(summaryDetail(total, s.moved, "sent", elapsed))
	var exceptions []string
	if s.verified > 0 && !s.allTransferred {
		exceptions = append(exceptions, uxlog.CountNoun(s.verified, "file")+" verified (BLAKE3)")
	}
	if n := s.skippedFiles - s.keptFiles; n > 0 {
		// The receiver's word for these is "up to date"; "skipped" reads
		// like a failure on the side that did nothing wrong.
		exceptions = append(exceptions, fmt.Sprintf("%d already there", n))
	}
	if s.keptFiles > 0 {
		exceptions = append(exceptions, fmt.Sprintf("%d kept by the receiver", s.keptFiles))
	}
	if len(exceptions) > 0 {
		uxlog.Note(uxlog.Join(exceptions...))
	}
	if s.allTransferred {
		uxlog.Status(uxlog.Check(), "All files transferred · "+
			uxlog.CountNoun(s.verified, "file")+" verified (BLAKE3)")
	}
	if s.keptFiles == 0 && s.moved > 0 {
		uxlog.Notify("Sent "+uxlog.HumanBytes(max(total, s.moved)), time.Since(runStart))
	}
}

// sendSubject names what a send carried, for the summary headline: the
// single path (green, a file reference), "3 files", "text" or "stdin".
func sendSubject(plan *sendPlan) string {
	switch {
	case plan.mode == wire.ModeStream && plan.isText:
		return "text"
	case plan.mode == wire.ModeStream:
		return "stdin"
	case plan.label != "":
		return uxlog.Subject(plan.label)
	}
	return uxlog.CountNoun(plan.totalFiles, "file")
}

// wantsBar reports whether a transfer earns a progress bar: anything of a
// megabyte or more, and streams of unknown size. Smaller transfers finish
// before a bar says anything; the summary line covers them.
func wantsBar(total int64, unknownSize bool) bool {
	return unknownSize || total >= 1000*1000
}

// sendState is the sender's memory across re-pair rounds: who the
// receiver is and how far the last round got, for the lines that name
// them. Package state like errorRole: the transfer stack is long gone by
// the time some of those lines print.
var sendState sessionState

type sessionState struct {
	mu       sync.Mutex
	peer     string // sanitized device name; "" until the first HELLO_ACK
	accepted string // the peer that last accepted; "" until one has
	pct      int    // bar position of the latest round, 0..100
}

func (s *sessionState) setPeer(name string) (changed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed = name != s.peer
	s.peer = name
	return changed
}

func (s *sessionState) peerName() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.peer
}

// markAccepted records that the current peer accepted, reporting whether
// that is news (a retry round re-accepts silently).
func (s *sessionState) markAccepted() (changed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed = s.accepted != s.peer
	s.accepted = s.peer
	return changed
}

// acceptedBy reports whether name has already accepted this send.
func (s *sessionState) acceptedBy(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return name != "" && s.accepted == name
}

func (s *sessionState) setPct(p int) {
	s.mu.Lock()
	s.pct = p
	s.mu.Unlock()
}

func (s *sessionState) percent() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pct
}

// onPeer is the sender's transfer.SendOptions.OnPeer: it records the
// receiver's self-reported device name for the lines that name it, and
// tells --json who it is (once per receiver). The HELLO reply is not
// consent — see onAccepted.
func onPeer(hostname string, path connpath.Info) {
	name := sanitizeRemote(hostname)
	if sendState.setPeer(name) {
		jsonEmitPeer(name, jsonRoute(path.Kind))
	}
}

// onAccepted prints "✓ bobs-laptop accepted" once the receiver has really
// agreed (transfer.SendOptions.OnAccepted) — once per receiver, so a retry
// round doesn't repeat it.
func onAccepted(f *flags) {
	if !sendState.markAccepted() {
		return
	}
	jsonEmitAccepted()
	if !f.quiet {
		uxlog.Status(uxlog.Check(), sendState.peerName()+" accepted")
	}
}

// passwordMissNotice names a round that ended on the password.
func passwordMissNotice(err error) string {
	who := sendState.peerName()
	if who == "" {
		who = "the receiver"
	}
	if errors.Is(err, fserrors.ErrPasswordRequired) {
		return "No password from " + who
	}
	return "Wrong password from " + who
}

// dropNotice is what a sender sees when its receiver goes away
// mid-transfer: the headline (who, and how far it got) and the label for
// the resume command, which the caller prints with LineCommand so the code
// is never split by a wrap.
func dropNotice(deliberate bool) (headline, label string) {
	who := sendState.peerName()
	at := ""
	if p := sendState.percent(); p > 0 && p < 100 {
		at = fmt.Sprintf(" at %d%%", p)
	}
	if deliberate {
		if who == "" {
			who = "The receiver"
		}
		return fmt.Sprintf("%s stopped%s", who, at), "To resume, rerun on that device:"
	}
	if who == "" {
		who = "the receiver"
	}
	return fmt.Sprintf("Lost contact with %s%s — waiting", who, at), "To resume, rerun on that device:"
}

// summaryDetail renders the numbers line shared by both summaries:
// "209.7 MB · 4.5 s · 46.1 MB/s". The route is not repeated here: it was
// already named when the connection was established. moved below total
// says so ("50 MB of 200 MB sent") and bases the rate on moved alone —
// unless the two round to the same figure, where the clause would only
// repeat it.
func summaryDetail(total, moved int64, verb string, elapsed time.Duration) string {
	// A stream's total is unknown up front (0); by summary time the moved
	// count is the size — "0 B" for a 15 MB pipe would be a lie.
	if moved > total {
		total = moved
	}
	size := uxlog.HumanBytes(total)
	if moved < total && moved > 0 && uxlog.HumanBytes(moved) != size {
		size = uxlog.HumanBytes(moved) + " of " + size + " " + verb
	}
	// With zero bytes moved, elapsed is prompt dwell or connection wall
	// time, not a transfer duration — "0 B · 5.8 s" reads as a slow
	// transfer. Omit it (HumanRate already suppresses the rate).
	dur := ""
	if moved > 0 {
		dur = uxlog.HumanDuration(elapsed)
	}
	return uxlog.Join(size, dur, uxlog.HumanRate(moved, elapsed))
}

// displayPath renders an absolute path as short as it stays unambiguous:
// relative to the working directory ("." or "./sub/x"), else with $HOME
// collapsed to "~". Long absolute paths made prompts wrap.
func displayPath(p string) string {
	if wd, err := os.Getwd(); err == nil {
		if p == wd {
			return "."
		}
		if rel, err := filepath.Rel(wd, p); err == nil && filepath.IsLocal(rel) {
			return "." + string(filepath.Separator) + rel
		}
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	if p == home {
		return "~"
	}
	if strings.HasPrefix(p, home+string(filepath.Separator)) {
		return "~" + p[len(home):]
	}
	return p
}

// signalContext wires Ctrl-C / SIGTERM to ctx cancellation; a second signal
// reverts to the default disposition and terminates outright. Teardown
// (session delete, QUIC close) usually ends within a second; only when it
// doesn't does the force-quit hint appear — otherwise the pause reads as a
// hang.
func signalContext(quiet bool) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	var mu sync.Mutex
	var hint *time.Timer
	done := false
	released := make(chan struct{})
	var releaseOnce sync.Once
	go func() {
		select {
		case <-ch:
		case <-ctx.Done():
			return // run finished without a signal
		}
		// Notice before cancel(): the grid printer clears a live spinner's
		// line first, and hands the line to a live progress bar, whose next
		// refresh would erase a raw stderr write; cancel() races the bar's
		// teardown.
		if !quiet {
			// The terminal has just echoed "^C", leaving the cursor two
			// columns in; the line belongs in column 0.
			uxlog.StatusAfterInterrupt(uxlog.Info(), "Cancelling…")
			mu.Lock()
			if !done {
				hint = time.AfterFunc(time.Second, func() {
					uxlog.Line("Still cleaning up — press Ctrl-C again to force quit.")
				})
			}
			mu.Unlock()
		}
		cancel()
		// A second signal force-quits. Caught rather than left to the
		// default action, so the terminal's flow control comes back first.
		select {
		case s := <-ch:
			restoreTerminalState()
			uxlog.RestoreFlowControl()
			n := 2 // SIGINT
			if sn, ok := s.(syscall.Signal); ok {
				n = int(sn)
			}
			os.Exit(128 + n)
		case <-released:
		}
	}()
	// The caller's cancel marks teardown done: release the signal and make
	// sure the hint never fires late.
	return ctx, func() {
		signal.Stop(ch)
		releaseOnce.Do(func() { close(released) })
		cancel()
		mu.Lock()
		done = true
		if hint != nil {
			hint.Stop()
		}
		mu.Unlock()
	}
}

// sourceIssueHooks returns the engine callbacks for files that could not be
// read (skipped, reported now and listed at the end) or changed while being
// read, plus an accessor for the skipped paths. Keyed by index, so a retry
// that hits the same file doesn't count it twice.
func sourceIssueHooks(f *flags, plan *sendPlan) (skipped func() []string, countSkipped func() int, onSkipped func(uint32, error), onChanged func(uint32)) {
	var mu sync.Mutex
	paths := map[uint32]string{}
	runtimeSeen := map[uint32]struct{}{}
	// Entries the walk already left out, keyed from the top of the index
	// space so they never meet a real file index.
	for i, sk := range plan.walkSkips {
		paths[^uint32(i)] = sanitizeForDisplay(sk.Path, 160) + " — " + sanitizeForDisplay(sk.Reason, 160)
	}
	name := func(i uint32) string {
		if int(i) < len(plan.sources) {
			return sanitizeForDisplay(displayPath(plan.sources[i].AbsPath), 160)
		}
		return fmt.Sprintf("#%d", i)
	}
	skipped = func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := make([]string, 0, len(paths))
		for _, p := range paths {
			out = append(out, p)
		}
		sort.Strings(out)
		return out
	}
	countSkipped = func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(runtimeSeen)
	}
	onSkipped = func(i uint32, err error) {
		why := sanitizeForDisplay(sourceErrReason(err), 160)
		mu.Lock()
		paths[i] = name(i) + " — " + why
		runtimeSeen[i] = struct{}{}
		mu.Unlock()
		if !f.quiet {
			uxlog.Status(uxlog.Warn(), fmt.Sprintf("Skipped %s: %s", name(i), why))
		}
	}
	onChanged = func(i uint32) {
		if !f.quiet {
			uxlog.Status(uxlog.Warn(), name(i)+" changed while it was being sent — the copy may be inconsistent")
		}
	}
	return skipped, countSkipped, onSkipped, onChanged
}

// refusalHooks collects the entries the receiver refused because its system
// cannot create their names (transfer.SendOptions.OnRefused), keyed by index
// so a retry doesn't count one twice; list returns them sorted for
// printSkippedList, with how many more the receiver refused than it named
// (onMore, transfer.SendOptions.OnRefusedMore).
func refusalHooks(plan *sendPlan) (list func() (rows []string, more int), on func(uint32, string), onMore func(int)) {
	var mu sync.Mutex
	rows := map[uint32]string{}
	unnamed := 0
	list = func() ([]string, int) {
		mu.Lock()
		defer mu.Unlock()
		out := make([]string, 0, len(rows))
		for _, r := range rows {
			out = append(out, r)
		}
		sort.Strings(out)
		return out, unnamed
	}
	onMore = func(n int) {
		mu.Lock()
		unnamed = n
		mu.Unlock()
	}
	on = func(i uint32, reason string) {
		name := fmt.Sprintf("#%d", i)
		if int(i) < len(plan.sources) {
			name = sanitizeForDisplay(plan.sources[i].Entry.RelativePath, 160)
		}
		mu.Lock()
		// The reason is peer-supplied text: sanitize it like a name.
		rows[i] = name + " — " + sanitizeForDisplay(reason, 160)
		mu.Unlock()
	}
	return list, on, onMore
}

// sourceErrReason is the cause of a source read failure without the path
// (which the caller already shows).
func sourceErrReason(err error) string {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}

// skippedListRows is how many skipped files printSkippedList names before
// collapsing the rest into "… and N more".
const skippedListRows = 10

// printSkippedList lists files a transfer skipped, after the summary.
// cause, if set, says why ("could not be read"). more counts skipped files
// there is no row for (the receiver names only so many).
func printSkippedList(f *flags, cause string, rows []string, more int) {
	total := len(rows) + more
	if f.quiet || total == 0 {
		return
	}
	verb := "were"
	if total == 1 {
		verb = "was"
	}
	if cause != "" {
		cause += " and "
	}
	uxlog.Status(uxlog.Warn(), fmt.Sprintf("%s %s%s skipped:", uxlog.CountNoun(total, "file"), cause, verb))
	// uxlog.Shown: a list one over the limit is printed whole, so the
	// closing line never stands for a single file that has a row. (It can
	// still say "1 more" for a file the receiver counted without naming.)
	shown := uxlog.Shown(len(rows), skippedListRows)
	cols := uxlog.Columns()
	for _, r := range rows[:shown] {
		for _, line := range fitSkippedRow(r, cols) {
			uxlog.Item(line)
		}
	}
	if total > shown {
		more := fmt.Sprintf("… and %d more", total-shown)
		if cols > 0 {
			more = uxlog.Clip(more, max(1, cols-1-len(uxlog.ItemRow(""))))
		}
		uxlog.Item(more)
	}
}

// fitSkippedRow keeps a skipped-file row inside the pane: the name and its
// reason stay on one row when both still fit, otherwise each gets a clipped
// row of its own.
func fitSkippedRow(row string, cols int) []string {
	if cols <= 0 {
		return []string{row}
	}
	avail := max(1, cols-1-len(uxlog.ItemRow("")))
	if uxlog.Width(row) <= avail {
		return []string{row}
	}
	name, reason, ok := strings.Cut(row, " — ")
	if !ok {
		return []string{uxlog.Clip(row, avail)}
	}
	return []string{uxlog.Clip(name, avail), uxlog.Clip(reason, avail)}
}

func renderSendQRBlock(w io.Writer, f *flags, shareCode string) {
	if !f.qr {
		return
	}
	srv := withServerOverride(loadConfig(true)).EffectiveServer()
	uri := qrcode.FormatQRPayload(shareCode, srv, f.local || f.mode == modeLocal)
	grid, err := qrcode.EncodeQRMatrix(uri)
	if err != nil {
		return
	}
	out := uxlog.On(w)
	out.Blank()
	for _, line := range qrcode.RenderTerminalLines(grid, uxlog.ColorFor(w)) {
		out.Line(line)
	}
}

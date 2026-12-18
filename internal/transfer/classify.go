package transfer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/polius/fsend/internal/conv"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/wire"
)

// disposition is the receiver's local verdict for one listing entry.
type disposition uint8

const (
	dispNew       disposition = iota // absent → create/send
	dispIdentical                    // present and the same → skip
	dispDiffers                      // present, content/target differs
	dispConflict                     // present with a different kind (file↔dir↔symlink)
	dispResume                       // partial present → resume
	dispVerify                       // --checksum: present at matching size → hash to decide
	dispRefused                      // can't be placed safely (name collision, reserved name); skipped and reported
)

// entryPlan is one classified entry: its disposition, resolved target, and
// the wire Decision the sender receives (filled after consent).
type entryPlan struct {
	entry  wire.ListingEntry
	rel    string // OS-native path under the target dir (renamed under keep-both)
	target string
	disp   disposition

	resumeOffset uint64
	prefixBlocks [][32]byte // block hashes of the resume prefix
	partial      string     // resume partial path

	// sha256 holds the hex digest of the content written for this entry,
	// set when bytes actually landed and a manifest was requested.
	sha256 string
	// blockedAncestor marks a target reachable only by traversing a
	// receiver-side symlink in its path. Such an entry is kept untouched (never
	// sent, materialized, or chmod'd) even under --overwrite, so a write or
	// mode change can't escape the receive tree through the link.
	blockedAncestor bool
	// nonEmptyDir: a folder with contents sits where this entry goes. fsend
	// never deletes it, even under --overwrite.
	nonEmptyDir bool
	renamed     bool // keep-both: saved under a fresh name
	// replaceResume: a differing regular file whose partial from an
	// interrupted replace is still valid (resumeOffset/partial hold it). If
	// the user approves the replace, the transfer resumes from it instead of
	// sending every byte again.
	replaceResume bool
	// keptAs: an earlier keep-both copy of this exact version (rel path).
	keptAs string
	// keptCands (--checksum): the numbered copies beside the target whose
	// size matches the incoming file. Which of them, if any, holds this
	// version is decided by content (resolveVerify), then keptAs is set.
	keptCands  []string
	skipReason string // dispRefused: why, for the user
}

// needsConsent reports a destructive disagreement requiring --overwrite.
func (p *entryPlan) needsConsent() bool { return p.disp == dispDiffers || p.disp == dispConflict }

// classifySummary is the breakdown shown in the accept prompt.
type classifySummary struct {
	Total       int
	NewItems    int
	Identical   int
	Differing   int // dispDiffers + dispConflict
	Refused     int // entries that can't be placed (name collisions, reserved names)
	BytesToRecv uint64
	// OfferedBytes is the size of the whole payload (every entry), matching
	// the sender's total. The headline shows this so both sides agree on one
	// number; BytesToRecv is what the progress bar fills to.
	OfferedBytes uint64
	// DifferingBytes is the size of the differing/conflicting entries — bytes
	// that move only if the user consents to replace or keep both. The CLI
	// adds these to the bar total on consent so it doesn't read past 100%.
	DifferingBytes uint64
	Files          []SummaryEntry // per-file rows for the pre-transfer preview
	// Conflicts lists the entries that already exist and differ, so the
	// accept prompt can ask what to do with them in the same question.
	Conflicts []Conflict
}

// SummaryEntry is one regular file (or symlink) the receiver is offered, with
// the per-entry status the preview annotates rows with.
type SummaryEntry struct {
	Index        uint32 // wire file index, keys the progress callbacks
	RelativePath string
	Size         uint64
	Status       string // "new" | "identical" | "differs" | "resume" | "refused"
	Type         wire.EntryType
	// KeptAs names an earlier keep-both copy ("src/f1 (1).go") that already
	// holds this exact version (same size and mtime). Under keep-both the
	// file counts as up to date instead of gaining another copy.
	KeptAs string
}

// Conflict describes one entry that disagrees with what's on disk, for the
// consolidated overwrite prompt.
type Conflict struct {
	RelativePath string
	Kind         string // "differs" | "file vs folder" | "folder vs file" | "symlink"
	LocalSize    int64
	LocalModTime time.Time // local copy's mtime; the tiebreaker when sizes read equal
	IncomingSize uint64
	// IncomingModTime is the sender's mtime for the entry (whole seconds),
	// so the prompt can say which copy is newer.
	IncomingModTime time.Time
	// NonEmptyDir: a folder with contents is in the way. Replace keeps it
	// (fsend never deletes a folder's contents); keep both still works.
	NonEmptyDir bool
	// KeptAs: see SummaryEntry.KeptAs.
	KeptAs string
}

// classifier resolves listing entries against the receive directory.
type classifier struct {
	// ctx ends the hashing of partials when the transfer does (a dropped
	// connection, Ctrl-C); nil means no deadline.
	ctx       context.Context
	targetDir string
	checksum  bool
	sem       fsSemantics
	ps        *partialStore
	progress  func(done, total uint64) // resume-prefix hashing

	// policy is the conflict answer given up front (--rename, --overwrite),
	// when there is one: a keep-both whose earlier copy already holds the
	// incoming version is then up to date from the start.
	policy ConflictPolicy

	// allowSymlinks is true when both peers advertised CapSymlinks: only then
	// may the listing carry link entries (wire.EntrySymlink).
	allowSymlinks bool

	// Per-directory memos for the ancestor checks: a tree's entries share
	// their parents, so each folder is examined once per receive instead of
	// once per entry under it (500,000 entries six deep was 12 s of Lstat).
	// Valid for one classification, before anything is written.
	linkMemo, fileMemo map[string]bool
}

// linkAbove reports whether any folder between targetDir (exclusive) and
// target is a symlink. Lstat on the full target only inspects the leaf — an
// intermediate link is silently followed — so each ancestor is Lstat'd in
// turn, where it is itself the leaf. A receiver-planted link on the path
// would let a later write or chmod traverse out of the receive tree;
// callers must refuse to act on such a target.
func (c *classifier) linkAbove(target string) bool {
	return c.memoWalk(&c.linkMemo, target, func(st os.FileInfo) (bool, bool) {
		if st.Mode()&os.ModeSymlink != 0 {
			return true, true
		}
		return false, false
	})
}

// fileAbove reports whether the first existing ancestor of target (below
// targetDir) is not a folder — a file sits where one of target's parent
// folders needs to be, so target can't be placed until that conflict is
// resolved.
func (c *classifier) fileAbove(target string) bool {
	return c.memoWalk(&c.fileMemo, target, func(st os.FileInfo) (bool, bool) {
		return !st.IsDir(), true
	})
}

// memoWalk walks target's ancestors up to targetDir. decide examines an
// existing ancestor and returns (verdict, final); a missing one, or one that
// isn't final, defers to its parent. Every folder walked gets the verdict it
// inherits, so later entries stop at the first folder already known.
func (c *classifier) memoWalk(memo *map[string]bool, target string, decide func(os.FileInfo) (bool, bool)) bool {
	if *memo == nil {
		*memo = make(map[string]bool)
	}
	root := filepath.Clean(c.targetDir)
	var walked []string
	verdict := false
	for d := filepath.Dir(target); d != root; {
		if v, ok := (*memo)[d]; ok {
			verdict = v
			break
		}
		walked = append(walked, d)
		if st, err := os.Lstat(d); err == nil {
			if v, final := decide(st); final {
				verdict = v
				break
			}
		}
		parent := filepath.Dir(d)
		if parent == d {
			break // outside targetDir: classify never builds such a target
		}
		d = parent
	}
	for _, d := range walked {
		(*memo)[d] = verdict
	}
	return verdict
}

// run returns the per-entry plans (in listing order) or an error if any path
// is unsafe or the listing names one path twice.
func (c *classifier) run(entries []wire.ListingEntry) ([]entryPlan, error) {
	plans := make([]entryPlan, 0, len(entries))
	exact := make(map[string]struct{}, len(entries))
	keys := make(map[string]string, len(entries)) // fs identity → first path
	absDir, err := filepath.Abs(c.targetDir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		// Only files, folders and negotiated links: the sender never emits
		// anything else. A symlink entry without CapSymlinks on both sides
		// (or type 2, the retired one) would be a malicious sender planting a
		// link that a later write traverses to escape targetDir, which the
		// lexical path checks here can't see through; any other type is just
		// as unknown.
		if !e.Type.Valid() || (e.Type == wire.EntrySymlink && !c.allowSymlinks) {
			return nil, fmt.Errorf("%w: peer sent an entry of type %d (%q); fsend accepts only files, folders and negotiated links", fserrors.ErrPathTraversal, e.Type, e.RelativePath)
		}
		rel, err := SanitizeRelativePath(e.RelativePath)
		if err != nil {
			// A name this system cannot create costs that entry, not the
			// transfer, and is not an attack (E012 stays for traversal).
			// rel is display-only here: a refused plan is never written.
			var un *UnplaceableError
			if !errors.As(err, &un) {
				return nil, fmt.Errorf("%w: %v", fserrors.ErrPathTraversal, err)
			}
			slash := e.RelativePath
			if _, dup := exact[slash]; dup {
				return nil, fmt.Errorf("%w: duplicate path %q", fserrors.ErrProtocolError, e.RelativePath)
			}
			exact[slash] = struct{}{}
			plans = append(plans, entryPlan{entry: e, rel: filepath.FromSlash(slash), disp: dispRefused,
				skipReason: "the name isn't allowed on this system (" + un.Reason + ")"})
			continue
		}
		target := filepath.Join(c.targetDir, rel)
		// Defense-in-depth: target must stay under targetDir.
		if abs, err := filepath.Abs(target); err != nil || !pathIsUnder(abs, absDir) {
			return nil, fserrors.ErrPathTraversal
		}
		slash := filepath.ToSlash(rel)
		if _, dup := exact[slash]; dup {
			return nil, fmt.Errorf("%w: duplicate path %q", fserrors.ErrProtocolError, e.RelativePath)
		}
		exact[slash] = struct{}{}

		key := c.sem.nameKey(slash)
		first, collides := keys[key]
		if !collides {
			keys[key] = slash
		}
		switch {
		case isReserved(rel):
			plans = append(plans, entryPlan{entry: e, rel: rel, target: target, disp: dispRefused,
				skipReason: "the name " + stateDirName + " is reserved for fsend's partial downloads"})
			continue
		case collides:
			// Two spellings that this filesystem treats as one name (case, or
			// NFC/NFD): writing both would silently overwrite the first.
			plans = append(plans, entryPlan{entry: e, rel: rel, target: target, disp: dispRefused,
				skipReason: fmt.Sprintf("same name as %q on this filesystem", first)})
			continue
		}
		p := c.classifyOne(e, rel, target)
		p.blockedAncestor = c.linkAbove(target)
		plans = append(plans, p)
	}
	if err := checkPlansChildless(plans); err != nil {
		return nil, err
	}
	if err := c.hashResumePrefixes(plans); err != nil {
		return nil, err
	}
	return plans, nil
}

// checkPlansChildless runs checkLinksChildless on classified plans.
func checkPlansChildless(plans []entryPlan) error {
	var links []int
	for i := range plans {
		if plans[i].entry.Type == wire.EntrySymlink {
			links = append(links, i)
		}
	}
	if len(links) == 0 {
		return nil
	}
	paths := make([]string, len(plans))
	for i := range plans {
		paths[i] = plans[i].rel
	}
	return checkLinksChildless(paths, links)
}

// checkLinksChildless rejects a listing where an entry lives under a symlink
// entry (links indexes paths). A preserving sender never descends into a
// link, so a child means a crafted listing aiming a later write through the
// link (the classic tar attack). The receiver also refuses to write through
// a link, but keeping the listing itself free of the shape means the two
// guarantees don't depend on each other.
func checkLinksChildless(paths []string, links []int) error {
	isLink := make(map[string]struct{}, len(links))
	for _, i := range links {
		isLink[paths[i]] = struct{}{}
	}
	// One verdict per folder, so a deep tree is walked once per directory,
	// not once per entry.
	underLink := make(map[string]bool)
	for _, p := range paths {
		var chain []string
		bad := false
		for d := filepath.Dir(p); d != "." && d != string(filepath.Separator); d = filepath.Dir(d) {
			if v, ok := underLink[d]; ok {
				bad = v
				break
			}
			chain = append(chain, d)
			if _, isLink := isLink[d]; isLink {
				bad = true
				break
			}
		}
		for _, d := range chain {
			underLink[d] = bad
		}
		if bad {
			return fmt.Errorf("%w: entry %q lives under a symlink entry", fserrors.ErrPathTraversal, p)
		}
	}
	return nil
}

// maxLinkTarget bounds a link target. Linux's PATH_MAX is 4096; a target is
// stored in the link's inode, not resolved by fsend, so this only keeps a
// hostile sender from spending receiver memory.
const maxLinkTarget = 4096

// linkTargetHazard reports why a link target can't be created here at all;
// "" means it is worth handing to the OS (which may still refuse it).
func linkTargetHazard(target string) string {
	switch {
	case target == "":
		return "empty link target"
	case strings.IndexByte(target, 0) >= 0:
		return "link target contains a NUL byte"
	case len(target) > maxLinkTarget:
		return fmt.Sprintf("link target longer than %d bytes", maxLinkTarget)
	}
	return ""
}

// context is the classifier's ctx, never nil.
func (c *classifier) context() context.Context {
	if c.ctx == nil {
		return context.Background()
	}
	return c.ctx
}

// prefixBlocks returns the block hashes of the first n bytes of p's
// partial. A partial that can't be read is dropped, so the file is sent
// fresh; one whose hashing was cut short by the transfer ending is kept,
// for the retry.
func (c *classifier) prefixBlocks(p *entryPlan, progress func(int64)) ([][32]byte, error) {
	var last int64
	blocks, _, err := hashCache.hashPrefix(c.context(), p.partial, conv.Int64(p.resumeOffset), func(done int64) {
		if progress != nil {
			progress(done - last)
		}
		last = done
	})
	if err != nil && c.context().Err() == nil {
		c.ps.remove(p.rel)
	}
	return blocks, err
}

// hashResumePrefixes computes the block hashes of every resume partial's
// prefix, several files at a time, so the sender can verify them. A partial
// that can't be read is dropped and its file sent fresh. It returns an
// error only when the transfer ended while it was hashing.
func (c *classifier) hashResumePrefixes(plans []entryPlan) error {
	var total uint64
	var idx []int
	for i := range plans {
		if plans[i].disp == dispResume {
			idx = append(idx, i)
			total += plans[i].resumeOffset
		}
	}
	if len(idx) == 0 {
		return nil
	}
	prog := newProgressMeter(total, c.progress)
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for _, i := range idx {
		wg.Add(1)
		sem <- struct{}{}
		go func(p *entryPlan) {
			defer func() { <-sem; wg.Done() }()
			blocks, err := c.prefixBlocks(p, prog.add)
			if err != nil {
				p.disp, p.resumeOffset, p.partial = dispNew, 0, ""
				return
			}
			p.prefixBlocks = blocks
		}(&plans[i])
	}
	wg.Wait()
	return c.context().Err()
}

// dirHasEntries reports whether dir contains anything.
func dirHasEntries(dir string) bool {
	f, err := os.Open(dir)
	if err != nil {
		return true // unknown: treat as non-empty, never delete it
	}
	defer func() { _ = f.Close() }()
	names, _ := f.Readdirnames(1)
	return len(names) > 0
}

func (c *classifier) classifyOne(e wire.ListingEntry, rel, target string) entryPlan {
	p := entryPlan{entry: e, rel: rel, target: target, disp: dispNew}
	st, statErr := os.Lstat(target)
	exists := statErr == nil

	switch e.Type {
	case wire.EntryDir:
		switch {
		case !exists:
			if c.fileAbove(target) {
				p.disp = dispConflict
			}
		case st.IsDir():
			p.disp = dispIdentical
		default:
			p.disp = dispConflict
		}
		return p

	// Links carry no data: they are compared by target and created after
	// every file, so a target in this tree already exists (which Windows
	// needs to tell a file link from a folder one).
	case wire.EntrySymlink:
		if reason := linkTargetHazard(e.LinkTarget); reason != "" {
			p.disp, p.skipReason = dispRefused, reason
			return p
		}
		switch {
		case exists && st.Mode()&os.ModeSymlink != 0:
			if cur, err := os.Readlink(target); err == nil && cur == e.LinkTarget {
				p.disp = dispIdentical
			} else {
				p.disp = dispDiffers
			}
		case exists:
			p.disp = dispConflict
			if st.IsDir() {
				p.nonEmptyDir = dirHasEntries(target)
			}
		case c.fileAbove(target):
			p.disp = dispConflict
		}
		return p

	// Only files reach here: classify() refuses every other type before
	// this point.

	default: // EntryFile
		// Precedence: identical/verify target → resume → differ/conflict → new.
		if exists && st.Mode().IsRegular() && conv.Uint64(st.Size()) == e.Size {
			if c.checksum {
				// Same size — defer the skip/differ verdict to a content hash.
				// Should it differ, an earlier keep-both copy may hold this
				// version: note the candidates for the same check.
				p.disp = dispVerify
				p.keptCands = c.keptCandidates(rel, e)
				return p
			}
			if c.sem.sameMtime(st.ModTime(), e.ModTimeSec) {
				p.disp = dispIdentical
				c.ps.remove(rel) // drop any stale partial
				return p
			}
		}
		// Resume only when the target is absent. An existing non-identical
		// target is the user's file — resuming would rename over it with no
		// consent, so fall through to differs/conflict (an approved
		// overwrite re-sends fresh, truncating the stale partial).
		if !exists {
			c.resumeCandidate(&p)
			if p.disp == dispResume {
				return p
			}
		}
		switch {
		case exists && st.IsDir():
			p.disp = dispConflict
			p.nonEmptyDir = dirHasEntries(target)
		case exists && st.Mode()&os.ModeSymlink != 0:
			p.disp = dispConflict
		case exists:
			p.disp = dispDiffers
			// An interrupted replace leaves a partial of the new version:
			// note it now, use it only once the replace is approved.
			if st.Mode().IsRegular() {
				// A previous keep-both may already have saved this version.
				// Under --checksum a matching size and time is not proof:
				// the candidates are compared by content in resolveVerify.
				if c.checksum {
					p.keptCands = c.keptCandidates(rel, e)
				} else if p.keptAs = c.keptCopy(rel, e); p.keptAs != "" && c.policy == ConflictRename {
					p.disp = dispIdentical
					return p
				}
				c.resumeCandidate(&p)
				if p.disp == dispResume {
					p.disp, p.replaceResume = dispDiffers, true
				}
			}
		case c.fileAbove(target):
			// A file sits where one of this file's parent folders needs to be;
			// it can't be placed until that conflict is resolved.
			p.disp = dispConflict
		default:
			p.disp = dispNew
		}
		return p
	}
}

// resumeCandidate marks p for resume when a partial written from this exact
// source version (per its sidecar) holds at least one whole block. The
// offset stays below the size so the final block always crosses the wire
// and carries the EOF root.
func (c *classifier) resumeCandidate(p *entryPlan) {
	if p.entry.Size == 0 {
		return
	}
	path, size, ok := c.ps.lookup(p.rel, p.entry)
	if !ok {
		return
	}
	limit := min(conv.Uint64(size), p.entry.Size-1)
	aligned := limit / hashBlockSize * hashBlockSize
	if aligned == 0 {
		return
	}
	p.disp = dispResume
	p.resumeOffset = aligned
	p.partial = path
}

// summarize tallies the plans for the accept prompt.
func summarize(plans []entryPlan) classifySummary {
	s := classifySummary{Total: len(plans)}
	for _, p := range plans {
		s.OfferedBytes += p.entry.Size
		switch p.disp {
		case dispNew:
			s.NewItems++
			s.BytesToRecv += p.entry.Size
		case dispIdentical:
			s.Identical++
		case dispResume:
			s.NewItems++
			if p.entry.Size > p.resumeOffset {
				s.BytesToRecv += p.entry.Size - p.resumeOffset
			}
		case dispRefused:
			if p.entry.Type != wire.EntryDir {
				s.Refused++
			}
		case dispDiffers, dispConflict:
			// A directory isn't a user-facing "file"; excluding it keeps the
			// "N differ" header and the --overwrite warning agreeing with the
			// per-file row count and the sender's kept tally.
			if p.entry.Type != wire.EntryDir {
				s.Differing++
				// What moves if the user approves: a resumable replace only
				// sends the rest (the CLI's bar then gets the prefix back
				// through OnResume, as for any resume).
				s.DifferingBytes += p.entry.Size - p.resumeOffset
			}
		}
		// Directories aren't files the user thinks about; mirror CountFiles
		// so the preview's row count matches the headline's file count.
		if p.entry.Type != wire.EntryDir {
			s.Files = append(s.Files, SummaryEntry{
				Index:        p.entry.Index,
				RelativePath: p.entry.RelativePath,
				Size:         p.entry.Size,
				Status:       dispStatus(p.disp),
				Type:         p.entry.Type,
				KeptAs:       filepath.ToSlash(p.keptAs),
			})
		}
	}
	s.Conflicts = conflicts(plans)
	return s
}

// dispStatus maps a disposition to the preview's status vocabulary. Verify
// (same-size, undecided) is treated as incoming until the content hash rules.
func dispStatus(d disposition) string {
	switch d {
	case dispIdentical:
		return "identical"
	case dispDiffers, dispConflict:
		return "differs"
	case dispResume:
		return "resume"
	case dispRefused:
		return "refused"
	default:
		return "new"
	}
}

// conflicts extracts the consent-needing entries for the overwrite prompt.
func conflicts(plans []entryPlan) []Conflict {
	var out []Conflict
	var dirs []string // conflicting folders; their contents follow them
	for _, p := range plans {
		if !p.needsConsent() || p.blockedAncestor || underAny(p.rel, dirs) {
			continue
		}
		if p.entry.Type == wire.EntryDir {
			dirs = append(dirs, p.rel)
		}
		c := Conflict{RelativePath: p.entry.RelativePath, IncomingSize: p.entry.Size, Kind: "differs", NonEmptyDir: p.nonEmptyDir,
			IncomingModTime: time.Unix(p.entry.ModTimeSec, 0), KeptAs: filepath.ToSlash(p.keptAs)}
		if st, err := os.Lstat(p.target); err == nil {
			c.LocalSize = st.Size()
			c.LocalModTime = st.ModTime()
			if p.disp == dispConflict {
				switch {
				case st.IsDir():
					c.Kind = "folder vs file"
				case st.Mode()&os.ModeSymlink != 0:
					c.Kind = "symlink"
				default:
					c.Kind = "file vs folder"
				}
			}
		} else if p.disp == dispConflict {
			c.Kind = "file vs folder" // a file sits where a parent folder goes
		}
		out = append(out, c)
	}
	return out
}

func underAny(rel string, dirs []string) bool {
	for _, d := range dirs {
		if strings.HasPrefix(rel, d+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// applyPolicy turns the user's answer for conflicting entries into plan
// changes. Replace never deletes a non-empty folder; keep both moves each
// conflicting entry (and, for a folder, everything under it) to a free
// "name (n)" spelling.
func applyPolicy(plans []entryPlan, policy ConflictPolicy, c *classifier) {
	switch policy {
	case ConflictReplace:
		for i := range plans {
			p := &plans[i]
			if p.needsConsent() && p.nonEmptyDir {
				p.disp = dispRefused
				p.skipReason = "a folder with files is in the way (fsend never deletes a folder's contents)"
			}
			// Approved: resume an interrupted replace from its verified
			// partial (the same check keep-both runs in retarget). The
			// commit renames over the user's file, which they agreed to.
			if p.replaceResume && p.disp == dispDiffers && !p.blockedAncestor {
				if blocks, err := c.prefixBlocks(p, nil); err == nil {
					p.disp, p.prefixBlocks = dispResume, blocks
				} else {
					p.resumeOffset, p.partial = 0, ""
				}
			}
		}
	case ConflictRename:
		taken := make(map[string]struct{}, len(plans))
		for i := range plans {
			taken[c.sem.nameKey(plans[i].rel)] = struct{}{}
		}
		type move struct{ from, to string }
		var moves []move
		for i := range plans {
			p := &plans[i]
			if p.blockedAncestor || p.disp == dispRefused {
				continue
			}
			moved := false
			for _, m := range moves {
				if rest, ok := strings.CutPrefix(p.rel, m.from+string(filepath.Separator)); ok {
					c.retarget(p, filepath.Join(m.to, rest))
					moved = true
					break
				}
			}
			if moved || !p.needsConsent() {
				continue
			}
			// An earlier keep-both copy already holds this version: the
			// file is up to date; another "(n)" copy would be a duplicate.
			if p.keptAs != "" && p.disp == dispDiffers {
				p.disp = dispIdentical
				continue
			}
			to := freeName(p.rel, c, taken)
			if p.entry.Type == wire.EntryDir {
				moves = append(moves, move{p.rel, to})
			}
			c.retarget(p, to)
		}
	}
}

// retarget points p at a fresh relative path, which is absent on disk.
func (c *classifier) retarget(p *entryPlan, rel string) {
	p.replaceResume, p.resumeOffset, p.partial = false, 0, ""
	p.rel = rel
	p.target = filepath.Join(c.targetDir, rel)
	p.renamed = true
	p.nonEmptyDir = false
	p.disp = dispNew
	if p.entry.Type == wire.EntryFile {
		// An earlier interrupted keep-both run may have left a partial.
		c.resumeCandidate(p)
		if p.disp == dispResume {
			if blocks, err := c.prefixBlocks(p, nil); err == nil {
				p.prefixBlocks = blocks
			} else {
				p.disp, p.resumeOffset, p.partial = dispNew, 0, ""
			}
		}
	}
}

// keptCopy returns the first "name (k).ext" beside rel that is a regular
// file holding e's version (same size and mtime) — what an earlier
// keep-both saved — or "". The numbered copies are contiguous from 1, as
// freeName creates them; the scan stops at the first gap.
func (c *classifier) keptCopy(rel string, e wire.ListingEntry) string {
	for _, cand := range c.numberedCopies(rel, e, true) {
		return cand
	}
	return ""
}

// keptCandidates is keptCopy for --checksum: every numbered copy whose size
// matches, whatever its time. The caller compares their content.
func (c *classifier) keptCandidates(rel string, e wire.ListingEntry) []string {
	return c.numberedCopies(rel, e, false)
}

// numberedCopies lists the regular files "name (k).ext" beside rel that
// have e's size and, with sameTime, its mtime, up to the first gap in the
// numbering.
func (c *classifier) numberedCopies(rel string, e wire.ListingEntry, sameTime bool) []string {
	dir, base := filepath.Split(rel)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if stem == "" {
		stem, ext = base, ""
	}
	var out []string
	for k := 1; k <= 99; k++ {
		cand := filepath.Join(dir, fmt.Sprintf("%s (%d)%s", stem, k, ext))
		st, err := os.Lstat(filepath.Join(c.targetDir, cand))
		if err != nil {
			break
		}
		if st.Mode().IsRegular() && conv.Uint64(st.Size()) == e.Size && (!sameTime || c.sem.sameMtime(st.ModTime(), e.ModTimeSec)) {
			out = append(out, cand)
		}
	}
	return out
}

// freeName returns "name (n).ext" beside rel, unused on disk and in this
// transfer under the filesystem's name semantics.
func freeName(rel string, c *classifier, taken map[string]struct{}) string {
	dir, base := filepath.Split(rel)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if stem == "" { // ".bashrc" has no stem to number
		stem, ext = base, ""
	}
	for n := 1; ; n++ {
		cand := filepath.Join(dir, fmt.Sprintf("%s (%d)%s", stem, n, ext))
		key := c.sem.nameKey(cand)
		if _, used := taken[key]; used {
			continue
		}
		if _, err := os.Lstat(filepath.Join(c.targetDir, cand)); err == nil {
			continue
		}
		taken[key] = struct{}{}
		return cand
	}
}

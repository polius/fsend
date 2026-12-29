package transfer

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"

	"github.com/polius/fsend/internal/atomicfile"
	"github.com/polius/fsend/internal/conv"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/syserr"
	"github.com/polius/fsend/internal/wire"
)

// ConflictPolicy says what happens to incoming entries that differ from what
// is already on disk.
type ConflictPolicy uint8

// ConflictPolicy values.
const (
	ConflictKeep    ConflictPolicy = iota // keep the local copy; skip the incoming one
	ConflictReplace                       // replace the local copy (never a non-empty folder)
	ConflictRename                        // keep both: save the incoming one as "name (1).ext"
)

// RecvOptions configures one receive invocation.
type RecvOptions struct {
	Hostname      string
	OS            string
	ClientVersion string
	TargetDir     string // where files are written
	// Conflict applies to differing entries when ResolveConflicts is nil.
	Conflict ConflictPolicy
	// Overwrite is shorthand for Conflict: ConflictReplace.
	Overwrite bool
	Checksum  bool // verify same-size files by content hash, not mtime

	// Accept is shown the HELLO and (ModeFiles) the classification breakdown,
	// including any conflicts. nil → auto-accept. false declines everything.
	Accept func(hello wire.SenderHello, summary ClassifySummary) bool
	// Unanswered runs after Accept returned false. A non-nil error means
	// nobody could answer (no input): the receiver leaves with that error
	// and, for files, sends no decline, so the sender keeps waiting for a
	// rerun. A stream is still declined: its sender can't replay it.
	Unanswered func() error
	// ResolveConflicts decides, once, what to do with all differing entries.
	// It runs right after Accept, so a UI can ask both in one prompt.
	ResolveConflicts func(conflicts []Conflict) ConflictPolicy

	Password string
	// PromptPass asks the user for the sender's password. attempt starts at
	// 1 and grows when the sender rejects a try (up to PasswordAttempts),
	// so the prompt can say "wrong password — try again".
	PromptPass func(attempt int) (string, error)

	ProgressFn func(index uint32, bytesWritten uint64)
	OnResume   func(index uint32, offset, total uint64)
	OnSkip     func(index uint32)
	// OnFileDone fires once per file once it is durable on disk (including
	// empty ones) with its absolute path and, when OnManifest is set, its
	// SHA-256 hex digest. Not called for sink streams.
	OnFileDone func(path, sha256Hex string)
	// OnFileVerified fires once per file after its content is confirmed:
	// its BLAKE3 root matched the sender's, or it is an empty file the
	// receiver created from a zero-size listing entry. Skipped files are
	// not reported. Sink streams report too: their bytes are verified the
	// same way.
	OnFileVerified func(index uint32)
	// OnConflictKept fires once per differing/conflicting entry left
	// untouched (no consent). The CLI uses it to set a non-zero exit code.
	OnConflictKept func(rel string)
	// OnEntrySkipped fires for an entry that was not saved for a reason
	// other than the user's choice: the sender could not read it, or it
	// can't be placed safely here (name collision, folder in the way).
	OnEntrySkipped func(rel, reason string)
	// OnSourceChanged fires when the sender reports that a file changed
	// while it was being read, so the copy may be inconsistent.
	OnSourceChanged func(rel string)
	// OnHashProgress reports local hashing before the accept prompt
	// (--checksum comparisons, resume-prefix checks).
	OnHashProgress func(done, total uint64)
	// OnManifest, when set, receives one row per file after a successful
	// receive — its path, size, and what fsend did with it — backing --manifest.
	OnManifest func(entries []ManifestEntry)

	// Sink, when non-nil, streams the payload here instead of writing under
	// TargetDir: raw bytes for a single file or stream, a tar archive for a
	// folder or several files.
	Sink io.Writer
	// ResumableSink, when non-nil, receives ModeFiles per file with
	// persistent partials and resume decisions. Takes precedence over Sink
	// for ModeFiles; ModeStream still uses Sink.
	ResumableSink ResumableSink

	// withoutCaps drops capability bits from what this receiver advertises
	// and uses — tests stand in for an older build with it.
	withoutCaps wire.Capability
}

// caps is the capability bitmap this receiver advertises and honours.
func (o *RecvOptions) caps() wire.Capability { return wire.CapsSupported &^ o.withoutCaps }

// unanswered is the Unanswered hook's error, nil without a hook.
func (o *RecvOptions) unanswered() error {
	if o.Unanswered == nil {
		return nil
	}
	return o.Unanswered()
}

func (o *RecvOptions) policy() ConflictPolicy {
	if o.Overwrite {
		return ConflictReplace
	}
	return o.Conflict
}

// ClassifySummary is the breakdown surfaced to the accept prompt.
type ClassifySummary = classifySummary

// ManifestEntry is one row of the post-transfer --manifest record: a file and
// what fsend did with it.
type ManifestEntry struct {
	RelativePath string // where it was saved, relative to the target dir
	Size         uint64
	Status       string // new | identical | overwritten | kept | resumed | renamed | skipped
	// SHA256 hex digest of the content fsend wrote, empty when no bytes
	// moved this run (identical/kept files) — not recomputed from disk.
	SHA256 string
}

// Recv executes the full receiver-side protocol over the supplied streams.
func Recv(ctx context.Context, s *Streams, opts RecvOptions) error {
	// Bind the streams to ctx so a Ctrl-C parked in a blocked QUIC read
	// unblocks promptly instead of waiting out the idle timeout.
	s, stop := bindCtx(ctx, s)
	defer stop()

	var hello wire.SenderHello
	ft, err := wire.ReadControl(s.Control, &hello)
	if err != nil {
		if errors.Is(err, wire.ErrUnsupportedVersion) {
			// The peer speaks a different wire protocol (a breaking release).
			// Reply with a HELLO_ACK carrying our version range so the
			// sender's negotiation fails too and both sides report it clearly.
			ackProceed(s, opts, false)
			drainControl(s)
			return fserrors.ErrIncompatibleVersion
		}
		return fmt.Errorf("recv: hello: %w", err)
	}
	if ft != wire.TypeHello {
		return fmt.Errorf("%w: expected HELLO, got %v", fserrors.ErrProtocolError, ft)
	}
	v, ok := wire.Negotiate(hello.MinVersion, hello.MaxVersion)
	if !ok {
		ackProceed(s, opts, false)
		drainControl(s)
		return fserrors.ErrIncompatibleVersion
	}
	setVersion(s, v)

	if hello.Mode == wire.ModeStream {
		return recvStream(ctx, s, &hello, opts)
	}
	return recvFiles(ctx, s, &hello, opts)
}

// checkPasswordOffer enforces the v2 password handshake before the
// receiver commits to the transfer. A sender that predates
// CapPasswordPSK cannot be asked for a password; a sender that says it has
// no password while the receiver supplied one is exactly the downgrade a
// code-knowing impersonator would try. Both fail closed.
func checkPasswordOffer(s *Streams, hello *wire.SenderHello, opts RecvOptions) error {
	if hello.HasPassword && !hello.Caps.Has(wire.CapPasswordPSK) {
		return fmt.Errorf("%w: the sender uses the old password handshake; update both sides", fserrors.ErrIncompatibleVersion)
	}
	if !hello.HasPassword && opts.Password != "" {
		declineTransfer(s, wire.ErrCodePasswordRequired, "the receiver expected a password the sender did not offer")
		return fmt.Errorf("%w: the sender did not prove the password; if you were told to use one, the transfer may have been tampered with", fserrors.ErrPeerAuthFailed)
	}
	return nil
}

// recvFiles runs the listing → classify → consent → data flow.
func recvFiles(ctx context.Context, s *Streams, hello *wire.SenderHello, opts RecvOptions) error {
	if err := checkPasswordOffer(s, hello, opts); err != nil {
		return err
	}
	// Proceed to listing (real accept happens after the breakdown is known).
	ackProceed(s, opts, true)

	if hello.HasPassword {
		if err := receiverPasswordHandshake(s, opts); err != nil {
			return err
		}
	}

	entries, err := recvListing(s.Control)
	if err != nil {
		// Tell the sender why, so it doesn't misread the close as a drop.
		switch {
		case errors.Is(err, fserrors.ErrTooManyEntries):
			declineTransfer(s, wire.ErrCodeTooManyEntries, err.Error())
		case errors.Is(err, fserrors.ErrProtocolError):
			declineTransfer(s, wire.ErrCodeListingInvalid, "invalid listing")
		}
		return err
	}

	if opts.ResumableSink != nil {
		return recvFilesResumable(ctx, s, hello, entries, opts)
	}
	if opts.Sink != nil {
		return recvFilesToSink(ctx, s, hello, entries, opts)
	}
	r := newReceiver(s, opts)
	return r.run(ctx, hello, entries)
}

// receiver is one ModeFiles receive into TargetDir.
type receiver struct {
	s       *Streams
	opts    RecvOptions
	cls     *classifier
	ps      *partialStore
	dirs    *dirUnlocker
	commit  *committer
	placer  placer
	ready   map[string]struct{} // folders readyDir has prepared
	wantSHA bool
	plans   []entryPlan
	// stateMu guards the receive-time state touched by parallel placement
	// (ready, dirUnlocker, late/refusals). The data loop itself is single.
	stateMu sync.Mutex
	// verified counts files whose BLAKE3 root matched the sender's; the
	// final ack reports it to a sender that asked (CapVerifiedCount).
	verified uint32
	// late: files refused only once they were written (the first
	// wire.MaxWriteRefusals) and how many there were, for the final ack.
	late      []wire.WriteRefusal
	lateCount uint32
}

func newReceiver(s *Streams, opts RecvOptions) *receiver {
	ps := newPartialStore(opts.TargetDir)
	r := &receiver{s: s, opts: opts, ps: ps, wantSHA: opts.OnManifest != nil,
		dirs: newDirUnlocker(opts.TargetDir)}
	r.cls = &classifier{targetDir: opts.TargetDir, checksum: opts.Checksum, sem: probeFS(opts.TargetDir),
		ps: ps, progress: opts.OnHashProgress, policy: opts.policy()}
	r.commit = &committer{r: r}
	return r
}

func (r *receiver) run(ctx context.Context, hello *wire.SenderHello, entries []wire.ListingEntry) error {
	s, opts := r.s, r.opts
	r.ps.sweep()
	r.cls.ctx = ctx
	r.cls.allowSymlinks = hello.Caps.Has(wire.CapSymlinks) && opts.caps().Has(wire.CapSymlinks)
	plans, err := r.cls.run(entries)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err() // cut short while hashing partials, not a bad listing
		}
		declineTransfer(s, wire.ErrCodeListingInvalid, "invalid listing")
		return err
	}
	r.plans = plans

	// --checksum: resolve same-size candidates by content hash before the
	// breakdown is shown or any decision is made.
	if opts.Checksum {
		if err := r.cls.resolveVerify(ctx, s, plans, opts.OnHashProgress); err != nil {
			return err
		}
	}

	summary := summarize(plans)
	if err := r.checkSpace(summary.BytesToRecv); err != nil {
		return err
	}
	if opts.Accept != nil && !opts.Accept(*hello, summary) {
		if err := opts.unanswered(); err != nil {
			return err
		}
		declineTransfer(s, wire.ErrCodeDeclined, "receiver declined")
		return fserrors.ErrReceiverDeclined
	}

	policy := opts.policy()
	if len(summary.Conflicts) > 0 {
		if opts.ResolveConflicts != nil {
			policy = opts.ResolveConflicts(summary.Conflicts)
		}
		if policy != ConflictKeep {
			applyPolicy(plans, policy, r.cls)
			if err := ctx.Err(); err != nil {
				return err // ended while a partial was being hashed
			}
			if err := r.checkSpace(summary.BytesToRecv + summary.DifferingBytes); err != nil {
				return err
			}
		}
	}

	decisions := make([]wire.Decision, len(plans))
	for i := range plans {
		decisions[i] = planToDecision(&plans[i], policy == ConflictReplace, opts)
		if !hello.Caps.Has(wire.CapSkipReasons) || !opts.caps().Has(wire.CapSkipReasons) {
			decisions[i].Reason = ""
		}
	}
	if err := sendDecisions(s.Control, decisions); err != nil {
		return fmt.Errorf("recv: decisions: %w", err)
	}

	// Verified files are committed even when a later one fails, so a retry
	// only re-sends what is really missing; then folder modes go back.
	defer r.dirs.restore()
	defer func() { _ = r.commit.flush() }()

	// Materialize structural entries (dirs, empty files) we're creating;
	// data files are opened lazily during the data phase, and links are
	// made at the end (see below).
	expected := 0
	byIndex := make(map[uint32]*entryPlan, len(plans))
	var links []*entryPlan
	for i := range plans {
		p := &plans[i]
		byIndex[p.entry.Index] = p
		if decisions[i].Action == wire.DecisionSkip {
			// An identical file skips the data transfer, but a permission-only
			// change (chmod +x) leaves size+mtime untouched — repair the mode
			// locally or it never propagates. Kept conflicts stay as-is.
			if p.disp == dispIdentical {
				repairIdenticalMode(p)
			}
			continue
		}
		if p.entry.Type == wire.EntryFile && p.entry.Size > 0 {
			expected++
			continue
		}
		if p.entry.Type == wire.EntrySymlink {
			links = append(links, p)
			continue
		}
		if err := r.materialize(p); err != nil {
			return err
		}
	}

	if err := r.receiveData(ctx, byIndex, decisions, expected); err != nil {
		return err
	}
	if err := r.commit.flush(); err != nil {
		return err
	}
	// Links last: their targets in this tree now exist (Windows needs that to
	// tell a file link from a folder one), and no write ever runs beside a
	// link. Their folders are synced before "saved" is reported, as a file's
	// are.
	var made []*entryPlan
	linkDirs := make(map[string]struct{}, len(links))
	for _, p := range links {
		created, err := r.materializeLink(p)
		if err != nil {
			return err
		}
		if created {
			made = append(made, p)
			linkDirs[filepath.Dir(p.target)] = struct{}{}
		}
	}
	syncDirs(linkDirs)
	for _, p := range made {
		if opts.OnFileDone != nil {
			opts.OnFileDone(p.target, "")
		}
	}
	r.dirs.restore()
	restoreDirMeta(plans)
	if err := finishRecv(s, r.result(hello)); err != nil {
		return err
	}
	if opts.OnManifest != nil {
		opts.OnManifest(manifestEntries(plans, decisions))
	}
	r.ps.tidy()
	return nil
}

// checkSpace declines up front when the target filesystem can't hold need
// bytes, instead of filling the disk and failing halfway.
func (r *receiver) checkSpace(need uint64) error {
	free, ok := freeSpace(r.opts.TargetDir)
	if !ok || need <= free {
		return nil
	}
	msg := fmt.Sprintf("needs %s, %s free", humanSize(need), humanSize(free))
	declineTransfer(r.s, wire.ErrCodeDiskFull, msg)
	return fmt.Errorf("%w: %s", fserrors.ErrDiskFull, msg)
}

// result is what the final ack carries: nothing (an empty ack, the only
// form a v3 peer without CapWriteRefusals expects) unless entries were
// refused at write time or the sender asked for the verified count.
func (r *receiver) result(hello *wire.SenderHello) *wire.TransferResult {
	var res *wire.TransferResult
	if r.lateCount > 0 && hello.Caps.Has(wire.CapWriteRefusals) && r.opts.caps().Has(wire.CapWriteRefusals) {
		res = &wire.TransferResult{Refused: r.lateCount, Entries: r.late}
	}
	if r.verified > 0 && hello.Caps.Has(wire.CapVerifiedCount) && r.opts.caps().Has(wire.CapVerifiedCount) {
		if res == nil {
			res = new(wire.TransferResult)
		}
		res.Verified = r.verified
	}
	return res
}

// verifiedAck is the final ack for a receive that verified n files and
// has no refusal report: nil unless both peers speak CapVerifiedCount.
func verifiedAck(hello *wire.SenderHello, opts *RecvOptions, n uint32) *wire.TransferResult {
	if n == 0 || !hello.Caps.Has(wire.CapVerifiedCount) || !opts.caps().Has(wire.CapVerifiedCount) {
		return nil
	}
	return &wire.TransferResult{Verified: n}
}

// skipAtWrite records an entry that could not be saved once its bytes had
// arrived: it is marked refused, reported locally through OnEntrySkipped
// under name, and kept for the final ack, so the sender lists it too
// instead of reporting a clean send. forPeer is the reason as the sender's
// user should read it, when the local wording ("yours") would mislead.
//
// Only files go into the ack. A sender lists and counts files, as it does
// for names refused up front, and every file under a refused folder is
// refused in its own right; counting the folders too would spend the
// bounded list on entries the sender drops (folders are created first)
// and leave its count of the unnamed rest too high.
func (r *receiver) skipAtWrite(p *entryPlan, name, reason, forPeer string) {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	p.disp, p.skipReason = dispRefused, reason
	if p.entry.Type != wire.EntryDir {
		r.lateCount++
		if len(r.late) < wire.MaxWriteRefusals {
			if forPeer == "" {
				forPeer = reason
			}
			r.late = append(r.late, wire.WriteRefusal{Index: p.entry.Index, Reason: clipReason(forPeer)})
		}
	}
	if r.opts.OnEntrySkipped != nil {
		r.opts.OnEntrySkipped(name, reason)
	}
}

// clipReason cuts a reason to wire.MaxRefusalReason bytes on a rune boundary.
func clipReason(s string) string {
	if len(s) <= wire.MaxRefusalReason {
		return s
	}
	n := wire.MaxRefusalReason
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// finishRecv reads the sender's TRANSFER_COMPLETE, acks it (with result,
// when there is one to report), and waits for the sender's FIN so both
// sides finish before any transport close.
func finishRecv(s *Streams, result *wire.TransferResult) error {
	ft, body, err := wire.ReadControlRaw(s.Control)
	if err != nil {
		return fmt.Errorf("recv: read complete: %w", err)
	}
	if ft == wire.TypeError {
		return peerError(body)
	}
	if ft != wire.TypeTransferComplete {
		return fmt.Errorf("%w: expected TRANSFER_COMPLETE, got %v", fserrors.ErrProtocolError, ft)
	}
	// A nil *TransferResult must reach WriteControl as an untyped nil: the
	// empty ack is the frame every v3 peer sends.
	var payload any
	if result != nil {
		payload = result
	}
	if err := wire.WriteControl(s.Control, wire.TypeTransferAck, payload); err != nil {
		return err
	}
	drainControl(s)
	return nil
}

// maxVerifyIDsPerFrame bounds one VERIFY_REQUEST batch. Both frames of the
// round trip must fit MaxControlFrameSize (64 KiB): the gob []uint32 request
// grows ~2.5 B/idx, but the sender's []FileHash response (senderNegotiate
// answers one response per request) is the long pole — a 32-byte root plus
// per-field overhead, and gob encodes each hash byte as a varint so an
// all-0xFF (worst-case) root costs the most. Measured gob bodies, worst case:
//
//	idx    request    response
//	 100    ~0.4 KB      7.0 KB
//	 500    ~1.4 KB     35.4 KB
//	 800    ~2.1 KB     56.5 KB   ← this bound
//	 900    ~2.4 KB     63.6 KB   (3% headroom)
//	1000    ~2.6 KB     70.7 KB   (overflow)
//
// so the response, not the request, sets the ceiling. 800 keeps the response
// near 57 KB; a larger tree just becomes more round trips, each bounded (the
// sender caps the count at maxVerifyRounds).
const maxVerifyIDsPerFrame = 800

// verifyWorkers bounds how many local files --checksum hashes at once (each
// file's blocks are hashed in parallel as well).
const verifyWorkers = 4

// resolveVerify (--checksum) asks the sender for the root of every same-size
// candidate while hashing the local copies concurrently, then rewrites each
// dispVerify to dispIdentical (match) or dispDiffers. A match also takes the
// sender's mtime, so the next plain run sees the file as identical. Hashing
// failures fall to dispDiffers so an unreadable/changed file is re-sent
// rather than wrongly skipped. The local hashing ends with ctx, or as soon
// as the sender stops answering: a dropped connection doesn't leave it
// reading the rest of the tree.
//
// A file that differs may already have been kept as "name (1).ext" by an
// earlier keep-both. Under --checksum that too is decided by content: the
// sender's root is also requested for every differing file with such
// candidates, and they are hashed once the first verdicts are in
// (resolveKept).
func (c *classifier) resolveVerify(ctx context.Context, s *Streams, plans []entryPlan, progress func(done, total uint64)) error {
	sem := c.sem
	var idx []uint32
	var cand []*entryPlan
	var total uint64
	for i := range plans {
		switch p := &plans[i]; {
		case p.disp == dispVerify:
			idx = append(idx, p.entry.Index)
			cand = append(cand, p)
			total += p.entry.Size
		case p.disp == dispDiffers && len(p.keptCands) > 0:
			idx = append(idx, p.entry.Index) // only its root, for resolveKept
		}
	}
	if len(idx) == 0 {
		return nil
	}

	// Local hashing runs alongside the request/response rounds.
	hctx, stopHashing := context.WithCancel(ctx)
	defer stopHashing()
	local := make(map[uint32][32]byte, len(cand))
	var mu sync.Mutex
	var wg sync.WaitGroup
	meter := newProgressMeter(total, progress)
	work := make(chan *entryPlan)
	for range min(verifyWorkers, len(cand)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range work {
				var last int64
				root, err := hashCache.fileRoot(hctx, p.target, func(done int64) { meter.add(done - last); last = done })
				if err != nil {
					continue
				}
				mu.Lock()
				local[p.entry.Index] = root
				mu.Unlock()
			}
		}()
	}
	go func() {
		defer close(work)
		for _, p := range cand {
			select {
			case work <- p:
			case <-hctx.Done():
				return
			}
		}
	}()

	remote := make(map[uint32][32]byte, len(idx))
	var reqErr error
	for start := 0; start < len(idx) && reqErr == nil; start += maxVerifyIDsPerFrame {
		reqErr = verifyRound(s, idx[start:min(start+maxVerifyIDsPerFrame, len(idx))], remote)
	}
	if reqErr != nil {
		stopHashing()
	}
	wg.Wait()
	if reqErr != nil {
		return reqErr
	}
	if err := ctx.Err(); err != nil {
		return err // hashing was cut short: no verdict to act on
	}
	for _, p := range cand {
		lr, lok := local[p.entry.Index]
		rr, rok := remote[p.entry.Index]
		if !lok || !rok || lr != rr {
			p.disp = dispDiffers
			continue
		}
		p.disp = dispIdentical
		takeSenderTime(p.target, p.entry.ModTimeSec, sem)
	}
	return c.resolveKept(ctx, plans, remote, progress)
}

// resolveKept (--checksum) finds, for each differing file, the earlier
// keep-both copy that holds the incoming version by content — the first
// candidate whose root equals the sender's — and records it as keptAs, as
// keptCopy does by size and time without --checksum. Under an up-front
// keep-both the file then counts as up to date instead of gaining another
// copy on every run. A matching copy takes the sender's mtime, so a plain
// run recognises it as well.
func (c *classifier) resolveKept(ctx context.Context, plans []entryPlan, remote map[uint32][32]byte, progress func(done, total uint64)) error {
	var todo []*entryPlan
	var total uint64
	for i := range plans {
		p := &plans[i]
		if _, ok := remote[p.entry.Index]; ok && p.disp == dispDiffers && len(p.keptCands) > 0 && !p.blockedAncestor {
			todo = append(todo, p)
			total += p.entry.Size * uint64(len(p.keptCands))
		}
	}
	if len(todo) == 0 {
		return nil
	}
	meter := newProgressMeter(total, progress)
	work := make(chan *entryPlan)
	var wg sync.WaitGroup
	for range min(verifyWorkers, len(todo)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range work {
				want := remote[p.entry.Index]
				for i, cand := range p.keptCands {
					path := filepath.Join(c.targetDir, cand)
					var last int64
					root, err := hashCache.fileRoot(ctx, path, func(done int64) { meter.add(done - last); last = done })
					if err != nil || root != want {
						continue
					}
					p.keptAs = cand
					takeSenderTime(path, p.entry.ModTimeSec, c.sem)
					// The copies after it are not read.
					meter.add(conv.Int64(p.entry.Size) * int64(len(p.keptCands)-i-1))
					break
				}
			}
		}()
	}
	for _, p := range todo {
		work <- p
	}
	close(work)
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err // cut short: no verdict to act on
	}
	for _, p := range todo {
		if p.keptAs != "" && c.policy == ConflictRename {
			// Up to date through the copy: nothing to replace or resume.
			p.disp, p.replaceResume, p.resumeOffset, p.partial = dispIdentical, false, 0, ""
		}
	}
	return nil
}

// takeSenderTime gives a file whose content --checksum found equal to the
// sender's the sender's modification time, unless it has it already, so a
// plain run sees the two as identical. Its hashes stay remembered under the
// new time (hashCache.retimed): a retry compares it again and needn't read
// it again.
func takeSenderTime(path string, mtime int64, sem fsSemantics) {
	st, err := os.Lstat(path)
	if err != nil || sem.sameMtime(st.ModTime(), mtime) {
		return
	}
	t := time.Unix(mtime, 0)
	if os.Chtimes(path, t, t) == nil {
		hashCache.retimed(path, st)
	}
}

func verifyRound(s *Streams, batch []uint32, into map[uint32][32]byte) error {
	if err := wire.WriteControl(s.Control, wire.TypeVerifyRequest, batch); err != nil {
		return fmt.Errorf("recv: verify request: %w", err)
	}
	ft, body, err := wire.ReadControlRaw(s.Control)
	if err != nil {
		return fmt.Errorf("recv: verify response: %w", err)
	}
	if ft == wire.TypeError {
		return peerError(body)
	}
	if ft != wire.TypeVerifyResponse {
		return fmt.Errorf("%w: expected VERIFY_RESPONSE, got %v", fserrors.ErrProtocolError, ft)
	}
	var resp []wire.FileHash
	if err := wire.Decode(body, &resp); err != nil {
		return fmt.Errorf("recv: verify decode: %w", err)
	}
	for _, fh := range resp {
		into[fh.Index] = fh.Hash
	}
	return nil
}

// inChunk is one decoded data frame handed from the network reader to the
// disk writer. buf, when set, goes back to the block pool after use.
type inChunk struct {
	segs  []wire.Segment
	plain []byte
	bufs  [2][]byte
	err   error
	refs  *atomic.Int32 // set once the plain bytes are held past release
}

func (c *inChunk) release() {
	if c.refs != nil && c.refs.Add(-1) != 0 {
		return
	}
	putBlocks(c.bufs)
}

// hold keeps the chunk's buffers past release, for a hasher reading its
// plain bytes in place of copying them: they return to the pool once both
// release and the returned func have run.
func (c *inChunk) hold() func() {
	if c.refs == nil {
		c.refs = new(atomic.Int32)
		c.refs.Store(1) // release's
	}
	c.refs.Add(1)
	refs, bufs := c.refs, c.bufs
	return func() {
		if refs.Add(-1) == 0 {
			putBlocks(bufs)
		}
	}
}

func putBlocks(bufs [2][]byte) {
	for _, b := range bufs {
		if b != nil {
			putBlock(b)
		}
	}
}

// chunkHeaderReadBuf bounds the buffered reader around the data stream.
// A chunk packing thousands of tiny files has a header of many 9-byte
// segment records plus 32-byte roots; reading each with its own Read call
// went through the TLS/stripe layers thousands of times. The buffer only
// serves header reads: a payload at least this large bypasses it directly.
const chunkHeaderReadBuf = 4 << 10

// readChunks reads and decompresses frames on its own goroutine, so network
// reads and decompression overlap the disk writes. It stops on the first
// error (delivered in order, after any chunks before it) or when stop closes.
func readChunks(data io.Reader, out chan<- inChunk, stop <-chan struct{}) {
	var dec *zstd.Decoder
	defer func() {
		if dec != nil {
			dec.Close()
		}
	}()
	br := bufio.NewReaderSize(data, chunkHeaderReadBuf)
	for {
		raw := getBlock()
		c, err := wire.ReadChunkBuf(br, raw)
		var ic inChunk
		if err != nil {
			putBlock(raw)
			ic.err = err
		} else {
			ic.bufs[0] = raw
			var plainBuf []byte
			if c.Compressed {
				plainBuf = getBlock()
				ic.bufs[1] = plainBuf
			}
			ic.plain, ic.err = decodeChunkPayload(c, &dec, plainBuf)
			ic.segs = c.Segments
			if c.Compressed && ic.err == nil {
				// Decoded: the compressed bytes aren't read again, and a
				// chunk queued for the disk would hold both blocks.
				putBlock(raw)
				ic.bufs[0] = nil
			}
		}
		select {
		case out <- ic:
		case <-stop:
			ic.release()
			return
		}
		if ic.err != nil {
			return
		}
	}
}

// receiveData consumes chunks until every expected file reaches EOF or is
// skipped by the sender.
func (r *receiver) receiveData(ctx context.Context, byIndex map[uint32]*entryPlan, decisions []wire.Decision, expected int) error {
	s, opts := r.s, r.opts
	// Consent enforcement: data may land only for files the receiver actually
	// asked for (Send/Resume, regular, non-empty). Without this gate a peer
	// could stream bytes for a file the user chose to skip or keep and clobber
	// the protected local copy.
	allowed := make(map[uint32]bool, expected)
	for i := range decisions {
		d := decisions[i]
		if d.Action != wire.DecisionSend && d.Action != wire.DecisionResume {
			continue
		}
		if p, ok := byIndex[d.Index]; ok && p.entry.Type == wire.EntryFile && p.entry.Size > 0 {
			allowed[d.Index] = true
		}
	}
	done := make(map[uint32]bool, expected)
	if expected == 0 {
		return nil
	}

	in := make(chan inChunk, 4)
	stop := make(chan struct{})
	go readChunks(s.Data, in, stop)
	var cur *recvFile // an honest sender streams one file at a time
	defer func() {
		close(stop)
		if cur != nil {
			cur.abandon(true)
		}
	}()

	for expected > 0 {
		var c inChunk
		select {
		case c = <-in:
		case <-ctx.Done():
			return ctx.Err()
		}
		if c.err != nil {
			err := c.err
			if errors.Is(err, io.EOF) {
				if reason := tryReadPeerError(s.Control); reason != nil {
					// A content-correctness failure means the bytes on disk can't
					// be trusted; discard the open partial so a re-run starts clean.
					if errors.Is(reason, fserrors.ErrHashMismatch) && cur != nil {
						cur.abandon(false)
						cur = nil
					}
					return reason
				}
				return fmt.Errorf("recv: stream closed mid-file: %w", fserrors.ErrConnectFailed)
			}
			if errors.Is(err, fserrors.ErrProtocolError) || errors.Is(err, wire.ErrMalformedChunk) || errors.Is(err, wire.ErrChunkTooLarge) {
				declineTransfer(s, wire.ErrCodeProtocolError, "malformed chunk")
			}
			return fmt.Errorf("recv: chunk: %w", err)
		}
		err := func() error {
			defer c.release()
			off := 0
			for _, seg := range c.segs {
				data := c.plain[off : off+int(seg.Length)]
				off += int(seg.Length)
				idx := seg.FileIndex
				if !allowed[idx] || done[idx] || (cur != nil && cur.plan.entry.Index != idx) {
					declineTransfer(s, wire.ErrCodeListingInvalid, "chunk for a file not awaiting data")
					return fmt.Errorf("%w: chunk for file index %d not awaiting data", fserrors.ErrProtocolError, idx)
				}
				p := byIndex[idx]
				if seg.Skip {
					if cur != nil {
						cur.abandon(false)
						cur = nil
					}
					done[idx] = true
					expected--
					p.skipReason = "the sender could not read it"
					if opts.OnEntrySkipped != nil {
						opts.OnEntrySkipped(filepath.ToSlash(p.rel), p.skipReason)
					}
					continue
				}
				if cur == nil {
					rf, err := r.openFile(p, seg.Restart)
					if err != nil {
						return err
					}
					cur = rf
				} else if seg.Restart {
					declineTransfer(s, wire.ErrCodeProtocolError, "restart mid-file")
					return fmt.Errorf("%w: restart flag mid-file", fserrors.ErrProtocolError)
				}
				if err := cur.write(data, seg.EOF, c.hold); err != nil {
					return err
				}
				if seg.EOF {
					rf := cur
					cur = nil
					if err := rf.finalize(seg.RootHash); err != nil {
						return err
					}
					done[idx] = true
					expected--
					if seg.Changed && opts.OnSourceChanged != nil {
						opts.OnSourceChanged(filepath.ToSlash(p.rel))
					}
				}
			}
			return nil
		}()
		if err != nil {
			return err
		}
	}
	return nil
}

// sparseBlock is the granularity of hole detection: an aligned all-zero run
// this long is skipped (left as a hole) instead of written.
const sparseBlock = 64 << 10

var zeroBlock [sparseBlock]byte

// periodicSync bounds how much unsynced data a partial holds, so an
// interrupted large file resumes from close to where it stopped.
const periodicSync = 64 << 20

// recvFile is one in-flight file's write state.
type recvFile struct {
	r        *receiver
	plan     *entryPlan
	f        *os.File
	partial  string
	hasher   *fileHasher
	sha      hash.Hash // only with --manifest
	written  uint64
	unsynced uint64
	tailHole bool
	closed   bool
	modeSet  bool // created with the entry's final mode (no chmod needed)

	syncMu  sync.Mutex
	syncing bool
	syncWG  sync.WaitGroup
}

// startBackgroundSync flushes the partial off the receive loop: the sync is
// only for crash-resume durability, and a synchronous fsync every 64 MiB
// stalled the network reader and writer for the disk's latency. At most one
// sync is in flight per file; later thresholds coalesce into the next one.
func (rf *recvFile) startBackgroundSync() {
	rf.syncMu.Lock()
	if rf.syncing {
		rf.syncMu.Unlock()
		return
	}
	rf.syncing = true
	rf.syncWG.Add(1)
	rf.syncMu.Unlock()
	go func() {
		defer rf.syncWG.Done()
		_ = fsyncData(rf.f)
		rf.syncMu.Lock()
		rf.syncing = false
		rf.syncMu.Unlock()
	}()
}

// waitSync waits for any background sync before the file is closed or
// committed. The final commit syncs again anyway; this only keeps the
// background goroutine from racing the fd's close.
func (rf *recvFile) waitSync() { rf.syncWG.Wait() }

// guardRegular fails closed when a non-regular file (a planted symlink or
// directory) sits where fsend is about to write or rename into. Needs local
// write access to the output dir, so it is defense in depth, not a
// remote-exploitable hole.
func guardRegular(s *Streams, path, what string) error {
	if st, err := os.Lstat(path); err == nil && !st.Mode().IsRegular() {
		declineTransfer(s, wire.ErrCodeProtocolError, what+" not a regular file")
		return fmt.Errorf("%w: %s %s not a regular file", fserrors.ErrWriteFailed, what, path)
	}
	return nil
}

func (r *receiver) openFile(p *entryPlan, restart bool) (*recvFile, error) {
	s, opts := r.s, r.opts
	if restart && p.disp != dispResume {
		declineTransfer(s, wire.ErrCodeProtocolError, "restart for a file not resumed")
		return nil, fmt.Errorf("%w: restart for a file not resumed", fserrors.ErrProtocolError)
	}
	rf := &recvFile{r: r, plan: p, hasher: newFileHasher(r.s)}
	if r.wantSHA {
		rf.sha = sha256.New()
	}
	if p.disp == dispResume && !restart {
		if err := guardRegular(s, p.partial, "partial"); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(p.partial, os.O_RDWR, 0)
		if err != nil {
			return nil, r.writeFail("open partial", p.rel, err)
		}
		rf.f, rf.partial = f, p.partial
		off := conv.Int64(p.resumeOffset)
		if err := f.Truncate(off); err != nil {
			rf.abandon(false)
			return nil, r.writeFail("truncate", p.rel, err)
		}
		rf.hasher.seed(p.prefixBlocks)
		if rf.sha != nil {
			// The manifest digest covers the whole file, prefix included.
			if _, err := io.Copy(rf.sha, io.NewSectionReader(f, 0, off)); err != nil {
				rf.abandon(false)
				return nil, r.writeFail("read partial", p.rel, err)
			}
		}
		rf.written = p.resumeOffset
		if opts.OnResume != nil {
			opts.OnResume(p.entry.Index, p.resumeOffset, p.entry.Size)
		}
		return rf, nil
	}
	if restart {
		// The sender's source no longer matches the partial: start over.
		p.disp = dispNew
		p.prefixBlocks = nil
	}
	f, path, fresh, err := r.ps.create(p.rel, p.entry)
	if err != nil {
		return nil, r.writeFail("create partial", p.rel, err)
	}
	rf.f, rf.partial, rf.modeSet = f, path, fresh
	return rf, nil
}

// abandon closes the file. keep leaves the partial for a retry to resume
// from, with the hashes of the whole blocks written so far remembered, so
// the retry needn't read them back; otherwise the partial is deleted.
func (rf *recvFile) abandon(keep bool) {
	if rf.closed {
		return
	}
	rf.closed = true
	rf.waitSync()
	if !keep || !canResume(rf.plan.entry.Size) {
		rf.hasher.discard()
		_ = rf.f.Close()
		if !keep {
			rf.r.ps.remove(rf.plan.rel)
		}
		return
	}
	// Only the blocks the hasher saw whole: bytes of a write that failed
	// part-way may be on disk beyond them, unhashed.
	whole := conv.Int64(rf.hasher.n / hashBlockSize)
	blocks := rf.hasher.blocks()
	_ = rf.f.Close()
	hashCache.rememberBlocks(rf.partial, blocks[:min(whole, int64(len(blocks)))])
}

// write lands data at the file's current offset; last says no more bytes
// of the file follow. hold, when set, keeps data's buffer readable past the
// call: a block that starts on a block boundary and is whole, or is the
// file's last, is then hashed where it lies instead of copied into the
// hasher (a 1 MiB buffer per small file of a folder, otherwise).
func (rf *recvFile) write(data []byte, last bool, hold func() func()) error {
	if len(data) == 0 {
		return nil
	}
	r := rf.r
	if rf.written+uint64(len(data)) > rf.plan.entry.Size {
		declineTransfer(r.s, wire.ErrCodeProtocolError, "received bytes exceed declared size")
		return fmt.Errorf("%w: received bytes exceed size %d", fserrors.ErrProtocolError, rf.plan.entry.Size)
	}
	if err := rf.writeSparse(data); err != nil {
		code := wire.ErrCodeWriteFailed
		if syserr.IsNoSpace(err) {
			// Free the space we took: a full disk breaks other apps too.
			code = wire.ErrCodeDiskFull
			rf.abandon(false)
		}
		_ = r.s.Data.Close()
		declineTransfer(r.s, code, peerSafe("write", rf.plan.rel, err))
		return classifyWriteErr("write", err)
	}
	rf.hasher.addChunk(data, last, hold)
	if rf.sha != nil {
		_, _ = rf.sha.Write(data)
	}
	rf.written += uint64(len(data))
	if rf.unsynced += uint64(len(data)); rf.unsynced >= periodicSync {
		rf.unsynced = 0
		rf.startBackgroundSync()
	}
	if r.opts.ProgressFn != nil {
		r.opts.ProgressFn(rf.plan.entry.Index, rf.written)
	}
	return nil
}

// writeSparse writes data at the current offset, leaving aligned all-zero
// blocks as holes so sparse images stay sparse.
func (rf *recvFile) writeSparse(data []byte) error {
	pos := conv.Int64(rf.written)
	start := 0 // first byte of the pending non-zero run
	flush := func(end int) error {
		if end > start {
			if _, err := rf.f.WriteAt(data[start:end], pos+int64(start)); err != nil {
				return err
			}
		}
		return nil
	}
	i := 0
	if lead := int((sparseBlock - pos%sparseBlock) % sparseBlock); lead > 0 {
		i = min(lead, len(data))
	}
	for i+sparseBlock <= len(data) {
		if bytes.Equal(data[i:i+sparseBlock], zeroBlock[:]) {
			if err := flush(i); err != nil {
				return err
			}
			start = i + sparseBlock
		}
		i += sparseBlock
	}
	if err := flush(len(data)); err != nil {
		return err
	}
	rf.tailHole = start == len(data)
	return nil
}

func (rf *recvFile) finalize(root [32]byte) error {
	r, p := rf.r, rf.plan
	rf.waitSync()
	if rf.written != p.entry.Size {
		rf.abandon(false)
		declineTransfer(r.s, wire.ErrCodeProtocolError, "EOF before declared size reached")
		return fmt.Errorf("%w: got %d of %d declared bytes", fserrors.ErrProtocolError, rf.written, p.entry.Size)
	}
	if rf.hasher.Sum() != root {
		rf.abandon(false)
		declineTransfer(r.s, wire.ErrCodeFileHashMismatch, "root hash mismatch")
		return fserrors.ErrHashMismatch
	}
	r.verified++
	if r.opts.OnFileVerified != nil {
		r.opts.OnFileVerified(p.entry.Index)
	}
	if rf.tailHole {
		if err := rf.f.Truncate(conv.Int64(p.entry.Size)); err != nil {
			rf.abandon(true)
			return r.writeFail("extend", p.rel, err)
		}
	}
	if rf.sha != nil {
		p.sha256 = hex.EncodeToString(rf.sha.Sum(nil))
	}
	// Mode and mtime go on before the sync, so a crash can't leave a
	// committed file with today's date (which a later run would distrust).
	if !rf.modeSet {
		_ = rf.f.Chmod(fileMode(p.entry.Mode))
	}
	t := time.Unix(p.entry.ModTimeSec, 0)
	setFileMtime(rf.f, rf.partial, t)
	return r.commit.add(pendingFile{f: rf.f, partial: rf.partial, plan: p, size: p.entry.Size})
}

// pendingFile is a verified partial waiting for its batch commit.
type pendingFile struct {
	f       *os.File
	partial string
	plan    *entryPlan
	size    uint64
}

// committer makes verified files durable in batches: every file in a batch is
// fsynced (in parallel), then renamed into place, then each parent folder is
// synced once. A file counts as saved (OnFileDone) only after all of that,
// so what fsend reports as done survives a crash, without paying a full
// drive-cache flush per small file.
type committer struct {
	r       *receiver
	pending []pendingFile
	bytes   uint64
}

const (
	commitMaxFiles = 256
	commitMaxBytes = 64 << 20
)

func (c *committer) add(pf pendingFile) error {
	c.pending = append(c.pending, pf)
	c.bytes += pf.size
	if len(c.pending) >= commitMaxFiles || c.bytes >= commitMaxBytes {
		return c.flush()
	}
	return nil
}

func (c *committer) flush() error {
	batch := c.pending
	c.pending, c.bytes = nil, 0
	if len(batch) == 0 {
		return nil
	}
	r := c.r
	// Linux: one syncfs flushes the whole batch (and the filesystem's
	// metadata) for the price of one call, instead of an fsync per file.
	synced, syncErr := syncWholeFS(batch[0].f)
	if !synced {
		syncErr = parallelSync(batch)
		if syncErr == nil {
			syncErr = syncBarrier(batch[len(batch)-1].f)
		}
	}
	for _, pf := range batch {
		_ = pf.f.Close()
	}
	if syncErr != nil {
		return r.writeFail("sync", "", syncErr)
	}
	// Renaming independent files is otherwise a syscall-per-file serial
	// chain. A small worker pool overlaps them; results are folded in
	// batch order afterwards, so callbacks keep their order and error
	// reporting is unchanged.
	type placedFile struct {
		pf     pendingFile
		placed bool
		err    error
	}
	placed := make([]placedFile, len(batch))
	workers := min(runtime.GOMAXPROCS(0), 8, len(batch))
	if workers > 1 {
		jobs := make(chan int)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range jobs {
					ok, err := r.place(batch[i])
					placed[i] = placedFile{pf: batch[i], placed: ok, err: err}
				}
			}()
		}
		for i := range batch {
			jobs <- i
		}
		close(jobs)
		wg.Wait()
	} else {
		for i := range batch {
			ok, err := r.place(batch[i])
			placed[i] = placedFile{pf: batch[i], placed: ok, err: err}
		}
	}
	dirs := make(map[string]struct{})
	var done []pendingFile
	var firstErr error
	for _, pf := range placed {
		if pf.err != nil && firstErr == nil {
			firstErr = pf.err
		}
		if pf.placed {
			dirs[filepath.Dir(pf.pf.plan.target)] = struct{}{}
			done = append(done, pf.pf)
		}
	}
	syncDirs(dirs)
	for _, pf := range done {
		if r.opts.OnFileDone != nil {
			r.opts.OnFileDone(pf.plan.target, pf.plan.sha256)
		}
	}
	if firstErr != nil {
		return r.writeFail("finalize", "", firstErr)
	}
	return nil
}

// place renames a synced partial onto its target. The slot may hold only
// what the user agreed to replace: a file, a symlink or an empty folder.
func (r *receiver) place(pf pendingFile) (bool, error) {
	p := pf.plan
	target := p.target
	if p.needsConsent() {
		if st, err := os.Lstat(target); err == nil {
			switch {
			case st.IsDir():
				// Never RemoveAll: os.Remove only succeeds on an empty folder.
				if err := os.Remove(target); err != nil {
					r.ps.remove(p.rel)
					r.skipAtWrite(p, filepath.ToSlash(p.rel), "a folder with files is in the way", "")
					return false, nil
				}
			case st.Mode()&os.ModeSymlink != 0:
				_ = os.Remove(target) // the link itself, never its target
			}
		}
	}
	parent := filepath.Dir(target)
	if err := r.readyDir(parent); err != nil {
		return false, r.refuseName(p, err)
	}
	// A target that was absent at classification must still be absent: a
	// file the user created meanwhile is theirs, not ours to replace.
	place := moveFile
	if !p.needsConsent() && !p.replaceResume {
		place = r.placer.placeNew
	}
	err := place(pf.partial, target)
	if err != nil && errors.Is(err, fs.ErrNotExist) {
		// The folder was removed since readyDir last saw it: make it again.
		r.stateMu.Lock()
		delete(r.ready, parent)
		r.stateMu.Unlock()
		if rerr := r.readyDir(parent); rerr != nil {
			return false, r.refuseName(p, rerr)
		}
		err = place(pf.partial, target)
	}
	if err != nil {
		if errors.Is(err, errTargetAppeared) {
			r.ps.remove(p.rel)
			r.skipAtWrite(p, filepath.ToSlash(p.rel), "a file appeared here during the transfer; yours was kept",
				"a file appeared there during the transfer; the receiver's was kept")
			return false, nil
		}
		return false, r.refuseName(p, err)
	}
	if canResume(p.entry.Size) {
		r.ps.dropMeta(p.rel) // small files never had one
	}
	if runtime.GOOS == "windows" {
		// NTFS may stamp the write time again when the handle closes.
		t := time.Unix(p.entry.ModTimeSec, 0)
		_ = os.Chtimes(target, t, t)
	}
	return true, nil
}

// readyDir makes dir exist and writable, once per receive: the files of a
// folder share it, and checking it again for each of them was four stat
// calls per file.
func (r *receiver) readyDir(dir string) error {
	r.stateMu.Lock()
	_, ok := r.ready[dir]
	if !ok {
		r.dirs.unlock(dir)
	}
	r.stateMu.Unlock()
	if ok {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	r.stateMu.Lock()
	if r.ready == nil {
		r.ready = make(map[string]struct{})
	}
	r.ready[dir] = struct{}{}
	r.stateMu.Unlock()
	return nil
}

// refuseName turns a failure to create p into a per-entry refusal when the
// filesystem rejected the name itself (isNameErr): the partial is dropped,
// the entry is reported on both sides (skipAtWrite), and the transfer
// carries on. Any other error is returned unchanged.
func (r *receiver) refuseName(p *entryPlan, err error) error {
	if !isNameErr(err) {
		return err
	}
	r.ps.remove(p.rel)
	r.skipAtWrite(p, p.entry.RelativePath, nameRefusedReason, "")
	return nil
}

// parallelSync flushes every file in batch to the device, a few at a time.
func parallelSync(batch []pendingFile) error {
	var wg sync.WaitGroup
	var mu sync.Mutex
	var first error
	sem := make(chan struct{}, 8)
	for i := range batch {
		wg.Add(1)
		sem <- struct{}{}
		go func(f *os.File) {
			defer func() { <-sem; wg.Done() }()
			if err := fsyncData(f); err != nil {
				mu.Lock()
				if first == nil {
					first = err
				}
				mu.Unlock()
			}
		}(batch[i].f)
	}
	wg.Wait()
	return first
}

// syncDirs makes the renames durable: each folder once, plus one barrier.
func syncDirs(dirs map[string]struct{}) {
	var last *os.File
	for d := range dirs {
		f, err := os.Open(d)
		if err != nil {
			continue
		}
		_ = fsyncData(f)
		if last != nil {
			_ = last.Close()
		}
		last = f
	}
	if last != nil {
		_ = syncBarrier(last)
		_ = last.Close()
	}
}

// dirUnlocker temporarily makes read-only folders writable so a re-send
// into a tree that arrived read-only works, and restores them afterwards.
type dirUnlocker struct {
	root string
	orig map[string]os.FileMode
}

func newDirUnlocker(root string) *dirUnlocker {
	abs, err := filepath.Abs(root)
	if err != nil {
		abs = root
	}
	return &dirUnlocker{root: abs, orig: make(map[string]os.FileMode)}
}

func (d *dirUnlocker) unlock(dir string) {
	abs, err := filepath.Abs(dir)
	if err != nil || !pathIsUnder(abs, d.root) {
		return
	}
	for cur := abs; ; cur = filepath.Dir(cur) {
		if _, seen := d.orig[cur]; !seen {
			// Lstat: never chmod through a symlink.
			if st, err := os.Lstat(cur); err == nil && st.IsDir() && st.Mode().Perm()&0o300 != 0o300 {
				if os.Chmod(cur, st.Mode().Perm()|0o700) == nil {
					d.orig[cur] = st.Mode().Perm()
				}
			}
		}
		if cur == d.root || filepath.Dir(cur) == cur {
			return
		}
	}
}

func (d *dirUnlocker) restore() {
	for dir, m := range d.orig {
		_ = os.Chmod(dir, m)
	}
	clear(d.orig)
}

// materialize creates a structural entry (dir / empty file).
func (r *receiver) materialize(p *entryPlan) error {
	target := p.target
	switch p.entry.Type {
	case wire.EntryDir:
		if p.needsConsent() {
			// Approved replace of a file or symlink in the folder's slot. A
			// blocked ancestor was cleared by its own (earlier) entry.
			if st, err := os.Lstat(target); err == nil && !st.IsDir() {
				_ = os.Remove(target)
			}
		}
		r.dirs.unlock(filepath.Dir(target))
		if err := os.MkdirAll(target, dirMode(p.entry.Mode)); err != nil {
			if isNameErr(err) {
				return r.refuseName(p, err)
			}
			return r.writeFail("mkdir", p.rel, err)
		}
		return nil
	case wire.EntryFile:
		// Empty regular file: same partial → sync → rename path as any other,
		// so an approved replace never truncates the old inode (or its
		// hardlinks) in place.
		f, path, fresh, err := r.ps.create(p.rel, p.entry)
		if err != nil {
			return r.writeFail("create", p.rel, err)
		}
		p.sha256 = emptySHA256
		if !fresh {
			_ = f.Chmod(fileMode(p.entry.Mode))
		}
		t := time.Unix(p.entry.ModTimeSec, 0)
		_ = os.Chtimes(path, t, t)
		// An empty file has no data segment to hash, but its content is
		// known from the zero-size entry: it is correct by construction.
		r.verified++
		if r.opts.OnFileVerified != nil {
			r.opts.OnFileVerified(p.entry.Index)
		}
		return r.commit.add(pendingFile{f: f, partial: path, plan: p})
	default:
		// Defense in depth: classify already refuses every other type.
		// Never create anything else from peer input. Fail closed.
		declineTransfer(r.s, wire.ErrCodeProtocolError, "only files, folders and links are accepted")
		return fmt.Errorf("%w: entry of type %d %q", fserrors.ErrPathTraversal, p.entry.Type, p.entry.RelativePath)
	}
}

// materializeLink creates one preserved symlink, after every file and folder
// of the transfer. The link is inert: nothing here follows it, and a later
// write can never run beside it (checkLinksChildless keeps the listing free
// of entries under a link). created reports that the link now exists.
func (r *receiver) materializeLink(p *entryPlan) (created bool, err error) {
	target := p.target
	if p.needsConsent() {
		if st, err := os.Lstat(target); err == nil {
			if st.IsDir() {
				// Never RemoveAll: os.Remove only succeeds on an empty folder.
				if err := os.Remove(target); err != nil {
					r.skipAtWrite(p, filepath.ToSlash(p.rel), "a folder with files is in the way", "")
					return false, nil
				}
			} else if err := os.Remove(target); err != nil {
				r.skipAtWrite(p, filepath.ToSlash(p.rel), peerSafe("remove", p.rel, err), "")
				return false, nil
			}
		}
	}
	if err := r.readyDir(filepath.Dir(target)); err != nil {
		return false, r.writeFail("mkdir", p.rel, err)
	}
	if err := os.Symlink(p.entry.LinkTarget, target); err != nil {
		switch {
		case os.IsExist(err):
			// A file appeared here during the transfer: it is the user's.
			r.skipAtWrite(p, filepath.ToSlash(p.rel), "a file appeared here during the transfer; yours was kept",
				"a file appeared there during the transfer; the receiver's was kept")
		case isNameErr(err):
			r.skipAtWrite(p, filepath.ToSlash(p.rel), nameRefusedReason, "")
		default:
			r.skipAtWrite(p, filepath.ToSlash(p.rel), symlinkCreateReason(err), "")
		}
		return false, nil
	}
	return true, nil
}

// symlinkCreateReason explains a refused link creation. The usual cause on
// Windows is the privilege a symlink needs; elsewhere it is a filesystem
// that does not support links (FAT, some network mounts).
func symlinkCreateReason(err error) string {
	var pe *os.LinkError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	if runtime.GOOS == "windows" {
		return "this system refused the link (Windows needs Developer Mode or admin): " + err.Error()
	}
	return "this filesystem refused the link: " + err.Error()
}

// restoreDirMeta gives each received directory the sender's mode and
// modification time, after its children are written (which bump it).
// Applied last, deepest first. dirMode keeps the owner's rwx, so a later run
// can still write into the folder.
func restoreDirMeta(plans []entryPlan) {
	for i := len(plans) - 1; i >= 0; i-- {
		p := &plans[i]
		if p.entry.Type != wire.EntryDir || p.blockedAncestor || p.disp == dispRefused {
			continue
		}
		want := dirMode(p.entry.Mode)
		// Lstat, not Stat: if a receiver-side symlink sits in the slot (a kept
		// dir↔symlink conflict), Stat would follow it and chmod the link's
		// target anywhere on disk. Lstat reports the link itself, so IsDir is
		// false and we skip it — we only ever touch a real directory we own.
		st, err := os.Lstat(p.target)
		if err != nil || !st.IsDir() {
			continue
		}
		if st.Mode()&os.ModePerm != want {
			_ = os.Chmod(p.target, want)
		}
		if p.entry.ModTimeSec != 0 {
			t := time.Unix(p.entry.ModTimeSec, 0)
			_ = os.Chtimes(p.target, t, t)
		}
	}
}

// repairIdenticalMode propagates a permission-only change onto an
// already-identical regular file, whose unchanged size+mtime (or content
// hash under --checksum) would otherwise skip it and never pick up the new
// mode. Best-effort; a chmod failure isn't worth failing the transfer.
func repairIdenticalMode(p *entryPlan) {
	// keptAs: "identical" through an earlier copy; the file at target is
	// the user's own differing version and keeps its mode.
	if p.entry.Type != wire.EntryFile || p.blockedAncestor || p.keptAs != "" {
		return
	}
	want := fileMode(p.entry.Mode)
	// Lstat, not Stat: never chmod through a symlink swapped into the slot.
	if st, err := os.Lstat(p.target); err == nil && st.Mode().IsRegular() && st.Mode()&os.ModePerm != want {
		_ = os.Chmod(p.target, want)
	}
}

// planToDecision maps a plan to its wire decision and fires receiver-side
// notifications (skip / conflict-kept / refused).
func planToDecision(p *entryPlan, approveOverwrite bool, opts RecvOptions) wire.Decision {
	d := wire.Decision{Index: p.entry.Index}
	// A target reachable only through a receiver-side symlink is kept untouched
	// regardless of overwrite — sending or materializing it would write through
	// the link, out of the receive tree.
	if p.blockedAncestor {
		d.Action = wire.DecisionSkip
		d.Kept = true
		if opts.OnConflictKept != nil && p.entry.Type != wire.EntryDir {
			opts.OnConflictKept(p.entry.RelativePath)
		}
		return d
	}
	switch p.disp {
	case dispIdentical:
		d.Action = wire.DecisionSkip
		// Count only files/symlinks as "skipped" — an already-present
		// directory isn't a file, and counting it would inflate the
		// "N files unchanged" tally past the sender's file count.
		if opts.OnSkip != nil && p.entry.Type != wire.EntryDir {
			opts.OnSkip(p.entry.Index)
		}
	case dispResume:
		d.Action = wire.DecisionResume
		d.ResumeOffset = p.resumeOffset
		root := foldRoot(p.prefixBlocks, p.resumeOffset)
		d.PrefixRoot = root[:]
	case dispNew:
		d.Action = wire.DecisionSend
	case dispRefused:
		d.Action = wire.DecisionSkip
		d.Kept = true
		d.Reason = p.skipReason
		if opts.OnEntrySkipped != nil {
			opts.OnEntrySkipped(filepath.ToSlash(p.rel), p.skipReason)
		}
	case dispDiffers, dispConflict:
		if approveOverwrite {
			d.Action = wire.DecisionSend
		} else {
			d.Action = wire.DecisionSkip
			d.Kept = true
			// Count only files/symlinks as kept — a kept directory isn't a
			// user-facing file, and counting it would inflate the tally past
			// the sender's (which excludes dirs the same way).
			if opts.OnConflictKept != nil && p.entry.Type != wire.EntryDir {
				opts.OnConflictKept(p.entry.RelativePath)
			}
		}
	}
	return d
}

// StreamFileName is the filename a ModeStream payload lands under: the
// sanitized base of the peer-supplied display name, or a fixed fallback.
// Exported so the CLI accept prompt can show the exact name recvStream
// will write.
func StreamFileName(displayName string) string {
	name, err := SanitizeRelativePath(displayName)
	if err != nil {
		return "fsend-received"
	}
	base := filepath.Base(name)
	if base == "." || base == string(filepath.Separator) {
		return "fsend-received"
	}
	return base
}

// recvStream receives one ModeStream payload (stdin/--text) to a sink or a
// single file under TargetDir.
func recvStream(ctx context.Context, s *Streams, hello *wire.SenderHello, opts RecvOptions) error {
	if err := checkPasswordOffer(s, hello, opts); err != nil {
		return err
	}
	accept := opts.Accept == nil || opts.Accept(*hello, ClassifySummary{})
	ackProceed(s, opts, accept)
	if !accept {
		drainControl(s)
		// A stream can't be replayed, so its sender can't wait for a
		// rerun: it hears a decline either way, and an unanswered
		// prompt only changes this side's exit.
		if err := opts.unanswered(); err != nil {
			return err
		}
		return fserrors.ErrReceiverDeclined
	}
	if hello.HasPassword {
		if err := receiverPasswordHandshake(s, opts); err != nil {
			return err
		}
	}

	w := opts.Sink
	var target, partial, rel string
	var f *os.File
	var sha hash.Hash
	ps := newPartialStore(opts.TargetDir)
	if w == nil {
		rel = StreamFileName(hello.DisplayName)
		target = filepath.Join(opts.TargetDir, rel)
		// An honest sender names streams with a random suffix, so an existing
		// target means a crafted DisplayName (or a freak collision) — refuse
		// to clobber it unless the user opted in.
		if _, lerr := os.Lstat(target); lerr == nil {
			switch opts.policy() {
			case ConflictReplace:
				if err := guardRegular(s, target, "target"); err != nil {
					return err
				}
			case ConflictRename:
				c := &classifier{targetDir: opts.TargetDir, sem: probeFS(opts.TargetDir)}
				rel = freeName(rel, c, map[string]struct{}{})
				target = filepath.Join(opts.TargetDir, rel)
			default:
				declineTransfer(s, wire.ErrCodeTargetExists, rel)
				return fmt.Errorf("%w: %s (use --overwrite to replace it)", fserrors.ErrTargetExists, rel)
			}
		}
		var err error
		f, partial, _, err = ps.create(rel, wire.ListingEntry{})
		if err != nil {
			declineTransfer(s, wire.ErrCodeWriteFailed, peerSafe("create", rel, err))
			return fmt.Errorf("%w: create stream file: %v", fserrors.ErrWriteFailed, err)
		}
		// The digest is only part of the OnFileDone contract when the
		// caller asked for a manifest. Hashing every streamed byte with
		// SHA-256 otherwise was a second full pass, single-threaded, on
		// the receive loop: the CLI's callback ignores it and --out -
		// never uses it.
		if opts.OnManifest != nil {
			sha = sha256.New()
			w = io.MultiWriter(f, sha)
		} else {
			w = f
		}
	}

	err := streamPayload(ctx, s, w, func(n uint64) {
		if opts.ProgressFn != nil {
			opts.ProgressFn(0, n)
		}
	})
	if f != nil {
		// Flush data before the rename so a crash can't commit a
		// correctly-named file with unpersisted contents.
		if err == nil {
			if serr := f.Sync(); serr != nil {
				err = fmt.Errorf("%w: sync stream file: %v", fserrors.ErrWriteFailed, serr)
			}
		}
		_ = f.Close()
		if err != nil {
			ps.remove(rel)
		}
	}
	if err != nil {
		return err
	}
	if opts.OnFileVerified != nil {
		opts.OnFileVerified(0)
	}
	if f != nil {
		if err := moveFile(partial, target); err != nil {
			ps.remove(rel)
			declineTransfer(s, wire.ErrCodeWriteFailed, peerSafe("finalize", rel, err))
			return fmt.Errorf("%w: finalize: %v", fserrors.ErrWriteFailed, err)
		}
		ps.dropMeta(rel)
		ps.tidy()
		atomicfile.SyncDir(filepath.Dir(target)) // make the rename itself durable
		if opts.OnFileDone != nil {
			digest := ""
			if sha != nil {
				digest = hex.EncodeToString(sha.Sum(nil))
			}
			opts.OnFileDone(target, digest)
		}
	}
	return finishRecv(s, verifiedAck(hello, &opts, 1))
}

// streamPayload reads chunks for a single file/stream and writes their bytes
// to w, verifying the tree root on the EOF segment. Used for an unknown-length
// stream and by streamPayloadSized for a listed single file.
func streamPayload(ctx context.Context, s *Streams, w io.Writer, progress func(uint64)) error {
	return streamPayloadSized(ctx, s, w, 0, progress)
}

// streamPayloadSized is streamPayload with a declared size to enforce when
// expected > 0: it rejects both extra bytes and a short EOF. A listed file
// sent to --out - must match the size the user consented to, just as a file
// received onto disk does.
func streamPayloadSized(ctx context.Context, s *Streams, w io.Writer, expected uint64, progress func(uint64)) error {
	verifier := newFileHasher(s)
	defer verifier.discard()
	in := make(chan inChunk, 4)
	stop := make(chan struct{})
	defer close(stop)
	go readChunks(s.Data, in, stop)
	var written uint64
	for {
		var c inChunk
		select {
		case c = <-in:
		case <-ctx.Done():
			return ctx.Err()
		}
		if c.err != nil {
			c.release()
			err := c.err
			if errors.Is(err, io.EOF) {
				if reason := tryReadPeerError(s.Control); reason != nil {
					return reason
				}
				return fmt.Errorf("recv: stream closed mid-file: %w", fserrors.ErrConnectFailed)
			}
			if errors.Is(err, fserrors.ErrProtocolError) {
				declineTransfer(s, wire.ErrCodeProtocolError, "malformed chunk")
			}
			return fmt.Errorf("recv: chunk: %w", err)
		}
		done, err := func() (bool, error) {
			defer c.release()
			off := 0
			for _, seg := range c.segs {
				data := c.plain[off : off+int(seg.Length)]
				off += int(seg.Length)
				if seg.FileIndex != 0 || seg.Restart {
					declineTransfer(s, wire.ErrCodeProtocolError, "unexpected segment in a single-file stream")
					return false, fmt.Errorf("%w: unexpected segment for index %d", fserrors.ErrProtocolError, seg.FileIndex)
				}
				if seg.Skip {
					return false, fmt.Errorf("%w: the sender could not read the file", fserrors.ErrReadFailed)
				}
				if len(data) > 0 {
					if expected > 0 && (written > expected || uint64(len(data)) > expected-written) {
						_ = s.Data.Close()
						declineTransfer(s, wire.ErrCodeProtocolError, "received bytes exceed declared size")
						return false, fmt.Errorf("%w: received bytes exceed declared size %d", fserrors.ErrProtocolError, expected)
					}
					if _, err := w.Write(data); err != nil {
						_ = s.Data.Close()
						code := wire.ErrCodeWriteFailed
						if syserr.IsNoSpace(err) {
							code = wire.ErrCodeDiskFull
						}
						declineTransfer(s, code, peerSafe("write", "", err))
						return false, classifyWriteErr("sink write", err)
					}
					verifier.addChunk(data, seg.EOF, c.hold)
					written += uint64(len(data))
					if progress != nil {
						progress(written)
					}
				}
				if seg.EOF {
					if expected > 0 && written != expected {
						declineTransfer(s, wire.ErrCodeProtocolError, "EOF before declared size reached")
						return false, fmt.Errorf("%w: got %d of %d declared bytes", fserrors.ErrProtocolError, written, expected)
					}
					if verifier.Sum() != seg.RootHash {
						declineTransfer(s, wire.ErrCodeFileHashMismatch, "root hash mismatch")
						return false, fserrors.ErrHashMismatch
					}
					return true, nil
				}
			}
			return false, nil
		}()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}
}

// --- helpers ---

// manifestEntries pairs each non-directory entry with what fsend did to it,
// for the --manifest record. Directories are structural, not user files.
func manifestEntries(plans []entryPlan, decisions []wire.Decision) []ManifestEntry {
	out := make([]ManifestEntry, 0, len(plans))
	for i := range plans {
		if plans[i].entry.Type == wire.EntryDir {
			continue
		}
		out = append(out, ManifestEntry{
			RelativePath: filepath.ToSlash(plans[i].rel),
			Size:         plans[i].entry.Size,
			Status:       manifestStatus(&plans[i], decisions[i].Action),
			SHA256:       plans[i].sha256,
		})
	}
	return out
}

// manifestStatus names the outcome from the plan and the decision the
// receiver sent (which already folded in the conflict choice).
func manifestStatus(p *entryPlan, a wire.DecisionAction) string {
	switch {
	case p.skipReason != "":
		return "skipped"
	case p.renamed:
		return "renamed"
	}
	switch a {
	case wire.DecisionResume:
		return "resumed"
	case wire.DecisionSkip:
		if p.disp == dispIdentical {
			return "identical"
		}
		return "kept" // differs/conflict left untouched (no consent)
	default: // DecisionSend
		if p.needsConsent() {
			return "overwritten"
		}
		return "new"
	}
}

func ackProceed(s *Streams, opts RecvOptions, accepts bool) {
	ack := &wire.ReceiverHello{
		MinVersion: wire.MinProtocolVersion, MaxVersion: wire.ProtocolVersion, Caps: opts.caps(),
		Hostname: opts.Hostname, OS: opts.OS, ClientVersion: opts.ClientVersion, Accepts: accepts,
	}
	_ = wire.WriteControl(s.Control, wire.TypeHelloAck, ack)
}

func drainControl(s *Streams) {
	_ = s.Control.Close()
	_, _ = io.Copy(io.Discard, s.Control)
}

// writeFail reports a local filesystem failure to the sender (relative path
// and error class only) and returns the matching catalog error.
func (r *receiver) writeFail(op, rel string, err error) error {
	code := wire.ErrCodeWriteFailed
	if syserr.IsNoSpace(err) {
		code = wire.ErrCodeDiskFull
	}
	if r.s.Data != nil {
		_ = r.s.Data.Close()
	}
	declineTransfer(r.s, code, peerSafe(op, filepath.ToSlash(rel), err))
	return classifyWriteErr(op, err)
}

// classifyWriteErr maps a filesystem write failure to the right catalog error.
func classifyWriteErr(op string, err error) error {
	base := fserrors.ErrWriteFailed
	if syserr.IsNoSpace(err) {
		base = fserrors.ErrDiskFull
	}
	// err stays wrapped so the CLI can spot EPIPE on the stdout sink
	// (`--out -`) and exit 141 instead of rendering E009.
	return fmt.Errorf("%w: %s: %w", base, op, err)
}

// declineTransfer posts an ERROR frame and runs the symmetric shutdown. The
// data stream is closed first so a sender blocked writing chunks unblocks and
// falls through to read the reason on control, instead of deadlocking.
func declineTransfer(s *Streams, code wire.ErrorCode, msg string) {
	if s.Data != nil {
		_ = s.Data.Close()
	}
	_ = wire.WriteControl(s.Control, wire.TypeError, &wire.ErrorFrame{Code: code, Message: msg})
	_ = s.Control.Close()
	_, _ = io.Copy(io.Discard, s.Control)
}

// tryReadPeerError reads at most one frame and maps a TypeError to a sentinel.
func tryReadPeerError(r io.Reader) error {
	var ef wire.ErrorFrame
	ft, err := wire.ReadControl(r, &ef)
	if err != nil || ft != wire.TypeError {
		return nil
	}
	return mapPeerError(ef)
}

// mapPeerError translates a peer ERROR frame into a user-visible sentinel.
func mapPeerError(ef wire.ErrorFrame) error {
	switch ef.Code {
	case wire.ErrCodeWrongPassword:
		return fserrors.ErrWrongPassword
	case wire.ErrCodePasswordRequired:
		return fserrors.ErrPasswordRequired
	case wire.ErrCodeFileHashMismatch:
		return fserrors.ErrHashMismatch
	case wire.ErrCodePartialMismatch:
		return fserrors.ErrPartialMismatch
	case wire.ErrCodeTargetExists:
		return fserrors.ErrTargetExists
	case wire.ErrCodeListingInvalid:
		return fmt.Errorf("%w: %s", fserrors.ErrProtocolError, ef.Message)
	case wire.ErrCodeDeclined:
		return fserrors.ErrReceiverDeclined
	case wire.ErrCodeWriteFailed:
		return fmt.Errorf("%w: receiver: %s", fserrors.ErrWriteFailed, ef.Message)
	case wire.ErrCodeReadFailed:
		return fmt.Errorf("%w: sender: %s", fserrors.ErrReadFailed, ef.Message)
	case wire.ErrCodeDiskFull:
		return fmt.Errorf("%w: receiver: %s", fserrors.ErrDiskFull, ef.Message)
	case wire.ErrCodeTooManyEntries:
		return fmt.Errorf("%w: %s", fserrors.ErrTooManyEntries, ef.Message)
	case wire.ErrCodeCancelled:
		return fserrors.ErrPeerCancelled
	default:
		return fmt.Errorf("%w: peer reported %d: %s", fserrors.ErrProtocolError, ef.Code, ef.Message)
	}
}

// humanSize renders a byte count for messages ("1.5 GB").
func humanSize(n uint64) string {
	const unit = 1000
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "kMGTPE"[exp])
}

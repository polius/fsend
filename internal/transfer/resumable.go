package transfer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"github.com/polius/fsend/internal/conv"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/wire"
)

// PartialFile is an existing partial stored by a ResumableSink.
type PartialFile interface {
	Size() uint64
	io.ReaderAt
	io.Closer
}

// PartialWriter is a partial file opened for writing (new or resumed).
type PartialWriter interface {
	Write([]byte) error
	Truncate(uint64) error
	Close() error
	Abort() error
}

// ResumableSink is receiver storage that can keep partial files across
// reconnects and page reloads. Paths are transfer-relative.
type ResumableSink interface {
	OpenDir(path string) error
	OpenPartial(path string, size uint64, modTime int64) (PartialFile, bool, error)
	OpenPartialWriter(path string, size uint64, modTime int64, offset uint64, resume bool) (PartialWriter, error)
	CommitPartial(path string, size uint64, modTime int64) error
	DiscardPartial(path string, size uint64, modTime int64) error
	IsComplete(path string, size uint64, modTime int64) (bool, error)
	Finish() error
	Abort(error) error
}

type resumablePlan struct {
	entry    wire.ListingEntry
	rel      string
	decision wire.Decision
	prefix   [][32]byte
	complete bool
}

type resumableFile struct {
	plan    *resumablePlan
	w       PartialWriter
	hasher  *fileHasher
	written uint64
}

// recvFilesResumable receives ModeFiles into a ResumableSink. It uses the
// same wire protocol, validation and BLAKE3 verification as the disk
// receiver while keeping partials in the sink so a reconnect can resume.
func recvFilesResumable(ctx context.Context, s *Streams, hello *wire.SenderHello, entries []wire.ListingEntry, opts RecvOptions) error {
	sink := opts.ResumableSink

	plans := make([]resumablePlan, len(entries))
	seen := make(map[string]struct{}, len(entries))
	var summary ClassifySummary
	summary.Total = len(entries)
	for i, e := range entries {
		if !e.Type.Valid() || e.Type == wire.EntrySymlink {
			declineTransfer(s, wire.ErrCodeListingInvalid, "unsupported entry type")
			return fmt.Errorf("%w: unsupported entry %q", fserrors.ErrProtocolError, e.RelativePath)
		}
		rel, err := SanitizeRelativePath(e.RelativePath)
		if err != nil {
			declineTransfer(s, wire.ErrCodeListingInvalid, "invalid path")
			return fmt.Errorf("%w: %v", fserrors.ErrPathTraversal, err)
		}
		slash := filepath.ToSlash(rel)
		if _, dup := seen[slash]; dup {
			declineTransfer(s, wire.ErrCodeListingInvalid, "duplicate path")
			return fmt.Errorf("%w: duplicate path %q", fserrors.ErrProtocolError, e.RelativePath)
		}
		seen[slash] = struct{}{}
		p := resumablePlan{entry: e, rel: slash}
		p.decision = wire.Decision{Index: e.Index, Action: wire.DecisionSend}
		summary.OfferedBytes += e.Size
		status := "new"
		if e.Type == wire.EntryFile && e.Size > 0 {
			complete, cerr := sink.IsComplete(slash, e.Size, e.ModTimeSec)
			if cerr != nil {
				return cerr
			}
			if complete {
				p.complete = true
				p.decision.Action = wire.DecisionSkip
				status = "identical"
				summary.Identical++
			}
			var pf PartialFile
			var ok bool
			if !p.complete {
				pf, ok, err = sink.OpenPartial(slash, e.Size, e.ModTimeSec)
				if err != nil {
					return err
				}
			}
			if ok {
				size := pf.Size()
				if size > e.Size {
					_ = pf.Close()
					_ = sink.DiscardPartial(slash, e.Size, e.ModTimeSec)
				} else {
					limit := min(size, e.Size-1)
					aligned := limit / hashBlockSize * hashBlockSize
					if aligned > 0 {
						blocks, herr := hashBlocksFrom(ctx, pf, 0, conv.Int64(aligned), nil)
						_ = pf.Close()
						if herr == nil {
							root := foldRoot(blocks, aligned)
							p.decision.Action = wire.DecisionResume
							p.decision.ResumeOffset = aligned
							p.decision.PrefixRoot = root[:]
							p.prefix = blocks
							status = "resume"
							summary.BytesToRecv += e.Size - aligned
						}
					} else {
						_ = pf.Close()
					}
				}
			}
			if p.decision.Action == wire.DecisionSend {
				summary.BytesToRecv += e.Size
			}
		}
		if !p.complete {
			summary.NewItems++
		}
		if e.Type != wire.EntryDir {
			summary.Files = append(summary.Files, SummaryEntry{
				Index:        e.Index,
				RelativePath: e.RelativePath,
				Size:         e.Size,
				Status:       status,
				Type:         e.Type,
			})
		}
		plans[i] = p
	}

	if opts.Accept != nil && !opts.Accept(*hello, summary) {
		if err := opts.unanswered(); err != nil {
			return err
		}
		declineTransfer(s, wire.ErrCodeDeclined, "receiver declined")
		return fserrors.ErrReceiverDeclined
	}

	for i := range plans {
		p := &plans[i]
		if p.entry.Type == wire.EntryDir {
			if err := sink.OpenDir(p.rel); err != nil {
				declineTransfer(s, wire.ErrCodeWriteFailed, "could not create folder")
				return classifyWriteErr("mkdir", err)
			}
		}
	}
	decisions := make([]wire.Decision, len(plans))
	for i := range plans {
		decisions[i] = plans[i].decision
		if !hello.Caps.Has(wire.CapSkipReasons) || !opts.caps().Has(wire.CapSkipReasons) {
			decisions[i].Reason = ""
		}
	}
	if err := sendDecisions(s.Control, decisions); err != nil {
		return fmt.Errorf("recv: decisions: %w", err)
	}

	var verified uint32
	for i := range plans {
		p := &plans[i]
		if p.complete {
			if opts.OnFileDone != nil {
				opts.OnFileDone(p.rel, "")
			}
			continue
		}
		if p.entry.Type != wire.EntryFile || p.entry.Size != 0 {
			continue
		}
		w, err := sink.OpenPartialWriter(p.rel, p.entry.Size, p.entry.ModTimeSec, 0, false)
		if err != nil {
			declineTransfer(s, wire.ErrCodeWriteFailed, "could not create file")
			return classifyWriteErr("create", err)
		}
		if err := w.Close(); err != nil {
			declineTransfer(s, wire.ErrCodeWriteFailed, "could not create file")
			return classifyWriteErr("create", err)
		}
		if err := sink.CommitPartial(p.rel, p.entry.Size, p.entry.ModTimeSec); err != nil {
			declineTransfer(s, wire.ErrCodeWriteFailed, "could not save file")
			return classifyWriteErr("commit", err)
		}
		verified++
		if opts.OnFileVerified != nil {
			opts.OnFileVerified(p.entry.Index)
		}
		if opts.OnFileDone != nil {
			opts.OnFileDone(p.rel, "")
		}
	}

	byIndex := make(map[uint32]*resumablePlan, len(plans))
	allowed := make(map[uint32]bool)
	expected := 0
	for i := range plans {
		p := &plans[i]
		byIndex[p.entry.Index] = p
		if p.entry.Type == wire.EntryFile && p.entry.Size > 0 &&
			(p.decision.Action == wire.DecisionSend || p.decision.Action == wire.DecisionResume) {
			allowed[p.entry.Index] = true
			expected++
		}
	}
	if expected > 0 {
		v, derr := receiveResumableData(ctx, s, sink, opts, byIndex, allowed, expected)
		verified += v
		if derr != nil {
			return derr
		}
	}
	if err := finishRecv(s, verifiedAck(hello, &opts, verified)); err != nil {
		return err
	}
	return sink.Finish()
}

func receiveResumableData(ctx context.Context, s *Streams, sink ResumableSink, opts RecvOptions, byIndex map[uint32]*resumablePlan, allowed map[uint32]bool, expected int) (uint32, error) {
	in := make(chan inChunk, 4)
	stop := make(chan struct{})
	go readChunks(s.Data, in, stop)
	var cur *resumableFile
	var verified uint32
	done := make(map[uint32]bool, expected)
	defer func() {
		close(stop)
		if cur != nil {
			// Keep the partial for the next attempt.
			_ = cur.w.Close()
		}
	}()

	for expected > 0 {
		var c inChunk
		select {
		case c = <-in:
		case <-ctx.Done():
			return verified, ctx.Err()
		}
		if c.err != nil {
			err := c.err
			if errors.Is(err, io.EOF) {
				if reason := tryReadPeerError(s.Control); reason != nil {
					return verified, reason
				}
				return verified, fmt.Errorf("recv: stream closed mid-file: %w", fserrors.ErrConnectFailed)
			}
			if errors.Is(err, fserrors.ErrProtocolError) || errors.Is(err, wire.ErrMalformedChunk) || errors.Is(err, wire.ErrChunkTooLarge) {
				declineTransfer(s, wire.ErrCodeProtocolError, "malformed chunk")
			}
			return verified, fmt.Errorf("recv: chunk: %w", err)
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
						_ = cur.w.Abort()
						cur = nil
					}
					_ = sink.DiscardPartial(p.rel, p.entry.Size, p.entry.ModTimeSec)
					done[idx] = true
					expected--
					if opts.OnEntrySkipped != nil {
						opts.OnEntrySkipped(p.rel, "the sender could not read it")
					}
					continue
				}
				if cur == nil {
					resume := p.decision.Action == wire.DecisionResume && !seg.Restart
					if seg.Restart && p.decision.Action != wire.DecisionResume {
						declineTransfer(s, wire.ErrCodeProtocolError, "restart for a file not resumed")
						return fmt.Errorf("%w: restart for a file not resumed", fserrors.ErrProtocolError)
					}
					offset := uint64(0)
					if resume {
						offset = p.decision.ResumeOffset
					}
					w, err := sink.OpenPartialWriter(p.rel, p.entry.Size, p.entry.ModTimeSec, offset, resume)
					if err != nil {
						declineTransfer(s, wire.ErrCodeWriteFailed, "could not open file")
						return classifyWriteErr("open", err)
					}
					h := newFileHasher(s)
					if resume {
						h.seed(p.prefix)
						if opts.OnResume != nil {
							opts.OnResume(idx, offset, p.entry.Size)
						}
					}
					cur = &resumableFile{plan: p, w: w, hasher: h, written: offset}
				} else if seg.Restart {
					declineTransfer(s, wire.ErrCodeProtocolError, "restart flag mid-file")
					return fmt.Errorf("%w: restart flag mid-file", fserrors.ErrProtocolError)
				}
				if cur.written+uint64(len(data)) > p.entry.Size {
					declineTransfer(s, wire.ErrCodeProtocolError, "received bytes exceed declared size")
					return fmt.Errorf("%w: received bytes exceed size %d", fserrors.ErrProtocolError, p.entry.Size)
				}
				if err := cur.w.Write(data); err != nil {
					declineTransfer(s, wire.ErrCodeWriteFailed, "could not write file")
					return classifyWriteErr("write", err)
				}
				cur.hasher.addChunk(data, seg.EOF, c.hold)
				cur.written += uint64(len(data))
				if opts.ProgressFn != nil {
					opts.ProgressFn(idx, cur.written)
				}
				if seg.EOF {
					rf := cur
					cur = nil
					if rf.written != p.entry.Size {
						_ = rf.w.Abort()
						declineTransfer(s, wire.ErrCodeProtocolError, "EOF before declared size reached")
						return fmt.Errorf("%w: got %d of %d declared bytes", fserrors.ErrProtocolError, rf.written, p.entry.Size)
					}
					root := rf.hasher.Sum()
					if root != seg.RootHash {
						_ = rf.w.Abort()
						_ = sink.DiscardPartial(p.rel, p.entry.Size, p.entry.ModTimeSec)
						declineTransfer(s, wire.ErrCodeFileHashMismatch, "root hash mismatch")
						return fserrors.ErrHashMismatch
					}
					if err := rf.w.Close(); err != nil {
						declineTransfer(s, wire.ErrCodeWriteFailed, "could not save file")
						return classifyWriteErr("close", err)
					}
					if err := sink.CommitPartial(p.rel, p.entry.Size, p.entry.ModTimeSec); err != nil {
						declineTransfer(s, wire.ErrCodeWriteFailed, "could not save file")
						return classifyWriteErr("commit", err)
					}
					verified++
					done[idx] = true
					expected--
					if opts.OnFileVerified != nil {
						opts.OnFileVerified(idx)
					}
					if opts.OnFileDone != nil {
						opts.OnFileDone(p.rel, "")
					}
					if seg.Changed && opts.OnSourceChanged != nil {
						opts.OnSourceChanged(p.rel)
					}
				}
			}
			return nil
		}()
		if err != nil {
			return verified, err
		}
	}
	return verified, nil
}

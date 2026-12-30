// Package fsend exposes fsend's end-to-end encrypted transfer engine to
// embedders, including native Go/mobile/desktop applications and the browser
// WebAssembly library.
//
// Native callers use Send with Paths/Stream and Receive with TargetDir/Sink
// (and LocalOnly for LAN mDNS transfers). Browser bridges use the lower-level
// FileSource/FileSink/ResumableSink surface over WebRTC + relay. The package
// keeps the existing fsend protocol, authentication, transfer and resume
// engine unchanged.
package fsend

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/config"
	"github.com/polius/fsend/internal/conv"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/quicconn"
	"github.com/polius/fsend/internal/relay"
	"github.com/polius/fsend/internal/resume"
	"github.com/polius/fsend/internal/retry"
	"github.com/polius/fsend/internal/server"
	"github.com/polius/fsend/internal/signaling"
	"github.com/polius/fsend/internal/transfer"
	"github.com/polius/fsend/internal/version"
	"github.com/polius/fsend/internal/webrtc"
	"github.com/polius/fsend/internal/wire"
)

const (
	relayDialTimeout     = 15 * time.Second
	joinRetryBudget      = 6 * time.Second
	resumeJoinBudget     = 90 * time.Second
	acceptTimeout        = 60 * time.Second
	sessionTimeout       = 3 * time.Second
	webrtcConnectTimeout = 4 * time.Second
	peerCancelGrace      = 250 * time.Millisecond
	resumeReconnectWait  = 10 * time.Second
	maxTransferAttempts  = 4
)

// SourceReader is the stream interface a FileSource opener must implement.
type SourceReader interface {
	io.Reader
	io.ReaderAt
	io.Seeker
	io.Closer
}

// FileSource is one file to send. Path is its relative transfer path
// (folders are inferred from '/'-separated segments).
type FileSource struct {
	Path    string
	Size    uint64
	ModTime int64
	Open    func() (SourceReader, error)
}

// Progress is one progress update sent to OnProgress.
type Progress struct {
	Path               string
	Transferred        uint64
	Total              uint64
	OverallTransferred uint64
	OverallTotal       uint64
}

// DefaultServer is the public pairing server used when Server is empty.
const DefaultServer = config.DefaultServer

// SendOptions configures Send, SendText, and SendFiles.
type SendOptions struct {
	// High-level native inputs: Paths (files/folders) or a raw Stream.
	Paths       []string
	Stream      io.Reader
	IsText      bool
	DisplayName string
	LocalOnly   bool

	Server         string
	ServerPassword string
	Password       string
	DeviceName     string
	// ResumeCode resumes an interrupted file send with the same share code
	// and PAKE-derived resume key. The caller must supply the same sources.
	ResumeCode string
	OnCode     func(code string)
	OnPeer     func(peer, route string, accepted bool)
	OnProgress func(Progress)
}

// SendResult reports a completed send.
type SendResult struct {
	Code          string
	Peer          string
	Route         string
	TotalFiles    int
	TotalBytes    uint64
	VerifiedFiles int
}

// OfferEntry describes one incoming file.
type OfferEntry struct {
	Index uint32
	Path  string
	Kind  string // "file"
	Size  uint64
}

// OfferFile describes one incoming entry with its classification status.
type OfferFile struct {
	Path   string
	Size   uint64
	Status string
}

// Offer is shown to Accept before any payload bytes are written.
type Offer struct {
	Text       bool
	TextSize   uint64
	Entries    []OfferEntry
	TotalBytes uint64

	Peer        string
	DisplayName string
	Route       string
	HasPassword bool
	FileCount   int
	Files       []OfferFile
}

// FileInfo describes one received file.
type FileInfo struct {
	Path string
	Size uint64
}

// ReceiveOptions configures Receive.
type ReceiveOptions struct {
	Code           string
	Server         string
	ServerPassword string
	Password       string
	DeviceName     string
	// High-level destinations: TargetDir writes files to disk; Sink streams
	// raw bytes (single file/stream) or a tar archive (multi-file/folder).
	TargetDir      string
	Sink           io.Writer
	Overwrite      bool
	PromptPassword func(attempt int) (string, error)
	LocalOnly      bool

	Accept     func(Offer) bool
	OnProgress func(Progress)
	OnText     func(string)
	// Browser/advanced destinations: per-file sink and resumable partials.
	FileSink      FileSink
	ResumableSink ResumableSink
}

// ReceiveResult reports a completed receive.
type ReceiveResult struct {
	Files         []FileInfo
	Text          string
	Peer          string
	Route         string
	TotalBytes    uint64
	VerifiedFiles int
}

// FileWriter is the destination writer for one received file.
type FileWriter interface {
	Write([]byte) error
	Close() error
	Abort() error
}

// FileSink is the automatic per-file destination storage used by Receive.
type FileSink interface {
	OpenDir(path string) error
	OpenFile(path string, size uint64, modTime int64) (FileWriter, error)
	Finish() error
	Abort(error) error
}

// PartialFile is an existing partial stored by a ResumableSink.
type PartialFile interface {
	Size() uint64
	io.ReaderAt
	io.Closer
}

// PartialWriter writes/resumes a partial file.
type PartialWriter interface {
	Write([]byte) error
	Truncate(uint64) error
	Close() error
	Abort() error
}

// ResumableSink persists partial files so a receive can resume after a
// connection drop or page reload.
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

// GenerateCode returns a fresh fsend share code.
func GenerateCode() (string, error) { return code.Generate() }

// ValidateCode checks whether codeStr has valid fsend syntax and check digits.
func ValidateCode(codeStr string) error {
	return code.Validate(strings.ToLower(strings.TrimSpace(codeStr)))
}

func signalingBaseURL(serverAddr string) string {
	addr := strings.TrimSpace(serverAddr)
	if addr == "" {
		addr = config.DefaultServer
	}
	return signaling.BaseURL(addr)
}

func newSignalingClient(serverAddr, serverPassword string) *signaling.Client {
	return signaling.New(signalingBaseURL(serverAddr), version.Version).
		WithPassword(strings.TrimRight(serverPassword, "\r\n")).
		WithBrowser()
}

func webrtcOptions(relayAddr string) webrtc.Options {
	if u := webrtc.STUNURL(relayAddr); u != "" {
		return webrtc.Options{ICEServers: []string{u}}
	}
	return webrtc.Options{}
}

func setupRelay(ctx context.Context, sig *signaling.Client, sessionID, roleToken string) (net.PacketConn, error) {
	alloc, err := sig.AllocateRelay(ctx, sessionID, roleToken)
	if err != nil {
		return nil, fmt.Errorf("allocating relay: %w", err)
	}
	if alloc.BudgetExhausted {
		return nil, fserrors.ErrRelayBudgetExhausted
	}
	if alloc.ForwardingDisabled {
		return nil, fmt.Errorf("%w: relay forwarding is disabled on this server", fserrors.ErrConnectFailed)
	}
	if !alloc.TCPFallback || alloc.WSTicket == "" {
		return nil, fmt.Errorf("%w: this server does not offer the WebSocket relay", fserrors.ErrConnectFailed)
	}
	tok, err := relay.ParseToken(alloc.SessionToken)
	if err != nil {
		return nil, fmt.Errorf("parsing relay token: %w", err)
	}
	wsURL, _ := sig.RelayWSEndpoint(sessionID, roleToken)
	subprotocols := []string{relay.WSSubprotocol, relay.WSTicketSubprotocolPrefix + alloc.WSTicket}
	wctx, cancel := context.WithTimeout(ctx, relayDialTimeout)
	defer cancel()
	link, err := relay.ConnectWS(wctx, wsURL, nil, subprotocols...)
	if err != nil {
		return nil, err
	}
	pc, err := link.Register(wctx, tok, relay.PeerIDFor(roleToken))
	if err != nil {
		link.Close()
		return nil, err
	}
	return pc, nil
}

// directOrRelay tries the WebRTC DataChannel first (offer for a receiver,
// answer for a sender) and falls back to the WebSocket relay. The receiver
// always offers and the sender always answers, so no glare negotiation is
// needed.
// wrapTestPacketConn is a test-only fault-injection hook; nil in production.
var wrapTestPacketConn func(net.PacketConn) net.PacketConn

func directOrRelay(ctx context.Context, sig *signaling.Client, sessionID, roleToken, relayAddr string, forwardingDisabled, offer bool) (net.PacketConn, bool, error) {
	wctx, cancel := context.WithTimeout(ctx, webrtcConnectTimeout)
	ex := webrtc.NewSignalingExchange(sig, sessionID, roleToken)
	var pc net.PacketConn
	var err error
	if offer {
		pc, err = webrtc.Offer(wctx, webrtcOptions(relayAddr), ex)
	} else {
		pc, err = webrtc.Answer(wctx, webrtcOptions(relayAddr), ex)
	}
	cancel()
	if err == nil {
		if wrapTestPacketConn != nil {
			pc = wrapTestPacketConn(pc)
		}
		return pc, true, nil
	}
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if forwardingDisabled {
		return nil, false, fmt.Errorf("%w: WebRTC direct connection failed and this server has relay forwarding disabled", fserrors.ErrConnectFailed)
	}
	rc, rerr := setupRelay(ctx, sig, sessionID, roleToken)
	if rerr == nil && wrapTestPacketConn != nil {
		rc = wrapTestPacketConn(rc)
	}
	return rc, false, rerr
}

func deviceName(name string) string {
	name = strings.TrimSpace(name)
	if name != "" {
		return name
	}
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "fsend"
}

// Send executes a headless sender session. Provide Paths (files/folders) or
// a raw Stream. Stream/text transfers are one-shot; Paths transfers retry and
// resume automatically.
func Send(ctx context.Context, opts SendOptions) (*SendResult, error) {
	if len(opts.Paths) > 0 {
		sources, err := transfer.Walk(opts.Paths, nil, transfer.LinkPreserve)
		if err != nil {
			return nil, err
		}
		var fileCount int
		var totalBytes uint64
		var single string
		for _, src := range sources {
			if src.Entry.Type == wire.EntryFile {
				fileCount++
				totalBytes += src.Entry.Size
				single = src.Entry.RelativePath
			}
		}
		displayName := strings.TrimSpace(opts.DisplayName)
		if displayName == "" {
			if fileCount == 1 {
				displayName = path.Base(single)
			} else {
				displayName = fmt.Sprintf("%d files", fileCount)
			}
		}
		return sendEngine(ctx, opts, wire.ModeFiles, sources, nil, false, displayName, totalBytes, fileCount)
	}
	if opts.Stream != nil {
		displayName := strings.TrimSpace(opts.DisplayName)
		if displayName == "" {
			if opts.IsText {
				displayName = "text"
			} else {
				displayName = "stream"
			}
		}
		stream := opts.Stream
		return sendEngine(ctx, opts, wire.ModeStream, nil, func() io.Reader { return stream }, opts.IsText, displayName, 0, 0)
	}
	return nil, fmt.Errorf("%w: provide Paths or Stream", fserrors.ErrUsage)
}

// SendText sends a literal text payload.
func SendText(ctx context.Context, text string, opts SendOptions) (*SendResult, error) {
	return sendEngine(ctx, opts, wire.ModeStream, nil, func() io.Reader { return strings.NewReader(text) }, true, "text", uint64(len(text)), 0)
}

// SendFiles sends one or more browser/virtual file sources; folders are
// inferred from relative path segments.
func SendFiles(ctx context.Context, files []FileSource, opts SendOptions) (*SendResult, error) {
	if len(files) == 0 {
		return nil, fmt.Errorf("%w: no files to send", fserrors.ErrUsage)
	}
	pathByIndex := make(map[uint32]string)
	sizeByIndex := make(map[uint32]uint64)
	sources, err := buildTransferSources(files, pathByIndex, sizeByIndex)
	if err != nil {
		return nil, err
	}
	var fileCount int
	var totalBytes uint64
	var single string
	for _, src := range sources {
		if src.Entry.Type == wire.EntryFile {
			fileCount++
			totalBytes += src.Entry.Size
			single = src.Entry.RelativePath
		}
	}
	displayName := strings.TrimSpace(opts.DisplayName)
	if displayName == "" {
		if fileCount == 1 {
			displayName = path.Base(single)
		} else {
			displayName = fmt.Sprintf("%d files", fileCount)
		}
	}
	return sendEngine(ctx, opts, wire.ModeFiles, sources, nil, false, displayName, totalBytes, fileCount)
}

func sendEngine(ctx context.Context, opts SendOptions, mode wire.TransferMode, sources []transfer.Source, streamFactory func() io.Reader, isText bool, displayName string, totalBytes uint64, totalFiles int) (*SendResult, error) {
	pathByIndex := make(map[uint32]string, len(sources))
	sizeByIndex := make(map[uint32]uint64, len(sources))
	for _, src := range sources {
		pathByIndex[src.Entry.Index] = src.Entry.RelativePath
		if src.Entry.Type == wire.EntryFile {
			sizeByIndex[src.Entry.Index] = src.Entry.Size
		}
	}
	if opts.LocalOnly {
		return sendLAN(ctx, opts, mode, sources, streamFactory, isText, displayName, totalBytes, totalFiles)
	}
	var err error
	serverKey := signalingBaseURL(opts.Server)
	shareCode := strings.ToLower(strings.TrimSpace(opts.ResumeCode))
	firstPaired := false
	resumedPending := false
	var currentKey resume.Key
	if shareCode != "" {
		if err := code.Validate(shareCode); err != nil {
			return nil, fserrors.ErrInvalidCodeFormat
		}
		if mode == wire.ModeStream {
			return nil, fmt.Errorf("%w: stream sends cannot be resumed", fserrors.ErrUsage)
		}
		rec, ok := senderStateLoad(serverKey, shareCode)
		if !ok {
			return nil, fmt.Errorf("%w: no interrupted send for this code", fserrors.ErrUsage)
		}
		currentKey = resume.Key{Rendezvous: rec.Rendezvous, Secret: rec.Secret}
		firstPaired = true
		resumedPending = true
		// Refresh the recorded source metadata we match on after a reload.
		senderStateSave(serverKey, opts.Server, shareCode, currentKey, sources)
	} else {
		shareCode, err = code.Generate()
		if err != nil {
			return nil, fmt.Errorf("generating code: %w", err)
		}
		currentKey = resume.CodeKey(shareCode)
	}

	sig := newSignalingClient(opts.Server, opts.ServerPassword)
	attempts := maxTransferAttempts
	if mode == wire.ModeStream {
		attempts = 1
	}
	var (
		progMu  sync.Mutex
		perFile = make(map[uint32]uint64)
		overall uint64
		fails   int
	)
	progress := func(index uint32, n uint64) {
		if opts.OnProgress == nil {
			return
		}
		progMu.Lock()
		prev := perFile[index]
		perFile[index] = n
		if n >= prev {
			overall += n - prev
		} else {
			overall -= prev - n
		}
		p := Progress{
			Path:               pathByIndex[index],
			Transferred:        n,
			Total:              sizeByIndex[index],
			OverallTransferred: overall,
			OverallTotal:       totalBytes,
		}
		progMu.Unlock()
		opts.OnProgress(p)
	}

	var (
		lastErr   error
		peerName  string
		routeName string
		verified  int
	)
	forgetSender := func() {
		if mode == wire.ModeFiles {
			senderStateForget(serverKey, shareCode)
		}
	}
	for attempt := 1; attempt <= attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			forgetSender()
			return nil, err
		}
		created, err := createWithRetry(ctx, sig, currentKey.Rendezvous, attempt > 1)
		if err != nil {
			if ctx.Err() != nil {
				forgetSender()
				return nil, ctx.Err()
			}
			return nil, err
		}
		if attempt == 1 && opts.OnCode != nil {
			opts.OnCode(shareCode)
		}
		ended := false
		endSession := func(consumed bool) {
			if ended {
				return
			}
			ended = true
			cleanupCtx, cancel := context.WithTimeout(context.Background(), sessionTimeout)
			defer cancel()
			if consumed {
				_ = sig.Consume(cleanupCtx, created.SessionID, created.RoleToken)
			} else {
				_ = sig.Delete(cleanupCtx, created.SessionID, created.RoleToken)
			}
		}

		// The first attempt may wait as long as the sender keeps the task
		// alive; later attempts are re-pairing a dropped transfer, so bound
		// how long we wait for the receiver to come back.
		waitCtx := ctx
		cancelWait := func() {}
		if attempt > 1 || resumedPending {
			waitCtx, cancelWait = context.WithTimeout(ctx, resumeReconnectWait)
		}
		var waitErr error
		for {
			resp, werr := sig.Wait(waitCtx, created.Code)
			if werr != nil {
				waitErr = werr
				break
			}
			if resp != nil {
				break
			}
		}
		cancelWait()
		if waitErr != nil {
			endSession(false)
			if ctx.Err() != nil {
				forgetSender()
				return nil, ctx.Err()
			}
			if resumedPending && attempt == 1 && errors.Is(waitErr, context.DeadlineExceeded) {
				// The interrupted send's receiver did not come back for the
				// saved resume key. Fall back transparently to a fresh code
				// rather than leaving the sender waiting forever.
				forgetSender()
				fresh, gerr := code.Generate()
				if gerr != nil {
					return nil, fmt.Errorf("generating code: %w", gerr)
				}
				shareCode = fresh
				currentKey = resume.CodeKey(fresh)
				firstPaired = false
				resumedPending = false
				lastErr = nil
				attempt = 0
				continue
			}
			if attempt > 1 && errors.Is(waitErr, context.DeadlineExceeded) {
				if lastErr != nil {
					return nil, fmt.Errorf("%w: receiver did not reconnect: %v", fserrors.ErrTransientFailure, lastErr)
				}
				return nil, fmt.Errorf("%w: receiver did not reconnect: %v", fserrors.ErrTransientFailure, waitErr)
			}
			return nil, waitErr
		}

		attemptErr := func() error {
			pc, isWebRTC, err := directOrRelay(ctx, sig, created.SessionID, created.RoleToken, created.RelayAddr, created.RelayForwardingDisabled, false)
			if err != nil {
				return err
			}
			if isWebRTC {
				routeName = "direct over internet"
			} else {
				routeName = "relay over internet"
			}
			tr := quicconn.NewTransport(pc)
			defer func() {
				if isWebRTC {
					time.Sleep(200 * time.Millisecond)
				}
				_ = pc.Close()
				_ = tr.Close()
			}()
			tlsCfg, err := quicconn.SenderTLSConfig()
			if err != nil {
				return err
			}
			qln, err := tr.Listen(tlsCfg, quicconn.QuicConfig())
			if err != nil {
				return fmt.Errorf("QUIC listen: %w", err)
			}
			ln := quicconn.NewListener(qln, currentKey.Secret)
			defer func() { _ = ln.Close() }()
			acceptCtx, cancelAccept := context.WithTimeout(ctx, acceptTimeout)
			res, err := ln.Accept(acceptCtx)
			cancelAccept()
			if err != nil {
				return err
			}
			defer res.Close()

			if !firstPaired {
				currentKey = resume.FromBinding(res.Streams.Binding)
				firstPaired = true
				if mode == wire.ModeFiles {
					senderStateSave(serverKey, opts.Server, shareCode, currentKey, sources)
				}
			}
			resumedPending = false
			var stream io.Reader
			if streamFactory != nil {
				stream = streamFactory()
			}
			connCtx := ctx
			if res.Conn != nil {
				connCtx = res.Conn.Context()
			}
			return transfer.Send(ctx, &res.Streams, transfer.SendOptions{
				Conn:          connCtx,
				Hostname:      deviceName(opts.DeviceName),
				OS:            runtime.GOOS,
				ClientVersion: version.Version,
				Mode:          mode,
				Sources:       sources,
				Stream:        stream,
				IsText:        isText,
				DisplayName:   displayName,
				Password:      opts.Password,
				ProgressFn:    progress,
				OnPeer: func(hostname string, accepted bool) {
					peerName = hostname
					if opts.OnPeer != nil {
						opts.OnPeer(hostname, routeName, accepted)
					}
				},
				OnVerified: func(n int) {
					verified = n
				},
				OnPasswordFail: func() bool {
					fails++
					return fails >= 3
				},
			})
		}()

		if attemptErr == nil {
			endSession(true)
			forgetSender()
			return &SendResult{
				Code:          shareCode,
				Peer:          peerName,
				Route:         routeName,
				TotalFiles:    totalFiles,
				TotalBytes:    totalBytes,
				VerifiedFiles: verified,
			}, nil
		}
		// Delete (not consume) on failure: a later round re-creates a fresh
		// session on the resume rendezvous, which must not be tombstoned.
		endSession(false)
		if ctx.Err() != nil {
			forgetSender()
			return nil, ctx.Err()
		}
		lastErr = attemptErr
		if firstPaired && attempt < attempts && retry.IsTransient(attemptErr) {
			delay := time.Duration(500<<(attempt-1)) * time.Millisecond
			if delay > 5*time.Second {
				delay = 5 * time.Second
			}
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				forgetSender()
				return nil, ctx.Err()
			}
			continue
		}
		if firstPaired && retry.IsTransient(attemptErr) {
			return nil, fmt.Errorf("%w: %v", fserrors.ErrTransientFailure, attemptErr)
		}
		forgetSender()
		return nil, attemptErr
	}
	if lastErr != nil {
		return nil, fmt.Errorf("%w: %v", fserrors.ErrTransientFailure, lastErr)
	}
	return nil, fserrors.ErrTransientFailure
}

func buildTransferSources(files []FileSource, pathByIndex map[uint32]string, sizeByIndex map[uint32]uint64) ([]transfer.Source, error) {
	dirs := make(map[string]struct{})
	fileMap := make(map[string]FileSource)
	for _, f := range files {
		if strings.TrimSpace(f.Path) == "" {
			return nil, fmt.Errorf("%w: empty file path", fserrors.ErrUsage)
		}
		clean, err := transfer.SanitizeRelativePath(f.Path)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid path %q", fserrors.ErrUsage, f.Path)
		}
		rel := filepath.ToSlash(clean)
		if _, dup := fileMap[rel]; dup {
			return nil, fmt.Errorf("%w: duplicate path %q", fserrors.ErrUsage, rel)
		}
		fileMap[rel] = f
		for d := path.Dir(rel); d != "." && d != "/" && d != ""; d = path.Dir(d) {
			dirs[d] = struct{}{}
		}
	}
	all := make([]string, 0, len(dirs)+len(fileMap))
	for d := range dirs {
		all = append(all, d)
	}
	for p := range fileMap {
		all = append(all, p)
	}
	sort.Strings(all)
	out := make([]transfer.Source, 0, len(all))
	for i, p := range all {
		if _, isDir := dirs[p]; isDir {
			out = append(out, transfer.Source{Entry: wire.ListingEntry{
				Index:        uint32(len(out)), //nolint:gosec // bounded by the in-memory source listing
				RelativePath: p,
				Type:         wire.EntryDir,
				Mode:         0o755,
			}})
			continue
		}
		f := fileMap[p]
		if f.Open == nil {
			return nil, fmt.Errorf("%w: source %q has no opener", fserrors.ErrUsage, p)
		}
		out = append(out, transfer.Source{
			Entry: wire.ListingEntry{
				Index:        uint32(len(out)), //nolint:gosec // bounded by the in-memory source listing
				RelativePath: p,
				Size:         f.Size,
				ModTimeSec:   f.ModTime,
				Mode:         0o644,
				Type:         wire.EntryFile,
			},
			Open: func() (transfer.SourceReader, error) { return f.Open() },
		})
		_ = i
	}
	for idx := range out {
		src := &out[idx]
		pathByIndex[src.Entry.Index] = src.Entry.RelativePath
		if src.Entry.Type == wire.EntryFile {
			sizeByIndex[src.Entry.Index] = src.Entry.Size
		}
	}
	return out, nil
}

// createWithRetry creates a session on rendezvous. A resumed rendezvous may
// still hold the previous round's session for a moment (the peer's delete or
// our own cleanup can race a lost response), so retry 409 for a short window.
func createWithRetry(ctx context.Context, sig *signaling.Client, rendezvous string, retryConflict bool) (*signaling.CreateResult, error) {
	deadline := time.Now().Add(10 * time.Second)
	delay := 300 * time.Millisecond
	for {
		created, err := sig.Create(ctx, rendezvous)
		if err == nil {
			return created, nil
		}
		if !retryConflict || !errors.Is(err, fserrors.ErrCodeAlreadyClaimed) || time.Now().After(deadline) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
		if delay < 2*time.Second {
			delay *= 2
		}
	}
}

func joinWithRetry(ctx context.Context, sig *signaling.Client, rendezvous string, resumed bool) (*server.JoinSessionResponse, error) {
	budget := joinRetryBudget
	if resumed {
		budget = resumeJoinBudget
	}
	deadline := time.Now().Add(budget)
	delay := 500 * time.Millisecond
	var lastRetryable error
	for {
		joined, err := sig.Join(ctx, rendezvous)
		if err == nil {
			return joined, nil
		}
		throttled := lastRetryable != nil && errors.Is(err, fserrors.ErrRateLimited)
		if throttled {
			err = lastRetryable
		}
		retryable := !throttled && (errors.Is(err, fserrors.ErrCodeNotFound) ||
			(resumed && errors.Is(err, fserrors.ErrCodeAlreadyClaimed)))
		if !retryable || time.Now().After(deadline) {
			return nil, err
		}
		lastRetryable = err
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
		if delay < 4*time.Second {
			delay *= 2
		}
	}
}

func offerSize(offer Offer, path string) uint64 {
	for _, e := range offer.Entries {
		if e.Path == path {
			return e.Size
		}
	}
	return 0
}

type receiveState struct {
	opts             ReceiveOptions
	useDirect        bool
	acceptedOnce     bool
	offer            Offer
	filesByPath      map[string]FileInfo
	fileOrder        []string
	progMu           sync.Mutex
	perFile          map[uint32]uint64
	overall          uint64
	overallTotal     uint64
	pathByIndex      map[uint32]string
	sizeByIndex      map[uint32]uint64
	peerName         string
	routeName        string
	verified         int
	attemptResumable bool
}

func newReceiveState(opts ReceiveOptions, useDirect bool) *receiveState {
	return &receiveState{
		opts:        opts,
		useDirect:   useDirect,
		filesByPath: make(map[string]FileInfo),
		perFile:     make(map[uint32]uint64),
		pathByIndex: make(map[uint32]string),
		sizeByIndex: make(map[uint32]uint64),
	}
}

func (st *receiveState) progress(index uint32, n uint64) {
	if st.opts.OnProgress == nil {
		return
	}
	st.progMu.Lock()
	prev := st.perFile[index]
	st.perFile[index] = n
	if n >= prev {
		st.overall += n - prev
	} else {
		st.overall -= prev - n
	}
	p := Progress{
		Path:               st.pathByIndex[index],
		Transferred:        n,
		Total:              st.sizeByIndex[index],
		OverallTransferred: st.overall,
		OverallTotal:       st.overallTotal,
	}
	st.progMu.Unlock()
	st.opts.OnProgress(p)
}

func (st *receiveState) addFileDone(path string) {
	if _, ok := st.filesByPath[path]; ok {
		return
	}
	size := offerSize(st.offer, path)
	if size == 0 {
		if fi, err := os.Stat(path); err == nil {
			size = conv.Uint64(fi.Size())
		}
	}
	st.filesByPath[path] = FileInfo{Path: path, Size: size}
	st.fileOrder = append(st.fileOrder, path)
}

func (st *receiveState) snapshotFiles() []FileInfo {
	out := make([]FileInfo, 0, len(st.fileOrder))
	for _, p := range st.fileOrder {
		out = append(out, st.filesByPath[p])
	}
	return out
}

func (st *receiveState) result(files []FileInfo, text string) *ReceiveResult {
	st.progMu.Lock()
	overall := st.overall
	offered := st.overallTotal
	verified := st.verified
	peer := st.peerName
	route := st.routeName
	st.progMu.Unlock()
	total := overall
	if total == 0 {
		total = offered
	}
	return &ReceiveResult{
		Files:         files,
		Text:          text,
		Peer:          peer,
		Route:         route,
		TotalBytes:    total,
		VerifiedFiles: verified,
	}
}

func (st *receiveState) runAttempt(ctx context.Context, res *quicconn.AcceptResult, route string) ([]FileInfo, string, error) {
	opts := st.opts
	st.attemptResumable = false
	st.progMu.Lock()
	st.routeName = route
	st.offer = Offer{}
	st.progMu.Unlock()

	var rw *receiverWriter
	if !st.useDirect {
		rw = newReceiverWriter(opts.FileSink, opts.OnProgress)
	}

	accept := func(hello wire.SenderHello, summary transfer.ClassifySummary) bool {
		offer := decorateOffer(offerFrom(hello, summary), hello, summary, route)
		st.progMu.Lock()
		st.offer = offer
		st.peerName = hello.Hostname
		st.routeName = route
		if hello.Mode == wire.ModeFiles {
			st.overallTotal = summary.OfferedBytes
			for _, e := range offer.Entries {
				st.sizeByIndex[e.Index] = e.Size
				st.pathByIndex[e.Index] = e.Path
			}
		}
		st.progMu.Unlock()
		resumable := hello.Mode == wire.ModeFiles &&
			(opts.ResumableSink != nil || (st.useDirect && strings.TrimSpace(opts.TargetDir) != ""))
		if resumable {
			st.attemptResumable = true
		}
		if !st.useDirect && !resumable {
			if err := rw.configure(hello, summary, offer); err != nil {
				rw.setError(err)
				return false
			}
		}
		if st.acceptedOnce {
			return true
		}
		if opts.Accept != nil && !opts.Accept(offer) {
			return false
		}
		st.acceptedOnce = true
		return true
	}

	recvOpts := transfer.RecvOptions{
		Hostname:      deviceName(opts.DeviceName),
		OS:            runtime.GOOS,
		ClientVersion: version.Version,
		Password:      opts.Password,
		Accept:        accept,
		ProgressFn:    st.progress,
		OnResume:      func(idx uint32, offset, _ uint64) { st.progress(idx, offset) },
		OnFileDone:    func(path, _ string) { st.addFileDone(path) },
		OnFileVerified: func(_ uint32) {
			st.progMu.Lock()
			st.verified++
			st.progMu.Unlock()
		},
	}
	if st.useDirect {
		conflict := transfer.ConflictRename
		if opts.Overwrite {
			conflict = transfer.ConflictReplace
		}
		recvOpts.TargetDir = opts.TargetDir
		recvOpts.Sink = opts.Sink
		recvOpts.Conflict = conflict
		recvOpts.Overwrite = opts.Overwrite
		recvOpts.PromptPass = opts.PromptPassword
	} else {
		recvOpts.Sink = rw
		if opts.ResumableSink != nil {
			recvOpts.ResumableSink = resumableAdapter{opts.ResumableSink}
			recvOpts.ProgressFn = st.progress
		}
		if opts.PromptPassword != nil {
			recvOpts.PromptPass = opts.PromptPassword
		} else if opts.Password != "" {
			recvOpts.PromptPass = func(attempt int) (string, error) {
				return "", fmt.Errorf("%w: password required", fserrors.ErrWrongPassword)
			}
		}
	}

	connCtx, stop := context.WithCancel(ctx)
	defer stop()
	if res.Conn != nil {
		defer context.AfterFunc(res.Conn.Context(), stop)()
	}
	err := transfer.Recv(connCtx, &res.Streams, recvOpts)
	if err != nil {
		if ctx.Err() == nil && connCtx.Err() != nil && errors.Is(err, context.Canceled) {
			if res.PeerCancelled(peerCancelGrace) {
				return nil, "", fserrors.ErrPeerCancelled
			}
			err = fmt.Errorf("%w: connection lost: %v", fserrors.ErrConnectFailed, context.Cause(res.Conn.Context()))
		}
		if quicconn.IsCancelClose(err) {
			return nil, "", fserrors.ErrPeerCancelled
		}
		if st.attemptResumable {
			return nil, "", err
		}
		if rw != nil {
			abortErr := rw.abort(err)
			if abortErr != nil && !errors.Is(err, fserrors.ErrReceiverDeclined) {
				return nil, "", fmt.Errorf("%w: %v", err, abortErr)
			}
			return nil, "", err
		}
		return nil, "", err
	}
	if st.attemptResumable {
		return st.snapshotFiles(), "", nil
	}
	if rw != nil {
		files, text, ferr := rw.finish()
		if ferr != nil {
			_ = rw.abort(ferr)
			return nil, "", ferr
		}
		if err := opts.FileSink.Finish(); err != nil {
			_ = opts.FileSink.Abort(err)
			return nil, "", err
		}
		return files, text, nil
	}
	return st.snapshotFiles(), "", nil
}

// Receive joins a sender and receives files or text. Native callers can use
// TargetDir or Sink; browser bridges use FileSink/ResumableSink. File
// transfers retry and resume automatically.
func Receive(ctx context.Context, opts ReceiveOptions) (*ReceiveResult, error) {
	codeStr := strings.ToLower(strings.TrimSpace(opts.Code))
	if err := code.Validate(codeStr); err != nil {
		return nil, fserrors.ErrInvalidCodeFormat
	}
	if opts.FileSink == nil && opts.ResumableSink != nil {
		return nil, fmt.Errorf("%w: FileSink is required with ResumableSink", fserrors.ErrUsage)
	}
	hasTarget := strings.TrimSpace(opts.TargetDir) != ""
	if opts.FileSink == nil && opts.ResumableSink == nil && !hasTarget && opts.Sink == nil {
		return nil, fmt.Errorf("%w: TargetDir, Sink, or FileSink is required", fserrors.ErrUsage)
	}
	useDirect := opts.FileSink == nil && opts.ResumableSink == nil
	if useDirect && hasTarget {
		if err := os.MkdirAll(opts.TargetDir, 0o755); err != nil {
			return nil, err
		}
	}
	st := newReceiveState(opts, useDirect)

	if opts.LocalOnly {
		if !useDirect {
			return nil, fmt.Errorf("%w: LocalOnly requires TargetDir or Sink", fserrors.ErrUsage)
		}
		res, route, cleanup, err := connectLANReceiver(ctx, codeStr)
		if err != nil {
			return nil, err
		}
		defer cleanup()
		defer res.Close()
		files, text, err := st.runAttempt(ctx, res, route)
		if err != nil {
			return nil, err
		}
		if st.offer.Text && opts.OnText != nil {
			opts.OnText(text)
		}
		return st.result(files, text), nil
	}

	sig := newSignalingClient(opts.Server, opts.ServerPassword)
	serverKey := signalingBaseURL(opts.Server)
	originalCode := codeStr
	currentKey := resume.CodeKey(codeStr)
	resumed := false
	if k, ok := resumeLoad(serverKey, originalCode); ok {
		currentKey = k
		resumed = true
	}
	loadedResume := resumed

	cleanupFailure := func(err error) {
		resumeForget(serverKey, originalCode)
		if opts.ResumableSink != nil {
			_ = opts.ResumableSink.Abort(err)
		}
	}
	sleepRetry := func(attempt int) error {
		delay := time.Duration(500<<(attempt-1)) * time.Millisecond
		if delay > 5*time.Second {
			delay = 5 * time.Second
		}
		select {
		case <-time.After(delay):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	for attempt := 1; attempt <= maxTransferAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			if loadedResume {
				cleanupFailure(err)
			}
			return nil, err
		}
		joined, err := joinWithRetry(ctx, sig, currentKey.Rendezvous, resumed)
		if err != nil {
			if ctx.Err() != nil {
				if loadedResume {
					cleanupFailure(ctx.Err())
				}
				return nil, ctx.Err()
			}
			cleanupFailure(err)
			return nil, err
		}
		joinedResumed := resumed
		var attemptFiles []FileInfo
		var attemptText string
		attemptErr := func() error {
			pc, isWebRTC, err := directOrRelay(ctx, sig, joined.SessionID, joined.RoleToken, joined.RelayAddr, joined.RelayForwardingDisabled, true)
			if err != nil {
				return err
			}
			route := "relay over internet"
			if isWebRTC {
				route = "direct over internet"
			}
			tr := quicconn.NewTransport(pc)
			defer func() {
				if isWebRTC {
					time.Sleep(200 * time.Millisecond)
				}
				_ = pc.Close()
				_ = tr.Close()
			}()
			dialCtx, cancelDial := context.WithTimeout(ctx, relayDialTimeout)
			qc, err := tr.Dial(dialCtx, relay.SyntheticPeer, quicconn.ReceiverTLSConfig(), quicconn.QuicConfig())
			cancelDial()
			if err != nil {
				return fmt.Errorf("QUIC dial: %w", err)
			}
			res, err := quicconn.ReceiverHandshakeOver(ctx, tr, qc, currentKey.Secret)
			if err != nil {
				return err
			}
			defer res.Close()
			if !resumed {
				newKey := resume.FromBinding(res.Streams.Binding)
				currentKey = newKey
				resumeSave(serverKey, originalCode, newKey)
				resumed = true
			}
			files, text, err := st.runAttempt(ctx, res, route)
			if err != nil {
				return err
			}
			attemptFiles, attemptText = files, text
			return nil
		}()

		if attemptErr == nil {
			resumeForget(serverKey, originalCode)
			if st.offer.Text && opts.OnText != nil {
				opts.OnText(attemptText)
			}
			return st.result(attemptFiles, attemptText), nil
		}

		cleanupCtx, cancel := context.WithTimeout(context.Background(), sessionTimeout)
		_ = sig.Delete(cleanupCtx, joined.SessionID, joined.RoleToken)
		cancel()

		if ctx.Err() != nil {
			if loadedResume || joinedResumed || st.attemptResumable {
				cleanupFailure(ctx.Err())
			}
			return nil, ctx.Err()
		}
		canResume := joinedResumed || st.attemptResumable
		if !canResume {
			cleanupFailure(attemptErr)
			return nil, attemptErr
		}
		if retry.IsTransient(attemptErr) && attempt < maxTransferAttempts {
			if err := sleepRetry(attempt); err != nil {
				cleanupFailure(err)
				return nil, err
			}
			continue
		}
		cleanupFailure(attemptErr)
		if retry.IsTransient(attemptErr) {
			return nil, fmt.Errorf("%w: %v", fserrors.ErrTransientFailure, attemptErr)
		}
		return nil, attemptErr
	}
	return nil, fserrors.ErrTransientFailure
}

func offerFrom(hello wire.SenderHello, summary transfer.ClassifySummary) Offer {
	if hello.Mode == wire.ModeStream {
		if hello.IsText {
			return Offer{Text: true}
		}
		return Offer{
			Entries: []OfferEntry{{
				Path: transfer.StreamFileName(hello.DisplayName),
				Kind: "file",
			}},
		}
	}
	offer := Offer{TotalBytes: summary.OfferedBytes}
	for _, f := range summary.Files {
		if f.Type == wire.EntryDir {
			continue
		}
		offer.Entries = append(offer.Entries, OfferEntry{
			Index: f.Index,
			Path:  f.RelativePath,
			Kind:  "file",
			Size:  f.Size,
		})
	}
	return offer
}

func decorateOffer(offer Offer, hello wire.SenderHello, summary transfer.ClassifySummary, route string) Offer {
	offer.Peer = hello.Hostname
	offer.DisplayName = hello.DisplayName
	offer.Route = route
	offer.HasPassword = hello.HasPassword
	offer.FileCount = len(summary.Files)
	offer.Files = make([]OfferFile, 0, len(summary.Files))
	for _, f := range summary.Files {
		offer.Files = append(offer.Files, OfferFile{
			Path:   f.RelativePath,
			Size:   f.Size,
			Status: f.Status,
		})
	}
	return offer
}

// receiverWriter implements io.Writer for transfer.Recv and dispatches raw
// streams, tar-expanded folders/multi-file transfers, or text to the Sink.
type receiverWriter struct {
	sink     FileSink
	progress func(Progress)

	mu      sync.Mutex
	mode    string // "text" | "raw" | "tar"
	textBuf bytes.Buffer
	name    string
	size    uint64
	mod     int64
	writer  FileWriter

	totalBytes uint64
	overall    uint64
	current    string
	curTotal   uint64
	curDone    uint64
	files      []FileInfo

	pipeW   *io.PipeWriter
	pipeR   *io.PipeReader
	tarDone chan struct{}
	tarErr  error
	aborted bool
}

func newReceiverWriter(sink FileSink, progress func(Progress)) *receiverWriter {
	return &receiverWriter{sink: sink, progress: progress}
}

func (rw *receiverWriter) configure(hello wire.SenderHello, summary transfer.ClassifySummary, offer Offer) error {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	if hello.Mode == wire.ModeStream {
		if hello.IsText {
			rw.mode = "text"
			return nil
		}
		rw.mode = "raw"
		rw.name = transfer.StreamFileName(hello.DisplayName)
		rw.size = 0
		return nil
	}
	single := summary.Total == 1 && len(summary.Files) == 1 && summary.Files[0].Type == wire.EntryFile
	rw.totalBytes = summary.OfferedBytes
	if single {
		rw.mode = "raw"
		rw.name = summary.Files[0].RelativePath
		rw.size = summary.Files[0].Size
		return nil
	}
	rw.mode = "tar"
	rw.pipeR, rw.pipeW = io.Pipe()
	rw.tarDone = make(chan struct{})
	go rw.readTar(rw.pipeR)
	return nil
}

func (rw *receiverWriter) setError(err error) {
	rw.mu.Lock()
	if rw.tarErr == nil {
		rw.tarErr = err
	}
	rw.mu.Unlock()
}

func (rw *receiverWriter) Write(p []byte) (int, error) {
	rw.mu.Lock()
	mode := rw.mode
	rw.mu.Unlock()
	switch mode {
	case "text":
		n, err := rw.textBuf.Write(p)
		rw.emitProgress("", conv.Uint64(int64(n)), 0)
		return n, err
	case "raw":
		rw.mu.Lock()
		w := rw.writer
		name, size, mod := rw.name, rw.size, rw.mod
		rw.mu.Unlock()
		if w == nil {
			var err error
			w, err = rw.sink.OpenFile(name, size, mod)
			if err != nil {
				return 0, err
			}
			rw.mu.Lock()
			rw.writer = w
			rw.current = name
			rw.curTotal = size
			rw.mu.Unlock()
		}
		if err := w.Write(p); err != nil {
			return 0, err
		}
		rw.emitProgress(name, uint64(len(p)), size)
		return len(p), nil
	case "tar":
		n, err := rw.pipeW.Write(p)
		if err != nil {
			rw.mu.Lock()
			te := rw.tarErr
			rw.mu.Unlock()
			if te != nil {
				return n, te
			}
		}
		return n, err
	default:
		return 0, fmt.Errorf("receive: unexpected write before offer")
	}
}

func (rw *receiverWriter) emitProgress(path string, n, total uint64) {
	if rw.progress == nil {
		return
	}
	rw.mu.Lock()
	rw.curDone += n
	rw.overall += n
	p := Progress{
		Path:               path,
		Transferred:        rw.curDone,
		Total:              total,
		OverallTransferred: rw.overall,
		OverallTotal:       rw.totalBytes,
	}
	rw.mu.Unlock()
	rw.progress(p)
}

func (rw *receiverWriter) readTar(pr *io.PipeReader) {
	defer close(rw.tarDone)
	tr := tar.NewReader(pr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return
		}
		if err != nil {
			rw.setError(err)
			_ = pr.CloseWithError(err)
			return
		}
		name := strings.TrimPrefix(path.Clean("/"+hdr.Name), "/")
		if name == "" || name == "." {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := rw.sink.OpenDir(name); err != nil {
				rw.setError(err)
				_ = pr.CloseWithError(err)
				return
			}
		case tar.TypeReg:
			w, err := rw.sink.OpenFile(name, conv.Uint64(hdr.Size), hdr.ModTime.Unix())
			if err != nil {
				rw.setError(err)
				_ = pr.CloseWithError(err)
				return
			}
			rw.mu.Lock()
			rw.current = name
			rw.curTotal = conv.Uint64(hdr.Size)
			rw.curDone = 0
			rw.mu.Unlock()
			buf := make([]byte, 64*1024)
			var written uint64
			for {
				n, rerr := tr.Read(buf)
				if n > 0 {
					if werr := w.Write(buf[:n]); werr != nil {
						_ = w.Abort()
						rw.setError(werr)
						return
					}
					written += conv.Uint64(int64(n))
					rw.emitProgress(name, conv.Uint64(int64(n)), conv.Uint64(hdr.Size))
				}
				if rerr == io.EOF {
					break
				}
				if rerr != nil {
					_ = w.Abort()
					rw.setError(rerr)
					_ = pr.CloseWithError(rerr)
					return
				}
			}
			if err := w.Close(); err != nil {
				rw.setError(err)
				_ = pr.CloseWithError(err)
				return
			}
			rw.mu.Lock()
			rw.files = append(rw.files, FileInfo{Path: name, Size: written})
			rw.mu.Unlock()
		default:
			// Browser sinks cannot recreate symlinks/special entries.
			err := fmt.Errorf("unsupported tar entry %q (type %d)", name, hdr.Typeflag)
			rw.setError(err)
			_ = pr.CloseWithError(err)
			return
		}
	}
}

func (rw *receiverWriter) finish() ([]FileInfo, string, error) {
	rw.mu.Lock()
	mode := rw.mode
	rw.mu.Unlock()
	switch mode {
	case "text":
		return nil, rw.textBuf.String(), nil
	case "raw":
		rw.mu.Lock()
		w := rw.writer
		name, size, mod := rw.name, rw.size, rw.mod
		rw.mu.Unlock()
		if w == nil {
			var err error
			w, err = rw.sink.OpenFile(name, size, mod)
			if err != nil {
				return nil, "", err
			}
		}
		if err := w.Close(); err != nil {
			return nil, "", err
		}
		sizeOut := size
		if sizeOut == 0 {
			rw.mu.Lock()
			sizeOut = rw.curDone
			rw.mu.Unlock()
		}
		return []FileInfo{{Path: name, Size: sizeOut}}, "", nil
	case "tar":
		if rw.pipeW != nil {
			_ = rw.pipeW.Close()
		}
		<-rw.tarDone
		rw.mu.Lock()
		err := rw.tarErr
		files := append([]FileInfo(nil), rw.files...)
		rw.mu.Unlock()
		if err != nil {
			return nil, "", err
		}
		return files, "", nil
	default:
		return nil, "", fmt.Errorf("receive: no transfer configured")
	}
}

func (rw *receiverWriter) abort(cause error) error {
	rw.mu.Lock()
	if rw.aborted {
		rw.mu.Unlock()
		return nil
	}
	rw.aborted = true
	if rw.tarErr == nil {
		rw.tarErr = cause
	}
	if rw.pipeW != nil {
		_ = rw.pipeW.CloseWithError(cause)
	}
	w := rw.writer
	rw.mu.Unlock()
	if w != nil {
		_ = w.Abort()
	}
	if rw.tarDone != nil {
		<-rw.tarDone
	}
	return rw.sink.Abort(cause)
}

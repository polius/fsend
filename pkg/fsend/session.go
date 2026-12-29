// Package fsend exposes fsend's end-to-end encrypted transfer engine to
// embedders, including the browser WebAssembly library.
//
// It keeps the existing fsend protocol, authentication and transfer engine.
// Browsers get a direct WebRTC DataChannel transport when ICE succeeds and
// fall back to the server's WebSocket relay otherwise.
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
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/quicconn"
	"github.com/polius/fsend/internal/relay"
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
	acceptTimeout        = 60 * time.Second
	sessionTimeout       = 3 * time.Second
	webrtcConnectTimeout = 6 * time.Second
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

// SendOptions configures SendText / SendFiles.
type SendOptions struct {
	Server         string
	ServerPassword string
	Password       string
	DeviceName     string
	OnCode         func(code string)
	OnProgress     func(Progress)
}

// SendResult reports a completed send.
type SendResult struct {
	Code string
}

// OfferEntry describes one incoming file.
type OfferEntry struct {
	Path string
	Kind string // "file"
	Size uint64
}

// Offer is shown to Accept before any payload bytes are written.
type Offer struct {
	Text       bool
	TextSize   uint64
	Entries    []OfferEntry
	TotalBytes uint64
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
	Accept         func(Offer) bool
	OnProgress     func(Progress)
	OnText         func(string)
	Sink           Sink
}

// ReceiveResult reports a completed receive.
type ReceiveResult struct {
	Files []FileInfo
	Text  string
}

// FileWriter is the destination writer for one received file.
type FileWriter interface {
	Write([]byte) error
	Close() error
	Abort() error
}

// Sink is the automatic destination storage used by Receive.
type Sink interface {
	OpenDir(path string) error
	OpenFile(path string, size uint64, modTime int64) (FileWriter, error)
	Finish() error
	Abort(error) error
}

// GenerateCode returns a fresh fsend share code.
func GenerateCode() (string, error) { return code.Generate() }

func newSignalingClient(serverAddr, serverPassword string) *signaling.Client {
	addr := strings.TrimSpace(serverAddr)
	if addr == "" {
		addr = config.DefaultServer
	}
	return signaling.New(signaling.BaseURL(addr), version.Version).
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
		return pc, true, nil
	}
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if forwardingDisabled {
		return nil, false, fmt.Errorf("%w: WebRTC direct connection failed and this server has relay forwarding disabled", fserrors.ErrConnectFailed)
	}
	rc, rerr := setupRelay(ctx, sig, sessionID, roleToken)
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

// SendText sends a literal text payload.
func SendText(ctx context.Context, text string, opts SendOptions) (*SendResult, error) {
	return send(ctx, opts, true, nil, text)
}

// SendFiles sends one or more files; folders are inferred from relative
// path segments.
func SendFiles(ctx context.Context, files []FileSource, opts SendOptions) (*SendResult, error) {
	if len(files) == 0 {
		return nil, fmt.Errorf("%w: no files to send", fserrors.ErrUsage)
	}
	return send(ctx, opts, false, files, "")
}

func send(ctx context.Context, opts SendOptions, isText bool, files []FileSource, text string) (*SendResult, error) {
	shareCode, err := code.Generate()
	if err != nil {
		return nil, fmt.Errorf("generating code: %w", err)
	}

	var (
		sources     []transfer.Source
		mode        = wire.ModeStream
		displayName string
		totalBytes  uint64
		pathByIndex = make(map[uint32]string)
		sizeByIndex = make(map[uint32]uint64)
		stream      io.Reader
	)
	if isText {
		stream = strings.NewReader(text)
		displayName = "text"
		totalBytes = uint64(len(text))
	} else {
		sources, err = buildTransferSources(files, pathByIndex, sizeByIndex)
		if err != nil {
			return nil, err
		}
		mode = wire.ModeFiles
		for _, s := range sources {
			if s.Entry.Type == wire.EntryFile {
				totalBytes += s.Entry.Size
			}
		}
		var fileCount int
		var single string
		for _, s := range sources {
			if s.Entry.Type == wire.EntryFile {
				fileCount++
				single = s.Entry.RelativePath
			}
		}
		if fileCount == 1 {
			displayName = path.Base(single)
		} else {
			displayName = fmt.Sprintf("%d files", fileCount)
		}
	}

	sig := newSignalingClient(opts.Server, opts.ServerPassword)
	created, err := sig.Create(ctx, shareCode)
	if err != nil {
		return nil, err
	}
	if opts.OnCode != nil {
		opts.OnCode(shareCode)
	}
	consumed := false
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), sessionTimeout)
		defer cancel()
		if consumed {
			_ = sig.Consume(cleanupCtx, created.SessionID, created.RoleToken)
			return
		}
		_ = sig.Delete(cleanupCtx, created.SessionID, created.RoleToken)
	}()

	for {
		resp, err := sig.Wait(ctx, created.Code)
		if err != nil {
			return nil, err
		}
		if resp != nil {
			break
		}
	}

	// The browser side is the sender here, so it always answers the
	// receiver's WebRTC offer. Fall back to the relay if WebRTC fails.
	pc, isWebRTC, err := directOrRelay(ctx, sig, created.SessionID, created.RoleToken, created.RelayAddr, created.RelayForwardingDisabled, false)
	if err != nil {
		return nil, err
	}
	tr := quicconn.NewTransport(pc)
	defer func() {
		// Close the browser transport first so QUIC's final close packets
		// do not hit an already-closed WebRTC channel (WebKit reports those
		// sends as uncaught errors even if caught). A short linger lets the
		// peer finish its final QUIC close/ack before the channel goes away.
		if isWebRTC {
			time.Sleep(200 * time.Millisecond)
		}
		_ = pc.Close()
		_ = tr.Close()
	}()
	tlsCfg, err := quicconn.SenderTLSConfig()
	if err != nil {
		return nil, err
	}
	qln, err := tr.Listen(tlsCfg, quicconn.QuicConfig())
	if err != nil {
		return nil, fmt.Errorf("QUIC listen: %w", err)
	}
	ln := quicconn.NewListener(qln, shareCode)
	defer func() { _ = ln.Close() }()

	acceptCtx, cancelAccept := context.WithTimeout(ctx, acceptTimeout)
	res, err := ln.Accept(acceptCtx)
	cancelAccept()
	if err != nil {
		return nil, err
	}
	defer res.Close()

	connCtx := ctx
	if res.Conn != nil {
		connCtx = res.Conn.Context()
	}
	var progMu sync.Mutex
	perFile := make(map[uint32]uint64)
	var overall uint64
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
	var fails int
	err = transfer.Send(ctx, &res.Streams, transfer.SendOptions{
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
		OnPasswordFail: func() bool {
			fails++
			return fails >= 3
		},
	})
	if err != nil {
		return nil, err
	}
	consumed = true
	return &SendResult{Code: shareCode}, nil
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
				Index:        uint32(len(out)),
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
				Index:        uint32(len(out)),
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

func joinWithRetry(ctx context.Context, sig *signaling.Client, codeStr string) (*server.JoinSessionResponse, error) {
	deadline := time.Now().Add(joinRetryBudget)
	delay := 300 * time.Millisecond
	for {
		joined, err := sig.Join(ctx, codeStr)
		if err == nil {
			return joined, nil
		}
		if !errors.Is(err, fserrors.ErrCodeNotFound) || time.Now().After(deadline) {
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

// Receive joins a sender, receives its text or files through the automatic
// sink, and returns the delivered metadata.
func Receive(ctx context.Context, opts ReceiveOptions) (*ReceiveResult, error) {
	codeStr := strings.ToLower(strings.TrimSpace(opts.Code))
	if err := code.Validate(codeStr); err != nil {
		return nil, fserrors.ErrInvalidCodeFormat
	}
	if opts.Sink == nil {
		return nil, fmt.Errorf("%w: sink is required", fserrors.ErrUsage)
	}

	sig := newSignalingClient(opts.Server, opts.ServerPassword)
	joined, err := joinWithRetry(ctx, sig, codeStr)
	if err != nil {
		return nil, err
	}
	deleteOnFailure := true
	defer func() {
		if !deleteOnFailure {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), sessionTimeout)
		defer cancel()
		_ = sig.Delete(cleanupCtx, joined.SessionID, joined.RoleToken)
	}()

	// Receiver always offers WebRTC; fall back to the relay if it fails.
	pc, isWebRTC, err := directOrRelay(ctx, sig, joined.SessionID, joined.RoleToken, joined.RelayAddr, joined.RelayForwardingDisabled, true)
	if err != nil {
		return nil, err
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
		return nil, fmt.Errorf("QUIC dial: %w", err)
	}
	res, err := quicconn.ReceiverHandshakeOver(ctx, tr, qc, codeStr)
	if err != nil {
		return nil, err
	}
	defer res.Close()

	connCtx, stop := context.WithCancel(ctx)
	defer stop()
	if res.Conn != nil {
		defer context.AfterFunc(res.Conn.Context(), stop)()
	}

	rw := newReceiverWriter(opts.Sink, opts.OnProgress)
	var offer Offer
	recvOpts := transfer.RecvOptions{
		Hostname:      deviceName(opts.DeviceName),
		OS:            runtime.GOOS,
		ClientVersion: version.Version,
		Sink:          rw,
		Password:      opts.Password,
		Accept: func(hello wire.SenderHello, summary transfer.ClassifySummary) bool {
			offer = offerFrom(hello, summary)
			if err := rw.configure(hello, summary, offer); err != nil {
				rw.setError(err)
				return false
			}
			if opts.Accept != nil && !opts.Accept(offer) {
				return false
			}
			return true
		},
	}
	if opts.Password != "" {
		recvOpts.PromptPass = func(attempt int) (string, error) {
			return "", fmt.Errorf("%w: password required", fserrors.ErrWrongPassword)
		}
	}
	err = transfer.Recv(connCtx, &res.Streams, recvOpts)
	if err != nil {
		abortErr := rw.abort(err)
		if abortErr != nil && !errors.Is(err, fserrors.ErrReceiverDeclined) {
			return nil, fmt.Errorf("%w: %v", err, abortErr)
		}
		return nil, err
	}
	files, text, err := rw.finish()
	if err != nil {
		_ = rw.abort(err)
		return nil, err
	}
	if err := opts.Sink.Finish(); err != nil {
		_ = opts.Sink.Abort(err)
		return nil, err
	}
	deleteOnFailure = false
	if offer.Text && opts.OnText != nil {
		opts.OnText(text)
	}
	return &ReceiveResult{Files: files, Text: text}, nil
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
			Path: f.RelativePath,
			Kind: "file",
			Size: f.Size,
		})
	}
	return offer
}

// receiverWriter implements io.Writer for transfer.Recv and dispatches raw
// streams, tar-expanded folders/multi-file transfers, or text to the Sink.
type receiverWriter struct {
	sink     Sink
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

func newReceiverWriter(sink Sink, progress func(Progress)) *receiverWriter {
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
		rw.emitProgress("", uint64(n), 0)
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
			w, err := rw.sink.OpenFile(name, uint64(hdr.Size), hdr.ModTime.Unix())
			if err != nil {
				rw.setError(err)
				_ = pr.CloseWithError(err)
				return
			}
			rw.mu.Lock()
			rw.current = name
			rw.curTotal = uint64(hdr.Size)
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
					written += uint64(n)
					rw.emitProgress(name, uint64(n), uint64(hdr.Size))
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

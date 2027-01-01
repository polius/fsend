// Package fsend exposes fsend's end-to-end encrypted transfer engine to
// embedders such as Go and desktop applications. Callers use Send with
// local Paths or a Stream, and Receive with a TargetDir or an io.Writer Sink,
// without invoking the CLI.
package fsend

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/polius/fsend/internal/client"
	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/config"
	"github.com/polius/fsend/internal/connpath"
	"github.com/polius/fsend/internal/conv"
	"github.com/polius/fsend/internal/display"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/quicconn"
	"github.com/polius/fsend/internal/signaling"
	"github.com/polius/fsend/internal/transfer"
	"github.com/polius/fsend/internal/version"
	"github.com/polius/fsend/internal/wire"
)

var disableLAN bool

// peerCancelGrace bounds how long a failed receive attempt waits for the
// sender's close to say whether it was a deliberate cancel.
const peerCancelGrace = 250 * time.Millisecond

// Progress is one progress update sent to OnProgress.
type Progress struct {
	Path               string // relative path of the current file; empty for streams
	Transferred        uint64 // bytes transferred for Path
	Total              uint64 // total size of Path; 0 when unknown
	OverallTransferred uint64 // bytes transferred across all files
	OverallTotal       uint64 // total offered bytes
}

// DefaultServer is the public pairing server used when Server is empty.
const DefaultServer = config.DefaultServer

// SendOptions configures Send and SendText.
type SendOptions struct {
	// Paths names the local files or directories to transfer in file mode.
	// Mutually exclusive with Stream.
	Paths []string
	// Stream supplies bytes for stream or text mode. Mutually exclusive with
	// Paths.
	Stream io.Reader
	// IsText marks Stream as UTF-8 text rather than an opaque byte stream.
	IsText bool
	// DisplayName overrides the peer-visible transfer label.
	DisplayName string
	// Password enables secondary Argon2id + PSK passphrase verification.
	Password string
	// Server overrides DefaultServer (host, host:port, or http(s):// URL).
	Server string
	// ServerPassword authenticates against a password-protected server.
	ServerPassword string
	// DeviceName overrides os.Hostname() in the peer greeting.
	DeviceName string
	// LocalOnly restricts discovery to same-LAN mDNS without contacting a server.
	LocalOnly bool
	// CodeLength selects the generated share-code length: 16 (default, 80
	// bits) or 32 (160 bits).
	CodeLength int
	// OnCode fires when the share code is ready to share: after the
	// pairing server accepted it, or when local-network pairing begins/wins.
	// It may fire again if an uncertain Create outcome replaces the code,
	// and may not fire if the send fails before either path succeeds.
	OnCode func(shareCode string)
	// OnPeer fires when a receiver answers the greeting. accepted reports
	// whether the receiver agreed to receive.
	OnPeer func(peer string, route string, accepted bool)
	// OnProgress fires as payload bytes are sent. Progress can repeat or reset
	// after an automatic retry.
	OnProgress func(Progress)
}

// SendResult reports the outcome of a completed Send transfer.
type SendResult struct {
	Code          string // share code presented to the receiver
	Peer          string // sanitized receiver device name
	Route         string // selected connection route
	TotalFiles    int    // number of files offered (directories excluded)
	TotalBytes    uint64 // total offered file bytes
	VerifiedFiles int    // files verified by the receiver
}

// OfferFile describes one incoming file and its classification against the
// destination. Status is one of "new", "identical", "differs", "resume", or
// "refused".
type OfferFile struct {
	Path   string // sanitized path relative to TargetDir, or stream file name
	Size   uint64
	Status string
}

// Offer is shown to Accept before any payload bytes are written.
type Offer struct {
	Text        bool        // true for a text transfer
	Files       []OfferFile // incoming files; a byte stream has one unspecified-size file
	TotalBytes  uint64      // total offered bytes in file mode
	Peer        string      // sanitized sender device name
	DisplayName string      // sanitized sender-provided label
	Route       string      // connection route
	HasPassword bool        // sender requires Password or PromptPassword
}

// FileInfo describes one file completed during this Receive call.
type FileInfo struct {
	Path string // saved path under TargetDir
	Size uint64
}

// ReceiveOptions configures Receive.
type ReceiveOptions struct {
	// Code is the sender's share code (for example "7K3M-9Q2X-4V8B-R5TZ").
	Code string
	// TargetDir is the directory where received files are written. Mutually
	// exclusive with Sink.
	TargetDir string
	// Sink streams received bytes directly: raw bytes for one file/stream, or a
	// tar archive for a folder/multiple files. Mutually exclusive with TargetDir.
	Sink io.Writer
	// Password supplies the sender's secondary transfer passphrase, if any.
	Password string
	// PromptPassword synchronously requests a passphrase when Password is empty
	// or rejected. attempt starts at 1 and grows on retries. The transfer waits
	// for the callback to return or ctx to be cancelled.
	PromptPassword func(attempt int) (string, error)
	// Server overrides DefaultServer (host, host:port, or http(s):// URL).
	Server string
	// ServerPassword authenticates against a password-protected server.
	ServerPassword string
	// DeviceName overrides os.Hostname() in the peer greeting.
	DeviceName string
	// LocalOnly restricts discovery to same-LAN mDNS without contacting a server.
	LocalOnly bool
	// Overwrite replaces conflicting files instead of renaming incoming copies.
	Overwrite bool
	// Accept synchronously inspects the incoming offer and returns true to
	// proceed. nil auto-accepts. Returning false declines the transfer; the
	// transfer waits for the callback to return or ctx to be cancelled.
	Accept func(offer Offer) bool
	// OnProgress fires as payload bytes are written. Progress can repeat after
	// an automatic retry.
	OnProgress func(Progress)
	// OnText receives the decoded text payload for text transfers.
	OnText func(string)
}

// ReceiveResult reports the outcome of a completed Receive transfer.
type ReceiveResult struct {
	Files         []FileInfo // files completed on disk; files skipped as identical are omitted
	Text          string     // decoded text payload, for text transfers
	Peer          string     // sanitized sender device name
	Route         string     // selected connection route
	TotalBytes    uint64     // bytes written; offered bytes when nothing moved
	VerifiedFiles int        // files whose content hash was verified
}

// GenerateCode returns a fresh 16-character fsend share code in display
// form (XXXX-XXXX-XXXX-XXXX).
func GenerateCode() (string, error) { return GenerateCodeLength(code.DefaultLength) }

// GenerateCodeLength returns a fresh 16- or 32-character share code in
// display form.
func GenerateCodeLength(length int) (string, error) {
	c, err := code.Generate(length)
	if err != nil {
		return "", err
	}
	return code.Format(c), nil
}

// ValidateCode checks whether codeStr has valid fsend v5 syntax (16 or 32
// Crockford characters, with optional hyphens/spaces and any case).
func ValidateCode(codeStr string) error {
	return code.Validate(codeStr)
}

func signalingBaseURL(serverAddr string) string {
	s := strings.TrimSpace(serverAddr)
	if s == "" {
		s = config.DefaultServer
	}
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
		return strings.TrimRight(s, "/")
	}
	host := s
	if h, _, err := net.SplitHostPort(s); err == nil {
		host = h
	}
	if host == "" || host == "localhost" || host == "127.0.0.1" || host == "::1" {
		return "http://" + s
	}
	return "https://" + s
}

func newSignalingClient(serverAddr, serverPassword string) *signaling.Client {
	return signaling.New(signalingBaseURL(serverAddr), version.Version).
		WithPassword(strings.TrimRight(serverPassword, "\r\n"))
}

func newSignalingFactory(serverAddr, serverPassword string) func() (*signaling.Client, error) {
	return func() (*signaling.Client, error) {
		return newSignalingClient(serverAddr, serverPassword), nil
	}
}

func cleanDisplay(s string, limit int) string {
	return display.Sanitize(strings.TrimSpace(s), limit)
}

func deviceName(name string) string {
	if s := cleanDisplay(name, 128); s != "" {
		return s
	}
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "fsend-client"
}

// Send executes a headless sender session. Callbacks are invoked in sequence
// during Send and are not called concurrently with each other; OnCode may
// run on a pairing goroutine and may fire again if an uncertain Create
// outcome replaces the code. Notification callbacks should return promptly
// and must not call Send or Receive recursively; cancel the transfer through
// ctx instead.
func Send(ctx context.Context, opts SendOptions) (*SendResult, error) {
	if opts.CodeLength != 0 && !code.ValidLength(opts.CodeLength) {
		return nil, fmt.Errorf("%w: CodeLength must be 16 or 32", fserrors.ErrUsage)
	}
	var (
		mode        wire.TransferMode
		sources     []transfer.Source
		stream      io.Reader
		isText      bool
		displayName = cleanDisplay(opts.DisplayName, 128)
		totalFiles  int
		totalBytes  uint64
	)
	switch {
	case len(opts.Paths) > 0 && opts.Stream != nil:
		return nil, fmt.Errorf("%w: provide either Paths or Stream, not both", fserrors.ErrUsage)
	case len(opts.Paths) > 0:
		mode = wire.ModeFiles
		walked, err := transfer.Walk(opts.Paths, nil, transfer.LinkPreserve)
		if err != nil {
			return nil, err
		}
		sources = walked
		var single string
		for _, src := range sources {
			if src.Entry.Type == wire.EntryFile {
				totalFiles++
				totalBytes += src.Entry.Size
				single = src.Entry.RelativePath
			}
		}
		if displayName == "" {
			if totalFiles == 1 {
				displayName = path.Base(single)
			} else {
				displayName = fmt.Sprintf("%d files", totalFiles)
			}
		}
	case opts.Stream != nil:
		mode = wire.ModeStream
		stream = opts.Stream
		isText = opts.IsText
		if displayName == "" {
			if isText {
				displayName = "text"
			} else {
				displayName = "stream"
			}
		}
	default:
		return nil, fmt.Errorf("%w: provide Paths or Stream", fserrors.ErrUsage)
	}

	var (
		peerName  string
		verified  int
		progMu    sync.Mutex
		perFile   = make(map[uint32]uint64)
		overall   uint64
		pathIndex = make(map[uint32]string, len(sources))
		sizeIndex = make(map[uint32]uint64, len(sources))
	)
	for _, src := range sources {
		pathIndex[src.Entry.Index] = src.Entry.RelativePath
		if src.Entry.Type == wire.EntryFile {
			sizeIndex[src.Entry.Index] = src.Entry.Size
		}
	}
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
			Path:               pathIndex[index],
			Transferred:        n,
			Total:              sizeIndex[index],
			OverallTransferred: overall,
			OverallTotal:       totalBytes,
		}
		progMu.Unlock()
		opts.OnProgress(p)
	}
	var onCode func(string)
	if opts.OnCode != nil {
		onCode = func(c string) { opts.OnCode(code.Format(c)) }
	}
	req := client.SendRequest{
		Mode:         mode,
		PathMode:     client.PathAuto,
		NewSignaling: newSignalingFactory(opts.Server, opts.ServerPassword),
		DisableLAN:   disableLAN,
		CodeLength:   opts.CodeLength,
		Hooks: client.SendHooks{
			OnCode: onCode,
			RunTransfer: func(ctx context.Context, res *quicconn.AcceptResult, route connpath.Info, attempt int, charge func() bool) error {
				_ = attempt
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
						peerName = cleanDisplay(hostname, 128)
						if opts.OnPeer != nil {
							opts.OnPeer(peerName, route.Tag(), accepted)
						}
					},
					OnVerified:     func(n int) { verified = n },
					OnPasswordFail: charge,
				})
			},
		},
	}
	if opts.LocalOnly {
		req.PathMode = client.PathLocal
	}
	result, err := client.Send(ctx, req)
	if err != nil {
		return nil, err
	}
	return &SendResult{
		Code:          code.Format(result.Code),
		Peer:          peerName,
		Route:         result.Path.Tag(),
		TotalFiles:    totalFiles,
		TotalBytes:    totalBytes,
		VerifiedFiles: verified,
	}, nil
}

// SendText sends a literal text payload.
func SendText(ctx context.Context, text string, opts SendOptions) (*SendResult, error) {
	opts.Stream = strings.NewReader(text)
	opts.IsText = true
	return Send(ctx, opts)
}

// Receive joins a sender and receives files or text. Callbacks are invoked in
// sequence during Receive and are not called concurrently with each other.
// Accept and PromptPassword may block for user input; the transfer waits for
// them. Other callbacks should return promptly and must not call Send or
// Receive recursively; cancel the transfer through ctx instead.
func Receive(ctx context.Context, opts ReceiveOptions) (*ReceiveResult, error) {
	codeStr, ok := code.Normalize(opts.Code)
	if !ok {
		return nil, fserrors.ErrInvalidCodeFormat
	}
	hasTarget := strings.TrimSpace(opts.TargetDir) != ""
	if hasTarget && opts.Sink != nil {
		return nil, fmt.Errorf("%w: provide either TargetDir or Sink, not both", fserrors.ErrUsage)
	}
	if !hasTarget && opts.Sink == nil {
		return nil, fmt.Errorf("%w: TargetDir or Sink is required", fserrors.ErrUsage)
	}
	if hasTarget {
		if err := os.MkdirAll(opts.TargetDir, 0o755); err != nil {
			return nil, err
		}
	}

	st := newReceiveState(opts)
	req := client.ReceiveRequest{
		Code:         codeStr,
		PathMode:     client.PathAuto,
		Sink:         opts.Sink != nil,
		NewSignaling: newSignalingFactory(opts.Server, opts.ServerPassword),
		DisableLAN:   disableLAN,
		Hooks: client.ReceiveHooks{
			RunReceive: func(ctx context.Context, res *quicconn.AcceptResult, route connpath.Info, attempt int) error {
				_ = attempt
				return st.runAttempt(ctx, res, route.Tag())
			},
		},
	}
	if opts.LocalOnly {
		req.PathMode = client.PathLocal
	}
	if err := client.Receive(ctx, req); err != nil {
		return nil, err
	}
	text := st.text
	if text != "" && opts.OnText != nil {
		opts.OnText(text)
	}
	return st.result(), nil
}

func offerSize(offer Offer, path string) uint64 {
	for _, f := range offer.Files {
		if f.Path == path {
			return f.Size
		}
	}
	return 0
}

type receiveState struct {
	opts         ReceiveOptions
	acceptedOnce bool
	offer        Offer
	filesByPath  map[string]FileInfo
	fileOrder    []string
	progMu       sync.Mutex
	perFile      map[uint32]uint64
	overall      uint64
	overallTotal uint64
	pathByIndex  map[uint32]string
	sizeByIndex  map[uint32]uint64
	peerName     string
	routeName    string
	verified     int
	text         string
}

func newReceiveState(opts ReceiveOptions) *receiveState {
	return &receiveState{
		opts:        opts,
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

func (st *receiveState) result() *ReceiveResult {
	st.progMu.Lock()
	defer st.progMu.Unlock()
	total := st.overall
	if total == 0 {
		total = st.overallTotal
	}
	return &ReceiveResult{
		Files:         st.snapshotFiles(),
		Text:          st.text,
		Peer:          st.peerName,
		Route:         st.routeName,
		TotalBytes:    total,
		VerifiedFiles: st.verified,
	}
}

type textCapture struct {
	w       io.Writer
	capture bool
	buf     bytes.Buffer
}

func (c *textCapture) Write(p []byte) (int, error) {
	if c.capture {
		_, _ = c.buf.Write(p)
	}
	return c.w.Write(p)
}

func (st *receiveState) runAttempt(ctx context.Context, res *quicconn.AcceptResult, route string) error {
	opts := st.opts
	st.progMu.Lock()
	st.routeName = route
	st.offer = Offer{}
	st.progMu.Unlock()

	var capture *textCapture
	sink := opts.Sink
	if sink != nil {
		capture = &textCapture{w: sink}
		sink = capture
	}
	accept := func(hello wire.SenderHello, summary transfer.ClassifySummary) bool {
		offer := offerFrom(hello, summary, route)
		st.progMu.Lock()
		st.offer = offer
		st.peerName = cleanDisplay(hello.Hostname, 128)
		st.routeName = route
		if hello.Mode == wire.ModeFiles {
			st.overallTotal = summary.OfferedBytes
			for _, f := range summary.Files {
				st.sizeByIndex[f.Index] = f.Size
				st.pathByIndex[f.Index] = cleanDisplay(f.RelativePath, 180)
			}
		}
		st.progMu.Unlock()
		if capture != nil && hello.Mode == wire.ModeStream && hello.IsText {
			capture.capture = true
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
	conflict := transfer.ConflictRename
	if opts.Overwrite {
		conflict = transfer.ConflictReplace
	}
	recvOpts := transfer.RecvOptions{
		Hostname:      deviceName(opts.DeviceName),
		OS:            runtime.GOOS,
		ClientVersion: version.Version,
		TargetDir:     opts.TargetDir,
		Sink:          sink,
		Conflict:      conflict,
		Overwrite:     opts.Overwrite,
		Password:      opts.Password,
		PromptPass:    opts.PromptPassword,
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
	connCtx, stop := context.WithCancel(ctx)
	defer stop()
	if res.Conn != nil {
		defer context.AfterFunc(res.Conn.Context(), stop)()
	}
	err := transfer.Recv(connCtx, &res.Streams, recvOpts)
	if err != nil {
		if quicconn.IsCancelClose(err) {
			return fserrors.ErrPeerCancelled
		}
		if ctx.Err() == nil && connCtx.Err() != nil && !terminalRecvError(err) {
			if res.PeerCancelled(peerCancelGrace) {
				return fserrors.ErrPeerCancelled
			}
			cause := context.Cause(connCtx)
			if cause == nil {
				cause = err
			}
			return fmt.Errorf("%w: connection lost: %v", fserrors.ErrConnectFailed, cause)
		}
		return err
	}
	if st.offer.Text && capture != nil {
		st.text = capture.buf.String()
	}
	return nil
}

func terminalRecvError(err error) bool {
	for _, terminal := range []error{
		fserrors.ErrReceiverDeclined,
		fserrors.ErrWrongPassword,
		fserrors.ErrPasswordRequired,
		fserrors.ErrHashMismatch,
		fserrors.ErrProtocolError,
		fserrors.ErrPathTraversal,
		fserrors.ErrWriteFailed,
		fserrors.ErrDiskFull,
		fserrors.ErrReadFailed,
		fserrors.ErrPeerAuthFailed,
		fserrors.ErrIncompatibleVersion,
		fserrors.ErrTargetExists,
		fserrors.ErrTooManyPairingFailures,
	} {
		if errors.Is(err, terminal) {
			return true
		}
	}
	return false
}

func offerFrom(hello wire.SenderHello, summary transfer.ClassifySummary, route string) Offer {
	offer := Offer{
		Peer:        cleanDisplay(hello.Hostname, 128),
		DisplayName: cleanDisplay(hello.DisplayName, 128),
		Route:       route,
		HasPassword: hello.HasPassword,
	}
	if hello.Mode == wire.ModeStream {
		if hello.IsText {
			offer.Text = true
		} else {
			offer.Files = []OfferFile{{
				Path:   cleanDisplay(transfer.StreamFileName(hello.DisplayName), 180),
				Status: "new",
			}}
		}
		return offer
	}
	offer.TotalBytes = summary.OfferedBytes
	offer.Files = make([]OfferFile, 0, len(summary.Files))
	for _, f := range summary.Files {
		offer.Files = append(offer.Files, OfferFile{
			Path:   cleanDisplay(f.RelativePath, 180),
			Size:   f.Size,
			Status: f.Status,
		})
	}
	return offer
}

// Package fsend exposes fsend's end-to-end encrypted transfer engine to
// embedders such as Go/mobile/desktop applications. Callers use Send with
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
	"unicode"

	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/config"
	"github.com/polius/fsend/internal/connpath"
	"github.com/polius/fsend/internal/conv"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/iceconn"
	"github.com/polius/fsend/internal/quicconn"
	"github.com/polius/fsend/internal/resume"
	"github.com/polius/fsend/internal/retry"
	"github.com/polius/fsend/internal/server"
	"github.com/polius/fsend/internal/session"
	"github.com/polius/fsend/internal/signaling"
	"github.com/polius/fsend/internal/transfer"
	"github.com/polius/fsend/internal/version"
	"github.com/polius/fsend/internal/wire"
)

const (
	joinRetryBudget     = 6 * time.Second
	resumeJoinBudget    = 90 * time.Second
	acceptTimeout       = 60 * time.Second
	sessionTimeout      = 3 * time.Second
	peerCancelGrace     = 250 * time.Millisecond
	reconnectWait       = 10 * time.Second
	defaultPairTTL      = time.Hour
	maxTransferAttempts = 4
)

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

// SendOptions configures Send and SendText.
type SendOptions struct {
	// Paths names the local files or directories to transfer in file mode.
	Paths []string
	// Stream provides raw bytes for stream or text mode when Paths is empty.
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
	// OnCode fires once the share code is ready to display to the user.
	OnCode func(shareCode string)
	// OnPeer fires when a receiver pairs and answers the protocol greeting.
	OnPeer func(peer string, route string, accepted bool)
	// OnProgress fires as payload bytes are transmitted.
	OnProgress func(Progress)
}

// SendResult reports the outcome of a completed Send transfer.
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
	// Code is the sender's share code (for example "abc-defg-jkm").
	Code string
	// TargetDir is the directory where received files are written when Sink is nil.
	TargetDir string
	// Sink streams received bytes directly (raw bytes for one file/stream, tar for multiple).
	Sink io.Writer
	// Password supplies the sender's secondary transfer passphrase, if any.
	Password string
	// PromptPassword requests a passphrase when Password is empty or rejected.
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
	// Accept inspects the incoming offer and returns true to proceed; nil auto-accepts.
	Accept func(offer Offer) bool
	// OnProgress fires as payload bytes are written.
	OnProgress func(Progress)
	// OnText receives the decoded text payload for text transfers.
	OnText func(string)
}

// ReceiveResult reports the outcome of a completed Receive transfer.
type ReceiveResult struct {
	Files         []FileInfo
	Text          string
	Peer          string
	Route         string
	TotalBytes    uint64
	VerifiedFiles int
}

// GenerateCode returns a fresh fsend share code.
func GenerateCode() (string, error) { return code.Generate() }

// ValidateCode checks whether codeStr has valid fsend syntax and check digits.
func ValidateCode(codeStr string) error {
	return code.Validate(strings.ToLower(strings.TrimSpace(codeStr)))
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

// wrapTestPacketConn is a test-only fault-injection hook; nil in production.
var wrapTestPacketConn func(net.PacketConn) net.PacketConn

// disableLAN is a test-only hook to force server-path tests deterministic.
var disableLAN bool

func wrapPC(pc net.PacketConn) net.PacketConn {
	if pc != nil && wrapTestPacketConn != nil {
		return wrapTestPacketConn(pc)
	}
	return pc
}

// cleanDisplay strips control characters and caps the length of a
// peer-provided display string before exposing it to the host app.
func cleanDisplay(s string, limit int) string {
	var b strings.Builder
	n := 0
	for _, r := range strings.TrimSpace(s) {
		if n >= limit {
			b.WriteRune('…')
			break
		}
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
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

// sendTransfer owns the progress accounting and transfer.Send call shared by
// the server and LAN sender paths.
type sendTransfer struct {
	opts          SendOptions
	mode          wire.TransferMode
	sources       []transfer.Source
	streamFactory func() io.Reader
	isText        bool
	displayName   string
	totalBytes    uint64
	pathByIndex   map[uint32]string
	sizeByIndex   map[uint32]uint64

	mu      sync.Mutex
	perFile map[uint32]uint64
	overall uint64
}

func newSendTransfer(opts SendOptions, mode wire.TransferMode, sources []transfer.Source, streamFactory func() io.Reader, isText bool, displayName string, totalBytes uint64) *sendTransfer {
	t := &sendTransfer{
		opts:          opts,
		mode:          mode,
		sources:       sources,
		streamFactory: streamFactory,
		isText:        isText,
		displayName:   displayName,
		totalBytes:    totalBytes,
		pathByIndex:   make(map[uint32]string, len(sources)),
		sizeByIndex:   make(map[uint32]uint64, len(sources)),
		perFile:       make(map[uint32]uint64),
	}
	for _, src := range sources {
		t.pathByIndex[src.Entry.Index] = src.Entry.RelativePath
		if src.Entry.Type == wire.EntryFile {
			t.sizeByIndex[src.Entry.Index] = src.Entry.Size
		}
	}
	return t
}

func (t *sendTransfer) progress(index uint32, n uint64) {
	if t.opts.OnProgress == nil {
		return
	}
	t.mu.Lock()
	prev := t.perFile[index]
	t.perFile[index] = n
	if n >= prev {
		t.overall += n - prev
	} else {
		t.overall -= prev - n
	}
	p := Progress{
		Path:               t.pathByIndex[index],
		Transferred:        n,
		Total:              t.sizeByIndex[index],
		OverallTransferred: t.overall,
		OverallTotal:       t.totalBytes,
	}
	t.mu.Unlock()
	t.opts.OnProgress(p)
}

func (t *sendTransfer) run(ctx context.Context, res *quicconn.AcceptResult, route string, budget *session.Budget) (peer string, verified int, err error) {
	var stream io.Reader
	if t.streamFactory != nil {
		stream = t.streamFactory()
	}
	connCtx := ctx
	if res.Conn != nil {
		connCtx = res.Conn.Context()
	}
	err = transfer.Send(ctx, &res.Streams, transfer.SendOptions{
		Conn:          connCtx,
		Hostname:      deviceName(t.opts.DeviceName),
		OS:            runtime.GOOS,
		ClientVersion: version.Version,
		Mode:          t.mode,
		Sources:       t.sources,
		Stream:        stream,
		IsText:        t.isText,
		DisplayName:   t.displayName,
		Password:      t.opts.Password,
		ProgressFn:    t.progress,
		OnPeer: func(hostname string, accepted bool) {
			peer = cleanDisplay(hostname, 128)
			if t.opts.OnPeer != nil {
				t.opts.OnPeer(peer, route, accepted)
			}
		},
		OnVerified: func(n int) {
			verified = n
		},
		OnPasswordFail: budget.FailPassword,
	})
	if err != nil && quicconn.IsCancelClose(err) {
		return peer, verified, fserrors.ErrPeerCancelled
	}
	return peer, verified, err
}

// Send executes a headless sender session. Provide Paths (files/folders) or a
// raw Stream. Stream/text transfers are one-shot; Paths transfers retry and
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
		displayName := cleanDisplay(opts.DisplayName, 128)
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
		displayName := cleanDisplay(opts.DisplayName, 128)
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

type serverSenderPair struct {
	res      *quicconn.AcceptResult
	route    string
	sig      *signaling.Client
	created  *signaling.CreateResult
	teardown func()
	finished bool
}

func (p *serverSenderPair) finish(consumed bool) {
	if p.finished {
		return
	}
	p.finished = true
	if p.res != nil {
		p.res.Close()
	}
	if p.teardown != nil {
		p.teardown()
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), sessionTimeout)
	defer cancel()
	if consumed {
		_ = p.sig.Consume(cleanupCtx, p.created.SessionID, p.created.RoleToken)
	} else {
		_ = p.sig.Delete(cleanupCtx, p.created.SessionID, p.created.RoleToken)
	}
}

func deleteServerSession(sig *signaling.Client, created *signaling.CreateResult) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), sessionTimeout)
	defer cancel()
	_ = sig.Delete(cleanupCtx, created.SessionID, created.RoleToken)
}

// pairServer creates/waits for the pairing server session, establishes the
// ICE-or-relay data path and accepts the authenticated QUIC connection.
func pairServer(ctx, waitCtx context.Context, sig *signaling.Client, currentKey resume.Key, budget *session.Budget, retryConflict, initial bool) (*serverSenderPair, resume.Key, error) {
	created, err := session.CreateWithRetry(ctx, sig, currentKey.Rendezvous, session.CreateOptions{
		RetryConflict: retryConflict,
	})
	if err != nil {
		return nil, currentKey, err
	}
	waitResp, waitErr := session.WaitForReceiver(waitCtx, sig, created.Code, session.WaitOptions{})
	if waitErr != nil {
		deleteServerSession(sig, created)
		return nil, currentKey, waitErr
	}
	pc, pathInfo, err := senderPath(ctx, sig, created, waitResp)
	if err != nil {
		deleteServerSession(sig, created)
		return nil, currentKey, err
	}
	acceptCtx, cancelAccept := context.WithTimeout(ctx, acceptTimeout)
	_, res, teardown, err := session.AcceptSenderQUIC(acceptCtx, pc, currentKey.Secret, budget)
	cancelAccept()
	if err != nil {
		deleteServerSession(sig, created)
		return nil, currentKey, err
	}
	newKey := currentKey
	if initial {
		newKey = resume.FromBinding(res.Streams.Binding)
	}
	return &serverSenderPair{
		res:      res,
		route:    pathInfo.Tag(),
		sig:      sig,
		created:  created,
		teardown: teardown,
	}, newKey, nil
}

func finishServerSender(ctx context.Context, sig *signaling.Client, shareCode string, send *sendTransfer, budget *session.Budget, mode wire.TransferMode, first *serverSenderPair, currentKey resume.Key, totalFiles int, totalBytes uint64) (*SendResult, error) {
	attempts := maxTransferAttempts
	if mode == wire.ModeStream {
		attempts = 1
	}
	var lastErr error
	pair := first
	for attempt := 1; attempt <= attempts; attempt++ {
		peerName, verified, err := send.run(ctx, pair.res, pair.route, budget)
		if err == nil {
			pair.finish(true)
			return &SendResult{
				Code:          shareCode,
				Peer:          peerName,
				Route:         pair.route,
				TotalFiles:    totalFiles,
				TotalBytes:    totalBytes,
				VerifiedFiles: verified,
			}, nil
		}
		pair.finish(false)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		lastErr = err
		if !retry.IsTransient(err) || attempt == attempts {
			break
		}
		if err := sleepRetry(ctx, attempt); err != nil {
			return nil, err
		}
		waitCtx, cancelWait := context.WithTimeout(ctx, reconnectWait)
		next, _, perr := pairServer(ctx, waitCtx, sig, currentKey, budget, true, false)
		cancelWait()
		if perr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(perr, context.DeadlineExceeded) {
				return nil, fmt.Errorf("%w: receiver did not reconnect: %v", fserrors.ErrTransientFailure, lastErr)
			}
			return nil, perr
		}
		pair = next
	}
	if retry.IsTransient(lastErr) {
		return nil, fmt.Errorf("%w: %v", fserrors.ErrTransientFailure, lastErr)
	}
	return nil, lastErr
}

func sendEngine(ctx context.Context, opts SendOptions, mode wire.TransferMode, sources []transfer.Source, streamFactory func() io.Reader, isText bool, displayName string, totalBytes uint64, totalFiles int) (*SendResult, error) {
	shareCode, err := code.Generate()
	if err != nil {
		return nil, fmt.Errorf("generating code: %w", err)
	}
	if opts.OnCode != nil {
		opts.OnCode(shareCode)
	}
	send := newSendTransfer(opts, mode, sources, streamFactory, isText, displayName, totalBytes)
	budget := session.NewBudget(shareCode)
	pairCtx, cancelPair := context.WithTimeout(ctx, defaultPairTTL)
	defer cancelPair()

	if opts.LocalOnly {
		p, err := pairLAN(pairCtx, shareCode, budget)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		defer p.cleanup()
		peer, verified, err := send.run(ctx, p.res, p.route, budget)
		if err != nil {
			return nil, err
		}
		return &SendResult{
			Code:          shareCode,
			Peer:          peer,
			Route:         p.route,
			TotalFiles:    totalFiles,
			TotalBytes:    totalBytes,
			VerifiedFiles: verified,
		}, nil
	}

	sig := newSignalingClient(opts.Server, opts.ServerPassword)
	if disableLAN {
		p, _, err := pairServer(ctx, ctx, sig, resume.CodeKey(shareCode), budget, false, true)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		currentKey := resume.FromBinding(p.res.Streams.Binding)
		return finishServerSender(ctx, sig, shareCode, send, budget, mode, p, currentKey, totalFiles, totalBytes)
	}

	type pairOutcome struct {
		lan *lanSenderPair
		srv *serverSenderPair
		err error
	}
	outcomes := make(chan pairOutcome, 2)
	go func() {
		p, err := pairLAN(pairCtx, shareCode, budget)
		outcomes <- pairOutcome{lan: p, err: err}
	}()
	go func() {
		p, _, err := pairServer(pairCtx, pairCtx, sig, resume.CodeKey(shareCode), budget, false, true)
		outcomes <- pairOutcome{srv: p, err: err}
	}()

	var (
		winnerLAN *lanSenderPair
		winnerSRV *serverSenderPair
		lastErr   error
	)
	for i := 0; i < 2; i++ {
		out := <-outcomes
		if out.err == nil {
			if winnerLAN == nil && winnerSRV == nil {
				winnerLAN, winnerSRV = out.lan, out.srv
				cancelPair()
				continue
			}
			if out.lan != nil {
				out.lan.cleanup()
			} else if out.srv != nil {
				out.srv.finish(false)
			}
			continue
		}
		if !errors.Is(out.err, context.Canceled) {
			lastErr = out.err
		}
	}
	if winnerLAN == nil && winnerSRV == nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, fserrors.ErrSessionExpired
	}
	if winnerLAN != nil {
		defer winnerLAN.cleanup()
		peer, verified, err := send.run(ctx, winnerLAN.res, winnerLAN.route, budget)
		if err != nil {
			return nil, err
		}
		return &SendResult{
			Code:          shareCode,
			Peer:          peer,
			Route:         winnerLAN.route,
			TotalFiles:    totalFiles,
			TotalBytes:    totalBytes,
			VerifiedFiles: verified,
		}, nil
	}
	currentKey := resume.FromBinding(winnerSRV.res.Streams.Binding)
	return finishServerSender(ctx, sig, shareCode, send, budget, mode, winnerSRV, currentKey, totalFiles, totalBytes)
}

func sleepRetry(ctx context.Context, attempt int) error {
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

// iceOrRelay tries the native ICE direct path and falls back to the shared
// relay transport.
func iceOrRelay(ctx context.Context, sig *signaling.Client, sessionID, roleToken string, connOpts iceconn.Options, controlling, forwardingDisabled bool) (net.PacketConn, connpath.Info, error) {
	pc, pathInfo, err := session.ICE(ctx, sig, sessionID, roleToken, session.ICEOptions{
		Connection:  connOpts,
		Controlling: controlling,
	})
	if err == nil {
		return wrapPC(pc), pathInfo, nil
	}
	if ctx.Err() != nil {
		return nil, connpath.Info{}, ctx.Err()
	}
	if forwardingDisabled {
		return nil, connpath.Info{}, fmt.Errorf("%w: direct connection failed and this server has relay forwarding disabled", fserrors.ErrConnectFailed)
	}
	rc, relayPath, rerr := session.AllocateAndDialRelay(ctx, sig, sessionID, roleToken, session.DefaultRelayOptions())
	if rerr == nil {
		rc = wrapPC(rc)
	}
	return rc, relayPath, rerr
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

// textCapture forwards writes to the real sink and optionally records text.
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

func (st *receiveState) runAttempt(ctx context.Context, res *quicconn.AcceptResult, route string) ([]FileInfo, string, error) {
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
		offer := decorateOffer(offerFrom(hello, summary), hello, summary, route)
		st.progMu.Lock()
		st.offer = offer
		st.peerName = cleanDisplay(hello.Hostname, 128)
		st.routeName = route
		if hello.Mode == wire.ModeFiles {
			st.overallTotal = summary.OfferedBytes
			for _, e := range offer.Entries {
				st.sizeByIndex[e.Index] = e.Size
				st.pathByIndex[e.Index] = e.Path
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
			return nil, "", fserrors.ErrPeerCancelled
		}
		if ctx.Err() == nil && connCtx.Err() != nil && !terminalRecvError(err) {
			if res.PeerCancelled(peerCancelGrace) {
				return nil, "", fserrors.ErrPeerCancelled
			}
			cause := context.Cause(connCtx)
			if cause == nil {
				cause = err
			}
			err = fmt.Errorf("%w: connection lost: %v", fserrors.ErrConnectFailed, cause)
		}
		return nil, "", err
	}
	text := ""
	if st.offer.Text && capture != nil {
		text = capture.buf.String()
	}
	if st.offer.Text && st.opts.OnText != nil && text != "" {
		st.opts.OnText(text)
	}
	return st.snapshotFiles(), text, nil
}

// terminalRecvError reports protocol/user failures that must not be
// reclassified as connection loss just because the peer closed right after.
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

// Receive joins a sender and receives files or text. Calls with TargetDir
// write files to disk; Sink streams raw bytes or a tar archive instead.
// File transfers retry and resume automatically.
func Receive(ctx context.Context, opts ReceiveOptions) (*ReceiveResult, error) {
	codeStr := strings.ToLower(strings.TrimSpace(opts.Code))
	if err := code.Validate(codeStr); err != nil {
		return nil, fserrors.ErrInvalidCodeFormat
	}
	hasTarget := strings.TrimSpace(opts.TargetDir) != ""
	if !hasTarget && opts.Sink == nil {
		return nil, fmt.Errorf("%w: TargetDir or Sink is required", fserrors.ErrUsage)
	}
	if hasTarget {
		if err := os.MkdirAll(opts.TargetDir, 0o755); err != nil {
			return nil, err
		}
	}
	st := newReceiveState(opts)

	if opts.LocalOnly || !disableLAN {
		if res, route, cleanup, ok := tryLANReceiver(ctx, codeStr); ok {
			defer cleanup()
			defer res.Close()
			files, text, err := st.runAttempt(ctx, res, route)
			if err != nil {
				return nil, err
			}
			return st.result(files, text), nil
		}
		if opts.LocalOnly {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("%w: sender not found on local network", fserrors.ErrCodeNotFound)
		}
	}

	sig := newSignalingClient(opts.Server, opts.ServerPassword)
	currentKey := resume.CodeKey(codeStr)
	resumed := false
	firstPaired := false
	for attempt := 1; attempt <= maxTransferAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		joinOpts := session.JoinOptions{Budget: joinRetryBudget}
		if resumed {
			joinOpts.Budget, joinOpts.RetryClaimed = resumeJoinBudget, true
		}
		joined, err := session.JoinWithRetry(ctx, sig, currentKey.Rendezvous, joinOpts)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		var attemptFiles []FileInfo
		var attemptText string
		attemptErr := func() error {
			pc, pathInfo, err := receiverPath(ctx, sig, joined)
			if err != nil {
				return err
			}
			tr := quicconn.NewTransport(pc)
			defer func() {
				_ = pc.Close()
				_ = tr.Close()
			}()
			res, err := session.DialQUICReceiver(ctx, tr, currentKey.Secret)
			if err != nil {
				return err
			}
			defer res.Close()
			if !resumed {
				currentKey = resume.FromBinding(res.Streams.Binding)
				resumed = true
				firstPaired = true
			}
			files, text, err := st.runAttempt(ctx, res, pathInfo.Tag())
			if err != nil {
				return err
			}
			attemptFiles, attemptText = files, text
			return nil
		}()

		if attemptErr == nil {
			return st.result(attemptFiles, attemptText), nil
		}

		cleanupCtx, cancel := context.WithTimeout(context.Background(), sessionTimeout)
		_ = sig.Delete(cleanupCtx, joined.SessionID, joined.RoleToken)
		cancel()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !firstPaired && !resumed {
			return nil, attemptErr
		}
		if retry.IsTransient(attemptErr) && attempt < maxTransferAttempts {
			if err := sleepRetry(ctx, attempt); err != nil {
				return nil, err
			}
			continue
		}
		if retry.IsTransient(attemptErr) {
			return nil, fmt.Errorf("%w: %v", fserrors.ErrTransientFailure, attemptErr)
		}
		return nil, attemptErr
	}
	return nil, fserrors.ErrTransientFailure
}

func senderPath(ctx context.Context, sig *signaling.Client, created *signaling.CreateResult, waitResp *server.WaitResponse) (net.PacketConn, connpath.Info, error) {
	stun := session.ValidatedSTUNAddr(created.RelayAddr, sig.ServerHost())
	return iceOrRelay(ctx, sig, created.SessionID, created.RoleToken, iceconn.Options{
		LocalUfrag:  created.IceCredentials.Ufrag,
		LocalPwd:    created.IceCredentials.Pwd,
		RemoteUfrag: waitResp.PeerIceCredentials.Ufrag,
		RemotePwd:   waitResp.PeerIceCredentials.Pwd,
		STUNAddr:    stun,
	}, true, created.RelayForwardingDisabled)
}

func receiverPath(ctx context.Context, sig *signaling.Client, joined *server.JoinSessionResponse) (net.PacketConn, connpath.Info, error) {
	stun := session.ValidatedSTUNAddr(joined.RelayAddr, sig.ServerHost())
	return iceOrRelay(ctx, sig, joined.SessionID, joined.RoleToken, iceconn.Options{
		LocalUfrag:  joined.YourIceCredentials.Ufrag,
		LocalPwd:    joined.YourIceCredentials.Pwd,
		RemoteUfrag: joined.PeerIceCredentials.Ufrag,
		RemotePwd:   joined.PeerIceCredentials.Pwd,
		STUNAddr:    stun,
	}, false, joined.RelayForwardingDisabled)
}

func offerFrom(hello wire.SenderHello, summary transfer.ClassifySummary) Offer {
	if hello.Mode == wire.ModeStream {
		if hello.IsText {
			return Offer{Text: true}
		}
		return Offer{
			Entries: []OfferEntry{{
				Path: cleanDisplay(transfer.StreamFileName(hello.DisplayName), 180),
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
			Path:  cleanDisplay(f.RelativePath, 180),
			Kind:  "file",
			Size:  f.Size,
		})
	}
	return offer
}

func decorateOffer(offer Offer, hello wire.SenderHello, summary transfer.ClassifySummary, route string) Offer {
	offer.Peer = cleanDisplay(hello.Hostname, 128)
	offer.DisplayName = cleanDisplay(hello.DisplayName, 128)
	offer.Route = route
	offer.HasPassword = hello.HasPassword
	offer.FileCount = len(summary.Files)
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

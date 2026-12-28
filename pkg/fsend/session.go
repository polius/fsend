// Package fsend provides an embeddable, headless client API for end-to-end
// encrypted fsend file and stream transfers.
//
// Mobile (gomobile / Cgo JNI), desktop GUI, and custom Go applications can
// drive complete post-quantum PAKE (CPaceOQUAKE) + QUIC (SecP384r1MLKEM1024)
// transfers over LAN mDNS or a pairing/relay server using Send and Receive
// without invoking the CLI entrypoint.
package fsend

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/quic-go/quic-go"

	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/config"
	"github.com/polius/fsend/internal/connpath"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/iceconn"
	"github.com/polius/fsend/internal/landisc"
	"github.com/polius/fsend/internal/quicconn"
	"github.com/polius/fsend/internal/relay"
	"github.com/polius/fsend/internal/retry"
	"github.com/polius/fsend/internal/server"
	"github.com/polius/fsend/internal/signaling"
	"github.com/polius/fsend/internal/transfer"
	"github.com/polius/fsend/internal/version"
	"github.com/polius/fsend/internal/wire"
)

// DefaultServer is the public pairing server used when Server is empty.
const DefaultServer = config.DefaultServer

const (
	defaultPairTTL       = time.Hour
	defaultJoinBudget    = 6 * time.Second
	defaultLANWindow     = 1200 * time.Millisecond
	defaultICEBudget     = 5 * time.Second
	defaultRelayUDPWait  = 2 * time.Second
	defaultRelayTCPWait  = 15 * time.Second
	defaultAcceptTimeout = 25 * time.Second
	defaultDeleteTimeout = 3 * time.Second
	maxAuthFailures      = 3
	pathChoicePrefix     = "fsend-path "
	pathChoiceICE        = pathChoicePrefix + "ice"
	pathChoiceRelay      = pathChoicePrefix + "relay"
)

// OfferFile describes one incoming file presented to ReceiveOptions.Accept.
type OfferFile struct {
	Path   string
	Size   uint64
	Status string
}

// Offer summarizes an incoming transfer before payload data moves.
type Offer struct {
	Peer        string
	DisplayName string
	Route       string
	IsText      bool
	HasPassword bool
	FileCount   int
	TotalBytes  uint64
	Files       []OfferFile
}

// SendOptions configures a headless Send transfer.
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
	OnProgress func(bytesSent, totalBytes uint64)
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

// ReceiveOptions configures a headless Receive transfer.
type ReceiveOptions struct {
	// Code is the sender's share code (for example "abc-defg-jkm").
	Code string
	// TargetDir is the directory where received files are written when Sink is nil.
	TargetDir string
	// Sink streams received bytes directly (raw bytes for one file/stream, tar for multiple).
	Sink io.Writer
	// Password supplies the sender's secondary transfer passphrase, if any.
	Password string
	// PromptPassword requests a passphrase interactively when Password is empty.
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
	OnProgress func(bytesReceived, totalBytes uint64)
}

// ReceiveResult reports the outcome of a completed Receive transfer.
type ReceiveResult struct {
	Peer          string
	Route         string
	Files         []string
	TotalBytes    uint64
	VerifiedFiles int
}

// GenerateCode mints a cryptographically random fsend share code.
func GenerateCode() (string, error) {
	return code.Generate()
}

// ValidateCode checks whether shareCode has valid fsend syntax and check digits.
func ValidateCode(shareCode string) error {
	return code.Validate(strings.ToLower(strings.TrimSpace(shareCode)))
}

func serverBaseURL(addr string) string {
	s := strings.TrimSpace(addr)
	if s == "" {
		s = DefaultServer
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

func resolveDeviceName(name string) string {
	if s := cleanDisplay(name, 128); s != "" {
		return s
	}
	h, err := os.Hostname()
	if err == nil && h != "" {
		return h
	}
	return "fsend-client"
}

type pairedSender struct {
	ln      *quicconn.Listener
	first   *quicconn.AcceptResult
	route   string
	cleanup func()
}

// Send executes a complete sender session until payload delivery finishes or ctx is cancelled.
func Send(ctx context.Context, opts SendOptions) (*SendResult, error) {
	var (
		mode        wire.TransferMode
		sources     []transfer.Source
		totalFiles  int
		totalBytes  uint64
		displayName = cleanDisplay(opts.DisplayName, 128)
	)

	switch {
	case len(opts.Paths) > 0:
		mode = wire.ModeFiles
		walked, err := transfer.Walk(opts.Paths, nil, transfer.LinkPreserve)
		if err != nil {
			return nil, err
		}
		sources = walked
		var firstBase string
		for _, src := range sources {
			if src.Entry.Type != wire.EntryDir {
				totalFiles++
				totalBytes += src.Entry.Size
				if firstBase == "" {
					firstBase = filepath.Base(src.Entry.RelativePath)
				}
			}
		}
		if displayName == "" {
			if totalFiles == 1 {
				displayName = firstBase
			} else {
				displayName = fmt.Sprintf("%d files", totalFiles)
			}
		}
	case opts.Stream != nil:
		mode = wire.ModeStream
		if displayName == "" {
			if opts.IsText {
				displayName = "text"
			} else {
				displayName = "stream"
			}
		}
	default:
		return nil, fmt.Errorf("%w: provide Paths or Stream", fserrors.ErrUsage)
	}

	shareCode, err := code.Generate()
	if err != nil {
		return nil, err
	}
	if opts.OnCode != nil {
		opts.OnCode(shareCode)
	}

	pairCtx, cancelPair := context.WithTimeout(ctx, defaultPairTTL)
	defer cancelPair()

	var strikesMu sync.Mutex
	strikes := 0
	chargeStrike := func() bool {
		strikesMu.Lock()
		defer strikesMu.Unlock()
		strikes++
		return strikes >= maxAuthFailures
	}

	type pairOutcome struct {
		paired *pairedSender
		err    error
	}

	outcomes := make(chan pairOutcome, 2)
	expected := 1
	go func() {
		p, perr := pairSenderLAN(pairCtx, shareCode, chargeStrike)
		outcomes <- pairOutcome{paired: p, err: perr}
	}()
	if !opts.LocalOnly {
		expected++
		go func() {
			p, perr := pairSenderServer(pairCtx, shareCode, opts.Server, opts.ServerPassword, chargeStrike)
			outcomes <- pairOutcome{paired: p, err: perr}
		}()
	}

	var winner *pairedSender
	var lastErr error
	for range expected {
		out := <-outcomes
		if out.err == nil && winner == nil {
			winner = out.paired
			cancelPair()
			continue
		}
		if out.paired != nil {
			out.paired.cleanup()
		}
		if out.err != nil && !errors.Is(out.err, context.Canceled) {
			lastErr = out.err
		}
	}
	if winner == nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, fserrors.ErrSessionExpired
	}
	defer winner.cleanup()
	defer winner.first.Close()

	var progMu sync.Mutex
	perFile := make(map[uint32]uint64)
	peerName := ""
	verified := 0

	var connCtx context.Context
	if winner.first.Conn != nil {
		connCtx = winner.first.Conn.Context()
	}

	err = transfer.Send(ctx, &winner.first.Streams, transfer.SendOptions{
		Conn:          connCtx,
		Hostname:      resolveDeviceName(opts.DeviceName),
		OS:            runtime.GOOS,
		ClientVersion: version.Version,
		Mode:          mode,
		Sources:       sources,
		Stream:        opts.Stream,
		IsText:        opts.IsText,
		DisplayName:   displayName,
		Password:      opts.Password,
		ProgressFn: func(idx uint32, sent uint64) {
			if opts.OnProgress == nil {
				return
			}
			progMu.Lock()
			perFile[idx] = sent
			var sum uint64
			for _, v := range perFile {
				sum += v
			}
			progMu.Unlock()
			opts.OnProgress(sum, totalBytes)
		},
		OnPeer: func(host string, accepted bool) {
			peerName = cleanDisplay(host, 128)
			if opts.OnPeer != nil {
				opts.OnPeer(peerName, winner.route, accepted)
			}
		},
		OnPasswordFail: chargeStrike,
		OnVerified: func(n int) {
			verified = n
		},
	})
	if err != nil {
		return nil, err
	}

	return &SendResult{
		Code:          shareCode,
		Peer:          peerName,
		Route:         winner.route,
		TotalFiles:    totalFiles,
		TotalBytes:    totalBytes,
		VerifiedFiles: verified,
	}, nil
}

func acceptAuthenticated(ctx context.Context, ln *quicconn.Listener, chargeStrike func() bool) (*quicconn.AcceptResult, error) {
	for {
		res, err := ln.Accept(ctx)
		if err == nil {
			return res, nil
		}
		if errors.Is(err, quicconn.ErrHandshakeFailed) {
			if errors.Is(err, fserrors.ErrPeerAuthFailed) && !errors.Is(err, quicconn.ErrMalformedPake) {
				if chargeStrike() {
					return nil, fserrors.ErrTooManyPairingFailures
				}
			}
			continue
		}
		return nil, err
	}
}

func pairSenderLAN(ctx context.Context, shareCode string, chargeStrike func() bool) (*pairedSender, error) {
	epoch := code.Epoch(time.Now())
	port := landisc.PortForCode(shareCode, epoch)
	ln, err := quicconn.ListenAddr(":"+strconv.Itoa(port), shareCode, quicconn.WithPeerFilter(landisc.LocalPeer))
	if err != nil {
		return nil, err
	}
	ann, err := landisc.Announce(shareCode, epoch, nil)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	res, err := acceptAuthenticated(ctx, ln, chargeStrike)
	landisc.StopAnnounce(ann)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	return &pairedSender{
		ln:    ln,
		first: res,
		route: connpath.FromLAN().Chip(),
		cleanup: func() {
			_ = ln.Close()
		},
	}, nil
}

func pairSenderServer(ctx context.Context, shareCode, serverAddr, serverPw string, chargeStrike func() bool) (*pairedSender, error) {
	sig := signaling.New(serverBaseURL(serverAddr), version.Version).WithPassword(strings.TrimRight(serverPw, "\r\n"))
	created, err := sig.Create(ctx, shareCode)
	if err != nil {
		return nil, err
	}
	consumed := false
	endSession := func() {
		dctx, cancel := context.WithTimeout(context.Background(), defaultDeleteTimeout)
		defer cancel()
		if consumed {
			_ = sig.Consume(dctx, created.SessionID, created.RoleToken)
			return
		}
		_ = sig.Delete(dctx, created.SessionID, created.RoleToken)
	}

	var waitResp *server.WaitResponse
	for waitResp == nil {
		resp, werr := sig.Wait(ctx, shareCode)
		if werr != nil {
			endSession()
			return nil, werr
		}
		waitResp = resp
	}

	pc, route, err := establishPath(ctx, sig, created.SessionID, created.RoleToken, created.RelayAddr, created.RelayForwardingDisabled, iceconn.Options{
		LocalUfrag:  created.IceCredentials.Ufrag,
		LocalPwd:    created.IceCredentials.Pwd,
		RemoteUfrag: waitResp.PeerIceCredentials.Ufrag,
		RemotePwd:   waitResp.PeerIceCredentials.Pwd,
		STUNAddr:    created.RelayAddr,
	}, true)
	if err != nil {
		endSession()
		return nil, err
	}

	tlsCfg, err := quicconn.SenderTLSConfig()
	if err != nil {
		_ = pc.Close()
		endSession()
		return nil, err
	}
	tr := quicconn.NewTransport(pc)
	qln, err := tr.Listen(tlsCfg, quicconn.QuicConfig())
	if err != nil {
		_ = tr.Close()
		_ = pc.Close()
		endSession()
		return nil, err
	}
	ln := quicconn.NewListener(qln, shareCode)

	actx, cancelAccept := context.WithTimeout(ctx, defaultAcceptTimeout)
	res, err := acceptAuthenticated(actx, ln, chargeStrike)
	cancelAccept()
	if err != nil {
		_ = ln.Close()
		_ = tr.Close()
		_ = pc.Close()
		endSession()
		return nil, err
	}
	consumed = true
	return &pairedSender{
		ln:    ln,
		first: res,
		route: route,
		cleanup: func() {
			_ = ln.Close()
			_ = tr.Close()
			_ = pc.Close()
			endSession()
		},
	}, nil
}

func establishPath(
	ctx context.Context,
	sig *signaling.Client,
	sessionID, roleToken, relayAddr string,
	forwardingDisabled bool,
	iceOpts iceconn.Options,
	controlling bool,
) (net.PacketConn, string, error) {
	if pc, route, err := tryICE(ctx, sig, sessionID, roleToken, iceOpts, controlling); err == nil {
		return pc, route, nil
	}
	if forwardingDisabled {
		return nil, "", fmt.Errorf("%w: direct path failed and relay forwarding is disabled", fserrors.ErrConnectFailed)
	}
	_ = relayAddr
	return dialSessionRelay(ctx, sig, sessionID, roleToken)
}

func tryICE(
	parent context.Context,
	sig *signaling.Client,
	sessionID, roleToken string,
	opts iceconn.Options,
	controlling bool,
) (net.PacketConn, string, error) {
	budget := defaultICEBudget
	if !controlling {
		budget += 3 * time.Second
	}
	ctx, cancel := context.WithTimeout(parent, budget)
	defer cancel()

	agent, err := iceconn.New(opts)
	if err != nil {
		if controlling {
			_ = sig.PushCandidates(parent, sessionID, roleToken, []string{pathChoiceRelay})
		}
		return nil, "", err
	}

	pumpCtx, pumpCancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	decision := make(chan string, 1)

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-pumpCtx.Done():
				return
			case cand, ok := <-agent.LocalCandidates():
				if !ok {
					return
				}
				_ = sig.PushCandidates(pumpCtx, sessionID, roleToken, []string{cand})
			}
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		since := 0
		t := time.NewTicker(200 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-pumpCtx.Done():
				return
			case <-t.C:
			}
			resp, perr := sig.PullCandidates(pumpCtx, sessionID, roleToken, since)
			if perr != nil || resp == nil {
				continue
			}
			for _, c := range resp.Candidates {
				if strings.HasPrefix(c, pathChoicePrefix) {
					select {
					case decision <- c:
					default:
					}
					continue
				}
				_ = agent.AddRemoteCandidate(c)
			}
			since = resp.NextSince
		}
	}()

	var conn net.PacketConn
	var dialErr error
	if controlling {
		conn, dialErr = agent.Dial(ctx)
		choice := pathChoiceICE
		if dialErr != nil {
			choice = pathChoiceRelay
		}
		pctx, pcancel := context.WithTimeout(parent, 2*time.Second)
		_ = sig.PushCandidates(pctx, sessionID, roleToken, []string{choice})
		pcancel()
	} else {
		type acceptRes struct {
			c   net.PacketConn
			err error
		}
		ach := make(chan acceptRes, 1)
		go func() {
			c, aerr := agent.Accept(ctx)
			ach <- acceptRes{c: c, err: aerr}
		}()
		select {
		case dec := <-decision:
			if dec == pathChoiceRelay {
				pumpCancel()
				r := <-ach
				if r.c != nil {
					_ = r.c.Close()
				}
				wg.Wait()
				_ = agent.Close()
				return nil, "", errors.New("sender selected relay")
			}
			r := <-ach
			conn, dialErr = r.c, r.err
		case r := <-ach:
			conn, dialErr = r.c, r.err
		}
	}

	pumpCancel()
	wg.Wait()
	if dialErr != nil {
		_ = agent.Close()
		return nil, "", dialErr
	}
	localCT, remoteCT, ok := agent.SelectedPair()
	if !ok {
		_ = conn.Close()
		_ = agent.Close()
		return nil, "", errors.New("ice: no selected candidate pair")
	}
	return &ownedICEConn{PacketConn: conn, agent: agent}, connpath.FromICE(localCT, remoteCT).Chip(), nil
}

type ownedICEConn struct {
	net.PacketConn
	agent *iceconn.Agent
}

func (o *ownedICEConn) Close() error {
	err := o.PacketConn.Close()
	if aerr := o.agent.Close(); err == nil {
		err = aerr
	}
	return err
}

func dialSessionRelay(ctx context.Context, sig *signaling.Client, sessionID, roleToken string) (net.PacketConn, string, error) {
	alloc, err := sig.AllocateRelay(ctx, sessionID, roleToken)
	if err != nil {
		return nil, "", err
	}
	if alloc.BudgetExhausted {
		return nil, "", fserrors.ErrRelayBudgetExhausted
	}
	if alloc.ForwardingDisabled {
		return nil, "", fmt.Errorf("%w: relay forwarding disabled", fserrors.ErrConnectFailed)
	}
	tok, err := relay.ParseToken(alloc.SessionToken)
	if err != nil {
		return nil, "", err
	}
	peerID := relay.PeerIDFor(roleToken)

	if alloc.TCPFallback {
		wsURL, hdr := sig.RelayWSEndpoint(sessionID, roleToken)
		wctx, cancel := context.WithTimeout(ctx, defaultRelayTCPWait)
		link, werr := relay.ConnectWS(wctx, wsURL, hdr)
		if werr == nil {
			pc, rerr := link.Register(wctx, tok, peerID)
			cancel()
			if rerr == nil {
				return pc, connpath.FromRelay(sig.ServerHost()).Chip(), nil
			}
			link.Close()
		} else {
			cancel()
		}
	}

	raddr, err := net.ResolveUDPAddr("udp", alloc.RelayAddr)
	if err != nil {
		return nil, "", err
	}
	udpSock, err := net.ListenUDP("udp", &net.UDPAddr{Port: 0})
	if err != nil {
		return nil, "", err
	}
	iceconn.SizeBuffers(udpSock)
	rc := relay.NewClient(udpSock, raddr, tok).WithPeerID(peerID)
	uctx, cancel := context.WithTimeout(ctx, defaultRelayUDPWait)
	defer cancel()
	if err := rc.Register(uctx); err != nil {
		_ = rc.Close()
		return nil, "", err
	}
	return rc, connpath.FromRelay(alloc.RelayAddr).Chip(), nil
}

// Receive pairs using opts.Code, verifies the sender via hybrid post-quantum
// PAKE, and writes the payload to opts.TargetDir or opts.Sink.
func Receive(ctx context.Context, opts ReceiveOptions) (*ReceiveResult, error) {
	normalized := strings.ToLower(strings.TrimSpace(opts.Code))
	if err := ValidateCode(normalized); err != nil {
		return nil, fserrors.ErrInvalidCodeFormat
	}
	if opts.Sink == nil && strings.TrimSpace(opts.TargetDir) == "" {
		return nil, fmt.Errorf("%w: TargetDir or Sink is required", fserrors.ErrUsage)
	}
	if opts.Sink == nil {
		if err := os.MkdirAll(opts.TargetDir, 0o755); err != nil {
			return nil, err
		}
	}

	res, route, cleanup, err := connectReceiver(ctx, normalized, opts)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	defer res.Close()

	connCtx, stop := context.WithCancel(ctx)
	defer stop()
	if res.Conn != nil {
		defer context.AfterFunc(res.Conn.Context(), stop)()
	}

	conflict := transfer.ConflictRename
	if opts.Overwrite {
		conflict = transfer.ConflictReplace
	}

	var mu sync.Mutex
	perFile := make(map[uint32]uint64)
	var savedFiles []string
	var peerName string
	var offeredBytes uint64
	verified := 0

	err = transfer.Recv(connCtx, &res.Streams, transfer.RecvOptions{
		Hostname:      resolveDeviceName(opts.DeviceName),
		OS:            runtime.GOOS,
		ClientVersion: version.Version,
		TargetDir:     opts.TargetDir,
		Sink:          opts.Sink,
		Conflict:      conflict,
		Overwrite:     opts.Overwrite,
		Password:      opts.Password,
		PromptPass:    opts.PromptPassword,
		Accept: func(hello wire.SenderHello, summary transfer.ClassifySummary) bool {
			peer := cleanDisplay(hello.Hostname, 128)
			disp := cleanDisplay(hello.DisplayName, 128)
			mu.Lock()
			peerName = peer
			offeredBytes = summary.BytesToRecv
			mu.Unlock()
			if opts.Accept == nil {
				return true
			}
			files := make([]OfferFile, 0, len(summary.Files))
			for _, sf := range summary.Files {
				files = append(files, OfferFile{
					Path:   cleanDisplay(sf.RelativePath, 180),
					Size:   sf.Size,
					Status: sf.Status,
				})
			}
			return opts.Accept(Offer{
				Peer:        peer,
				DisplayName: disp,
				Route:       route,
				IsText:      hello.Mode == wire.ModeStream && hello.IsText,
				HasPassword: hello.HasPassword,
				FileCount:   len(summary.Files),
				TotalBytes:  summary.BytesToRecv,
				Files:       files,
			})
		},
		ProgressFn: func(idx uint32, written uint64) {
			mu.Lock()
			perFile[idx] = written
			var sum uint64
			for _, v := range perFile {
				sum += v
			}
			tot := offeredBytes
			mu.Unlock()
			if opts.OnProgress != nil {
				opts.OnProgress(sum, tot)
			}
		},
		OnFileDone: func(path, _ string) {
			mu.Lock()
			savedFiles = append(savedFiles, path)
			mu.Unlock()
		},
		OnFileVerified: func(_ uint32) {
			mu.Lock()
			verified++
			mu.Unlock()
		},
	})
	if err != nil {
		if retry.IsTransient(err) && quicconn.IsCancelClose(err) {
			return nil, fserrors.ErrPeerCancelled
		}
		return nil, err
	}

	mu.Lock()
	var totalBytes uint64
	for _, v := range perFile {
		totalBytes += v
	}
	if offeredBytes > totalBytes {
		totalBytes = offeredBytes
	}
	out := &ReceiveResult{
		Peer:          peerName,
		Route:         route,
		Files:         append([]string(nil), savedFiles...),
		TotalBytes:    totalBytes,
		VerifiedFiles: verified,
	}
	mu.Unlock()
	return out, nil
}

func connectReceiver(ctx context.Context, shareCode string, opts ReceiveOptions) (*quicconn.AcceptResult, string, func(), error) {
	if q, err := landisc.Query(ctx, shareCode, defaultLANWindow); err == nil && q != nil {
		addr := net.JoinHostPort(q.IP.String(), strconv.Itoa(q.Port))
		if res, derr := quicconn.Dial(ctx, addr, shareCode); derr == nil {
			return res, connpath.FromLAN().Chip(), func() {}, nil
		}
	}
	if opts.LocalOnly {
		return nil, "", nil, fmt.Errorf("%w: sender not found on local network", fserrors.ErrCodeNotFound)
	}

	sig := signaling.New(serverBaseURL(opts.Server), version.Version).WithPassword(strings.TrimRight(opts.ServerPassword, "\r\n"))
	joined, err := joinWithBudget(ctx, sig, shareCode)
	if err != nil {
		return nil, "", nil, err
	}

	pc, route, err := establishPath(ctx, sig, joined.SessionID, joined.RoleToken, joined.RelayAddr, joined.RelayForwardingDisabled, iceconn.Options{
		LocalUfrag:  joined.YourIceCredentials.Ufrag,
		LocalPwd:    joined.YourIceCredentials.Pwd,
		RemoteUfrag: joined.PeerIceCredentials.Ufrag,
		RemotePwd:   joined.PeerIceCredentials.Pwd,
		STUNAddr:    joined.RelayAddr,
	}, false)
	if err != nil {
		dctx, cancel := context.WithTimeout(context.Background(), defaultDeleteTimeout)
		_ = sig.Delete(dctx, joined.SessionID, joined.RoleToken)
		cancel()
		return nil, "", nil, err
	}

	tr := quicconn.NewTransport(pc)
	dctx, cancelDial := context.WithTimeout(ctx, 15*time.Second)
	qc, err := tr.Dial(dctx, relay.SyntheticPeer, quicconn.ReceiverTLSConfig(), quicconn.QuicConfig())
	cancelDial()
	if err != nil {
		_ = tr.Close()
		_ = pc.Close()
		return nil, "", nil, fmt.Errorf("QUIC dial: %w", err)
	}
	res, err := quicconn.ReceiverHandshakeOver(ctx, tr, qc, shareCode)
	if err != nil {
		_ = qc.CloseWithError(quic.ApplicationErrorCode(0), "")
		_ = tr.Close()
		_ = pc.Close()
		return nil, "", nil, err
	}
	return res, route, func() {
		_ = tr.Close()
		_ = pc.Close()
	}, nil
}

func joinWithBudget(ctx context.Context, sig *signaling.Client, shareCode string) (*server.JoinSessionResponse, error) {
	deadline := time.Now().Add(defaultJoinBudget)
	delay := 400 * time.Millisecond
	for {
		joined, err := sig.Join(ctx, shareCode)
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

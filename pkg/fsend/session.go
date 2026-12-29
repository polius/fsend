// Package fsend exposes fsend's end-to-end encrypted transfer engine as a
// small Go API for embedders, including the browser WebAssembly build.
//
// The browser client has no raw UDP sockets or local-network discovery, so
// this package pairs through the fsend server and carries QUIC over the
// server's WebSocket relay. The data is still end-to-end encrypted between
// the two peers; the relay only forwards it.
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
	"github.com/polius/fsend/internal/wire"
)

const (
	relayDialTimeout = 15 * time.Second
	joinRetryBudget  = 6 * time.Second
	acceptTimeout    = 60 * time.Second
	sessionTimeout   = 3 * time.Second
)

// Offer describes an incoming transfer before any file bytes are written.
type Offer struct {
	Name      string // filename the payload will be saved under
	IsText    bool   // the sender marked a stream as text
	Size      uint64 // declared bytes, when known (streams report 0)
	FileCount int
}

// SendOptions configures Send.
type SendOptions struct {
	// Stream is the payload to send. It is sent as one stream (file or text).
	Stream io.Reader
	// Name is the peer-visible filename. Defaults to "fsend-stream".
	Name   string
	IsText bool

	Server         string // base URL or host[:port]; empty uses DefaultServer
	ServerPassword string
	Password       string // optional transfer passphrase
	DeviceName     string

	OnCode     func(code string)
	OnPeer     func(name string)
	OnProgress func(bytesSent uint64)
}

// SendResult reports a completed Send.
type SendResult struct {
	Code string
	Peer string
}

// ReceiveOptions configures Receive.
type ReceiveOptions struct {
	Code string
	// Sink receives the payload: raw bytes for one file/stream, or a tar
	// archive for a folder or several files (same contract as the CLI's
	// --out -).
	Sink io.Writer

	Server         string
	ServerPassword string
	Password       string
	PromptPassword func(attempt int) (string, error)
	DeviceName     string

	// Accept is asked before any payload bytes arrive; nil accepts.
	Accept     func(Offer) bool
	OnProgress func(bytesReceived uint64)
}

// ReceiveResult reports a completed Receive.
type ReceiveResult struct {
	Name      string
	IsText    bool
	Size      uint64
	FileCount int
}

// GenerateCode returns a fresh fsend share code.
func GenerateCode() (string, error) { return code.Generate() }

// Send creates a session, waits for a receiver, and sends opts.Stream over
// the WebSocket relay.
func Send(ctx context.Context, opts SendOptions) (*SendResult, error) {
	if opts.Stream == nil {
		return nil, fmt.Errorf("%w: Stream is required", fserrors.ErrUsage)
	}
	name := strings.TrimSpace(opts.Name)
	if name == "" {
		name = "fsend-stream"
	}
	shareCode, err := code.Generate()
	if err != nil {
		return nil, fmt.Errorf("generating code: %w", err)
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

	// The browser cannot attempt ICE; tell the native receiver to use the
	// relay as soon as it joins.
	pushPathChoice(ctx, sig, created.SessionID, created.RoleToken, signaling.PathChoiceRelay)

	for {
		resp, err := sig.Wait(ctx, created.Code)
		if err != nil {
			return nil, err
		}
		if resp != nil {
			break
		}
	}

	pc, err := setupRelay(ctx, sig, created.SessionID, created.RoleToken)
	if err != nil {
		return nil, err
	}
	tr := quicconn.NewTransport(pc)
	defer func() {
		_ = tr.Close()
		_ = pc.Close()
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

	peerName := ""
	connCtx := ctx
	if res.Conn != nil {
		connCtx = res.Conn.Context()
	}
	err = transfer.Send(ctx, &res.Streams, transfer.SendOptions{
		Conn:          connCtx,
		Hostname:      deviceName(opts.DeviceName),
		OS:            runtime.GOOS,
		ClientVersion: version.Version,
		Mode:          wire.ModeStream,
		Stream:        opts.Stream,
		IsText:        opts.IsText,
		DisplayName:   name,
		Password:      opts.Password,
		OnPeer: func(host string, accepted bool) {
			if accepted {
				peerName = cleanHost(host)
				if opts.OnPeer != nil {
					opts.OnPeer(peerName)
				}
			}
		},
		ProgressFn: func(_ uint32, n uint64) {
			if opts.OnProgress != nil {
				opts.OnProgress(n)
			}
		},
	})
	if err != nil {
		return nil, err
	}
	consumed = true
	return &SendResult{Code: shareCode, Peer: peerName}, nil
}

// Receive joins the sender's session and receives the payload into
// opts.Sink through the WebSocket relay.
func Receive(ctx context.Context, opts ReceiveOptions) (*ReceiveResult, error) {
	codeStr := strings.ToLower(strings.TrimSpace(opts.Code))
	if err := code.Validate(codeStr); err != nil {
		return nil, fserrors.ErrInvalidCodeFormat
	}
	if opts.Sink == nil {
		return nil, fmt.Errorf("%w: Sink is required", fserrors.ErrUsage)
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

	// Tell a native sender not to wait on ICE; the browser can only relay.
	pushPathChoice(ctx, sig, joined.SessionID, joined.RoleToken, signaling.PathChoiceRelay)

	pc, err := setupRelay(ctx, sig, joined.SessionID, joined.RoleToken)
	if err != nil {
		return nil, err
	}
	tr := quicconn.NewTransport(pc)
	defer func() {
		_ = tr.Close()
		_ = pc.Close()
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

	var offer Offer
	var progMu sync.Mutex
	perFile := make(map[uint32]uint64)
	var received uint64
	err = transfer.Recv(connCtx, &res.Streams, transfer.RecvOptions{
		Hostname:      deviceName(opts.DeviceName),
		OS:            runtime.GOOS,
		ClientVersion: version.Version,
		Sink:          opts.Sink,
		Password:      opts.Password,
		PromptPass:    opts.PromptPassword,
		Accept: func(hello wire.SenderHello, summary transfer.ClassifySummary) bool {
			offer = offerFrom(hello, summary)
			if opts.Accept == nil {
				return true
			}
			return opts.Accept(offer)
		},
		ProgressFn: func(index uint32, written uint64) {
			progMu.Lock()
			perFile[index] = written
			var total uint64
			for _, n := range perFile {
				total += n
			}
			received = total
			progMu.Unlock()
			if opts.OnProgress != nil {
				opts.OnProgress(total)
			}
		},
	})
	if err != nil {
		return nil, err
	}
	deleteOnFailure = false
	size := received
	if offer.Size > size {
		size = offer.Size
	}
	return &ReceiveResult{
		Name:      offer.Name,
		IsText:    offer.IsText,
		Size:      size,
		FileCount: offer.FileCount,
	}, nil
}

func newSignalingClient(serverAddr, serverPassword string) *signaling.Client {
	addr := strings.TrimSpace(serverAddr)
	if addr == "" {
		addr = config.DefaultServer
	}
	return signaling.New(signaling.BaseURL(addr), version.Version).
		WithPassword(strings.TrimRight(serverPassword, "\r\n"))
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

func pushPathChoice(ctx context.Context, sig *signaling.Client, sessionID, roleToken, choice string) {
	pctx, cancel := context.WithTimeout(ctx, sessionTimeout)
	defer cancel()
	_ = sig.PushCandidates(pctx, sessionID, roleToken, []string{choice})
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
		return nil, fmt.Errorf("%w: this server does not offer the browser WebSocket relay", fserrors.ErrConnectFailed)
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

func offerFrom(hello wire.SenderHello, summary transfer.ClassifySummary) Offer {
	if hello.Mode == wire.ModeStream {
		return Offer{
			Name:      transfer.StreamFileName(hello.DisplayName),
			IsText:    hello.IsText,
			FileCount: 1,
		}
	}
	offer := Offer{
		Name:      "fsend-transfer.tar",
		Size:      summary.OfferedBytes,
		FileCount: len(summary.Files),
	}
	if len(summary.Files) == 1 && summary.Total == 1 {
		offer.Name = filepath.Base(summary.Files[0].RelativePath)
		offer.Size = summary.Files[0].Size
	}
	if offer.FileCount == 0 {
		offer.FileCount = 1
	}
	return offer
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

func cleanHost(name string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(name))
}

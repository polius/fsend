package fsend

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/connpath"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/landisc"
	"github.com/polius/fsend/internal/quicconn"
	"github.com/polius/fsend/internal/transfer"
	"github.com/polius/fsend/internal/version"
	"github.com/polius/fsend/internal/wire"
)

func sendLAN(ctx context.Context, opts SendOptions, mode wire.TransferMode, sources []transfer.Source, streamFactory func() io.Reader, isText bool, displayName string, totalBytes uint64, totalFiles int) (*SendResult, error) {
	if opts.ResumeCode != "" {
		return nil, fmt.Errorf("%w: resume is not supported with LocalOnly", fserrors.ErrUsage)
	}
	shareCode, err := code.Generate()
	if err != nil {
		return nil, fmt.Errorf("generating code: %w", err)
	}
	epoch := code.Epoch(time.Now())
	port := landisc.PortForCode(shareCode, epoch)
	ln, err := quicconn.ListenAddr(":"+strconv.Itoa(port), shareCode, quicconn.WithPeerFilter(landisc.LocalPeer))
	if err != nil {
		return nil, err
	}
	defer func() { _ = ln.Close() }()
	ann, err := landisc.Announce(shareCode, epoch, nil)
	if err != nil {
		return nil, err
	}
	if opts.OnCode != nil {
		opts.OnCode(shareCode)
	}
	announced := true
	defer func() {
		if announced {
			landisc.StopAnnounce(ann)
		}
	}()
	strikes := 0
	var res *quicconn.AcceptResult
	for {
		r, aerr := ln.Accept(ctx)
		if aerr == nil {
			res = r
			break
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(aerr, quicconn.ErrHandshakeFailed) {
			if errors.Is(aerr, fserrors.ErrPeerAuthFailed) && !errors.Is(aerr, quicconn.ErrMalformedPake) {
				strikes++
				if strikes >= 3 {
					return nil, fserrors.ErrTooManyPairingFailures
				}
			}
			continue
		}
		return nil, aerr
	}
	landisc.StopAnnounce(ann)
	announced = false
	defer res.Close()

	route := connpath.FromLAN().Chip()
	pathByIndex := make(map[uint32]string, len(sources))
	sizeByIndex := make(map[uint32]uint64, len(sources))
	for _, src := range sources {
		pathByIndex[src.Entry.Index] = src.Entry.RelativePath
		if src.Entry.Type == wire.EntryFile {
			sizeByIndex[src.Entry.Index] = src.Entry.Size
		}
	}
	var (
		progMu   sync.Mutex
		perFile  = make(map[uint32]uint64)
		overall  uint64
		peer     string
		verified int
		fails    int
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
	var stream io.Reader
	if streamFactory != nil {
		stream = streamFactory()
	}
	connCtx := ctx
	if res.Conn != nil {
		connCtx = res.Conn.Context()
	}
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
		OnPeer: func(hostname string, accepted bool) {
			peer = hostname
			if opts.OnPeer != nil {
				opts.OnPeer(hostname, route, accepted)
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
	if err != nil {
		if quicconn.IsCancelClose(err) {
			return nil, fserrors.ErrPeerCancelled
		}
		return nil, err
	}
	return &SendResult{
		Code:          shareCode,
		Peer:          peer,
		Route:         route,
		TotalFiles:    totalFiles,
		TotalBytes:    totalBytes,
		VerifiedFiles: verified,
	}, nil
}

func connectLANReceiver(ctx context.Context, codeStr string) (*quicconn.AcceptResult, string, func(), error) {
	q, err := landisc.Query(ctx, codeStr, 2*time.Second)
	if err != nil || q == nil {
		if ctx.Err() != nil {
			return nil, "", nil, ctx.Err()
		}
		return nil, "", nil, fmt.Errorf("%w: sender not found on local network", fserrors.ErrCodeNotFound)
	}
	addr := net.JoinHostPort(q.IP.String(), strconv.Itoa(q.Port))
	res, err := quicconn.Dial(ctx, addr, codeStr)
	if err != nil {
		return nil, "", nil, err
	}
	return res, connpath.FromLAN().Chip(), func() {}, nil
}

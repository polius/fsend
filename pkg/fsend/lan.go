package fsend

import (
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"

	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/connpath"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/landisc"
	"github.com/polius/fsend/internal/quicconn"
	"github.com/polius/fsend/internal/session"
	"github.com/polius/fsend/internal/transfer"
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
	budget := session.NewBudget(shareCode)
	res, err := session.AcceptCounting(ctx, ln, shareCode, budget)
	if err != nil {
		return nil, err
	}
	landisc.StopAnnounce(ann)
	announced = false
	defer res.Close()

	route := connpath.FromLAN().Chip()
	send := newSendTransfer(opts, mode, sources, streamFactory, isText, displayName, totalBytes)
	peer, verified, err := send.run(ctx, res, route, budget)
	if err != nil {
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

package fsend

import (
	"context"
	"net"
	"strconv"
	"time"

	"github.com/polius/fsend/internal/code"
	"github.com/polius/fsend/internal/connpath"
	"github.com/polius/fsend/internal/landisc"
	"github.com/polius/fsend/internal/quicconn"
	"github.com/polius/fsend/internal/session"
)

type lanSenderPair struct {
	res     *quicconn.AcceptResult
	route   string
	cleanup func()
}

// pairLAN starts the deterministic LAN listener and announces the share code
// over mDNS, then waits for an authenticated LAN receiver.
func pairLAN(ctx context.Context, shareCode string, budget *session.Budget) (*lanSenderPair, error) {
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
	announced := true
	defer func() {
		if announced {
			landisc.StopAnnounce(ann)
		}
	}()
	res, err := session.AcceptCounting(ctx, ln, shareCode, budget)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	landisc.StopAnnounce(ann)
	announced = false
	return &lanSenderPair{
		res:   res,
		route: connpath.FromLAN().Chip(),
		cleanup: func() {
			res.Close()
			_ = ln.Close()
		},
	}, nil
}

const defaultLANWindow = 1200 * time.Millisecond

// tryLANReceiver probes mDNS for a same-LAN sender and dials it. A miss leaves
// the caller free to fall back to the pairing server.
func tryLANReceiver(ctx context.Context, codeStr string) (*quicconn.AcceptResult, string, func(), bool) {
	q, err := landisc.Query(ctx, codeStr, defaultLANWindow)
	if err != nil || q == nil {
		return nil, "", nil, false
	}
	addr := net.JoinHostPort(q.IP.String(), strconv.Itoa(q.Port))
	res, err := quicconn.Dial(ctx, addr, codeStr)
	if err != nil {
		return nil, "", nil, false
	}
	return res, connpath.FromLAN().Chip(), func() {}, true
}

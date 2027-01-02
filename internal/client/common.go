package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/polius/fsend/internal/conv"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/relay"
	"github.com/polius/fsend/internal/signaling"
)

// Shared sender/receiver defaults. They match the CLI's shipped timings and
// can be overridden by internal tests through SendTiming or direct session
// options.
const (
	DefaultPairTTL         = time.Hour
	DefaultExpiryWarn      = 10 * time.Minute
	DefaultReacceptTimeout = 5 * time.Second

	defaultServerRetryMax       = 30 * time.Second
	defaultWaitRetryStep        = 2 * time.Second
	defaultSessionWatchEvery    = time.Second
	defaultSessionGoneGrace     = 2 * time.Second
	defaultSessionDeleteTimeout = 3 * time.Second
	// The server auto-requeues paired_unconfirmed sessions after its default
	// TentativeTTL (45s). Keep path setup + QUIC accept + Confirm inside that
	// window; defaultTentativeConfirmBudget leaves room for the final Confirm
	// round-trip.
	defaultFirstAcceptTimeout     = 30 * time.Second
	defaultTentativeConfirmBudget = 38 * time.Second
)

// ClassifyRelayDrop promotes a relay-path failure to the relay eviction
// reason the server reports, when it was evicted for a known cause.
func ClassifyRelayDrop(ctx context.Context, client *signaling.Client, sessionID, roleToken string, runErr error) error {
	if runErr == nil {
		return nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	status, err := client.RelayStatus(probeCtx, sessionID, roleToken)
	if err != nil || status == nil || status.State != "evicted" {
		return runErr
	}
	switch status.Reason {
	case relay.ReasonCapHit:
		if status.LimitBytes > 0 {
			return fmt.Errorf("%w: Server limit: %s on the wire (after compression)", fserrors.ErrRelayCapHit, humanBytes(conv.Int64(status.LimitBytes)))
		}
		return fserrors.ErrRelayCapHit
	case relay.ReasonBudgetHit:
		return fserrors.ErrRelayBudgetExhausted
	case relay.ReasonIdle:
		return fserrors.ErrRelayIdleTimeout
	}
	return runErr
}

func humanBytes(n int64) string {
	const unit = 1000
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	v := float64(n) / float64(div)
	s := strings.TrimSuffix(fmt.Sprintf("%.1f", v), ".0")
	return fmt.Sprintf("%s %cB", s, "KMGTPE"[exp])
}

var errRouteGone = errors.New("the route to the sender is gone")

// TestWrapPacketConn is a test-only data-plane fault-injection hook.
var TestWrapPacketConn func(net.PacketConn) net.PacketConn

func wrapPC(pc net.PacketConn) net.PacketConn {
	if pc != nil && TestWrapPacketConn != nil {
		return TestWrapPacketConn(pc)
	}
	return pc
}

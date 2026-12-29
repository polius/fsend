package webrtc

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/polius/fsend/internal/signaling"
)

// SignalingExchange implements Exchange over the fsend server's bounded
// per-session signal mailbox.
type SignalingExchange struct {
	Client    *signaling.Client
	SessionID string
	RoleToken string
	sendMu    sync.Mutex
	since     int
	queue     []string
}

// NewSignalingExchange creates a mailbox-backed exchange for one session side.
func NewSignalingExchange(client *signaling.Client, sessionID, roleToken string) *SignalingExchange {
	return &SignalingExchange{Client: client, SessionID: sessionID, RoleToken: roleToken}
}

// Send marshals and pushes one signal.
func (e *SignalingExchange) Send(ctx context.Context, sig Signal) error {
	data, err := json.Marshal(sig)
	if err != nil {
		return err
	}
	e.sendMu.Lock()
	defer e.sendMu.Unlock()
	return e.Client.PushSignal(ctx, e.SessionID, e.RoleToken, string(data))
}

// Recv polls until the peer pushes a signal or ctx ends.
func (e *SignalingExchange) Recv(ctx context.Context) (Signal, error) {
	for {
		if len(e.queue) > 0 {
			raw := e.queue[0]
			e.queue = e.queue[1:]
			var sig Signal
			if err := json.Unmarshal([]byte(raw), &sig); err != nil {
				return Signal{}, fmt.Errorf("decode signal: %w", err)
			}
			return sig, nil
		}
		msgs, next, err := e.Client.PullSignal(ctx, e.SessionID, e.RoleToken, e.since)
		if err != nil {
			return Signal{}, err
		}
		e.since = next
		e.queue = append(e.queue, msgs...)
		if len(e.queue) > 0 {
			continue
		}
		select {
		case <-ctx.Done():
			return Signal{}, ctx.Err()
		case <-time.After(80 * time.Millisecond):
		}
	}
}

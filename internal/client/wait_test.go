package client

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/polius/fsend/internal/resume"
	"github.com/polius/fsend/internal/session"
)

func TestSendWaitingWarnsBeforeExpiry(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)
	var notifications []time.Duration
	notified := make(chan struct{}, 8)
	req := sendRequestFor(baseURL, func(r *SendRequest) {
		r.PathMode = PathDirect
		r.Timing = SendTiming{
			PairTTL:        300 * time.Millisecond,
			ExpiryWarn:     150 * time.Millisecond,
			WaitRetryStep:  10 * time.Millisecond,
			ServerRetryMax: 20 * time.Millisecond,
		}
		r.Hooks = SendHooks{OnWaiting: func(_ WaitKind, remaining time.Duration) {
			notifications = append(notifications, remaining)
			select {
			case notified <- struct{}{}:
			default:
			}
		}}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		sess := &senderSession{key: resume.CodeKey("abc-defg-jkm"), budget: session.NewBudget("abc-defg-jkm")}
		_, err := runSendRound(ctx, req, req.Hooks, sess)
		done <- err
	}()

	select {
	case <-notified: // initial waiting notice
	case <-time.After(2 * time.Second):
		t.Fatal("initial waiting notice never fired")
	}
	select {
	case <-notified: // warning fires ttl-warn before expiry
	case <-time.After(2 * time.Second):
		t.Fatal("expiry warning never fired")
	}
	cancel()
	<-done
	if len(notifications) < 2 {
		t.Fatalf("got %d waiting notifications, want at least 2", len(notifications))
	}
	if notifications[0] < 200*time.Millisecond {
		t.Errorf("initial remaining = %v, want the full TTL", notifications[0])
	}
	if last := notifications[len(notifications)-1]; last > 160*time.Millisecond {
		t.Errorf("warning remaining = %v, want near the warn window", last)
	}
}

func TestSendWaitingNoWarningWhenLifetimeWithinWarn(t *testing.T) {
	_, baseURL := newSignalingTestServer(t)
	var count atomic.Int32
	notified := make(chan struct{}, 4)
	req := sendRequestFor(baseURL, func(r *SendRequest) {
		r.PathMode = PathDirect
		r.Timing = SendTiming{
			PairTTL:        80 * time.Millisecond,
			ExpiryWarn:     200 * time.Millisecond,
			WaitRetryStep:  10 * time.Millisecond,
			ServerRetryMax: 20 * time.Millisecond,
		}
		r.Hooks = SendHooks{OnWaiting: func(WaitKind, time.Duration) {
			count.Add(1)
			select {
			case notified <- struct{}{}:
			default:
			}
		}}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		sess := &senderSession{key: resume.CodeKey("abc-defg-jkh"), budget: session.NewBudget("abc-defg-jkh")}
		_, err := runSendRound(ctx, req, req.Hooks, sess)
		done <- err
	}()

	select {
	case <-notified:
	case <-time.After(2 * time.Second):
		t.Fatal("initial waiting notice never fired")
	}
	time.Sleep(150 * time.Millisecond)
	cancel()
	<-done
	if got := count.Load(); got != 1 {
		t.Fatalf("waiting notified %d times, want only the initial notice", got)
	}
}

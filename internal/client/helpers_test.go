package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/server"
	"github.com/polius/fsend/internal/signaling"
)

const testCode = "7K3M9Q2X4V8BR5TZ"

func newSignalingTestServer(t *testing.T) (*server.Server, string) {
	t.Helper()
	s := server.New(server.Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          10 * time.Second,
		PairedTTL:            10 * time.Second,
		TentativeTTL:         5 * time.Second,
		LongPollTimeout:      100 * time.Millisecond,
		MaxSessionsPerIP:     20,
		MaxNewSessionsPerMin: 200,
	})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return s, ts.URL
}

func proxyTo(t *testing.T, base string, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	req, err := http.NewRequestWithContext(r.Context(), r.Method, base+r.URL.RequestURI(), r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	req.Header = r.Header.Clone()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, v := range resp.Header {
		w.Header()[k] = v
	}
	w.WriteHeader(resp.StatusCode)
	buf := make([]byte, 32*1024)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			_, _ = w.Write(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

func joinUntil(ctx context.Context, t *testing.T, c *signaling.Client, code string) *signaling.JoinResult {
	t.Helper()
	for {
		joined, err := c.Join(ctx, code)
		if err == nil {
			return joined
		}
		if ctx.Err() != nil {
			t.Fatalf("join: %v", err)
		}
		if !errors.Is(err, fserrors.ErrCodeNotFound) && !errors.Is(err, fserrors.ErrCodeAlreadyClaimed) &&
			!errors.Is(err, fserrors.ErrSessionConflict) {
			t.Fatalf("join: %v", err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("join: %v", ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func sendRequestFor(baseURL string, mutate func(*SendRequest)) SendRequest {
	req := SendRequest{
		PathMode: PathAuto,
		NewSignaling: func() (*signaling.Client, error) {
			return signaling.New(baseURL, "test"), nil
		},
	}
	if mutate != nil {
		mutate(&req)
	}
	return req
}

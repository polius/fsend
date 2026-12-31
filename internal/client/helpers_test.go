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

func newSignalingTestServer(t *testing.T) (*server.Server, string) {
	t.Helper()
	s := server.New(server.Config{
		ServerVersion:        "0.0.0-test",
		UnpairedTTL:          5 * time.Second,
		PairedTTL:            5 * time.Second,
		LongPollTimeout:      500 * time.Millisecond,
		MaxSessionsPerIP:     10,
		MaxNewSessionsPerMin: 1000,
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

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func joinUntil(ctx context.Context, t *testing.T, c *signaling.Client, code string) *server.JoinSessionResponse {
	t.Helper()
	for {
		room, err := c.JoinRoom(ctx, code)
		if err == nil && len(room.Candidates) > 0 {
			joined, perr := c.Pair(ctx, room.Candidates[0].SessionID)
			if perr == nil {
				return joined
			}
			err = perr
		}
		if err == nil {
			err = fserrors.ErrCodeNotFound
		}
		if ctx.Err() != nil {
			t.Fatalf("join: %v", err)
		}
		if !errors.Is(err, fserrors.ErrCodeNotFound) && !errors.Is(err, fserrors.ErrCodeAlreadyClaimed) {
			t.Fatalf("join: %v", err)
		}
		time.Sleep(250 * time.Millisecond)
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

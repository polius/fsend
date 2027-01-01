package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/signaling"
)

func TestClassifyRelayDrop_MapsReasons(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		runErr     error
		wantErr    error
		wantDetail string
		wantSame   bool
	}{
		{
			name:       "cap_hit_with_limit_includes_value",
			body:       `{"state":"evicted","reason":"cap_hit","limit_bytes":100000000}`,
			runErr:     errors.New("idle timeout"),
			wantErr:    fserrors.ErrRelayCapHit,
			wantDetail: "Server limit: 100 MB",
		},
		{
			name:    "cap_hit_without_limit_is_bare_sentinel",
			body:    `{"state":"evicted","reason":"cap_hit"}`,
			runErr:  errors.New("idle timeout"),
			wantErr: fserrors.ErrRelayCapHit,
		},
		{
			name:    "idle_is_bare_sentinel",
			body:    `{"state":"evicted","reason":"idle"}`,
			runErr:  errors.New("idle timeout"),
			wantErr: fserrors.ErrRelayIdleTimeout,
		},
		{
			name:    "daily_budget_is_bare_sentinel",
			body:    `{"state":"evicted","reason":"daily_budget"}`,
			runErr:  errors.New("connection reset"),
			wantErr: fserrors.ErrRelayBudgetExhausted,
		},
		{
			name:     "active_keeps_run_err",
			body:     `{"state":"active"}`,
			runErr:   errors.New("idle timeout"),
			wantSame: true,
		},
		{
			name:     "unknown_keeps_run_err",
			body:     `{"state":"unknown"}`,
			runErr:   errors.New("idle timeout"),
			wantSame: true,
		},
		{
			name:     "unmapped_reason_keeps_run_err",
			body:     `{"state":"evicted","reason":"future_reason"}`,
			runErr:   errors.New("idle timeout"),
			wantSame: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Fsend-Protocol", "5")
				if r.URL.Path != "/v1/relay/status" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(c.body))
			}))
			defer ts.Close()
			client := signaling.New(ts.URL, "test")
			got := ClassifyRelayDrop(context.Background(), client, "sess-1", "tok-1", c.runErr)
			if c.wantSame {
				if got != c.runErr {
					t.Errorf("expected runErr unchanged, got %v", got)
				}
				return
			}
			if !errors.Is(got, c.wantErr) {
				t.Errorf("got %v, want %v", got, c.wantErr)
			}
			if c.wantDetail != "" && !strings.Contains(got.Error(), c.wantDetail) {
				t.Errorf("got %q, want detail containing %q", got.Error(), c.wantDetail)
			}
		})
	}
}

func TestClassifyRelayDrop_NilStaysNil(t *testing.T) {
	client := signaling.New("http://127.0.0.1:1", "test")
	if err := ClassifyRelayDrop(context.Background(), client, "sess-1", "tok-1", nil); err != nil {
		t.Errorf("nil runErr should pass through, got %v", err)
	}
}

func TestClassifyRelayDrop_ProbeFailureFallsBackToRunErr(t *testing.T) {
	client := signaling.New("http://127.0.0.1:1", "test")
	runErr := errors.New("idle timeout")
	got := ClassifyRelayDrop(context.Background(), client, "sess-1", "tok-1", runErr)
	if got != runErr {
		t.Errorf("expected runErr to survive a probe failure, got %v", got)
	}
}

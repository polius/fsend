package signaling

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/polius/fsend/internal/server"
)

func TestClockSkewDetail(t *testing.T) {
	for skew, want := range map[time.Duration]string{
		7 * time.Minute:                 "7 min behind",
		-(3*time.Hour + 12*time.Minute): "3 h 12 min ahead of",
		time.Hour + 5*time.Minute:       "1 h 05 min behind",
		26 * time.Hour:                  "26 h behind",
		-73 * time.Hour:                 "3 d ahead of",
	} {
		if got := ClockSkewDetail(skew); !strings.Contains(got, want) {
			t.Errorf("ClockSkewDetail(%v) = %q, want it to contain %q", skew, got, want)
		}
	}
	if _, ok := ServerSkew(http.Header{}, time.Now()); ok {
		t.Error("ServerSkew reported a skew without a Date header")
	}
}

// The server pairs the receiver but the response never arrives: Pair is
// retried with the same nonce and gets the pairing, not "already paired".
func TestClient_PairSurvivesLostResponse(t *testing.T) {
	s := server.New(server.Config{ServerVersion: "0.0.0-test", UnpairedTTL: 2 * time.Second, LongPollTimeout: 500 * time.Millisecond})
	inner := s.Handler()
	var dropped atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/pair") && dropped.CompareAndSwap(false, true) {
			inner.ServeHTTP(httptest.NewRecorder(), r) // the server pairs...
			conn, _, err := w.(http.Hijacker).Hijack() // ...and the answer is lost
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		inner.ServeHTTP(w, r)
	}))
	defer ts.Close()

	ctx := context.Background()
	created, err := New(ts.URL, "test").Create(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	joined, err := New(ts.URL, "test").Pair(ctx, created.SessionID)
	if err != nil {
		t.Fatalf("Pair after a lost response: %v", err)
	}
	if !dropped.Load() || joined.SessionID != created.SessionID {
		t.Fatalf("dropped=%v, paired %q, created %q", dropped.Load(), joined.SessionID, created.SessionID)
	}
}

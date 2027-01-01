package signaling

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestServerSkewAndPhrases(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	h := http.Header{"Date": []string{now.Add(7 * time.Minute).UTC().Format(http.TimeFormat)}}
	skew, ok := ServerSkew(h, now)
	if !ok || skew != 7*time.Minute {
		t.Fatalf("ServerSkew = %v, %v; want 7m true", skew, ok)
	}
	for skew, want := range map[time.Duration]string{
		7 * time.Minute:                 "7 min behind",
		-(3*time.Hour + 12*time.Minute): "3 h 12 min ahead of",
		time.Hour + 5*time.Minute:       "1 h 05 min behind",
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

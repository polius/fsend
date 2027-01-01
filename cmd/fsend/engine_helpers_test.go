package main

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/polius/fsend/internal/config"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/uxlog"
)

func TestEffectiveServerPassword(t *testing.T) {
	t.Setenv("FSEND_SERVER_PASSWORD", "env-secret")
	if got, err := effectiveServerPassword(&config.Config{Server: "fs.example.com"}); err != nil || got != "env-secret" {
		t.Errorf("env fallback = %q, err=%v, want env-secret", got, err)
	}
	for _, srv := range []string{"", config.DefaultServer, "fsend.alzina.dev", "https://FSEND.alzina.dev"} {
		if got, err := effectiveServerPassword(&config.Config{Server: srv}); err != nil || got != "" {
			t.Errorf("server %q: env password %q sent to the public default (err=%v)", srv, got, err)
		}
	}
	if got, err := effectiveServerPassword(&config.Config{ServerPassword: "cfg-secret"}); err != nil || got != "cfg-secret" {
		t.Errorf("config precedence = %q, err=%v, want cfg-secret", got, err)
	}
	t.Setenv("FSEND_SERVER_PASSWORD", "")
	if got, err := effectiveServerPassword(&config.Config{}); err != nil || got != "" {
		t.Errorf("unset env = %q, err=%v, want empty", got, err)
	}
}

func TestPlacePath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Chdir(home)
	sep := string(filepath.Separator)
	if got := saveTargetLabel(home); got != "~"+sep {
		t.Errorf("current folder = home: got %q, want ~/", got)
	}
	if got := placePath(filepath.Join(home, "Downloads", "report.pdf")); got != "~"+sep+filepath.Join("Downloads", "report.pdf") {
		t.Errorf("under home: got %q", got)
	}
	deep := filepath.Join(home, "projects", "a-rather-long-client-name", "deliverables", "2026", "november", "final")
	got := placePath(deep)
	if uxlog.Width(got) > placeMax || !strings.HasPrefix(got, "~"+sep+"…"+sep) || !strings.HasSuffix(got, sep+"final") {
		t.Errorf("long path: got %q (%d columns)", got, uxlog.Width(got))
	}
	if got := placePath("."); got != "~" {
		t.Errorf(`"." in home: got %q, want ~`, got)
	}
}

func TestServerPairNotice(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{fmt.Errorf("claim: %w", fserrors.ErrServerAuthRequired), "requires a password"},
		{fmt.Errorf("claim: %w", fserrors.ErrRateLimited), "rate-limited"},
		{fserrors.ErrServerUnreachable, "Server unavailable"},
		{errors.New("http 503"), "Server unavailable"},
	}
	for _, tc := range cases {
		got := serverPairNotice(tc.err)
		if !strings.Contains(got, tc.want) {
			t.Errorf("serverPairNotice(%v) = %q, want substring %q", tc.err, got, tc.want)
		}
		if !strings.Contains(got, "local network") {
			t.Errorf("notice %q must keep the LAN consolation", got)
		}
	}
}

func TestCodeLifetimeAndCountdown(t *testing.T) {
	for d, want := range map[time.Duration]string{
		time.Hour: "1 hour", 2 * time.Hour: "2 hours", 90 * time.Minute: "90 min", 90 * time.Second: "2 min",
	} {
		if got := codeLifetime(d); got != want {
			t.Errorf("codeLifetime(%v) = %q, want %q", d, got, want)
		}
	}
	if got := expiringLabel("Waiting for receiver", 4*time.Minute+10*time.Second); got != "Waiting for receiver · code expires in 5 min" {
		t.Errorf("expiringLabel = %q", got)
	}
	if got := expiringLabel("Waiting for receiver", 5*time.Second); !strings.HasSuffix(got, "expires in 1 min") {
		t.Errorf("the last minute still reads 1 min: %q", got)
	}

	old := pairTTL
	pairTTL = 2 * time.Minute
	t.Cleanup(func() { pairTTL = old })
	var buf bytes.Buffer
	renderCodeBlock(&buf, "7K3M-9Q2X-4V8B-R5TZ", false, false)
	if out := buf.String(); !strings.Contains(out, "valid for 2 min") || strings.Contains(out, "while this runs") {
		t.Errorf("code block must give the code's lifetime:\n%s", out)
	}
}

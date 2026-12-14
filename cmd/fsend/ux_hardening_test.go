package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/polius/fsend/internal/config"
	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/transfer"
	"github.com/polius/fsend/internal/uxlog"
	"github.com/polius/fsend/internal/wire"
)

func TestSanitizeForDisplay_StripsC1AndSeparators(t *testing.T) {
	in := "ok\u009b31mred\u009d0;title\u0007\nnext\u2028line"
	got := sanitizeForDisplay(in, 128)
	for _, bad := range []string{"\u009b", "\u009d", "\u0007", "\n", "\u2028"} {
		if strings.Contains(got, bad) {
			t.Errorf("sanitizeForDisplay kept %q in %q", bad, got)
		}
	}
	if !strings.Contains(got, "31mred") || !strings.Contains(got, "next") {
		t.Errorf("sanitizeForDisplay lost text: %q", got)
	}
}

func TestCollectPlan_AsRejectsReservedAndControls(t *testing.T) {
	for _, name := range []string{".fsend", "bad\nname", "bad\x1b[31m.txt"} {
		if _, err := collectPlan(&flags{as: name}, []string{"-"}); !errors.Is(err, fserrors.ErrUsage) {
			t.Errorf("--as %q: got %v, want ErrUsage", name, err)
		}
	}
}

func TestFitSkippedRow_Narrow(t *testing.T) {
	row := "./very/long/path/to/file.txt — permission denied"
	rows := fitSkippedRow(row, 30)
	if len(rows) != 2 {
		t.Fatalf("fitSkippedRow narrow = %q, want two rows", rows)
	}
	for _, r := range rows {
		if n := uxlog.Width(uxlog.ItemRow(r)); n > 29 {
			t.Errorf("row %q is %d columns", r, n)
		}
	}
	if compact := fitSkippedRow("a.txt — denied", 100); len(compact) != 1 {
		t.Errorf("wide row split unnecessarily: %q", compact)
	}
}

func TestConflictLines_Narrow(t *testing.T) {
	conflicts := []transfer.Conflict{{
		Kind: "differs", LocalSize: 9, IncomingSize: 6,
	}}
	names := []string{"this_is_a_very_long_file_name_that_will_overflow_forty_columns_easily.txt"}
	for _, cols := range []int{40, 30} {
		rows := conflictLines(conflicts, names, cols)
		if len(rows) == 0 {
			t.Fatalf("%d cols: no rows", cols)
		}
		for _, r := range rows {
			if n := uxlog.Width(uxlog.ItemRow(r)); n > cols-1 {
				t.Errorf("%d cols: row is %d columns: %q", cols, n, r)
			}
		}
	}
}

func TestSummaryDetail_OmitsRoute(t *testing.T) {
	line := summaryDetail(52, 52, "sent", time.Second)
	for _, route := range []string{"local network", "direct over internet", "relay over internet"} {
		if strings.Contains(line, route) {
			t.Errorf("summary repeated the route %q: %q", route, line)
		}
	}
}

func TestRenderError_SanitizesDetail(t *testing.T) {
	err := fmt.Errorf("%w: %s", fserrors.ErrSourceNotFound, "bad\x1b[31mfile")
	got := captureStderr(t, func() { renderError(err, false) })
	if strings.Contains(got, "\x1b") {
		t.Errorf("renderError leaked ESC: %q", got)
	}
	if !strings.Contains(got, "bad[31mfile") {
		t.Errorf("detail should be visible as plain text: %q", got)
	}
}

func TestConnectQuietIsSilent(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	config.SetPathForTesting(cfgPath)
	t.Cleanup(func() { config.SetPathForTesting("") })

	// A fresh non-default server with quiet: no confirmation text.
	got := captureStderr(t, func() {
		if err := runConnect(&flags{connectArgsRaw: []string{"relay.example.com:443"}, quiet: true}); err != nil {
			t.Fatalf("runConnect: %v", err)
		}
	})
	if got != "" {
		t.Errorf("quiet --connect printed %q", got)
	}
	// Show still writes the answer to stdout, but no guidance to stderr.
	var answer string
	got = captureStderr(t, func() {
		answer = captureStdout(t, func() {
			if err := runConnect(&flags{connectArgsRaw: []string{connectShowSentinel}, quiet: true}); err != nil {
				t.Fatalf("runConnect show: %v", err)
			}
		})
	})
	if got != "" {
		t.Errorf("quiet --connect show stderr = %q", got)
	}
	if !strings.Contains(answer, "relay.example.com:443") {
		t.Errorf("quiet --connect show stdout = %q", answer)
	}
}

func TestUninstallQuietRequiresYes(t *testing.T) {
	err := runUninstall(&flags{quiet: true})
	if !errors.Is(err, fserrors.ErrUsage) || !strings.Contains(err.Error(), "requires --yes") {
		t.Fatalf("runUninstall quiet: got %v", err)
	}
}

func TestSourceIssueHooks_CountsRuntimeUnreadable(t *testing.T) {
	plan := &sendPlan{
		sources: []transfer.Source{
			{Entry: wire.ListingEntry{Index: 0, RelativePath: "a.txt"}, AbsPath: filepath.Join(t.TempDir(), "a.txt")},
			{Entry: wire.ListingEntry{Index: 1, RelativePath: "b.txt"}, AbsPath: filepath.Join(t.TempDir(), "b.txt")},
		},
		walkSkips: []transfer.WalkSkip{{Path: "broken", Reason: "broken link"}},
	}
	skipped, count, onSkipped, _ := sourceIssueHooks(&flags{quiet: true}, plan)
	onSkipped(0, os.ErrPermission)
	onSkipped(0, os.ErrPermission) // a retry must not double-count
	onSkipped(1, os.ErrNotExist)
	if n := count(); n != 2 {
		t.Errorf("count = %d, want 2 runtime files (walk skips excluded)", n)
	}
	if rows := skipped(); len(rows) != 3 {
		t.Errorf("rows = %d, want 2 runtime + 1 walk skip", len(rows))
	}
}

func TestRenderHelp_PlainASCII(t *testing.T) {
	t.Setenv("FSEND_PLAIN", "1")
	out := renderHelp(helpTemplate)
	for _, r := range out {
		if r > 127 {
			t.Errorf("plain help contains non-ASCII %q", r)
			break
		}
	}
	if uxlog.PlainText("a · b — c…") != "a - b - c..." {
		t.Errorf("PlainText = %q", uxlog.PlainText("a · b — c…"))
	}
}

func TestPrintDoctorRow_PlainASCII(t *testing.T) {
	t.Setenv("FSEND_PLAIN", "1")
	var b bytes.Buffer
	printDoctorRow(&b, warnRow("firewall", "blocked — run sudo fsend doctor").with("to open them:"))
	for _, r := range b.String() {
		if r > 127 {
			t.Errorf("plain doctor row contains non-ASCII %q: %q", r, b.String())
			break
		}
	}
}

func TestConnectSaveFailureIsE062(t *testing.T) {
	dir := t.TempDir()
	// Make the config's parent path a regular file so creating the temp file fails.
	blocker := filepath.Join(dir, "blocked")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	config.SetPathForTesting(filepath.Join(blocker, "config.json"))
	t.Cleanup(func() { config.SetPathForTesting("") })
	err := runConnect(&flags{connectArgsRaw: []string{"relay.example.com:443"}})
	if !errors.Is(err, fserrors.ErrConfigWriteFailed) {
		t.Fatalf("runConnect error = %v, want ErrConfigWriteFailed", err)
	}
	got := captureStderr(t, func() { renderError(err, false) })
	if !strings.Contains(got, "[E062]") || strings.Contains(got, "E099") {
		t.Errorf("rendered E062 expected, got:\n%s", got)
	}
}

func TestRenderError_CodeNotFoundLocalAdvice(t *testing.T) {
	err := fmt.Errorf("%w: not found on the local network (--local)", fserrors.ErrCodeNotFound)
	got := captureStderr(t, func() { renderError(err, false) })
	if !strings.Contains(got, "not found on the local network (--local)") ||
		!strings.Contains(got, "Only local-network discovery is enabled with --local") {
		t.Errorf("local E002 advice missing:\n%s", got)
	}
	if strings.Contains(got, "still running. Both sides") {
		t.Errorf("generic server/update advice shown under --local:\n%s", got)
	}
}

package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/update"
	"github.com/polius/fsend/internal/version"
)

// withVersion sets the reported build version for the test.
func withVersion(t *testing.T, v string) {
	t.Helper()
	orig := version.Version
	version.Version = v
	t.Cleanup(func() { version.Version = orig })
}

// stubUpdateAvailable replaces the cache/network lookup.
func stubUpdateAvailable(t *testing.T, latest string, ok bool) {
	t.Helper()
	orig := updateAvailable
	t.Cleanup(func() { updateAvailable = orig })
	updateAvailable = func(context.Context, string) (string, bool) { return latest, ok }
}

// stubUpdateAnswer replaces the line the prompt reads.
func stubUpdateAnswer(t *testing.T, line string, eof, ok bool) {
	t.Helper()
	orig := readUpdateLine
	t.Cleanup(func() { readUpdateLine = orig })
	readUpdateLine = func(context.Context) (string, bool, bool) { return line, eof, ok }
}

// stubInstaller replaces the binary-ownership probe.
func stubInstaller(t *testing.T, by installer) {
	t.Helper()
	orig := detectInstaller
	t.Cleanup(func() { detectInstaller = orig })
	detectInstaller = func() installer { return by }
}

// No newer release: the prompt is silent and the transfer is untouched.
func TestOfferUpdate_NoNewerIsSilent(t *testing.T) {
	withVersion(t, "1.41.0")
	stubUpdateAvailable(t, "", false)
	stubUpdateAnswer(t, "y", false, true)

	var err error
	got := captureStderr(t, func() { err = offerUpdate(context.Background(), "sending") })
	if err != nil {
		t.Fatalf("offerUpdate: %v", err)
	}
	if got != "" {
		t.Errorf("printed with no newer release:\n%q", got)
	}
}

// The notice names both versions and the question names the pending action.
func TestOfferUpdate_DeclineContinues(t *testing.T) {
	for _, c := range []struct {
		action string
		wantQ  string
	}{
		{"sending", "[?] Update before sending?  [y/N] "},
		{"receiving", "[?] Update before receiving?  [y/N] "},
	} {
		withVersion(t, "1.41.0")
		stubUpdateAvailable(t, "1.43.0", true)
		stubUpdateAnswer(t, "n", false, true)

		var err error
		got := captureStderr(t, func() { err = offerUpdate(context.Background(), c.action) })
		if err != nil {
			t.Fatalf("%s: offerUpdate: %v", c.action, err)
		}
		for _, want := range []string{
			"[i] A newer version of fsend is available: v1.43.0 (you have v1.41.0).\n",
			c.wantQ,
			"Update anytime with: fsend --update\n",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("%s: missing %q in:\n%q", c.action, want, got)
			}
		}
	}
}

// Declining names the update route this installation can actually use.
func TestOfferUpdate_DeclineReminderPerInstaller(t *testing.T) {
	for _, c := range []struct {
		name     string
		by       installer
		want     string
		wantLink bool
	}{
		{"self-managed", installer{}, "Update anytime with: fsend --update", false},
		{"homebrew", installer{brew: true}, "Update anytime with: " + brewUpgrade, false},
		{"deb", installer{pkg: "deb"}, "Update anytime with the new .deb:", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			withVersion(t, "1.41.0")
			stubUpdateAvailable(t, "1.43.0", true)
			stubUpdateAnswer(t, "n", false, true)
			stubInstaller(t, c.by)
			var err error
			got := captureStderr(t, func() { err = offerUpdate(context.Background(), "sending") })
			if err != nil {
				t.Fatalf("offerUpdate: %v", err)
			}
			if !strings.Contains(got, c.want) {
				t.Errorf("missing %q in:\n%s", c.want, got)
			}
			if c.wantLink {
				// The link rides its own row so the reminder fits 80 columns.
				if !strings.Contains(got, "  "+update.ReleaseURL("1.43.0")+"\n") {
					t.Errorf("missing the link row in:\n%s", got)
				}
			}
		})
	}
}

// EOF is never consent, and neither is an empty line or any other word.
func TestOfferUpdate_OnlyExplicitYesConsents(t *testing.T) {
	for _, c := range []struct {
		name string
		line string
		eof  bool
		ok   bool
		want error
	}{
		{"enter", "", false, true, nil},
		{"n", "n", false, true, nil},
		{"word", "sure", false, true, nil},
		{"eof", "", true, true, nil},
		{"cancel", "", false, false, context.Canceled},
	} {
		t.Run(c.name, func(t *testing.T) {
			withVersion(t, "1.41.0")
			stubUpdateAvailable(t, "1.43.0", true)
			stubUpdateAnswer(t, c.line, c.eof, c.ok)
			var err error
			out := captureStderr(t, func() { err = offerUpdate(context.Background(), "sending") })
			if c.want == nil {
				if err != nil {
					t.Fatalf("err = %v, want nil (continue)", err)
				}
				if !strings.Contains(out, "Update anytime with:") {
					t.Errorf("decline did not print the update reminder:\n%s", out)
				}
				return
			}
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if strings.Contains(out, "Update anytime with:") {
				t.Errorf("cancel printed a decline reminder:\n%s", out)
			}
		})
	}
}

// A self-managed "yes" updates and then ends the run: the on-disk binary
// changed, so the user must start again.
func TestOfferUpdate_SelfManagedUpdatesThenStops(t *testing.T) {
	withVersion(t, "1.41.0")
	stubUpdateAvailable(t, "1.43.0", true)
	stubUpdateAnswer(t, "y", false, true)
	stubInstaller(t, installer{})
	_, ran := stubUpdate(t, "1.41.0", "1.43.0", false)

	var err error
	got := captureStderr(t, func() { err = offerUpdate(context.Background(), "sending") })
	if !errors.Is(err, errUpdateDone) {
		t.Fatalf("err = %v, want errUpdateDone", err)
	}
	for _, want := range []string{
		"Updating fsend 1.41.0 → 1.43.0",
		"Updated fsend — run fsend again to transfer.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if len(*ran) != 3 || (*ran)[2] != "1.43.0" {
		t.Errorf("installer not run for 1.43.0: %q", *ran)
	}
}

// Homebrew owns the binary: print its command and stop, never run it.
func TestOfferUpdate_HomebrewPrintsCommandThenStops(t *testing.T) {
	withVersion(t, "1.41.0")
	stubUpdateAvailable(t, "1.43.0", true)
	stubUpdateAnswer(t, "y", false, true)
	stubInstaller(t, installer{brew: true})

	var err error
	got := captureStderr(t, func() { err = offerUpdate(context.Background(), "sending") })
	if !errors.Is(err, errUpdateDone) {
		t.Fatalf("err = %v, want errUpdateDone", err)
	}
	for _, want := range []string{
		"This fsend is managed by Homebrew; update it with:",
		brewUpgrade,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Checking the latest release") {
		t.Errorf("ran fsend's own updater for a Homebrew install:\n%s", got)
	}
}

// A packaged install points at the release page and stops.
func TestOfferUpdate_PackagedPrintsLinkThenStops(t *testing.T) {
	withVersion(t, "1.41.0")
	stubUpdateAvailable(t, "1.43.0", true)
	stubUpdateAnswer(t, "y", false, true)
	stubInstaller(t, installer{pkg: "deb"})

	var err error
	got := captureStderr(t, func() { err = offerUpdate(context.Background(), "sending") })
	if !errors.Is(err, errUpdateDone) {
		t.Fatalf("err = %v, want errUpdateDone", err)
	}
	for _, want := range []string{
		"This fsend was installed from a .deb package.",
		update.ReleaseURL("1.43.0"),
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Checking the latest release") {
		t.Errorf("ran fsend's own updater for a packaged install:\n%s", got)
	}
}

// A failed install is a real error the caller must surface (E033), not a
// silent fall-through into the transfer.
func TestOfferUpdate_UpdateFailureIsReported(t *testing.T) {
	withVersion(t, "1.41.0")
	stubUpdateAvailable(t, "1.43.0", true)
	stubUpdateAnswer(t, "y", false, true)
	stubInstaller(t, installer{})
	stubUpdate(t, "1.41.0", "1.43.0", false)
	execInstaller = func(string, string, string) error { return errors.New("boom") }

	var err error
	got := captureStderr(t, func() { err = offerUpdate(context.Background(), "sending") })
	if !errors.Is(err, fserrors.ErrUpdateFailed) {
		t.Fatalf("err = %v, want wrapping ErrUpdateFailed", err)
	}
	if strings.Contains(got, "Updated fsend") {
		t.Errorf("claimed success after a failed install:\n%s", got)
	}
}

// The clean exit the prompt returns renders nothing and exits 0.
func TestErrUpdateDoneRendersCleanly(t *testing.T) {
	var code int
	got := captureStderr(t, func() { code = renderError(errUpdateDone, false) })
	if code != 0 {
		t.Errorf("exit = %d, want 0", code)
	}
	if got != "" {
		t.Errorf("printed for a completed update:\n%q", got)
	}
}

// The prompt gate: interactive-only, and never for a dev build.
func TestUpdatePromptEnabled_DevAndNonTTY(t *testing.T) {
	savedVersion := version.Version
	version.Version = "1.0.0"
	origIn, origErr := stdinIsTTY, stderrIsTTY
	stdinIsTTY, stderrIsTTY = func() bool { return true }, func() bool { return true }
	t.Cleanup(func() {
		version.Version = savedVersion
		stdinIsTTY, stderrIsTTY = origIn, origErr
	})

	if !updatePromptEnabled(&flags{}) {
		t.Fatal("plain interactive run must be eligible")
	}
	version.Version = "dev"
	if updatePromptEnabled(&flags{}) {
		t.Error("a dev build must not prompt")
	}
	version.Version = "1.0.0"
	stdinIsTTY = func() bool { return false }
	if updatePromptEnabled(&flags{}) {
		t.Error("non-TTY stdin must not prompt")
	}
	stdinIsTTY = func() bool { return true }
	stderrIsTTY = func() bool { return false }
	if updatePromptEnabled(&flags{}) {
		t.Error("non-TTY stderr must not prompt")
	}
}

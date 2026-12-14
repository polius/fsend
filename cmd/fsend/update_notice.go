package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/term"

	"github.com/polius/fsend/internal/update"
	"github.com/polius/fsend/internal/uxlog"
	"github.com/polius/fsend/internal/version"
)

// errUpdateDone ends a run after the user chose to update before the
// transfer. The prompt has already printed what to do (a fresh run for a
// self-managed build, the package manager's command otherwise), so
// renderError treats it as a clean exit with no message of its own.
var errUpdateDone = errors.New("update requested before transfer")

// stderrIsTTY reports whether the prompt can draw. A var so tests can
// drive updatePromptEnabled without a real terminal.
var stderrIsTTY = func() bool { return term.IsTerminal(int(os.Stderr.Fd())) }

// The seams below keep offerUpdate testable without a network, a
// terminal, or a package manager.
var (
	updateAvailable = func(_ context.Context, current string) (string, bool) {
		return update.Cached(current)
	}
	readUpdateLine  = readLineCtx
	detectInstaller = installedBy
)

// promptUpdate offers a newer release before the transfer begins. It is
// the only place the proactive update nudge runs.
//
// It is deliberately interactive-only: scripts, --quiet, --json, --yes,
// --local and non-TTY runs must never block waiting for an answer. When
// it is skipped, or the user declines, the transfer proceeds untouched
// and any real incompatibility is reported later by E034 at the
// handshake. A "yes" always ends this run (errUpdateDone): the on-disk
// binary is changing and the current process is still the old code.
func promptUpdate(ctx context.Context, f *flags, action string) error {
	if !updatePromptEnabled(f) {
		return nil
	}
	// Refresh the daily cache in the background, never before showing the
	// share code or prompt: offerUpdate only reads what is already cached.
	go update.Refresh(context.Background())
	return offerUpdate(ctx, action)
}

// updatePromptEnabled reports whether this run may stop to ask about an
// update. --local promises no outbound call, --yes is the "no prompts"
// switch for scripted receives, and --json owns a machine-readable
// contract; all three win over the TTY checks.
func updatePromptEnabled(f *flags) bool {
	if version.Version == "" || version.Version == "dev" {
		return false
	}
	return !f.quiet && !f.local && f.mode != modeLocal && !f.json && !f.yes &&
		stdinIsTTY() && stderrIsTTY()
}

// offerUpdate does the lookup and the prompt. It returns nil to mean
// "continue with the transfer": no newer release, or the user declined
// (including EOF, which is never consent). It returns errUpdateDone when
// the user said yes, and the wrapped error when an update was attempted
// and failed.
func offerUpdate(ctx context.Context, action string) error {
	latest, ok := updateAvailable(ctx, version.Version)
	if !ok {
		return nil
	}
	current := strings.TrimPrefix(version.Version, "v")
	uxlog.Status(uxlog.Info(), fmt.Sprintf(
		"A newer version of fsend is available: v%s (you have v%s).", latest, current))
	uxlog.Question("Update before "+action+"?", "[y/N]")

	line, eof, ok := readUpdateLine(ctx)
	if !ok {
		// Ctrl-C while the prompt waited. Cancel the run like any other
		// interrupted prompt rather than pretending the user said no.
		return context.Canceled
	}
	if eof || !isYes(line) {
		printUpdateReminder(latest)
		return nil
	}
	return applyUpdateChoice(latest)
}

// printUpdateReminder is the declined path's one line: how to update
// later, named for the installation that actually owns the binary so it
// never points at `fsend --update` where that refuses (E039).
func printUpdateReminder(latest string) {
	by := detectInstaller()
	switch {
	case by.brew:
		uxlog.Line("Update anytime with: " + uxlog.Code(brewUpgrade))
	case by.pkg != "":
		// Two rows: the link alone keeps the reminder under 80 columns.
		uxlog.Line("Update anytime with the new ." + by.pkg + ":")
		uxlog.Line(uxlog.Link(update.ReleaseURL(latest)))
	default:
		uxlog.Line("Update anytime with: " + uxlog.Code("fsend --update"))
	}
}

// isYes is the explicit consent the update prompt requires. An empty
// line, "n", or anything else continues the transfer on the old binary.
func isYes(line string) bool {
	return line == "y" || line == "yes"
}

// applyUpdateChoice carries out a "yes". fsend can replace its own binary
// only for a self-managed install; Homebrew and packaged installs are left
// to their package manager. Either way the run ends: the user chose to
// update before transferring.
func applyUpdateChoice(latest string) error {
	by := detectInstaller()
	switch {
	case by.brew:
		uxlog.Line("This fsend is managed by Homebrew; update it with:")
		uxlog.Line(uxlog.Code(brewUpgrade))
		return errUpdateDone
	case by.pkg != "":
		uxlog.Line("This fsend was installed from a ." + by.pkg + " package.")
		uxlog.Line("Install the new one from: " + uxlog.Link(update.ReleaseURL(latest)))
		return errUpdateDone
	}
	if err := runUpdateQuiet(false, false); err != nil {
		return err
	}
	uxlog.Status(uxlog.Check(), "Updated fsend — run fsend again to transfer.")
	return errUpdateDone
}

// printAvailable prints the "a newer release exists" notice, shared by
// `--update --check` so the two can never disagree: a neutral line naming
// both versions, and under it what to do about it on this installation.
func printAvailable(latest, current string) {
	head, action := availableNotice(latest, current, installedBy())
	uxlog.Status(uxlog.Info(), head)
	for _, row := range strings.Split(action, "\n") {
		uxlog.Line(row)
	}
}

// availableNotice words the notice for an installation of the given kind.
// The second part must name something that works: `fsend --update` refuses
// (E039) on a binary a package manager owns, so brew gets brew's command
// and a deb, rpm or apk install is pointed at the release page, where the
// new package is — the packages come from the release, not a repository,
// so there is no one command to run. The command is accented (the thing to
// type); the link shows what changed before updating. A newline in the
// action is a second row: Homebrew's command is long enough that the link
// on the same row would run past 80 columns.
func availableNotice(latest, current string, by installer) (head, action string) {
	head = fmt.Sprintf("fsend %s is available (you have %s)", latest, strings.TrimPrefix(current, "v"))
	link := uxlog.Link(update.ReleaseURL(latest))
	switch {
	case by.pkg != "":
		return head, "Install the new ." + by.pkg + ": " + link
	case by.brew:
		return head, uxlog.Code(brewUpgrade) + "\n" + whatsNew(latest)
	}
	return head, uxlog.Join(uxlog.Code("fsend --update"), link)
}

// whatsNew is the release link row shared by the notice and the update's
// own narration.
func whatsNew(latest string) string {
	return "what's new: " + uxlog.Link(update.ReleaseURL(latest))
}

// brewUpgrade updates a Homebrew install. `brew update` comes first on
// purpose: `brew upgrade` refreshes a third-party tap only if the last
// refresh is older than 24 hours (5 minutes when the argument is fully
// qualified), so right after a release it reads a stale cask and answers
// "already installed". The explicit update is the only form that always
// fetches — including when HOMEBREW_NO_AUTO_UPDATE is set. Keeping the
// fully qualified name also leaves the shorter window in place for anyone
// who runs the upgrade half alone.
const brewUpgrade = "brew update && brew upgrade polius/tap/fsend"

// installer says what owns the running binary, which decides how it is
// updated: Homebrew, a Linux package (pkg is "deb", "rpm" or "apk"), or —
// the zero value — fsend itself (the install script, a hand-placed binary,
// go install), where `fsend --update` works.
type installer struct {
	brew bool
	pkg  string
}

// installedBy inspects the running binary the same way runUpdate's
// refusals do (managedByHomebrew, packagedAs), so the notice and the
// refusal agree. An unreadable path counts as fsend's own.
func installedBy() installer {
	exe, err := os.Executable()
	if err != nil {
		return installer{}
	}
	return installerOf(resolveBinaryPath(exe))
}

// installerOf is installedBy for a given binary path.
func installerOf(binPath string) installer {
	if brewBuild || managedByHomebrew(binPath) {
		return installer{brew: true}
	}
	return installer{pkg: packagedAs(binPath)}
}

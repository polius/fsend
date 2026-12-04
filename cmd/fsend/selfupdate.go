package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/polius/fsend/internal/fserrors"
	"github.com/polius/fsend/internal/update"
	"github.com/polius/fsend/internal/uxlog"
	"github.com/polius/fsend/internal/version"
)

// The three steps of an update that leave the process — the release
// lookup, the installer's download and its run — are variables, so a test
// can drive runUpdate and read what it prints with no network and no
// installer.
var (
	latestRelease  = update.Latest
	fetchInstaller = update.FetchInstaller
	execInstaller  = runInstaller
)

// runUpdate replaces the running binary with the latest release by
// running that release's own installer (runInstaller, per-OS) pinned to
// the version and to the directory the binary lives in. fsend verifies
// the installer against the release checksums (and their signature when
// cosign is installed) before running it; the installer then verifies
// the archive, so the update path can never drift from a fresh install.
//
// check reports instead of installing: it shares the lookup and the
// wording, and stops before anything is written.
func runUpdate(check bool) error {
	// A brew build has self-update compiled out (see brew.go), so this
	// comes before the dev-build check: the message must name brew, not a
	// rebuild. --check is refused too — there is nothing to install.
	if brewBuild {
		return fmt.Errorf("%w: update it with: brew upgrade fsend", fserrors.ErrHomebrewManaged)
	}

	current := strings.TrimPrefix(version.Version, "v")
	if current == "" || current == "dev" {
		return fserrors.ErrUpdateDevBuild
	}

	binPath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("%w: locating the fsend binary: %v", fserrors.ErrUpdateFailed, err)
	}
	// Resolve symlinks — but only when the binary itself is one — so the
	// install lands on the real binary and an on-PATH
	// `~/.local/bin/fsend → /opt/fsend/fsend` link keeps working. Always
	// resolving would also rewrite symlinked directories (/var →
	// /private/var on macOS), handing the installer a physical prefix
	// that PATH spells differently: the installer then appends a
	// duplicate PATH line and warns about a shadow that isn't there.
	binPath = resolveBinaryPath(binPath)

	// The two refusals below exist to protect a write, so --check — which
	// only looks — is exempt from both.
	if !check {
		// A brew-managed binary must not be overwritten behind brew's back —
		// the Cellar file would diverge from the formula's metadata and the
		// next `brew upgrade` would fight it. Checked before any network work.
		if managedByHomebrew(binPath) {
			return fmt.Errorf("%w: update it with: brew upgrade fsend", fserrors.ErrHomebrewManaged)
		}
		if format := packagedAs(binPath); format != "" {
			return fmt.Errorf("%w: %s", fserrors.ErrHomebrewManaged, packageAdvice(format, false))
		}

		// The installers are per-user and refuse root (see scripts/install.*).
		// Mirror that here so the failure happens before any network work, with
		// an actionable message instead of an installer abort mid-update. The
		// same FSEND_ALLOW_ROOT opt-in applies: a root install (container,
		// appliance) must not become a dead end for --update. The env var
		// carries through to the installer re-run below, so it refuses only
		// once. Geteuid returns -1 on Windows, where the check does not apply.
		if os.Geteuid() == 0 && !rootOptIn() {
			return fserrors.ErrUpdateRootRefused
		}
	}

	// Narration is a neutral line: no glyph of its own (the gutter marks
	// outcomes), and the installer's own steps follow in the same form.
	uxlog.Status(uxlog.Info(), "Checking the latest release...")
	latest, err := latestRelease(context.Background())
	if err != nil {
		return fmt.Errorf("%w: could not look up the latest release: %v", fserrors.ErrUpdateFailed, err)
	}
	if !update.Newer(latest, current) {
		uxlog.Status(uxlog.Check(), fmt.Sprintf("fsend %s is already the latest version.", current))
		return nil
	}
	if check {
		printAvailable(latest, current)
		return nil
	}

	uxlog.Status(uxlog.Info(), fmt.Sprintf("Updating fsend %s → %s in %s", current, latest, filepath.Dir(binPath)))
	uxlog.Line("what's new: " + uxlog.Link(update.ReleaseURL(latest)))
	tmp, err := os.MkdirTemp("", "fsend-update-")
	if err != nil {
		return fmt.Errorf("%w: %v", fserrors.ErrUpdateFailed, err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	script, signed, err := fetchInstaller(context.Background(), latest, installerAsset, tmp)
	if err != nil {
		return fmt.Errorf("%w: verifying the installer: %v", fserrors.ErrUpdateFailed, err)
	}
	if signed {
		uxlog.Status(uxlog.Check(), "Release signature verified")
	} else {
		uxlog.Status(uxlog.Check(), "Installer checksum verified")
		uxlog.Note("Install cosign to also check the release signature")
	}
	if err := execInstaller(binPath, script, latest); err != nil {
		return fmt.Errorf("%w: %s", fserrors.ErrUpdateFailed, installerFailureDetail(err))
	}
	return nil
}

// installerFailureDetail phrases a failed installer run for a person:
// exec's bare "exit status 1" becomes "the installer exited with status
// 1". Anything else (no shell on PATH, say) passes through as-is.
func installerFailureDetail(err error) string {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return fmt.Sprintf("the installer exited with status %d", exit.ExitCode())
	}
	return err.Error()
}

// installerEnv pins the installer to version and to binPath's directory.
// An exported FSEND_VERSION, FSEND_PREFIX or PREFIX is dropped so a stale
// pin can't install an older release or land somewhere else. FSEND_UPDATE
// tells the installer this is an update: it drops its "currently
// installed" preamble and newcomer sign-off, which fsend already narrates.
func installerEnv(binPath, version string) []string {
	env := slices.DeleteFunc(slices.Clone(os.Environ()), func(e string) bool {
		return strings.HasPrefix(e, "FSEND_VERSION=") ||
			strings.HasPrefix(e, "FSEND_PREFIX=") ||
			strings.HasPrefix(e, "PREFIX=")
	})
	return append(env,
		"FSEND_VERSION=v"+strings.TrimPrefix(version, "v"),
		"FSEND_UPDATE=1",
		"FSEND_PREFIX="+filepath.Dir(binPath))
}

// rootOptIn reports whether the user explicitly accepted a root install
// or update via FSEND_ALLOW_ROOT — the escape hatch for single-user
// machines (containers, appliances) that have no other user. Same value
// semantics as FORCE_COLOR: empty, "0", or "false" means off.
func rootOptIn() bool {
	switch os.Getenv("FSEND_ALLOW_ROOT") {
	case "", "0", "false":
		return false
	}
	return true
}

// resolveBinaryPath resolves the executable's path through file
// symlinks, leaving it alone otherwise. See the call site in runUpdate
// for why directory symlinks must stay untouched.
func resolveBinaryPath(binPath string) string {
	if fi, err := os.Lstat(binPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		if resolved, rerr := filepath.EvalSymlinks(binPath); rerr == nil && resolved != "" {
			return resolved
		}
	}
	return binPath
}

// packageMarker is where the deb, rpm and apk packages record their format,
// relative to the binary's directory (see packaging/ and nfpms: in
// .goreleaser.yml).
const packageMarker = "../share/fsend/package-manager"

// packagedAs returns the package format ("deb", "rpm", "apk") that
// installed the binary at binPath, or "" when no package did.
func packagedAs(binPath string) string {
	b, err := os.ReadFile(filepath.Join(filepath.Dir(binPath), packageMarker))
	if err != nil {
		return ""
	}
	switch f := strings.TrimSpace(string(b)); f {
	case "deb", "rpm", "apk":
		return f
	}
	return ""
}

// packageAdvice says how to update (or, with remove, uninstall) a
// packaged fsend. The packages come from the GitHub release, not a
// repository, so an update means installing the newer package file.
func packageAdvice(format string, remove bool) string {
	if remove {
		switch format {
		case "deb":
			return "uninstall it with: sudo apt remove fsend"
		case "rpm":
			return "uninstall it with: sudo dnf remove fsend (or rpm -e fsend)"
		default:
			return "uninstall it with: sudo apk del fsend"
		}
	}
	return "it was installed from a ." + format + " package; update it by installing the new one from " +
		"https://github.com/polius/fsend/releases/latest"
}

// managedByHomebrew reports whether the (symlink-resolved) binary lives
// in a Homebrew prefix. Only brew is detected: its paths are unambiguous,
// and the project ships a brew tap so it's the real-world case — the
// curl script, go install, and hand-placed binaries stay self-managed.
func managedByHomebrew(binPath string) bool {
	for _, marker := range []string{"/Cellar/", "/Caskroom/", "/homebrew/", "/linuxbrew/"} {
		if strings.Contains(binPath, marker) {
			return true
		}
	}
	return false
}

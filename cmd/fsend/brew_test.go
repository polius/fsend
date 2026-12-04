//go:build brew

package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/polius/fsend/internal/fserrors"
)

// Brew owns the binary, so a brew build must refuse to update or remove it.
func TestBrewBuildDisablesSelfUpdate(t *testing.T) {
	for _, check := range []bool{false, true} {
		err := runUpdate(check)
		if !errors.Is(err, fserrors.ErrHomebrewManaged) {
			t.Fatalf("runUpdate(check=%v) = %v, want ErrHomebrewManaged", check, err)
		}
		if !strings.Contains(err.Error(), "brew upgrade fsend") {
			t.Errorf("runUpdate(check=%v) = %q, want it to name brew", check, err)
		}
	}
}

func TestBrewBuildDisablesUninstall(t *testing.T) {
	err := runUninstall(&flags{})
	if !errors.Is(err, fserrors.ErrHomebrewManaged) {
		t.Fatalf("runUninstall() = %v, want ErrHomebrewManaged", err)
	}
	if !strings.Contains(err.Error(), "brew uninstall fsend") {
		t.Errorf("runUninstall() = %q, want it to name brew", err)
	}
}

// The notice points at brew even for a path the runtime check misses.
func TestBrewBuildNoticePointsAtBrew(t *testing.T) {
	if got := installerOf("/usr/local/bin/fsend"); !got.brew {
		t.Fatalf("installerOf(/usr/local/bin/fsend) = %+v, want brew", got)
	}
}

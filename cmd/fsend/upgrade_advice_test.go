package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/polius/fsend/internal/fserrors"
)

func withInstaller(t *testing.T, by installer) {
	t.Helper()
	orig := detectInstaller
	detectInstaller = func() installer { return by }
	t.Cleanup(func() { detectInstaller = orig })
}

func TestUpgradeActionMatchesInstallMethod(t *testing.T) {
	cases := []struct {
		name       string
		by         installer
		wantClient []string
		wantPeer   []string
		wantNotice string
		deny       []string
	}{
		{
			name:       "self-managed",
			by:         installer{},
			wantClient: []string{"Update fsend", "fsend --update"},
			wantPeer:   []string{"Update both sides", "fsend --update"},
			wantNotice: "Run fsend --update.",
			deny:       []string{brewUpgrade, "releases/latest"},
		},
		{
			name:       "homebrew",
			by:         installer{brew: true},
			wantClient: []string{"with Homebrew", brewUpgrade},
			wantPeer:   []string{"Update both sides", brewUpgrade},
			wantNotice: brewUpgrade,
			deny:       []string{"fsend --update"},
		},
		{
			name:       "deb package",
			by:         installer{pkg: "deb"},
			wantClient: []string{"new .deb package", latestReleasePage},
			wantPeer:   []string{"Update both sides", latestReleasePage},
			wantNotice: "Install the new .deb package.",
			deny:       []string{"fsend --update", brewUpgrade},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withInstaller(t, tc.by)
			for _, check := range []struct {
				err  error
				want []string
			}{
				{fserrors.ErrClientTooOld, tc.wantClient},
				{fserrors.ErrIncompatibleVersion, tc.wantPeer},
			} {
				got := captureStderr(t, func() { renderError(check.err, false) })
				for _, want := range check.want {
					if !strings.Contains(got, want) {
						t.Errorf("%v output missing %q:\n%s", check.err, want, got)
					}
				}
				for _, deny := range tc.deny {
					if strings.Contains(got, deny) {
						t.Errorf("%v output unexpectedly contains %q:\n%s", check.err, deny, got)
					}
				}
			}
			if got := serverPairNotice(fmt.Errorf("%w: x", fserrors.ErrClientTooOld)); !strings.Contains(got, tc.wantNotice) {
				t.Errorf("serverPairNotice missing %q: %q", tc.wantNotice, got)
			}
		})
	}
}

func TestServerPairNotice_ServerTooOld(t *testing.T) {
	got := serverPairNotice(fmt.Errorf("%w: x", fserrors.ErrServerTooOld))
	for _, want := range []string{"server is too old", "Update the server", "fsend --connect"} {
		if !strings.Contains(got, want) {
			t.Errorf("serverPairNotice(ErrServerTooOld) missing %q: %q", want, got)
		}
	}
	if strings.Contains(got, "retrying") {
		t.Errorf("server too old must not say retrying: %q", got)
	}
}

//go:build brew

package main

// brewBuild marks a binary built for Homebrew (the formula passes
// -tags brew). Homebrew owns the binary and its version, so self-update
// and uninstall are disabled at compile time rather than guessed from the
// install path: Homebrew requires self-updating software to have that
// behaviour disabled, not merely guarded at runtime. The release archives,
// the install scripts and `go install` builds never carry this tag.
const brewBuild = true

//go:build brew

package main

// brewBuild marks a Homebrew build. Brew owns the binary, so self-update and
// uninstall are compiled out; Homebrew requires that, not a runtime check.
const brewBuild = true

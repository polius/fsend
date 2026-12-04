//go:build !brew

package main

// brewBuild is false for every binary fsend ships itself. Those still
// recognise a Homebrew-managed path at runtime (managedByHomebrew) so the
// tap's cask gets the right advice, but nothing is compiled out.
const brewBuild = false

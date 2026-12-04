//go:build !brew

package main

// brewBuild is false for every binary fsend ships itself; a Homebrew path is
// still recognised at runtime for the tap's cask.
const brewBuild = false

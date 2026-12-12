//go:build v5 && (amd64 || arm64)

package e2e

// buildTags is passed to the child `go build` so the fsend binary under
// test matches the test process.
const buildTags = "v5"

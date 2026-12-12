//go:build v5all

package e2e

// buildTags is passed to the child `go build`. v5all is test-only and
// allows the v5 integration to run on architectures outside the release
// guard for functional testing.
const buildTags = "v5 v5all"

//go:build !js

// Command fsend-wasm exposes pkg/fsend to browser JavaScript; it can only be
// built for js/wasm.
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "fsend-wasm must be built with GOOS=js GOARCH=wasm")
	os.Exit(1)
}

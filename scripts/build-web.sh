#!/bin/sh
# Build the browser library's WebAssembly engine into web/.
set -eu

root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
out="$root/web"
goroot=$(go env GOROOT)

GOOS=js GOARCH=wasm CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -buildid=" -o "$out/fsend.wasm" ./cmd/fsend-wasm
cp "$goroot/lib/wasm/wasm_exec.js" "$out/wasm_exec.js"
printf 'built %s/fsend.wasm and wasm_exec.js\n' "$out"

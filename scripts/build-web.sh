#!/bin/sh
# Build the browser client into internal/server/web so `fsend server`
# embeds and serves it at /browser/.
set -eu

root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
out="$root/internal/server/web"
goroot=$(go env GOROOT)

GOOS=js GOARCH=wasm CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -buildid=" -o "$out/fsend.wasm" ./cmd/fsend-wasm
cp "$goroot/lib/wasm/wasm_exec.js" "$out/wasm_exec.js"
printf 'built %s/fsend.wasm and wasm_exec.js\n' "$out"

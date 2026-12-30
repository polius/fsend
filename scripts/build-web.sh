#!/bin/sh
# Build the browser library's WebAssembly engine into web/ (or an output
# directory passed as the first argument).
set -eu

root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
out=${1:-"$root/web"}
cd "$root"
mkdir -p "$out"
goroot=$(go env GOROOT)

ldflags="-s -w -buildid="
if [ -n "${FSEND_VERSION:-}" ]; then
  ldflags="$ldflags -X github.com/polius/fsend/internal/version.Version=${FSEND_VERSION}"
  ldflags="$ldflags -X github.com/polius/fsend/internal/version.Commit=${FSEND_COMMIT:-unknown}"
  ldflags="$ldflags -X github.com/polius/fsend/internal/version.Date=${FSEND_DATE:-unknown}"
fi

GOOS=js GOARCH=wasm CGO_ENABLED=0 go build -trimpath -ldflags="$ldflags" -o "$out/fsend.wasm" ./cmd/fsend-wasm
cp "$goroot/lib/wasm/wasm_exec.js" "$out/wasm_exec.js"
printf 'built %s/fsend.wasm and wasm_exec.js\n' "$out"

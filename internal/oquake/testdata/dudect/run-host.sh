#!/bin/sh
# Native (non-Docker) dudect harness for boards/CI runners. Requires Go
# 1.27.x and a C compiler. QEMU timing is not valid; run this on the
# actual architecture.
set -eu
cd "$(dirname "$0")"
secs=${1:-120}
cflags=
if [ "$(go env GOARCH)" = 386 ]; then cflags=-msse2; fi
root=$(cd ../../../.. && pwd)
tmp=$(mktemp -d "${TMPDIR:-/tmp}/oquake-dudect-host.XXXXXX")
build="$root/.dudect-build-$$"
cleanup() { rm -rf "$tmp" "$build"; }
trap cleanup EXIT INT TERM

mkdir -p "$build"
cp export.go.txt "$build/export.go"
(cd "$root" && CGO_ENABLED=1 go build -buildmode=c-archive -tags v5 -o "$tmp/liboquake_go.a" "./$(basename "$build")/export.go")

run() {
  name=$1
  expected=$2
  defs=$3
  cc -O2 $cflags -DTIME_LIMIT_SECONDS="$secs" $defs -I. -I"$tmp" -o "$tmp/$name" harness.c "$tmp/liboquake_go.a" -lm
  set +e
  "$tmp/$name" >"$tmp/$name.log" 2>&1
  status=$?
  set -e
  echo "== $name (expect $expected) =="
  tail -n 2 "$tmp/$name.log"
  if [ "$expected" = diag ]; then
    if [ "$status" -ne 0 ] && [ "$status" -ne 1 ]; then
      echo "$name: dudect exited $status" >&2
      exit "$status"
    fi
    return 0
  fi
  if [ "$expected" = leak ]; then
    [ "$status" -eq 1 ] || { echo "$name: expected LEAKAGE_FOUND, exited $status" >&2; exit 1; }
  else
    [ "$status" -ne 1 ] || { echo "$name: reported leakage" >&2; exit 1; }
    [ "$status" -eq 0 ] || { echo "$name: exited $status" >&2; exit "$status"; }
  fi
}

run leaky leak "-DLEAKY_CONTROL"
run placebo clean "-DPLACEBO -DPAIR=0"
run same clean "-DPAIR=1"
run diff clean "-DPAIR=2"
run ct clean "-DPAIR=3"
run decaps diag "-DPAIR=1 -DDECAPS"
run decapsct clean "-DPAIR=3 -DDECAPS"
run expand diag "-DPAIR=1 -DEXPAND"
run expandct clean "-DPAIR=3 -DEXPAND"
run expandz clean "-DPAIR=4 -DEXPAND"

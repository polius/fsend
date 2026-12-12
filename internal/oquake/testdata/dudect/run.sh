#!/bin/sh
# dudect on OQUAKE.Finish: two successful, independent states (plain),
# an identical-state placebo, and a leaky branch control. The arm64
# dudect patch is the same as ../../../kemeleon/testdata/dudect.
#
# Usage: ./run.sh [seconds-per-target]   (default 180)
set -eu
cd "$(dirname "$0")"
secs=${1:-180}
only=${2:-}
cflags=
case "${DOCKER_DEFAULT_PLATFORM:-}" in *386*) cflags=-msse2;; esac
tag=oquake-dudect
tmp=$(mktemp -d "${TMPDIR:-/tmp}/oquake-dudect-src.XXXXXX")
had_base=no
if docker image inspect golang:1.27.5-bookworm >/dev/null 2>&1; then
  had_base=yes
fi
cleanup() {
  rm -rf "$tmp"
  docker rmi -f "$tag" >/dev/null 2>&1 || true
  if [ "$had_base" = no ]; then
    docker rmi -f golang:1.27.5-bookworm >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT INT TERM

mkdir -p "$tmp/internal/oquake" "$tmp/internal/mlbuaskem" "$tmp/internal/kemeleon" "$tmp/internal/pqkdf" "$tmp/cmd/dudect"
cp ../../oquake.go "$tmp/internal/oquake/"
cp ../../../mlbuaskem/mlbuaskem.go "$tmp/internal/mlbuaskem/"
cp ../../../kemeleon/kemeleon.go "$tmp/internal/kemeleon/"
cp ../../../pqkdf/pqkdf.go "$tmp/internal/pqkdf/"
cp export.go.txt "$tmp/cmd/dudect/export.go"
cp go.mod harness.c Dockerfile "$tmp/"
cp dudect.h "$tmp/"
docker build -q -t "$tag" "$tmp" >/dev/null

run() {
  name=$1
  expected=$2
  defs=$3
  echo "== $name (expect $expected) =="
  set +e
  docker run --rm -e GODEBUG=asyncpreemptoff=1 -e GOMAXPROCS=1 -e GOGC=100 \
    "$tag" sh -c "cc -O2 $cflags -DTIME_LIMIT_SECONDS=$secs $defs -I. -o /tmp/dudect_$name harness.c /work/liboquake_go.a -lm && /tmp/dudect_$name"
  status=$?
  set -e
  if [ "$expected" = leak ]; then
    if [ "$status" -ne 1 ]; then
      echo "$name: expected LEAKAGE_FOUND, exited $status" >&2
      exit 1
    fi
  else
    if [ "$status" -eq 1 ]; then
      echo "$name: reported leakage" >&2
      exit 1
    fi
    if [ "$status" -ne 0 ]; then
      echo "$name: dudect exited $status" >&2
      exit "$status"
    fi
  fi
}

want() { [ -z "$only" ] || [ "$only" = "$1" ]; }
if want leaky;  then run leaky  leak  "-DLEAKY_CONTROL"; fi
if want placebo; then run placebo clean "-DPLACEBO -DPAIR=0"; fi
if want layout; then run layout clean "-DPAIR=0"; fi
if want same;   then run same   clean "-DPAIR=1"; fi
if want diff;   then run diff   clean "-DPAIR=2"; fi
if want ct;     then run ct     clean "-DPAIR=3"; fi
if want decaps; then run decaps diag "-DPAIR=1 -DDECAPS"; fi
if want decapsct; then run decapsct clean "-DPAIR=3 -DDECAPS"; fi
if want expand; then run expand diag "-DPAIR=1 -DEXPAND"; fi
if want expandct; then run expandct clean "-DPAIR=3 -DEXPAND"; fi
if want expandz; then run expandz clean "-DPAIR=4 -DEXPAND"; fi

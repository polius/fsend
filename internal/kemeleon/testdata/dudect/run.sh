#!/bin/sh
# Runs dudect against this package's EncodeEk and DecodeEk.
#
# dudect is x86-only upstream (RDTSC), so dudect.h here is the upstream
# file at oreparaz/dudect dc269651fb2567e46755cfb2a13d3875592968b5
# with two guards: x86 intrinsics are included only on x86, and
# cpucycles() uses CLOCK_MONOTONIC_RAW elsewhere. The statistical
# tests are unchanged.
#
# Each target runs until the time limit or a verdict. A placebo run
# (both classes get identical data) must come back clean; otherwise the
# machine's noise is being read as leakage.
#
# Usage: ./run.sh [seconds-per-target]   (default 180)
set -eu
cd "$(dirname "$0")"
secs=${1:-180}
cflags=
if [ "$(go env GOARCH)" = 386 ]; then cflags=-msse2; fi
out=$(mktemp -d "${TMPDIR:-/tmp}/kemeleon-dudect.XXXXXX")
mkdir -p .build
trap 'rm -rf "$out" .build' EXIT INT TERM

cp export.go.txt .build/export.go
go build -buildmode=c-archive -tags kemeleon -o "$out/libkemeleon_go.a" ./.build/export.go

build() {
  name=$1
  shift
  cc -O2 $cflags -DTIME_LIMIT_SECONDS="$secs" "$@" -I. -I"$out" -o "$out/$name" harness.c "$out/libkemeleon_go.a" -lm
}

build leaky -DLEAKY_CONTROL
build enc_placebo -DPLACEBO
build enc_real
build dec_placebo -DPLACEBO -DDECODE_HARNESS
build dec_real -DDECODE_HARNESS

# expect <leak|clean> <name> <binary>
expect() {
  want=$1
  name=$2
  shift 2
  log="$out/$name.log"
  echo "== $name (expect $want) =="
  set +e
  "$@" >"$log" 2>&1
  status=$?
  set -e
  tail -n 2 "$log"
  if [ "$want" = leak ]; then
    if [ "$status" -ne 1 ]; then
      echo "$name: expected LEAKAGE_FOUND, exited $status" >&2
      exit 1
    fi
    return 0
  fi
  if [ "$status" -eq 1 ]; then
    echo "$name: placebo/real target reported leakage (see $log)" >&2
    exit 1
  fi
  if [ "$status" -ne 0 ]; then
    echo "$name: dudect exited $status" >&2
    exit "$status"
  fi
}

expect leak leaky "$out/leaky"
expect clean enc_placebo "$out/enc_placebo"
expect clean enc_real "$out/enc_real"
expect clean dec_placebo "$out/dec_placebo"
expect clean dec_real "$out/dec_real"

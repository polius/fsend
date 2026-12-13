#!/bin/sh
# Runs the Kemeleon dudect harness inside a linux/386 container, so the Go
# archive, C driver, and measured binary are all 32-bit and execute natively
# on an x86_64 kernel. Host-native `run.sh` is for the build machine; boards
# use `run-host.sh`.
#
# Usage: ./run-docker.sh [seconds-per-target]   (default 120)
set -eu
cd "$(dirname "$0")"
secs=${1:-120}
root=$(cd ../../../.. && pwd)
exec docker run --rm --platform linux/386 \
  -v "$root:/src" -w /src/internal/kemeleon/testdata/dudect \
  golang:1.27.5-bookworm ./run-host.sh "$secs"

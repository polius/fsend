#!/bin/sh
# ctgrind-style Memcheck for EncodeEk/DecodeEk, in a throwaway container.
#
# The C driver marks the 144 coin bytes as undefined, calls the Go
# c-archive, and Memcheck reports any branch or address that depends on
# them. Positive controls (a secret branch and a secret index) must be
# detected; a copy-only control must not be.
#
# Usage: ./run.sh
set -eu
cd "$(dirname "$0")"
tag=kemeleon-ctgrind
maxsf=${MAX_STACKFRAME:-200000000000}
tmp=$(mktemp -d "${TMPDIR:-/tmp}/kemeleon-ctgrind-src.XXXXXX")
out=$(mktemp -d "${TMPDIR:-/tmp}/kemeleon-ctgrind-out.XXXXXX")
had_base=no
if docker image inspect golang:1.27.5-bookworm >/dev/null 2>&1; then
  had_base=yes
fi
cleanup() {
  rm -rf "$tmp" "$out"
  docker rmi -f "$tag" >/dev/null 2>&1 || true
  if [ "$had_base" = no ]; then
    docker rmi -f golang:1.27.5-bookworm >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT INT TERM

mkdir -p "$tmp/internal/kemeleon" "$tmp/cmd/ctgrind"
cp ../../kemeleon.go "$tmp/internal/kemeleon/"
cp export.go.txt "$tmp/cmd/ctgrind/export.go"
cp go.mod harness_ct.c Dockerfile "$tmp/"
docker build -q -t "$tag" "$tmp" >/dev/null

for mode in noop branch index copy encode decode; do
  docker run --rm -v "$out:/vgout" \
    -e GODEBUG=asyncpreemptoff=1 -e GOMAXPROCS=1 -e GOGC=off \
    "$tag" valgrind --tool=memcheck --track-origins=yes --leak-check=no \
    --num-callers=40 --error-limit=no --max-stackframe=$maxsf \
    --xml=yes --xml-file="/vgout/$mode.xml" /work/ctgrind "$mode" \
    >/dev/null 2>&1 || true
done

python3 - "$out" <<'PY'
import sys
import xml.etree.ElementTree as ET

out = sys.argv[1]
expect = {
    "noop": {},
    "branch": {"UninitCondition": 1},
    "index": {"UninitValue": 1},
    "copy": {},
    "encode": {},
    "decode": {},
}
failed = False
for mode, want in expect.items():
    root = ET.parse(f"{out}/{mode}.xml").getroot()
    got = {}
    for e in root.findall("error"):
        if "client request" not in (e.findtext("auxwhat") or ""):
            continue
        kind = e.findtext("kind")
        got[kind] = got.get(kind, 0) + 1
    print(f"{mode:7s} client-request-origin errors: {got or 'none'}")
    if got != want:
        print(f"  FAIL: want {want or 'none'}")
        failed = True
if failed:
    sys.exit(1)
print("ctgrind: controls behaved as required; Kemeleon shows no secret-dependent branch or address")
PY

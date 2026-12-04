#!/usr/bin/env bash
# Points Formula/fsend.rb at a release tag: rewrites the url and the
# sha256 from that tag's source archive. Run after the tag is pushed;
# the brew workflow re-validates the formula on the commit that lands.
#
#   scripts/bump-formula.sh v1.19.0

set -euo pipefail

cd "$(dirname "$0")/.."

formula=Formula/fsend.rb

usage() { echo "usage: $0 <tag>   e.g. $0 v1.19.0" >&2; exit 2; }

[ $# -eq 1 ] || usage
tag=${1#v}
# Semver only: the archive URL and the formula's version both come from it.
[[ $tag =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || usage

[ -f "$formula" ] || { echo "$0: $formula not found" >&2; exit 1; }

url="https://github.com/polius/fsend/archive/refs/tags/v${tag}.tar.gz"

if command -v sha256sum >/dev/null 2>&1; then
    sum() { sha256sum | cut -d' ' -f1; }
else
    sum() { shasum -a 256 | cut -d' ' -f1; }
fi

echo "==> fetching $url" >&2
sha=$(curl -fsSL "$url" | sum) || {
    echo "$0: could not fetch $url — is the tag pushed?" >&2
    exit 1
}

tmp=$(mktemp)
trap 'rm -f "$tmp"' EXIT

sed -e "s|^  url \".*\"$|  url \"${url}\"|" \
    -e "s|^  sha256 \".*\"$|  sha256 \"${sha}\"|" \
    "$formula" >"$tmp"

if cmp -s "$formula" "$tmp"; then
    echo "==> $formula already points at v${tag}" >&2
    exit 0
fi

mv "$tmp" "$formula"
echo "==> $formula now points at v${tag}" >&2
echo "    sha256 ${sha}" >&2

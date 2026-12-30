#!/bin/sh
# Build the deterministic browser-library release archive under build/.
# Called by GoReleaser's before hook with version metadata.
set -eu

if [ "$#" -ne 4 ]; then
  echo "usage: $0 VERSION COMMIT DATE EPOCH" >&2
  exit 2
fi
version=$1
commit=$2
date=$3
epoch=$4

root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$root"
stage_parent="$root/build"
stage="$stage_parent/fsend-web"
archive="$stage_parent/fsend-web_${version}.tar.gz"

rm -rf "$stage" "$archive"
mkdir -p "$stage/vendor"

FSEND_VERSION="$version" FSEND_COMMIT="$commit" FSEND_DATE="$date" \
  "$root/scripts/build-web.sh" "$stage"
cp "$root/web/fsend.js" "$stage/fsend.js"
cp "$root/web/fsend-worker.js" "$stage/fsend-worker.js"
cp "$root/web/vendor/client-zip.min.js" "$stage/vendor/client-zip.min.js"
cp "$root/web/vendor/README.md" "$stage/vendor/README.md"
cp "$root/docs/browser.md" "$stage/README.md"
cp "$root/LICENSE" "$stage/LICENSE"

# Package with fixed metadata and order so rebuilding the tag produces the
# same bytes (the snapshot job checks checksums across two runs).
python3 - "$stage_parent" "$stage" "$archive" "$epoch" <<'PY'
import gzip
import os
import sys
import tarfile

parent, stage, archive, epoch = sys.argv[1], sys.argv[2], sys.argv[3], int(sys.argv[4])
entries = []
for root, dirs, files in os.walk(stage):
    dirs.sort()
    files.sort()
    entries.append((root, True))
    entries.extend((os.path.join(root, name), False) for name in files)
entries.sort(key=lambda item: os.path.relpath(item[0], parent))

with open(archive, "wb") as raw:
    with gzip.GzipFile(filename="", mode="wb", fileobj=raw, mtime=epoch, compresslevel=9) as gz:
        with tarfile.open(fileobj=gz, mode="w", format=tarfile.USTAR_FORMAT) as tf:
            for path, is_dir in entries:
                arcname = os.path.relpath(path, parent)
                info = tf.gettarinfo(path, arcname=arcname)
                info.mtime = epoch
                info.uid = 0
                info.gid = 0
                info.uname = ""
                info.gname = ""
                info.mode = 0o755 if is_dir else 0o644
                if is_dir:
                    tf.addfile(info)
                else:
                    with open(path, "rb") as fh:
                        tf.addfile(info, fh)
PY
rm -rf "$stage"
printf 'built %s\n' "$archive"

#!/usr/bin/env sh
# End-to-end smoke test for scripts/install.sh: builds a fake release
# tree, serves it over local HTTP, and asserts the installer's behavior
# (latest/pinned resolution, checksum verification, install location,
# PATH handling, flags, root installs).
#
# Runs locally and in CI. The installer is pointed at the local server
# via FSEND_RELEASE_BASE_URL, so no network and no real release is used.
#
# Usage: sh scripts/smoke-install.sh [--with-root-test] [--with-busybox-test]
set -eu

WITH_ROOT=0
WITH_BUSYBOX=0
for arg in "$@"; do
    case "$arg" in
        --with-root-test) WITH_ROOT=1 ;;
        --with-busybox-test) WITH_BUSYBOX=1 ;;
        *) printf 'smoke: unknown flag: %s\n' "$arg" >&2; exit 2 ;;
    esac
done

HERE=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
INSTALLER="$HERE/install.sh"
VER=9.9.9

WORK="$(mktemp -d "${TMPDIR:-/tmp}/fsend-smoke.XXXXXXXX")"
SERVER_PID=""
cleanup() {
    if [ -n "$SERVER_PID" ]; then
        kill "$SERVER_PID" 2>/dev/null || true
        wait "$SERVER_PID" 2>/dev/null || true
    fi
    rm -rf "$WORK"
}
trap cleanup EXIT

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
pass() { PASS=$((PASS + 1)); printf 'ok   %s\n' "$1"; }
PASS=0

for tool in python3 curl tar; do
    command -v "$tool" >/dev/null 2>&1 \
        || { printf 'smoke: missing %s — skipping\n' "$tool" >&2; exit 0; }
done

# --- fixture release ------------------------------------------------------
os="$(uname -s | tr '[:upper:]' '[:lower:]')"
arch="$(uname -m)"
case "$arch" in
    x86_64|amd64) arch=amd64 ;;
    arm64|aarch64) arch=arm64 ;;
    *) printf 'smoke: unsupported arch %s — skipping\n' "$arch" >&2; exit 0 ;;
esac
case "$os" in
    linux|darwin) ;;
    *) printf 'smoke: unsupported os %s — skipping\n' "$os" >&2; exit 0 ;;
esac

FIX="$WORK/fixture"
ARCHIVE="fsend_${VER}_${os}_${arch}.tar.gz"
mkdir -p "$FIX/download/v$VER" "$FIX/latest/download"
cat > "$FIX/fsend" <<EOF
#!/bin/sh
if [ "\${1:-}" = "--receive" ]; then
    printf 'stub receiving %s\n' "\${FSEND_CODE:-}"
    exit 0
fi
printf 'fsend $VER (smoke)\n'
EOF
chmod 755 "$FIX/fsend"
tar -czf "$FIX/download/v$VER/$ARCHIVE" -C "$FIX" fsend
(
    cd "$FIX/download/v$VER" \
        && { sha256sum "$ARCHIVE" 2>/dev/null || shasum -a 256 "$ARCHIVE"; }
) > "$FIX/download/v$VER/checksums.txt"

# The busybox scenario installs from inside an Alpine container, which
# asks for LINUX archives while the fixture targets the host's os/arch —
# add the missing linux ones. On a linux host the host archive IS the
# linux archive: skip it, a duplicated line would break the checksum
# lookup. (A tar of a shell stub is tiny.)
if [ "$WITH_BUSYBOX" = "1" ]; then
    for A in amd64 arm64; do
        name="fsend_${VER}_linux_${A}.tar.gz"
        [ "$name" = "$ARCHIVE" ] && continue
        tar -czf "$FIX/download/v$VER/$name" -C "$FIX" fsend
        (
            cd "$FIX/download/v$VER" \
                && { sha256sum "$name" 2>/dev/null || shasum -a 256 "$name"; }
        ) >> "$FIX/download/v$VER/checksums.txt"
    done
fi
cp "$FIX/download/v$VER/checksums.txt" "$FIX/latest/download/checksums.txt"

# --- local release server --------------------------------------------------
PORT=18763
while ! python3 -c "import socket;s=socket.socket();s.bind(('127.0.0.1',$PORT));s.close()" 2>/dev/null; do
    PORT=$((PORT + 1))
    [ "$PORT" -gt 18800 ] && fail "no free port found"
done
python3 -m http.server "$PORT" --bind 127.0.0.1 --directory "$FIX" >/dev/null 2>&1 &
SERVER_PID=$!
for _ in 1 2 3 4 5 6 7 8 9 10; do
    curl -fsS -o /dev/null "http://127.0.0.1:$PORT/latest/download/checksums.txt" 2>/dev/null && break
    sleep 0.3
done
BASE="http://127.0.0.1:$PORT"

# Runs the installer fully isolated: fixed PATH (no cosign, no host junk),
# per-scenario HOME, /bin/sh as the shell so rc handling is deterministic.
SMOKE_PATH=/usr/bin:/bin
EXTRA_ENV=""
run_installer() {
    _home="$1"
    shift
    # shellcheck disable=SC2086  # EXTRA_ENV is deliberate word splitting
    env -i PATH="$SMOKE_PATH" HOME="$_home" SHELL=/bin/sh \
        FSEND_RELEASE_BASE_URL="$BASE" $EXTRA_ENV \
        sh "$INSTALLER" "$@"
}

# 1. fresh default install: resolves "latest", verifies, installs, writes rc.
H1="$WORK/home1"
mkdir -p "$H1"
if [ -w /usr/local/bin ]; then
    # Don't pollute the host; default-prefix selection is asserted in CI.
    run_installer "$H1" -p "$H1/.local/bin" >"$WORK/out1" 2>&1 \
        || { cat "$WORK/out1" >&2; fail "scenario1: installer failed"; }
    [ -x "$H1/.local/bin/fsend" ] || fail "scenario1: binary not installed"
else
    run_installer "$H1" >"$WORK/out1" 2>&1 \
        || { cat "$WORK/out1" >&2; fail "scenario1: installer failed"; }
    [ -x "$H1/.local/bin/fsend" ] || fail "scenario1: binary not at \$HOME/.local/bin"
fi
grep -q "✓ checksum verified" "$WORK/out1" || fail "scenario1: no verification line"
grep -q "fsend v$VER installed" "$WORK/out1" || fail "scenario1: no outro line"
grep -qF "export PATH=\"$H1/.local/bin:\$PATH\"" "$H1/.profile" \
    || fail "scenario1: PATH line not appended to .profile"
# A step is narration: an empty gutter, text from column 2, never a marker
# of its own (the binary's grid has six glyphs; a step is none of them).
grep -q "^  installing fsend v$VER " "$WORK/out1" || fail "scenario1: step line not in column 2"
if grep -q '^[›>] ' "$WORK/out1"; then fail "scenario1: a step marker is back"; fi
pass "fresh install: latest resolution, checksum, rc PATH line, outro"

# 2. pinned version, with and without the v prefix.
H2="$WORK/home2"
mkdir -p "$H2"
run_installer "$H2" -p "$H2/bin" -v "$VER" >"$WORK/out2" 2>&1 \
    || { cat "$WORK/out2" >&2; fail "scenario2: pinned $VER failed"; }
[ -x "$H2/bin/fsend" ] || fail "scenario2: pinned install missing"
run_installer "$H2" -p "$H2/bin2" --version "v$VER" >"$WORK/out2b" 2>&1 \
    || { cat "$WORK/out2b" >&2; fail "scenario2: v-prefixed install failed"; }
[ -x "$H2/bin2/fsend" ] || fail "scenario2: v-prefixed install missing"
pass "pinned versions ($VER and v$VER)"

# 3. --no-modify-path leaves rc files alone.
H3="$WORK/home3"
mkdir -p "$H3"
run_installer "$H3" -p "$H3/bin" -n >"$WORK/out3" 2>&1 \
    || { cat "$WORK/out3" >&2; fail "scenario3: installer failed"; }
[ -x "$H3/bin/fsend" ] || fail "scenario3: install missing"
[ ! -e "$H3/.profile" ] || fail "scenario3: rc written despite --no-modify-path"
pass "--no-modify-path skips rc files"

# 4. FSEND_PREFIX env is honored.
H4="$WORK/home4"
mkdir -p "$H4"
EXTRA_ENV="FSEND_PREFIX=$H4/bin"
run_installer "$H4" >"$WORK/out4" 2>&1 \
    || { cat "$WORK/out4" >&2; fail "scenario4: installer failed"; }
EXTRA_ENV=""
[ -x "$H4/bin/fsend" ] || fail "scenario4: FSEND_PREFIX ignored"
pass "FSEND_PREFIX env honored"

# 5. upgrade awareness: a second run reports what's already installed.
H5="$WORK/home5"
mkdir -p "$H5"
run_installer "$H5" -p "$H5/bin" >/dev/null 2>&1 || fail "scenario5: first install failed"
SMOKE_PATH="$H5/bin:/usr/bin:/bin"
run_installer "$H5" -p "$H5/bin" >"$WORK/out5" 2>&1 \
    || { cat "$WORK/out5" >&2; fail "scenario5: reinstall failed"; }
SMOKE_PATH=/usr/bin:/bin
grep -q "currently installed: fsend $VER (smoke)" "$WORK/out5" \
    || fail "scenario5: no 'currently installed' line on reinstall"
# ...but a `fsend --update` re-run (FSEND_UPDATE=1) drops that preamble and
# the newcomer sign-off: fsend's own narration already named both versions,
# and the pointers are for someone who has never run fsend.
SMOKE_PATH="$H5/bin:/usr/bin:/bin"
EXTRA_ENV="FSEND_UPDATE=1"
run_installer "$H5" -p "$H5/bin" >"$WORK/out5b" 2>&1 \
    || { cat "$WORK/out5b" >&2; fail "scenario5: FSEND_UPDATE run failed"; }
EXTRA_ENV=""
SMOKE_PATH=/usr/bin:/bin
grep -q "currently installed" "$WORK/out5b" \
    && fail "scenario5: FSEND_UPDATE kept the 'currently installed' preamble"
grep -q "all options" "$WORK/out5b" \
    && fail "scenario5: FSEND_UPDATE kept the newcomer sign-off"
grep -q "installed" "$WORK/out5b" \
    || fail "scenario5: FSEND_UPDATE dropped the install confirmation too"
pass "reinstall reports currently installed version; FSEND_UPDATE=1 trims it"

# 5b. the new binary is staged inside the prefix and renamed over the old
# one: nothing staged is left behind, and a copy that fails midway leaves
# the old binary in place (a plain mv from a tmpfs /tmp deletes it first).
staged_left() { for _f in "$H5/bin"/.fsend.new.*; do [ -e "$_f" ] && return 0; done; return 1; }
staged_left && fail "scenario5b: staged file left in the prefix"
[ -x "$H5/bin/fsend" ] || fail "scenario5b: installed binary not executable"
printf '#!/bin/sh\necho old-fsend\n' > "$H5/bin/fsend"
chmod 755 "$H5/bin/fsend"
mkdir -p "$WORK/failcp"
printf '#!/bin/sh\nexit 1\n' > "$WORK/failcp/cp"
chmod 755 "$WORK/failcp/cp"
SMOKE_PATH="$WORK/failcp:/usr/bin:/bin"
run_installer "$H5" -p "$H5/bin" -v "$VER" >"$WORK/out5c" 2>&1 \
    && fail "scenario5b: install with a failing copy succeeded"
SMOKE_PATH=/usr/bin:/bin
[ "$("$H5/bin/fsend")" = old-fsend ] || fail "scenario5b: failed install did not keep the old binary"
staged_left && fail "scenario5b: failed install left a staged file"
pass "binary staged in the prefix and renamed; a failed copy keeps the old one"

# 6. GitHub Actions: install dir lands in $GITHUB_PATH.
H6="$WORK/home6"
GHFILE="$WORK/ghpath"
mkdir -p "$H6"
: > "$GHFILE"
EXTRA_ENV="GITHUB_ACTIONS=true GITHUB_PATH=$GHFILE"
run_installer "$H6" -p "$H6/bin" >"$WORK/out6" 2>&1 \
    || { cat "$WORK/out6" >&2; fail "scenario6: installer failed"; }
EXTRA_ENV=""
grep -qF "$H6/bin" "$GHFILE" || fail "scenario6: \$GITHUB_PATH not populated"
pass "GITHUB_PATH populated in Actions"

# 7. flag handling.
H7="$WORK/home7"
mkdir -p "$H7"
run_installer "$H7" -v >"$WORK/out7a" 2>&1 && fail "scenario7: -v without value accepted"
run_installer "$H7" --bogus >"$WORK/out7b" 2>&1 && fail "scenario7: unknown flag accepted"
run_installer "$H7" a/b >"$WORK/out7c" 2>&1 && fail "scenario7: a path accepted as a code"
run_installer "$H7" abc-defg-hjk xyz-pqrs-tuv >"$WORK/out7f" 2>&1 && fail "scenario7: two codes accepted"
run_installer "$H7" -h >"$WORK/out7d" 2>&1 || fail "scenario7: -h failed"
run_installer "$H7" -p "$H7/bin" -v "$VER" --verbose >"$WORK/out7e" 2>&1 \
    || { cat "$WORK/out7e" >&2; fail "scenario7: --verbose run failed"; }
grep -q "downloading fsend_" "$WORK/out7e" || fail "scenario7: --verbose hides the steps"
pass "flag handling (missing value, unknown flag, stray positionals, -h, --verbose)"

# 13. a share code: install, then receive it with the fresh binary (its
# prompt needs the terminal, which CI lacks: then the command to run is
# printed instead). Either way, the PATH line for this shell is shown.
H13="$WORK/home13"
mkdir -p "$H13"
run_installer "$H13" -p "$H13/bin" -v "$VER" abc-defg-hjk >"$WORK/out13" 2>&1 \
    || { cat "$WORK/out13" >&2; fail "scenario13: install with a code failed"; }
[ -x "$H13/bin/fsend" ] || fail "scenario13: binary not installed"
if ( : </dev/tty ) 2>/dev/null; then
    grep -q "stub receiving abc-defg-hjk" "$WORK/out13" || { cat "$WORK/out13" >&2; fail "scenario13: the code was not received"; }
else
    grep -q "fsend abc-defg-hjk" "$WORK/out13" || { cat "$WORK/out13" >&2; fail "scenario13: no command to receive"; }
fi
grep -qF "To use it in this shell: export PATH=\"$H13/bin:\$PATH\"" "$WORK/out13" \
    || { cat "$WORK/out13" >&2; fail "scenario13: no PATH line for this shell"; }
grep -q "fsend <path>" "$WORK/out13" && fail "scenario13: newcomer pointers instead of receiving"
pass "share code: installs, then receives (or says how), PATH line for this shell"

# 8. root install and update (needs passwordless sudo). Both run with no
# opt-in and no warning: root is just another user to the installer.
if [ "$WITH_ROOT" = "1" ]; then
    if sudo -n true 2>/dev/null; then
        # The redirect is performed by our shell (not sudo) on purpose: we
        # want the installer's output captured for assertion.
        # shellcheck disable=SC2024
        sudo -n env PATH=/usr/bin:/bin HOME=/root FSEND_RELEASE_BASE_URL="$BASE" \
            sh "$INSTALLER" -p "$WORK/rootbin" -v "$VER" >"$WORK/root" 2>&1 \
            || { cat "$WORK/root" >&2; fail "scenario8: root install failed"; }
        [ -x "$WORK/rootbin/fsend" ] || fail "scenario8: root install missing"
        grep -q "fsend v$VER installed" "$WORK/root" \
            || { cat "$WORK/root" >&2; fail "scenario8: root install did not finish"; }
        if grep -qE "FSEND_ALLOW_ROOT|refusing to run as root|installing as root" "$WORK/root"; then
            cat "$WORK/root" >&2
            fail "scenario8: root install still asks for an opt-in"
        fi
        # The second run is the path `fsend --update` takes: same prefix,
        # FSEND_UPDATE=1, must update in place just as quietly.
        # shellcheck disable=SC2024
        sudo -n env PATH=/usr/bin:/bin HOME=/root FSEND_RELEASE_BASE_URL="$BASE" \
            FSEND_UPDATE=1 sh "$INSTALLER" -p "$WORK/rootbin" -v "$VER" >"$WORK/root-update" 2>&1 \
            || { cat "$WORK/root-update" >&2; fail "scenario8: root update failed"; }
        [ -x "$WORK/rootbin/fsend" ] || fail "scenario8: root update removed the binary"
        grep -q "fsend v$VER installed" "$WORK/root-update" \
            || { cat "$WORK/root-update" >&2; fail "scenario8: root update did not finish"; }
        if grep -qE "FSEND_ALLOW_ROOT|refusing to run as root|installing as root" "$WORK/root-update"; then
            cat "$WORK/root-update" >&2
            fail "scenario8: root update still asks for an opt-in"
        fi
        # The installs ran as root: they left root-owned files the
        # user-level EXIT trap cannot remove. Reap them with sudo now.
        sudo -n rm -rf "$WORK/rootbin"
        pass "root install and update work without an opt-in or warning"
    else
        printf 'smoke: no passwordless sudo — skipping root test\n' >&2
    fi
fi

# 9. busybox (alpine) via docker: the wget fallback path, ash semantics,
# and a real install as root. Skips when docker is unavailable. On Linux
# the container shares the host network; on macOS Docker Desktop reaches
# the host via host.docker.internal.
if [ "$WITH_BUSYBOX" = "1" ]; then
    if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
        case "$(uname -s)" in
            Darwin) net=""; dbase="http://host.docker.internal:$PORT" ;;
            *) net="--network host"; dbase="$BASE" ;;
        esac
        # The container's default user is root: the install must just work.
        # shellcheck disable=SC2086  # $net is empty on macOS Docker Desktop
        docker run --rm $net -v "$HERE:/src:ro" -e FSEND_RELEASE_BASE_URL="$dbase" \
            alpine:latest sh -c "sh /src/install.sh -p /tmp/fsend-root -v '$VER' \
                && /tmp/fsend-root/fsend --version | grep -q 'fsend $VER'" \
            >"$WORK/busybox-root" 2>&1 \
            || { cat "$WORK/busybox-root" >&2; fail "busybox: root install failed or binary broken"; }
        if grep -qE "FSEND_ALLOW_ROOT|refusing to run as root|installing as root" "$WORK/busybox-root"; then
            cat "$WORK/busybox-root" >&2
            fail "busybox: root install still asks for an opt-in"
        fi
        # Then a real per-user install: busybox wget (no curl in alpine),
        # ash semantics, rc write, and a binary that runs. The seam env
        # above also empties the installer's curl-only HTTPS pin, so a
        # second run goes through real GitHub with no seam — the exact
        # command path a user takes — proving the wget flag set is
        # accepted by the real busybox wget.
        cat > "$WORK/busybox-user.sh" <<EOF
adduser -D user >/dev/null
su user -c 'export HOME=/home/user SHELL=/bin/sh FSEND_RELEASE_BASE_URL=$dbase; sh /src/install.sh -v $VER'
/home/user/.local/bin/fsend --version
grep -qF 'export PATH="/home/user/.local/bin:\$PATH"' /home/user/.profile
su user -c 'export HOME=/home/user SHELL=/bin/sh; sh /src/install.sh -p /tmp/fsend-real -n'
/tmp/fsend-real/fsend --version | grep -qE '^fsend [0-9]+\.[0-9]+\.[0-9]+'
EOF
        # shellcheck disable=SC2086  # $net is empty on macOS Docker Desktop
        docker run --rm $net -v "$HERE:/src:ro" -v "$WORK:/work:ro" \
            alpine:latest sh /work/busybox-user.sh >"$WORK/busybox-out" 2>&1 \
            || { cat "$WORK/busybox-out" >&2; fail "busybox: install failed"; }
        pass "busybox (alpine): root install + wget-path install + rc line + real-flags guard"
    else
        printf 'smoke: docker unavailable — skipping busybox test\n' >&2
    fi
fi

# 11. a Homebrew-managed binary at the destination is never overwritten.
H11="$WORK/home11"
mkdir -p "$H11/bin" "$WORK/Cellar/fsend/1.0/bin"
printf '#!/bin/sh\n' > "$WORK/Cellar/fsend/1.0/bin/fsend"
ln -s "$WORK/Cellar/fsend/1.0/bin/fsend" "$H11/bin/fsend"
run_installer "$H11" -p "$H11/bin" -v "$VER" >"$WORK/out11" 2>&1 \
    && { cat "$WORK/out11" >&2; fail "scenario11: overwrote a brew-managed binary"; }
grep -q "managed by Homebrew" "$WORK/out11" || { cat "$WORK/out11" >&2; fail "scenario11: no Homebrew refusal"; }
[ -L "$H11/bin/fsend" ] || fail "scenario11: brew symlink replaced"
pass "Homebrew-managed binary left alone"

# 12. with cosign on PATH the signature gates the install (stub cosign:
# the real one needs a Sigstore-signed fixture).
H12="$WORK/home12"
mkdir -p "$H12" "$WORK/cosign-ok" "$WORK/cosign-bad"
printf '#!/bin/sh\nexit 0\n' > "$WORK/cosign-ok/cosign"
printf '#!/bin/sh\nexit 1\n' > "$WORK/cosign-bad/cosign"
chmod 755 "$WORK/cosign-ok/cosign" "$WORK/cosign-bad/cosign"
BUNDLE="$FIX/download/v$VER/checksums.txt.sigstore.json"
printf '{}' > "$BUNDLE"
SMOKE_PATH="$WORK/cosign-ok:/usr/bin:/bin"
run_installer "$H12" -p "$H12/ok" >"$WORK/out12a" 2>&1 \
    || { cat "$WORK/out12a" >&2; fail "scenario12: signed install failed"; }
grep -q "checksum and signature verified" "$WORK/out12a" || fail "scenario12: signature not reported"
SMOKE_PATH="$WORK/cosign-bad:/usr/bin:/bin"
run_installer "$H12" -p "$H12/bad" -v "$VER" >"$WORK/out12b" 2>&1 \
    && { cat "$WORK/out12b" >&2; fail "scenario12: bad signature installed"; }
grep -q "signature verification failed" "$WORK/out12b" || fail "scenario12: no signature error"
[ ! -e "$H12/bad/fsend" ] || fail "scenario12: binary installed despite bad signature"
rm -f "$BUNDLE"
SMOKE_PATH="$WORK/cosign-ok:/usr/bin:/bin"
run_installer "$H12" -p "$H12/unsigned" -v "$VER" >"$WORK/out12c" 2>&1 \
    || { cat "$WORK/out12c" >&2; fail "scenario12: unsigned release refused"; }
grep -q "publishes no signature" "$WORK/out12c" || fail "scenario12: unsigned release not flagged"
SMOKE_PATH=/usr/bin:/bin
pass "cosign: good signature reported, bad refused, unsigned flagged"

# 10. a corrupted archive is rejected by the checksum. Runs after every
# scenario that installs: it poisons the shared fixture archive.
H10="$WORK/home10"
mkdir -p "$H10"
printf 'X' | dd of="$FIX/download/v$VER/$ARCHIVE" bs=1 seek=50 conv=notrunc 2>/dev/null
run_installer "$H10" -p "$H10/bin" -v "$VER" >"$WORK/out10" 2>&1 \
    && { cat "$WORK/out10" >&2; fail "scenario10: corrupt archive installed"; }
grep -q "checksum mismatch" "$WORK/out10" || fail "scenario10: no checksum mismatch error"
pass "corrupted archive rejected by checksum"

printf '%d scenario(s) passed\n' "$PASS"

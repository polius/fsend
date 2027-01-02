#!/usr/bin/env bash
#
# Drives a scripted two-pane (sender / receiver) fsend transfer, used to
# record the README demo (see record-svg.sh). Everything runs locally and
# offline: an isolated fsend pairing server on loopback, two tmux panes,
# and a background "director" that types the commands, scrapes the dynamic
# share code out of the sender pane, and pastes it into the receiver.
#
# Usage:
#   scripts/preview/demo.sh          # set up + play in one terminal (manual preview)
#   scripts/preview/demo.sh setup    # build, start server, build the tmux session
#   scripts/preview/demo.sh play     # attach + run the director (used by record-svg.sh)
#
# Nothing here touches your real fsend config or home dir.
set -euo pipefail

# The recording needs fsend's truecolor dark palette; honouring a caller's
# NO_COLOR would silently flatten the demo to white text.
unset NO_COLOR

SESSION=fsenddemo
ROOT="${FSEND_DEMO_ROOT:-/tmp/fsend-demo}"
HTTP_ADDR="${FSEND_DEMO_HTTP:-127.0.0.1:8799}"
UDP_ADDR="${FSEND_DEMO_UDP:-127.0.0.1:8798}"
HOME_DIR="$ROOT/home"
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

# What gets transferred. A 2 GB file, so the local route's ~1 GB/s runs about
# two seconds: long enough to show the progress bar, short enough to stay brisk; a realistic name (not a plain "file.bin"). The payload
# is fresh /dev/urandom (incompressible, so zstd can't shrink it away) and cached.
FILE="backup.zip"
PAYLOAD="$ROOT/payload.bin"

# Two stacked panes: sender on top, receiver below. The terminal padding is the
# only top margin (no spacer pane), so the SENDER card sits right under the
# window bar; the director sizes the gap between the cards and the bottom margin
# (see "balance the layout").
P0="$SESSION.0"     # sender
P1="$SESSION.1"     # receiver

# Terminal geometry; ptyrec.py and svg-postprocess.py read the same values.
COLS="${FSEND_DEMO_COLS:-80}"
ROWS="${FSEND_DEMO_ROWS:-33}"
# The shell prompt colour (Tokyo Night blue, the family fsend's tokens come
# from). Deliberately not one of fsend's six roles: the prompt is the shell's,
# and borrowing a role colour would blur what that colour means.
PROMPT_RGB="122;162;247"
# Muted tone for the card's "· your laptop": svg-term ignores SGR dim.
HOST_RGB="154;165;206"

# ensure_payload generates the cached 2 GB transfer payload if missing. Fresh
# /dev/urandom so it stays incompressible — a compressible payload would shrink
# on the wire and the progress bar would misreport the transfer.
PAYLOAD_BYTES=2000000000  # 2 GB as fsend displays it; about two seconds in-render
ensure_payload() {
  [ -f "$PAYLOAD" ] && [ "$(wc -c <"$PAYLOAD")" -eq "$PAYLOAD_BYTES" ] && return
  mkdir -p "$(dirname "$PAYLOAD")"
  dd if=/dev/urandom of="$PAYLOAD" bs=1000000 count=$((PAYLOAD_BYTES / 1000000)) 2>/dev/null
}

# ---------------------------------------------------------------------------
# setup: build the binary, start an isolated pairing server, and lay out the
# two-pane tmux session (sender, receiver) with clean prompts.
# ---------------------------------------------------------------------------
do_setup() {
  local bin="${FSEND_BIN:-$ROOT/fsend}"
  if [ -z "${FSEND_BIN:-}" ]; then
    ( cd "$REPO_ROOT" && go build -o "$bin" ./cmd/fsend )
  fi

  tmux kill-session -t "$SESSION" 2>/dev/null || true
  [ -f "$ROOT/server.pid" ] && kill "$(cat "$ROOT/server.pid")" 2>/dev/null || true

  rm -rf "$ROOT/cfg" "$HOME_DIR"
  mkdir -p "$ROOT/cfg" "$HOME_DIR/Downloads"
  export XDG_CONFIG_HOME="$ROOT/cfg"
  export FSEND_NO_UPDATE_CHECK=1
  # Panes inherit this: silence macOS bash's "default shell is now zsh" notice.
  export BASH_SILENCE_DEPRECATION_WARNING=1

  # The 2 GB payload is cached (generation is the slow part). Hardlink it
  # into the sender's home so each run is instant; it's outside HOME_DIR,
  # which is wiped above.
  ensure_payload
  ln -f "$PAYLOAD" "$HOME_DIR/$FILE"

  FSEND_SERVER_ADDR="$HTTP_ADDR" FSEND_RELAY_ADDR="$UDP_ADDR" FSEND_LOG_LEVEL=error \
    "$bin" server >"$ROOT/server.log" 2>&1 &
  echo $! > "$ROOT/server.pid"
  disown

  # Point the isolated client config at the local server.
  local i
  for i in $(seq 1 50); do
    "$bin" --connect "$HTTP_ADDR" >/dev/null 2>&1 && break
    sleep 0.1
  done

  # A `fsend` shim on the panes' PATH pins the transfer to the local-network
  # route (--mode=local), the one two devices on one network take. It keeps
  # the recording deterministic, and a VPN or network filter that slows the
  # hole-punched path doesn't touch it. The on-screen command the viewer sees
  # stays a plain `fsend ...`.
  local shim="$ROOT/shim"
  mkdir -p "$shim"
  cat >"$shim/fsend" <<EOF
#!/usr/bin/env bash
args=(--mode=local)
# Advertise a neutral peer name (set per pane) instead of the real hostname.
[ -n "\${FSEND_DEMO_NAME:-}" ] && args+=(--name "\$FSEND_DEMO_NAME")
exec '$bin' "\${args[@]}" "\$@"
EOF
  chmod +x "$shim/fsend"

  # One rcfile per pane: env, prompt persona, cwd, and a coral card header so
  # each pane reads as a distinct machine without tmux border chrome.
  # $2 prompt label, $3 prompt colour (r;g;b), $4 cwd, $5 peer name, $6 role,
  # $7 host, $8 leading blank lines.
  # FSEND_THEME=dark + truecolor makes fsend paint its exact dark-column hexes,
  # which svg-postprocess.py maps 1:1 to the light column for the light SVG.
  mkrc() {
    cat >"$1" <<EOF
export HOME='$HOME_DIR'
export XDG_CONFIG_HOME='$ROOT/cfg'
export PATH='$shim':"\$PATH"
export FSEND_NO_UPDATE_CHECK=1
export FSEND_DEMO_NAME='$5'
export FSEND_THEME=dark COLORTERM=truecolor
unset NO_COLOR
PS1='\[\e[1;38;2;$3m\]$2\[\e[0m\]:\w\$ '
cd '$4'
clear
printf '$8\033[38;2;224;128;90m▌\033[0m \033[1m%s\033[0m  \033[38;2;${HOST_RGB}m%s\033[0m\n\n' '$6' '$7'
EOF
  }
  mkrc "$ROOT/sender.rc" "you@laptop"     "$PROMPT_RGB" "$HOME_DIR"           "laptop"  "SENDER"   "· your laptop"   "\n"
  mkrc "$ROOT/recver.rc" "friend@desktop" "$PROMPT_RGB" "$HOME_DIR/Downloads" "desktop" "RECEIVER" "· their desktop" ""

  # Two stacked panes top→bottom: sender, receiver. The divider between them is
  # hidden (blended into the bg) so the gap reads as whitespace. The director
  # sizes them after the recorder attaches (see "balance the layout").
  tmux new-session  -d -s "$SESSION" -x "$COLS" -y "$ROWS" "bash --rcfile '$ROOT/sender.rc' -i"
  tmux split-window -v -t "$SESSION" "bash --rcfile '$ROOT/recver.rc' -i"

  tmux set -t "$SESSION" status off
  tmux set -t "$SESSION" pane-border-status off
  tmux set -t "$SESSION" pane-border-lines spaces   # the divider row stays blank
  # The divider is blank padding; neutral styles keep tmux from painting
  # invisible coloured space runs into the cast.
  tmux set -t "$SESSION" pane-border-style 'fg=default,bg=default'
  tmux set -t "$SESSION" pane-active-border-style 'fg=default,bg=default'
  # ptyrec attaches with TERM=xterm-256color; tell tmux that client takes RGB
  # so the recorder gets fsend's truecolour hexes rather than 256-colour
  # approximations (and the light SVG can remap them).
  if ! tmux show-options -s -v terminal-features 2>/dev/null | grep -q 'xterm-256color:RGB'; then
    tmux set-option -sa terminal-features ',xterm-256color:RGB'
  fi
  tmux select-pane -t "$P0"  # sender types first; the cursor follows the typist
}

# ---------------------------------------------------------------------------
# director: the puppeteer. Runs in the background while a client is attached,
# typing into the panes and shuttling the share code between them.
# ---------------------------------------------------------------------------
typewriter() { # pane, text — type it character by character, like a person
  local p="$1" t="$2" i
  for ((i = 0; i < ${#t}; i++)); do
    tmux send-keys -t "$p" -l "${t:i:1}"
    sleep 0.05
  done
}
enter() { tmux send-keys -t "$1" Enter; }

await() { # pane, extended-regex — wait until the pane's text matches
  local p="$1" re="$2" i
  for i in $(seq 1 200); do   # up to ~40s; setup/transfer can be slow under render load
    tmux capture-pane -p -t "$p" | grep -qE "$re" && return 0
    sleep 0.2
  done
  return 1
}

# Crockford Base32: digits and uppercase letters without I, L, O, U.
CODE_RE='[0-9A-HJKMNP-TV-Z]{4}(-[0-9A-HJKMNP-TV-Z]{4}){3}'

grab_code() { # pane — extract the first fsend share code visible in the pane
  tmux capture-pane -p -t "$1" | grep -oE "$CODE_RE" | head -1
}

director() {
  # Start only once a client (the recorder, or you) has attached, so the
  # whole choreography lands inside the recording.
  local i
  for i in $(seq 1 150); do
    [ "$(tmux display -p -t "$SESSION" '#{session_attached}' 2>/dev/null)" = "1" ] && break
    sleep 0.1
  done

  # Balance the layout, sized to the *final* content so nothing scrolls (the
  # SENDER/RECEIVER card headers must stay visible). The sender's final content
  # is 19 rows (incl. its leading blank row), the receiver's 11. The sender pane
  # gets a middle gap of blank rows below it; the receiver pane takes the
  # remainder of ROWS (its trailing blank is the bottom margin). The -1 absorbs
  # the blank divider row.
  local sc=19 mid=2
  tmux resize-pane -t "$P0" -y $(( sc + mid - 1 ))
  sleep 1.5 # let the panes register first

  # Sender: announce the file and print a share code.
  typewriter "$P0" "fsend ${FILE}"
  sleep 0.7 # show the full command before it runs
  enter "$P0"
  await "$P0" "fsend $CODE_RE" || true
  local code; code="$(grab_code "$P0")"
  sleep 2.8 # time to read "on the other machine, run: fsend <code>"

  # Receiver: paste the code, review the incoming transfer, accept.
  tmux select-pane -t "$P1"
  typewriter "$P1" "fsend ${code}"
  sleep 0.7
  enter "$P1"
  await "$P1" '\[Y/n\]' || true
  sleep 2.4 # time to read the incoming-transfer breakdown
  typewriter "$P1" "y"
  sleep 0.4
  enter "$P1"
  await "$P1" 'Saved' || true

  # Keep the session alive just past the end of the recording. The real
  # end-of-loop pause is added by svg-postprocess.py (it rescales the SVG
  # keyframes to hold the final frame), so we don't record a long static tail.
  sleep 4
}

# ---------------------------------------------------------------------------
# play: attach and run the director; clean up the server + session on exit.
# ---------------------------------------------------------------------------
do_play() {
  cleanup() {
    tmux kill-session -t "$SESSION" 2>/dev/null || true
    [ -f "$ROOT/server.pid" ] && kill "$(cat "$ROOT/server.pid")" 2>/dev/null || true
    kill "${DIRECTOR_PID:-}" 2>/dev/null || true
  }
  trap cleanup EXIT INT TERM

  director &
  DIRECTOR_PID=$!
  tmux attach -t "$SESSION"
}

case "${1:-all}" in
  payload) ensure_payload ;;   # pre-warm the payload cache
  setup)   do_setup ;;
  play)    do_play ;;
  all)     do_setup; do_play ;;
  *) echo "usage: $0 [payload|setup|play]" >&2; exit 2 ;;
esac

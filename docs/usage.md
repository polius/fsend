# Usage

`fsend --help` shows the common flags. `fsend help advanced` shows the
rest, the environment variables and the exit codes.

## Quick reference

| Goal | Command |
|---|---|
| Send a file | `fsend report.pdf` |
| Send a folder | `fsend ./project` |
| Send several files | `fsend a.txt b.txt c.txt` |
| Send from a pipe | `cat file.bin \| fsend` |
| Send text | `fsend --text "hello world"` |
| Receive | `fsend 7K3M-9Q2X-4V8B-R5TZ` |
| Receive without a prompt | `fsend --yes 7K3M-9Q2X-4V8B-R5TZ` |
| Use your own server | `fsend --connect fs.example.com:443` |
| Back to the public server | `fsend --connect default` |

fsend picks send or receive from the argument: a code means receive,
anything else means send. If an argument is both a code and a file, it
asks. The same goes for a file or folder named like a command (`server`,
`doctor`, `help`, `completion`): in a terminal it asks, in a script the
command runs and `fsend --send server` sends the folder. In scripts, use
`--send` or `--receive`.

## Your first transfer

**On the sender:**

```console
$ fsend report.pdf

→ Sending report.pdf
  1 file · 2.4 MB

  On the other machine, run

      fsend 7K3M-9Q2X-4V8B-R5TZ

  One receiver · valid for 1 hour

⠋ Waiting for receiver · 4 s · Ctrl-C to cancel
```

Share the code any way you like. Install fsend on the other machine first
(see [Install](../README.md#install)), then run the code there. The code
lasts an hour; in its last ten minutes the waiting line counts down
(`code expires in 4 min`).

**On the receiver:**

```console
~/Downloads $ fsend 7K3M-9Q2X-4V8B-R5TZ

← Incoming report.pdf from macbook
  1 file · 2.4 MB · local network

? Save to ~/Downloads/  [Y/n] y
✓ Saved ~/Downloads/report.pdf
  2.4 MB · 8 ms
```

The route is named once per side before the transfer starts: in the
receiver's incoming block and on the sender's connected line. The labels
are `local network`, `direct over internet` and
`relay over internet via <server>`.

## Sending

```text
fsend [file|dir]... [flags]
```

- The code works for **one receiver**, while the sender keeps running.
- Piped input is sent without an argument: `tar c ./build | fsend`.
- When stdout isn't a terminal, the code is also printed there:
  `code=$(fsend file)`.
- The sender copies `fsend <code>` to the clipboard (never with a
  password).

| Flag | What it does |
|---|---|
| `--text <string>` | Sends text. The receiver prints it instead of saving a file. |
| `-p, --password[=<pw>]` | Requires a password. Bare `-p`/`--password` suggests a 256-bit default; press Enter to use it. The receiver uses the same value. Also `FSEND_PASSWORD`. |
| `--exclude <glob,…>` | Skips matching entries in a folder: `--exclude 'node_modules,*.log'`. |
| `--as <name>` | Name for a piped stream: `pg_dump db \| fsend --as db.sql`. |
| `--code-length <16\|32>` | Share-code length to generate when sending: 16 Crockford characters (default, 80 bits) or 32 (160 bits). The receiver accepts either length; the flag is rejected on receive. |
| `--preview` | Lists what would be sent (CSV: `path,size`) and exits. Cells starting with spreadsheet formula characters get a leading apostrophe, like `--manifest`. |

**Files that can't be sent:**

- A file in a folder that can't be read, or that vanishes mid-send, is
  skipped. Both sides list it and exit `E050`.
- A file named on the command line that can't be read stops the send
  with `E010`.
- A file that changes while being read is still sent, with a warning.
- One transfer holds up to 4,000,000 files and folders (`E051` above).

**Symlinks** are followed: the receiver gets a real copy of the target.
A broken link inside a folder is skipped (`E050`). A broken link named on
the command line, or a link loop, stops the send with `E036`.

### Sending in the background

The sender has to keep running until the receiver finishes (up to an
hour). Closing the terminal normally stops it. In an SSH session, run
fsend inside `tmux` or `screen` and detach (`Ctrl-b d` in tmux, `Ctrl-a
d` in screen); the sender keeps running if the connection drops.

Without a terminal, detach the sender with `nohup` and `--quiet`. The
code goes to a file instead of the screen:

```console
$ umask 077
$ nohup fsend report.pdf --quiet >code.txt 2>fsend.log &
$ cat code.txt
7K3M-9Q2X-4V8B-R5TZ
```

Wait until `code.txt` is non-empty, share the code, then close the
terminal. The sender still stops after the one-hour limit or when the
transfer finishes. Check `fsend.log` for errors; an early failure leaves
`code.txt` empty. Remove `code.txt` once the code has been shared. With a
password, use `--password=...` or `FSEND_PASSWORD`, not bare
`--password`, so the detached sender does not wait for a prompt.

## Receiving

```text
fsend <code> [flags]
```

The receiver sees who is sending what, then confirms. Codes are
forgiving about case, spaces or hyphens, or no hyphens at all — for
example `fsend 7k3m 9q2x 4v8b r5tz` works. Other characters and the old
10-letter format are rejected.

To keep the code out of the process list, use
`FSEND_CODE=7K3M-9Q2X-4V8B-R5TZ fsend`, or `fsend --receive` to be asked for it.

| Flag | What it does |
|---|---|
| `-y`, `--yes` | Accepts without asking. Existing files that differ are kept (`E013`), unless you add `--overwrite` or `--rename`. |
| `-o`, `--out <dir>` | Saves into `<dir>`, created if needed. Default: the current folder. |
| `-o -` | Writes to stdout. A folder arrives as a tar stream: `fsend <code> -o - \| tar x`. |
| `--overwrite` | Replaces existing files that differ. |
| `--rename` | Keeps both, saving the new one as `name (1).ext`. |
| `--checksum` | Compares file contents instead of size and date. Slower, but catches every change. |
| `--manifest <file>` | Writes a CSV of what happened to each file, with its SHA-256. Cells that begin with `=`, `+`, `-`, `@`, tab or CR are prefixed with `'` so spreadsheets do not run them as formulas. Choose a path that is not one of the received files; the manifest is written after the transfer. |
| `-p, --password=<pw>` | The sender's password. Also `FSEND_PASSWORD`. |

fsend checks for free space before writing (`E008` if there isn't
enough).

**Passwords.** Typed at the prompt, you get 3 tries. Given with
`-p=`/`--password=` or `FSEND_PASSWORD`, a wrong one fails at once. The
sender keeps waiting, so you can retry on the same device. The code's
CPaceOQUAKE authentication is post-quantum; a password is an independent
second factor. The generated default is 256 bits; a custom password is
only as strong as its entropy. If you were told to use a password, pass it
on the receiver: fsend refuses a sender that claims no password.

### When a file already exists

Re-sending a folder moves only what's new or changed. By default a file
with the same name, size and date counts as identical. `--checksum`
compares contents instead.

When files differ, fsend asks once:

```console
? 1 file here already exists and differs
    a.txt   2 B → 8 B   yours is newer by 3 h
! Yours is newer — replace would lose your changes
? Save to ~/Downloads/  [K]eep both · [r]eplace (deletes yours) · [s]kip them · [n]o
```

- **Keep both** (default): saves the new copy as `a (1).txt`.
- **Replace**: overwrites yours. A non-empty folder is never deleted.
- **Skip them**: keeps yours and receives the rest.
- **No**: declines the transfer.

**Names that can't be saved** are skipped, listed on both sides, and
both exit `E050`:

- Two names your disk treats as one (`Report.pdf` and `report.pdf` on a
  case-insensitive disk). The first is saved.
- A name the system refuses, like `aux.c` on Windows or one longer than
  255 bytes.

The name `.fsend` is reserved for partial downloads.

### Verifying what you received

fsend checks every file against a BLAKE3 root sent by the sender before
keeping it. A clean 1.20 transfer ends with `All files received · 12
files verified (BLAKE3)`; a 1.20 sender shows `All files transferred ·
12 files verified (BLAKE3)` when the receiver is 1.20 too (older
receivers verify as before, but send no count). If files were skipped or
kept, the line keeps the count and adds those exceptions without saying
"all". For your own check, `--manifest` records each file's SHA-256 to
compare with `shasum -a 256` on the sender.

### Resuming an interrupted transfer

Partial data is kept in a hidden `.fsend/` folder. Only the missing bytes
move next time, and short network drops are retried on their own.

- **Sender still running:** run the same `fsend <code>` again on the
  same device. The code works only for that device now; anyone else gets
  `E002`.
- **Sender has exited:** the sender runs its command again and gets a
  new code. The receiver runs the new code **in the same folder**.

If the source file changed, it is sent again from the start. Partials
untouched for 7 days are deleted.

## Scripting

With `--quiet`, the sender prints only the code on stdout. Everything
else goes to stderr. The receiver needs `--yes` with it; `--uninstall`
also needs `--yes` when `--quiet` is used. `--connect` and `--update`
suppress their status narration under `--quiet` (`--connect` still prints
the current server on stdout).

```sh
fsend file.txt --quiet > code.txt
FSEND_PASSWORD=swordfish fsend "$(cat code.txt)" --quiet --yes --out ~/incoming
```

### JSON output (`--json`)

`--json` prints one JSON object per line on stdout. Human output stays on
stderr, and exit codes don't change.

```json
{"v":1,"event":"code","code":"7K3M-9Q2X-4V8B-R5TZ","code_length":16}
{"v":1,"event":"peer","name":"mbp","route":"local"}
{"v":1,"event":"accepted"}
{"v":1,"event":"progress","bytes":1048576,"total":2100000}
{"v":1,"event":"done","ok":true,"role":"sender","exit":0,"bytes_total":2100000,"bytes_moved":2100000,"files_sent":1,"files_skipped":0,"files_kept":0,"files_verified":1,"duration_ms":312,"route":"local"}
```

| Event | When | Fields |
|---|---|---|
| `code` | Sender: the code is ready | `code`, `code_length` (16 or 32), and `install` / `install_powershell` (the install-and-receive lines; only with the default server) |
| `peer` | The other side connected | `name`, `route` |
| `accepted` | The receiver said yes | — |
| `retry` | A dropped connection is retried | `attempt`, `of`, `wait_ms` |
| `progress` | While data moves, at most once a second | `bytes`, `total` (not for a pipe), `file` |
| `done` | At the end | see below |

`done` fields:

| Field | Meaning |
|---|---|
| `ok`, `error`, `exit` | The outcome. `error` is the code, such as `"E013"`. |
| `role` | `sender` or `receiver`. Missing if the run failed before either started. |
| `bytes_total` | Sender: the size offered. Receiver: the bytes it accepted. |
| `bytes_moved` | Bytes that crossed the network in this run. |
| `files_sent`, `files_skipped`, `files_kept` | Sender counts. |
| `files_saved`, `files_up_to_date`, `files_kept` | Receiver counts. |
| `files_verified` | Files checked against the sender's BLAKE3 roots, on either side. |
| `duration_ms`, `route` | Time from the first byte; human routes are `local network`, `direct over internet`, `relay over internet`; JSON uses stable `local`, `direct`, `relay`. |
| `dir` | Receiver: the folder files were saved in. |
| `text` | Receiver: the text of a `--text` send. |

An early failure carries only `ok`, `error` and `exit`. New fields may
be added; `v` changes only on a breaking change. `--json` applies to
send/receive runs: it can't be combined with `--preview`, `--out -`,
`--connect`, `--update`, `--uninstall`, `--help`, `--version`, or the
`doctor`, `server` and `completion` subcommands. Running `--json` with no
transfer or command is a usage error.

## Chaining through a middle machine

If A and C can't reach each other but B reaches both, chain two
transfers on B. B never writes the data to disk, but it does decrypt it,
so only use a machine you trust.

```sh
fsend file.bin                          # A: prints code A
fsend <codeA> --out - --yes | fsend     # B: prints code B
fsend <codeB> --out - > file.bin        # C: saves it
```

A folder leaves B as a tar stream: on C, use
`fsend <codeB> --out - | tar x`.

## Choosing a server (`--connect`)

The default server is `fsend.alzina.dev`: free, best effort.

```sh
fsend --connect fs.example.com:443           # save a server
fsend --connect fs.example.com:443,mySecret  # with a password
fsend --connect default                      # back to the public server
fsend --connect                              # show the current one
fsend report.pdf --server fs.example.com     # this run only
```

Without a scheme, fsend uses HTTPS. `--server` and `FSEND_SERVER` never
change the config file, and don't use its saved password (set
`FSEND_SERVER_PASSWORD`).

The config file is at:

- Linux: `~/.config/fsend/config.json`
- macOS: `~/Library/Application Support/fsend/config.json`
- Windows: `%LOCALAPPDATA%\fsend\config.json`

Set `"code_length": 16` or `32` there to change the default code length for
sends; `--code-length` overrides it for one run.

To run your own server, see [Self-hosting](self-hosting.md).

## Other flags

| Flag | What it does |
|---|---|
| `--send`, `--receive` | Forces send or receive. |
| `--device-name <name>` | The name the other side sees. Default: the hostname. |
| `--server <host>` | Uses this server for one run. Also `FSEND_SERVER`. |
| `--local` | Local network only. No pairing server, relay, or update check. |
| `-q`, `--quiet` | Errors only. The sender still prints the code. For `--uninstall`, requires `--yes`. |
| `--debug` | Detailed logs on stderr. Also `FSEND_DEBUG=1`; accepted by `fsend doctor` too. |
| `--update` | Updates fsend (verifies the signature with `cosign`; if `cosign` is missing, prints a notice and continues with checksum verification). `--update --check` only reports. |
| `--uninstall` | Removes fsend and its config folder. `--yes` skips the question. |
| `-h`, `--help` / `-v`, `--version` | Help and version. |

`--local` requires mDNS and both devices on the same network. If the
sender isn't found, fsend fails instead of falling back to the server.
No pairing server, relay, or update check is contacted.

## Environment variables

Flags win over variables.

| Variable | What it does |
|---|---|
| `FSEND_PASSWORD` | The transfer password. |
| `FSEND_PASSWORD_FILE` | Reads the transfer password from a file. |
| `FSEND_SERVER_PASSWORD` | Password for your own server. Never sent to the public one. |
| `FSEND_SERVER_PASSWORD_FILE` | Reads that password from a file. |
| `FSEND_CODE` | The code to receive, kept out of the process list. |
| `FSEND_SERVER` | The server for this run. |
| `FSEND_THEME` | `light` or `dark`, to match your terminal. |
| `FSEND_PLAIN=1` | Plain output: no colors, animation or symbols. For screen readers and logs. |
| `FSEND_NO_NOTIFY=1` | No bell or desktop notification after a run of 10 s or more. |
| `FSEND_NO_CLIPBOARD=1` | Doesn't copy the receive command to the clipboard. |
| `FSEND_NO_UPDATE_CHECK=1` | Doesn't check for new releases. |
| `FSEND_DEBUG=1` | Same as `--debug`. |
| `NO_COLOR`, `FORCE_COLOR`, `TERM=dumb` | The usual color switches. |

In an interactive send or receive (not `--quiet`, `--json`, `--yes`,
`--local`, or a non-terminal), fsend refreshes its cached release info in
the background once a day without delaying the code or prompts. If the
cache shows a newer release, the next interactive send or receive offers
to update before starting (`Update before sending? [y/N]`); declining
continues and prints the update command for your install. Set
`FSEND_NO_UPDATE_CHECK=1` to disable both the check and the offer.

## `fsend doctor`

Checks everything a transfer depends on. Each problem says what it
affects and how to fix it. Exits `0` when all checks pass, `43` (`E043`)
otherwise.

```text
$ fsend doctor
fsend doctor — checking what a transfer depends on

✓ config   server fsend.alzina.dev:443 (default)
✓ server   reachable in 152 ms
✓ clock    matches the server's
✓ codes    16- and 32-character derivation ok
✓ UDP      relay fsend.alzina.dev:443 answered in 54 ms
✓ TCP      relay fallback over TCP works (echo in 61 ms)
✓ NAT      behind NAT, public address 203.0.113.7 — direct paths need hole
           punching; when it fails, transfers use the relay
✓ network  LAN address 192.168.1.85
✓ IPv6     no global address (IPv4 only) — fine; direct paths use IPv4
✓ listener answered at 192.168.1.85:50412 over TCP in 16 ms and QUIC in 209 ms
           dialled from this machine: the connection never left it, so this
           shows the listener works, not that other devices get past a firewall
✓ firewall macOS firewall allows incoming connections to fsend
✓ mDNS     local roundtrip ok in 3 ms
✓ mDNS     answered on the LAN in 30 ms

✓ All 13 checks passed. Transfers will try your local network first.
```

`✓` passed, `!` is a problem. A row with no mark is something doctor
couldn't find out, such as firewall rules that need root. It doesn't
count as a failure.

| Check | What it tests |
|---|---|
| `config` | Which server is set. |
| `server` | The server answers. If not, transfers between networks fail; local ones still work. |
| `clock` | Your clock against the server's. Rendezvous no longer depends on the clock; large skew can break TLS and logs. |
| `codes` | Both 16- and 32-character code derivation works. |
| `UDP` | The relay answers over UDP. If not, the relay falls back to TCP. |
| `TCP` | The relay's TCP fallback works, for networks that block UDP. |
| `NAT` | Whether you're behind NAT. Information only. |
| `network` | The local address fsend announces. |
| `route` | On Linux, whether local subnet addresses still route through the LAN interface instead of a VPN/tunnel. See [below](#the-route-check-linux). |
| `IPv6` | Whether you have a public IPv6 address. Information only. |
| `listener` | fsend's local listener answers. See [below](#the-listener-check). |
| `firewall` | Your firewall lets other devices reach it. See [below](#the-firewall-check). |
| `mDNS` | Local discovery works on this machine and on the network. |

Add `--debug` (or `FSEND_DEBUG=1`) to append the raw network error to
failed rows.

### The route check (Linux)

`route` checks that addresses inside your LAN subnet actually leave
through the LAN interface. A VPN configured to include local addresses —
for example Cloudflare WARP's Include mode — can install a policy route
such as `192.168.1.10 dev CloudflareWARP`, sending local traffic into the
tunnel even though the LAN address is still present. Doctor names the
conflicting address and interface and says to exclude your LAN from the
VPN's split tunnel or disconnect the VPN.

### The listener check

When you send, fsend listens on one port between 50000 and 50999 (picked
from the code), over TCP and UDP. This check opens that listener and
connects to it from this machine, like a receiver would.

A pass shows the listener works. It can't show that **another** device
gets through your Wi-Fi or firewall: the connection never leaves this
machine. On macOS it does show the firewall allows fsend. Only a real
transfer from a second device proves the rest.

### The firewall check

Reads your firewall's rules and says whether other devices can reach
fsend's ports (TCP and UDP 50000–50999):

- **macOS** and **Windows:** fully, without admin rights.
- **Linux (ufw, firewalld):** what an ordinary user can read. Otherwise
  it says the rules are unread.
- **Linux (nftables, iptables):** needs `sudo fsend doctor`.

If the firewall blocks fsend, local transfers still work through the
server, just slower. To open the ports:

```sh
# ufw
sudo ufw allow 50000:50999/udp && sudo ufw allow 50000:50999/tcp

# firewalld (use the zone doctor names)
sudo firewall-cmd --zone=public --add-port=50000-50999/udp --add-port=50000-50999/tcp
sudo firewall-cmd --runtime-to-permanent
```

On macOS: System Settings → Network → Firewall → Options, allow fsend.
On Windows: choose **Allow** when Windows asks, or run as administrator:

```bat
netsh advfirewall firewall add rule name="fsend" dir=in action=allow program="C:\path\to\fsend.exe" enable=yes
```

This exposes nothing to the internet: the listener accepts only local
devices, and each one must know the code.

## `fsend server`

The same binary runs the pairing server. It's configured with
environment variables; see [Self-hosting](self-hosting.md).

```text
fsend server                     Runs the server
fsend server --require-password  Refuses to start unless a password (>= 16 B) is set
fsend server --health-check      Exits 0 if the server is healthy
```

## Exit codes

`0` is success. It's also used for your own "no" at a prompt, such as
declining a transfer. A prompt that gets no input at all (cron, CI,
`ssh -T`) is not a "no": it exits `24`. For what to do about an error, see
[Troubleshooting](troubleshooting.md).

| Code | Meaning |
|---|---|
| `1` | `E001` Server unreachable. |
| `2` | `E002` Code not found. |
| `3` | `E003` Code conflict, or another fsend on this device is already receiving it. |
| `4` | `E004` Invalid code. |
| `6` | `E006` The receiver declined (sender side). |
| `7` | `E007` No receiver within an hour. |
| `8` | `E008` Disk full. |
| `9` | `E009` Couldn't write a file. |
| `10` | `E010` Couldn't read a file. |
| `11` | `E011` A file arrived corrupted. |
| `12` | `E012` Unsafe path rejected. |
| `13` | `E013` Differing files were kept (`--yes`). Use `--overwrite` or `--rename`. |
| `14` | `E014` Couldn't reach the other side, even through the relay. |
| `15` | `E015` The two sides couldn't agree on how to transfer. |
| `17` | `E017` Rate limited. |
| `18` | `E018` The default server was retired. |
| `19` | `E019` A partial download didn't match its source. |
| `20` | `E020` Transfer failed after retries. |
| `21` | `E021` Wrong transfer password. |
| `22` | `E022` Couldn't verify the other side. |
| `23` | `E023` The server's size limit was reached. |
| `24` | `E024` Invalid usage. Also a receive or uninstall with no input to answer its prompt (the sender keeps waiting on a receive). |
| `25` | `E025` File or folder not found. |
| `27` | `E027` Couldn't open the local-network port. |
| `28` | `E028` The server needs a password. |
| `29` | `E029` The server closed an idle connection. |
| `30` | `E030` `fsend server` couldn't start. |
| `31` | `E031` The transfer needs a password. |
| `32` | `E032` The other side cancelled. |
| `33` | `E033` `--update` failed. |
| `34` | `E034` The other device runs an incompatible version. |
| `35` | `E035` `--uninstall` couldn't remove the binary. |
| `36` | `E036` A symlink can't be followed. |
| `37` | `E037` The relay used its daily budget. |
| `38` | `E038` The `--manifest` file couldn't be written. |
| `39` | `E039` Installed by a package manager; use it to update or remove. |
| `41` | `E041` `--update` from a development build. |
| `42` | `E042` UDP is blocked and the TCP fallback failed. |
| `43` | `E043` `fsend doctor` found a problem. |
| `46` | `E046` Too many wrong password attempts; start a new transfer. |
| `47` | `E047` The server's certificate isn't trusted (captive portal or proxy). |
| `50` | `E050` Done, but some files were skipped. |
| `51` | `E051` More than 4,000,000 files and folders. |
| `60` | `E060` This fsend is too old for the server. |
| `61` | `E061` `fsend server` stopped: its relay socket failed. |
| `62` | `E062` Could not save the config file. |
| `64` | `E064` The pairing server is too old; update it or switch servers. |
| `65` | `E065` The pairing session changed state; retry or start a fresh transfer. |
| `99` | `E099` Unexpected error. Run with `--debug` and open an issue. |
| `130` | `E026` Cancelled (Ctrl-C). |
| `141` | The output pipe closed early (e.g. `\| head`). |

## Share codes

Codes are 16 Crockford Base32 characters shown as
`7K3M-9Q2X-4V8B-R5TZ` (80 bits), or 32 characters with `--code-length=32`
(160 bits hyphenated in groups of four). The alphabet omits `I`, `L`,
`O` and `U`. A code works for one receiver at a time and dies when the
sender exits. For how codes are protected, see
[Security → Share codes](security.md#share-codes).

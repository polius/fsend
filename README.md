<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/icon-dark.svg">
    <img src="docs/assets/icon-light.svg" alt="fsend" width="250">
  </picture>
</p>

<h3 align="center">Private file transfer, straight between two computers.</h3>

<p align="center">One command to send, one to receive.<br>End-to-end encrypted. No account, nothing to configure.</p>

<p align="center">
  <a href="https://github.com/polius/fsend/actions/workflows/checks.yml"><img src="https://github.com/polius/fsend/actions/workflows/checks.yml/badge.svg" alt="CI status"></a>
  <a href="https://github.com/polius/fsend/releases"><img src="https://img.shields.io/github/v/release/polius/fsend" alt="Latest release"></a>
  <a href="https://github.com/polius/fsend/releases"><img src="https://img.shields.io/github/downloads/polius/fsend/total" alt="Total downloads"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-blue.svg" alt="License: MIT"></a>
  <a href="https://fsend.alzina.dev/metrics.json"><img src="https://img.shields.io/website?url=https%3A%2F%2Ffsend.alzina.dev%2Fhealth&up_message=up&down_message=down&label=public%20server" alt="Public server status"></a>
</p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/demo.svg">
    <img src="docs/assets/demo-light.svg" width="640"
      alt="fsend demo: the sender runs 'fsend backup.zip' and gets a share code; the receiver runs 'fsend <code>' in ~/Downloads, accepts, and the file is saved there.">
  </picture>
</p>

## Install

**Linux, macOS, FreeBSD** (x86 and ARM):

```bash
curl -fsSL https://getfsend.alzina.dev | sh
```

**macOS**, with [Homebrew](https://brew.sh):

```bash
brew install polius/tap/fsend
```

**Windows**, in PowerShell:

```powershell
irm https://getfsend.alzina.dev/windows | iex
```

Then send your first file:

```bash
fsend backup.zip        # prints a code to share
fsend abc-defg-jkm      # run this on the other computer
```

<details>
<summary>Other ways to install</summary>

From source:

```bash
go install github.com/polius/fsend/cmd/fsend@latest
```

Linux packages: each release attaches `.deb`, `.rpm` and `.apk` files.
Install one with `sudo apt install ./fsend_<version>_amd64.deb`,
`sudo dnf install ./fsend-<version>-1.x86_64.rpm` or
`sudo apk add --allow-untrusted fsend_<version>_x86_64.apk`, and update by
installing the next release's package the same way.

Or grab a release binary from [the releases page](https://github.com/polius/fsend/releases).

</details>

<details>
<summary>Update, uninstall and tab-completion</summary>

`fsend --update` installs the latest release and verifies its signature with
`cosign` (if `cosign` is missing it prints a notice and continues with
checksum verification). `fsend --uninstall` removes
fsend and its settings. A Homebrew or package install is left to brew or the
package manager.

For tab-completion, add the line for your shell to its rc file (`$PROFILE` on
PowerShell):

```bash
eval "$(fsend completion zsh)"                                 # zsh
eval "$(fsend completion bash)"                                # bash
fsend completion fish | source                                 # fish
fsend completion powershell | Out-String | Invoke-Expression   # powershell
```

The deb, rpm and apk packages install completions for bash, zsh and fish
already, and the man pages (`man fsend`). Release archives carry the same
scripts in `completions/` and the pages in `manpages/`.

</details>

## Why fsend

- **Direct.** The bytes go straight from sender to receiver, on one network
  or across the internet. An encrypted relay is only the fallback.
- **Private.** End-to-end encrypted and post-quantum authenticated: the
  share code runs CPaceOQUAKE, a hybrid PAKE. Add `--password` for a second
  factor. The server receives only an opaque room ID derived from the
  code's first four letters, never the literal room, the 6-letter PAKE
  secret, password, file names or contents.
- **Fast.** Parallel connections and compression fill your link: 10,939 small
  files cross a lossy 100 Mbit/s path in 5.3 s ([benchmarks](#how-it-compares)).
- **Resumable.** A dropped transfer continues where it stopped. Re-sending a
  folder moves only what changed.
- **Send anything.** A file, a folder, several at once, a pipe, or a line of
  text.
- **Runs anywhere.** One static binary for Linux, macOS, FreeBSD and Windows,
  on x86, ARM (including ARMv6) and RISC-V.
- **Scriptable.** `--json` output, documented exit codes, and `fsend doctor`
  to diagnose a connection.

## Usage

**Send.** fsend prints a short code to share:

```bash
fsend backup.zip                   # a single file
fsend ./project                    # a whole folder
fsend a.txt b.txt c.txt            # several files at once
pg_dump mydb | fsend               # a stream from stdin
fsend --text "wifi: hunter2"       # a line of text
fsend backup.zip --password        # gated behind a password
```

**Receive.** Run fsend with that code on the other computer:

```bash
fsend abc-defg-jkm                    # save to the current folder
fsend --yes abc-defg-jkm              # skip the confirmation prompt
fsend --out ~/Downloads abc-defg-jkm  # save to a specific folder
fsend --out - abc-defg-jkm | tar x    # stream to stdout (a folder arrives as tar)
```

Install fsend on the other computer first, then run the code. See
[Install](README.md#install) or [Usage](docs/usage.md).

## How it compares

| | **fsend** | **croc** | **magic-wormhole** | **sendme** | **LocalSend** |
|---|:---:|:---:|:---:|:---:|:---:|
| Works across the internet | ✓ | ✓ | ✓ | ✓ | ✗ |
| Direct transfer, whatever the size | ✓ | ✗ | ✗ | ✓ | LAN only |
| Works with only port 443 open | ✓ | ✗ | ✗ | ✓ | — |
| Post-quantum encryption | ✓ | ~¹ | ✗ | ✗ | ✗ |
| Server sees only an opaque room ID, not the PAKE secret | ✓ | ~¹ | ✗ | — | — |
| Strength of the default code | ~45 bits | ~38 bits¹ | 16 bits | — | — |
| Stdin and stdout streaming | ✓ | ✓ | ✗ | ✗ | ✗ |
| Headless / embeddable API | ✓ | ✓² | ~² | ✗² | ~² |

¹ croc's default `--pake auto` is post-quantum only when both ends
support it; otherwise it falls back to classical SPAKE2 (`--pake pq`
forces it). Its default code is three words from a 7,223-word list, about
38 bits; the relay sees a hash of the first word (~13 bits), leaving the
other two (~26 bits) in the PAKE. fsend's server sees an opaque SHA-256
room ID over a 4-letter room space (~18 bits; hashing is prefix/log
hygiene, not secrecy) and the remaining 6 letters (~27 bits) are in the PAKE.
fsend's CPaceOQUAKE authentication is post-quantum by default, with no
fallback.
² croc's Go packages mirror the CLI options and have no embedding
guide; magic-wormhole's Python library is a record pipe without file
transfer; sendme is a binary-only crate; LocalSend documents its
protocol and has a headless CLI mode, but no published library.
[Security comparison](docs/comparison.md#security-fsend-vs-croc).

**Speed** on an emulated internet link (100 Mbit/s, 30 ms round trip, 0.1%
packet loss), fsend direct and croc through its own relay:

| | **fsend** | **croc** |
|---|:---:|:---:|
| One 256 MiB file (random data) | **24.4 s** | 24.7 s |
| 657 MB of source code | **17 s** | 46.8 s |
| 10,939 small files (139 MB) | **5.3 s** | 15.1 s |

<details>
<summary>Each tool's raw speed and memory, with both ends on one machine</summary>

<br>

With no network in between, these show each tool's own ceiling, not what
you'll see between two computers.

The route each tool uses on one network:

| | **fsend** | **croc** | **magic-wormhole** | **sendme** | **LocalSend** |
|---|:---:|:---:|:---:|:---:|:---:|
| One 1 GiB file | 0.65 s | 1.08 s | 16.3 s | 11.9 s | **0.63 s** |
| 5,000 files of 20 KiB | **1.08 s** | 7.19 s | 4.80 s | 38.3 s | 1.61 s |

The route each tool uses between networks. croc sends its 1 GiB file over
Tailscale's WireGuard here, not the relay tested above:

| | **fsend** | **croc** | **magic-wormhole** | **sendme** | **LocalSend** |
|---|:---:|:---:|:---:|:---:|:---:|
| One 1 GiB file | 12.2 s | 21.3 s | 16.3 s | **11.9 s** | LAN only |
| 5,000 files of 20 KiB | **2.29 s** | 7.09 s | 4.80 s | 38.3 s | LAN only |

Peak memory sending one 1 GiB file (sender / receiver):

| | **fsend** | **croc** | **magic-wormhole** | **sendme** |
|---|:---:|:---:|:---:|:---:|
| Peak memory | 35 / 31 MiB | 41 / 37 MiB | 72 / 71 MiB | **20 / 19 MiB** |

fsend's measured figure predates the 4-letter room split, which removed
the share code's Argon2id stretch from the server rendezvous and slot path.
LAN discovery derives an opaque fast room-derived mDNS name/port with no
PAKE-secret verifier; the 18-bit room space is enumerable, like the server's
room ID. All rows were re-measured on 14 December 2026 on an Apple M5 Pro
(the shaped rows in a Linux arm64 container with tc netem).

</details>

Method, sources and where the other tools win:
[full comparison](docs/comparison.md).

## How it works

A share code pairs the two computers, and fsend takes the fastest route that
works:

| Route | When | How |
|---|---|---|
| **Local network** | Same network | Found over mDNS. The data never touches a server. |
| **Direct over internet** | Different networks | NAT hole punching, then peer to peer over QUIC. |
| **Relay over internet** | No direct path | The server forwards encrypted data it can't read. |

The path used is shown once per side before the transfer starts: on the
sender's connected line and in the receiver's incoming-transfer line.

The default server, `fsend.alzina.dev`, is free and best effort. The same
binary lets you [run your own](docs/self-hosting.md).

<br>

<p align="center">
  <a href="https://pol.alzina.dev/videos/fsend.mp4">
    <img src="docs/assets/video-poster.png" width="820"
      alt="Watch the fsend video: a 65-second walkthrough of how it works">
  </a>
</p>

<p align="center"><em>A 65-second video (MP4) on pairing and the three routes.
Prefer reading? See <a href="docs/architecture.md">Architecture</a>.</em></p>

## Security

- **Encryption:** TLS 1.3 between the two computers, never ending at the
  server.
- **Key exchange:** SecP384r1MLKEM1024 (P-384 + ML-KEM-1024), a
  post-quantum hybrid, with no classical fallback and the negotiated group
  enforced on control and data connections.
- **Authentication:** CPaceOQUAKE binds the 6-letter PAKE secret (the
  last six characters of the code) to the TLS session; the first four
  letters are the room, represented to the server by an opaque SHA-256
  room ID (log/prefix hygiene, not secrecy). LAN discovery derives an opaque
  room-derived mDNS name with no PAKE-secret verifier. The sender warns
  after 8 failed PAKE attempts and caps the code at 20 evaluated guesses
  (worst-case guess chance ~1.35×10⁻⁷); the receiver caps candidate
  handshakes at 20 too. The optional `--password` is a 256-bit PSK
  (Argon2id + HMAC) and an independent second factor.
- **Local-only:** `--local` skips the pairing server, relay, and update
  check; only local discovery and the direct LAN connection remain.
- **Integrity:** a BLAKE3 hash per file, checked before the file is kept, and
  the count reported in the summary on both sides.
- **What the server sees:** IP addresses, the fsend version and an opaque
  room ID derived from the first four letters (never the literal room or
  the 6-letter PAKE secret). It stores nothing on disk.
- **Releases:** reproducible builds, a Sigstore signature, build attestations
  and an SBOM.

The whole threat model is in [Security](docs/security.md).

## Documentation

| | |
|---|---|
| [Usage](docs/usage.md) | Every flag, env var, and exit code |
| [Architecture](docs/architecture.md) | The three routes, and how fsend picks one |
| [Security](docs/security.md) | Threat model, and what the server can and cannot see |
| [Comparison](docs/comparison.md) | fsend vs croc, magic-wormhole, sendme and LocalSend |
| [Self-hosting](docs/self-hosting.md) | Run your own pairing server |
| [FAQ](docs/faq.md) | Short answers: privacy, routes and ports, speed, updating |
| [Troubleshooting](docs/troubleshooting.md) | Common errors and what to do about them |
| [Version compatibility](docs/compatibility.md) | Which versions work together; release notes on [GitHub Releases](https://github.com/polius/fsend/releases) |
| [Go API](docs/go-api.md) | Embed fsend in Go applications |
| [Development](docs/development.md) | Build and test from source |

## Contributing

Bug reports and pull requests are welcome: open an
[issue](https://github.com/polius/fsend/issues), or see
[Development](docs/development.md) to build from source. Report
vulnerabilities privately, through the [security policy](SECURITY.md).

If fsend is useful to you, a star helps other people find it.

## License

[MIT](LICENSE)

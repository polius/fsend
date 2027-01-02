# fsend compared with croc, magic-wormhole, sendme and LocalSend

All five encrypt by default and need no account. They differ in where
they work, what a server learns, and how fast they are
([Speed](#speed)).

> Behaviour checked against source code on 24 October 2026 (fsend PAKE
> rows updated 12 December 2026; croc relay logging and caps checked
> 1 January 2027); speed and memory measured on
> 14 December 2026 against the latest releases: fsend (CPaceOQUAKE, wire
> protocol 5), croc v11.7.2, magic-wormhole 0.25.0, sendme v0.37.3,
> LocalSend CLI v1.19.1. Out of date?
> [Open an issue](https://github.com/polius/fsend/issues).

## At a glance

| | **fsend** | **croc** | **magic-wormhole** | **sendme** | **LocalSend** |
|---|:---:|:---:|:---:|:---:|:---:|
| **Security** | | | | | |
| Peer authenticated by a shared secret | ✓ | ✓ | ✓ | Sender only¹ | ✗⁵ |
| No part of the code reaches a server | ✓ | ✗ | ✗ | n/a¹ | n/a |
| Signed Create/Join and signaling with code-derived identity¹⁸ | ✓ | ✗ | ✗ | ✗ | ✗ |
| Default code strength | **80 bits** | ~38 bits² | 16 bits | n/a¹ | n/a |
| Optional stronger code | **160 bits** (`--code-length=32`) | ~113 bits (`--letters`)² | ✗ | n/a¹ | n/a |
| Post-quantum encryption | ✓ | ~⁸ | ✗ | ✗ | ✗ |
| Post-quantum authentication | ✓ | ~⁸ | ✗ | ✗ | ✗ |
| PQ-only authentication (no classical fallback) | ✓ | ~⁸ | ✗ | ✗ | ✗ |
| Post-quantum signatures (ML-DSA-87) | ✓ | ✗ | ✗ | ✗ | ✗²⁰ |
| Optional end-to-end password | ✓ | ✗ | ✗ | ✗ | PIN only⁶ |
| Online-guess protection | ✓ | ✓ | ✗ | n/a¹ | n/a |
| Resume only by the original receiver | ✓ | ✗ | n/a | ✗ | n/a |
| **Network** | | | | | |
| Works across the internet | ✓ | ✓ | ✓ | ✓ | ✗ |
| Direct transfer, whatever the size | ✓ | ✗³ | ✗ | ✓ | ✓ (LAN) |
| No third-party infrastructure | ✓ | ✗³ | ✓ | ✓ | ✓ |
| Works with only port 443 open | ✓ | ✗ | ✗ | ✓ | n/a |
| Same LAN, no internet | ✓ | ✓ | ✗ | Opt-in | ✓ |
| **Tooling** | | | | | |
| Received-file manifest with SHA-256 | ✓ | ✗ | ✗ | ✗ | ✗ |
| JSON output and built-in diagnostics | ✓ | ✗ | ✗ | ✗ | ✗ |
| Headless / embeddable API | ✓ | ✓¹⁴ | ~¹⁵ | ✗¹⁶ | ~¹⁷ |
| Stdin and stdout streaming | ✓ | ✓ | ✗ | ✗ | ✗ |
| Signed releases | Checksums⁷ | ✗ | n/a⁴ | ✗ | Windows binaries |

¹ sendme uses a long ticket that names the sender's public key. It must
be copied whole, and anyone who sees it can download.
² Three words from a 7,223-word list (~38 bits). croc's relay learns the
first word and sees code-derived room material, so the relay-side search
space is smaller than the nominal code strength; `--letters` raises
croc's code to about 113 bits. fsend defaults to 80 bits and
`--code-length=32` raises it to 160 bits.
³ Under 128 MiB, croc sends data through its relay; above, through
Tailscale's WireGuard with Tailscale's public DERP servers as fallback.
⁴ Distributed as a Python package on PyPI.
⁵ LocalSend pins a self-signed certificate to the fingerprint each
device announces over unauthenticated multicast, so a device on the LAN
can pose as another.
⁶ A receive PIN checked over that TLS connection, not a PAKE.
⁷ fsend signs each release's `checksums.txt` with Sigstore (cosign,
keyless) and publishes build-provenance attestations. The binaries carry
no Apple or Microsoft code signature, so a browser download meets
Gatekeeper or SmartScreen.
⁸ croc's experimental `--pake pq` (or `auto` with a PQ-capable peer)
uses a post-quantum PAKE with P-384/ML-KEM-1024; `auto` falls back to
classical SPAKE2 for older peers. The data keys follow the PAKE. That
path is experimental and unaudited. fsend's CPaceOQUAKE is also
unaudited, but it is the default for every release target.

## Security: fsend vs croc

croc now has a real draft-04 PQ PAKE, so the difference is not "PQ vs no
PQ." It is whether PQ is the only path, what the relay learns, and how
the PAKE is bound.

`✓` always · `✗` not provided · `~` conditional or opt-in.

| Property | **fsend** | **croc** |
|---|:---:|:---:|
| Signed Create/Join and signaling | ✓ | ✗ |
| Code-derived signing identity; server slot is not a join credential | ✓ | ✗ |
| Per-epoch Join challenge and signaling sequence replay protection | ✓ | ✗ |
| Resume only by the original receiver | ✓ | ✗ |
| PQ authentication is the default | ✓ | ~⁹ |
| PQ end-to-end encryption is the default | ✓ | ~⁹ |
| No classical auth fallback | ✓ | ~⁹ |
| Post-quantum signatures (ML-DSA-87) | ✓ | ✗ |
| PQ TLS group enforced on control and data | ✓ | ✗¹⁰ |
| PAKE bound to the TLS session | ✓ | ~¹¹ |
| Relay/server never learns a code word | ✓ | ✗ |
| Server logs omit client IPs and secrets by default | ✓ | ✗¹⁹ |
| Default code strength | **80 bits** | 38 bits |
| Optional stronger code | **160 bits** (`--code-length=32`) | ~113 bits (`--letters`) |
| Optional end-to-end password factor | ✓ | ✗¹² |
| Peer confirmation part of the handshake | ✓ | ~¹³ |
| Per-file BLAKE3 + resume | ✓ | ✗ |
| Mixed-version fallback (availability, not security) | ✗ | ✓ |

⁹ croc's `--pake pq` forces the PQ PAKE; the default `--pake auto` falls
back to classical SPAKE2 when the peer does not support it.

¹⁰ croc's data keys follow the PAKE, but its separate transport group is
not enforced. With `--pake pq` the data path is PQ; `auto` can be
classical.

¹¹ croc's library takes an application-supplied session context; it does
not bind the PAKE to a TLS exporter the way fsend does. The security
depends on croc's integration.

¹² croc's `--pass` only unlocks its relay; it is not an end-to-end PAKE
factor.

¹³ croc's library says a nil `Finish` error does not authenticate the
peer and leaves final key confirmation to the caller.
¹⁴ Go package only (`github.com/schollz/croc/v11/src/croc`: `New`,
`Send`, `Receive`); its options mirror the CLI, it has no separate
embedding guide, and final key confirmation is left to the caller
(see ¹³).
¹⁵ The Python library provides the encrypted record pipe and Transit
connection, not the file-transfer protocol; applications must implement
send/receive negotiation themselves.
¹⁶ The `sendme` crate is a binary, not a library. Its `iroh` and
`iroh-blobs` dependencies are the reusable layers.
¹⁷ The protocol is documented and third-party libraries exist, and the
official CLI has a headless `send --to` mode, but the core Rust crate is
an unpublished path dependency inside the LocalSend repository.
¹⁸ fsend signs Create, Join, and every signaling envelope with a
code-derived ML-DSA-87 identity, per-epoch challenges, and replay
protection; croc's relay learns code-derived room material and has no
equivalent signed rendezvous layer. The other tools use PAKE, ticket, or
multicast models without code-derived signed signaling.
¹⁹ fsend access logs carry route and status metadata only at every
level, with no client IPs, paths, tokens, or bodies. croc's relay
defaults to debug logging and logs connecting client IP addresses
(`src/tcp/tcp.go`); it does redact room and password values from
client-side errors.
²⁰ fsend signs Create/Join/signaling and its ephemeral self-signed TLS
certificate with ML-DSA-87 (FIPS 204, NIST category 5); no classical
signature algorithms remain. The other tools have no post-quantum
signature layer.

**Bottom line:** fsend is the stronger security design: PQ is mandatory
for the end-to-end content and peer authentication, the PAKE is bound to
the enforced TLS session, the server never gets a code word, rendezvous
and signaling are signed with a code-derived identity (so the server
cannot join or forge them with the public-key slot), and the code is 80
bits by default rather than 38 (160 bits with `--code-length=32`). croc's
one genuine advantage here is mixed-version compatibility: `auto` can
fall back to SPAKE2. That is the price of fsend's no-fallback design, not
a free win.

Both PQ paths are unaudited; this table compares design and defaults, not
implementation assurance.

## What sets fsend apart

- **The server never learns the code.** It sees only the code-derived
  ML-DSA-87 public key and its hashed slot, and signed
  rendezvous/signaling blobs, never the code or password. Default fsend
  codes have 80 bits of entropy (160 with
  `--code-length=32`). By contrast, croc's relay learns the first of its
  three code words and code-derived room material (see ²), so the
  relay-side search space is already narrower than the nominal 38 bits;
  its `--pass` also only unlocks the relay instead of authenticating the
  two peers end to end.
- **No server-side code authority.** fsend requires signed Create, Join,
  and signaling (with a fresh Join challenge per epoch), so the server
  cannot join, impersonate a peer, or forge signaling with only the
  public-key slot. Session creation, joins, waiting slots, signaling
  envelopes, and relay bytes are bounded by configurable caps, and bearer
  tokens are stored hashed. In croc, the relay learns the first code word
  and code-derived room material; its `--pass` only unlocks the relay
  rather than authenticating the peers, and its default `--pake auto` can
  fall back to classical SPAKE2 — server-side weaknesses fsend avoids by
  design.
- **The code authenticates the encrypted channel itself** (CPaceOQUAKE
  bound to TLS 1.3). A man in the middle, even the server, fails. Add the
  generated `--password` for an independent second factor. croc's
  `--pass` only unlocks its relay; LocalSend has no shared secret.
- **Post-quantum encryption, always.** SecP384r1MLKEM1024 (P-384 plus
  ML-KEM-1024) on every connection, with the negotiated group enforced
  on the control and data connections and no classical fallback.
  croc's transport follows its PAKE, so its experimental `--pake pq` is
  post-quantum too, but `auto` falls back to SPAKE2 for older peers
  (see ⁸). fsend's first-contact authentication is CPaceOQUAKE, a hybrid
  post-quantum PAKE; `--password` is a second, independent factor.
- **Direct whatever the size, on port 443.** croc relays everything
  under 128 MiB, uses TCP 9009–9017, and needs Tailscale for larger
  files. LocalSend works only on the local network.
- **Verifiable.** Per-file BLAKE3 checks, resume only from the original
  device, `--manifest` with SHA-256, `--json` and `fsend doctor`.

## Speed

Both ends on one machine (Apple M5 Pro), so the network is out of the
picture: what's left is each tool's own overhead. Time from starting the
sender to the receiver finishing, with every byte written and checked.
Median of 3 or more runs.

| | **fsend** | **croc** | **magic-wormhole** | **sendme** | **LocalSend** |
|---|---:|---:|---:|---:|---:|
| **One 1 GiB file** (random data) | | | | | |
| Local network | 0.65 s<br>~1,650 MB/s | 1.08 s<br>~990 MB/s | 16.3 s<br>~66 MB/s | 11.9 s<br>~90 MB/s¹ | **0.63 s**<br>~1,700 MB/s⁵ |
| Direct between networks | 12.2 s<br>~88 MB/s | 21.3 s<br>~50 MB/s² | 16.3 s<br>~66 MB/s³ | **11.9 s**<br>~90 MB/s⁴ | local network only |
| **A folder of 5,000 files of 20 KiB** (102 MB) | | | | | |
| Local network | **1.08 s**<br>~95 MB/s | 7.19 s<br>~14 MB/s | 4.80 s<br>~21 MB/s | 38.3 s<br>~3 MB/s | 1.61 s<br>~64 MB/s⁵ |
| Direct between networks | **2.29 s**<br>~45 MB/s | 7.09 s<br>~14 MB/s, relayed² | 4.80 s<br>~21 MB/s³ | 38.3 s<br>~3 MB/s⁴ | local network only |


- **Local network:** fsend, croc and magic-wormhole use TCP, LocalSend
  HTTPS, sendme QUIC.
- **Direct between networks**, forced on one machine: fsend with
  `--mode direct` (QUIC), croc with Tailscale's WireGuard.
- Random data, so compression doesn't help anyone.
- Between two real machines, the network and disks add to these times.

¹ Median of 3 runs; no relay fallback was observed.
² croc sends files of 128 MiB or more over Tailscale's WireGuard
(`--transport derp --no-local`), and smaller transfers through its
relay (measured with a relay on the same machine, `--transport relay --no-local`).
³ Same connection as on the local network. magic-wormhole can't punch
through NAT: between networks it's direct only if one side accepts
incoming connections.
⁴ Same QUIC path as on the local network.
⁵ `localsend-cli`, driven through a pty. Its time starts when the device
is picked, so it leaves out the startup and discovery the others
include. The CLI flattens a folder's files into the destination folder,
so the folder went as its 5,000 files.

All rows re-measured on 14 December 2026 on an Apple M5 Pro with the
latest releases: fsend from this repository, croc v11.7.2,
magic-wormhole 0.25.0, sendme v0.37.3 and LocalSend CLI v1.19.1. fsend
and croc's local network paired through a server or relay on the same
machine; magic-wormhole through its public mailbox; sendme by ticket.

## Emulated networks

On one machine there is no network to slow anything down. To see how
the tools behave on a real one, loopback is shaped: the earlier Mac run
used pf and dummynet ([`scripts/bench/shape.sh`](../scripts/bench/shape.sh)),
and the 14 December 2026 re-measurement below shaped a Linux arm64
container's loopback with tc netem at the same settings (MTU 1,500
bytes; only benchmark traffic delayed, rate-limited and dropped). Each
run is timed from starting the sender to the receiver finishing, every
byte checked; [`scripts/bench/transfer.sh`](../scripts/bench/transfer.sh)
reproduces one run and reports both sides' peak memory.

- **LAN:** 1 Gbit/s, no added delay. The shaper caps it at about
  540 Mbit/s of real throughput.
- **Internet:** 100 Mbit/s, 30 ms round trip, with 0.1% random packet
  loss or none.

fsend takes its local route on the LAN, and its peer-to-peer QUIC route
(`--mode direct`) on the internet profiles. croc finds the sender on the LAN.
On the internet profiles it runs with `--no-local` through its relay
on the same machine, each leg shaped with half the delay. With its
public relay, croc sends 128 MiB or more over Tailscale's WireGuard
instead (see footnote ² above), which this setup doesn't reproduce.

Median of 3 runs, peak memory as sender / receiver. Both tools were
re-measured on 14 December 2026 on an Apple M5 Pro in a Linux arm64
container using tc netem (540 Mbit/s effective LAN; 100 Mbit/s, 30 ms
RTT, with 0.1% loss or none; croc ran through a local relay with each
leg shaped at half the delay), using freshly generated 657 MB source
tree and 10,939-file (139 MB) tree corpora. fsend is from this
repository; croc is v11.7.2.

**LAN:**

| | **fsend** | **croc** |
|---|---:|---:|
| One 1 GiB file (random) | **16.9 s**, **34 / 28 MiB** | 34.0 s, 50 / 45 MiB |
| 657 MB of source code | **2.9 s**, 77 / 36 MiB | 15.2 s, 51 / 46 MiB |
| 10,939 files (139 MB) | **0.80 s**, 67 / 44 MiB | 5.27 s, 68 / 64 MiB |

fsend's sender uses more memory on compressible data. It adds
compressors, up to four, for as long as the network waits on
them, which is where its speed on text comes from.

**Internet, 0.1% loss:**

| | **fsend** | **croc** |
|---|---:|---:|
| One 256 MiB file (random) | **24.4 s**, 46 / 33 MiB | 24.7 s, **28 / 28 MiB** |
| 657 MB of source code | **17.3 s**, 62 / 42 MiB | 46.8 s, **35 / 38 MiB** |
| 10,939 files (139 MB) | **5.3 s**, 63 / 48 MiB | 15.1 s, 58 / 60 MiB |

A single loss-based connection is capped by packet loss: at 0.1% loss
and a 30 ms round trip, one connection gets about 1.7 MB/s however fast
the link is. fsend's direct route therefore spreads each transfer over
eight QUIC connections that join the first one's authenticated session.
croc opens four TCP connections.

**Internet, no loss:**

| | **fsend** | **croc** |
|---|---:|---:|
| One 256 MiB file (random) | 24.4 s, 46 / 36 MiB | **23.4 s**, **29 / 30 MiB** |
| 657 MB of source code | **17.1 s**, 66 / 42 MiB | 43.1 s, **37 / 38 MiB** |
| 10,939 files (139 MB) | **5.2 s**, 59 / 43 MiB | 12.7 s, 52 / 59 MiB |

## Memory

Peak resident memory while sending one 1 GiB file, both ends on one
machine, median of 3–5 runs (`/usr/bin/time -l`), re-measured on
14 December 2026 on an Apple M5 Pro:

| | **fsend** | **croc** | **magic-wormhole** | **sendme** |
|---|:---:|:---:|:---:|:---:|
| Sender / receiver | 35 / 31 MiB | 41 / 37 MiB | 72 / 71 MiB¹ | **20 / 19 MiB** |

¹ Including the Python 3.14 interpreter.

fsend's figure includes the memory-hard Argon2id derivation of the share
code (32 MiB, [Security](security.md#share-codes)). LocalSend is a
desktop app and wasn't measured.

## Trade-offs

- croc has a browser receiver, QR codes, custom code phrases,
  store-and-forward and SOCKS5.
- magic-wormhole supports Tor and ships a Python library.
- sendme serves one send to many receivers, and can pair with no server
  when one side is directly reachable.
- LocalSend has graphical apps for Android, iOS, macOS, Windows and
  Linux, and lets a browser on the LAN receive through a link.

fsend is a command-line tool: one code, one receiver, by design.

## Sources

- **fsend:** this repository; see [architecture](architecture.md) and
  [security](security.md).
- **croc** [v11.7.2](https://github.com/schollz/croc/tree/v11.7.2):
  `src/codephrase/codephrase.go` (word list, room hash),
  `src/croc/tailcat_negotiation.go` (128 MiB threshold),
  `src/croc/croc.go` (library entry points), `src/tcp/defaults.go`
  (join caps), `disco.json` (relay ports).
- **croc PQ** [`schollz/pqpake` v0.1.0](https://github.com/schollz/pqpake):
  README (draft-04 suites, application-level final confirmation,
  unaudited research software).
- **magic-wormhole** [0.25.0](https://github.com/magic-wormhole/magic-wormhole/tree/0.25.0):
  `cli/cli.py`, `cli/public_relay.py`, `docs/introduction.rst` (library
  is a record pipe; file transfer is in the CLI); its
  [threat model](https://magic-wormhole.readthedocs.io/en/latest/attacks.html)
  notes the 16-bit default has no rate limiting.
- **sendme** [v0.37.3](https://github.com/n0-computer/sendme/tree/v0.37.3):
  `src/main.rs`, `Cargo.toml`, iroh's default relays.
- **LocalSend** [v1.19.1](https://github.com/localsend/localsend/tree/v1.19.1):
  `app/lib/provider/network/webrtc/signaling_provider.dart`
  (`webRTCEnabled = false`: internet transfer is not enabled),
  `cli/src/app/headless.rs` (headless send mode) and
  `packages/core/Cargo.toml` (internal crate),
  `packages/core/src/http/client/` (rustls with the `ring` provider,
  certificate pinned to the announced fingerprint),
  `packages/core/src/http/server/mod.rs` (receive PIN), and
  `CODE_SIGNING.md` (Windows signing via SignPath).

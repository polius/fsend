# fsend compared with croc, magic-wormhole, sendme and LocalSend

All five encrypt by default and need no account. They differ in where
they work, what a server learns, and how fast they are
([Speed](#speed)).

> Checked against source code on 24 October 2026; fsend's v5 comparison
> updated on 12 December 2026: fsend (v5 auth, wire protocol 4), croc v11.5.5
> (PQ behaviour re-checked against v11.7.2),
> magic-wormhole 0.24.0, sendme v0.37.1, LocalSend v1.18.2. Out of date?
> [Open an issue](https://github.com/polius/fsend/issues).

## At a glance

| | **fsend** | **croc** | **magic-wormhole** | **sendme** | **LocalSend** |
|---|:---:|:---:|:---:|:---:|:---:|
| **Security** | | | | | |
| Peer authenticated by a shared secret | ✓ | ✓ | ✓ | Sender only¹ | ✗⁵ |
| No part of the code reaches a server | ✓ | ✗ | ✗ | n/a¹ | n/a |
| Default code strength | **~45 bits** | ~38 bits² | 16 bits | n/a¹ | n/a |
| Post-quantum encryption | ✓ | ~⁸ | ✗ | ✗ | ✗ |
| Post-quantum authentication | ✓ | ~⁸ | ✗ | ✗ | ✗ |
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
| Stdin and stdout streaming | ✓ | ✓ | ✗ | ✗ | ✗ |
| Signed releases | Checksums⁷ | ✗ | n/a⁴ | ✗ | Windows binaries |

¹ sendme uses a long ticket that names the sender's public key. It must
be copied whole, and anyone who sees it can download.
² Three words from a 7,223-word list (~38 bits). croc's relay sees
code-derived room material, so the relay-side search space is smaller;
`--letters` raises the code to about 113 bits.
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
path is experimental and unaudited. fsend's v5 CPaceOQUAKE is also
unaudited, but it is the default for every release target.

## Security: fsend vs croc

croc now has a real draft-04 PQ PAKE, so the difference is not "PQ vs no
PQ." It is whether PQ is the only path, what the relay learns, and how
the PAKE is bound.

`✓` always · `✗` not provided · `~` conditional or opt-in.

| Property | **fsend** | **croc** |
|---|:---:|:---:|
| PQ authentication is the default | ✓ | ~⁹ |
| PQ end-to-end encryption is the default | ✓ | ~⁹ |
| No classical auth fallback | ✓ | ~⁹ |
| PQ TLS group enforced on control and data | ✓ | ✗¹⁰ |
| PAKE bound to the TLS session | ✓ | ~¹¹ |
| Relay/server never learns a code word | ✓ | ✗ |
| Default code strength | **45 bits** | 38 bits |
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

**Bottom line:** fsend is the stronger security design: PQ is mandatory
for the end-to-end content and peer authentication, the PAKE is bound to
the enforced TLS session, the server never gets a code word, and the code
is 45 bits rather than 38. croc's one genuine advantage here is mixed-version
compatibility: `auto` can fall back to SPAKE2. That is the price of
fsend's no-fallback design, not a free win.

Both PQ paths are unaudited; this table compares design and defaults, not
implementation assurance.

## What sets fsend apart

- **The server never learns the code.** It sees only argon2id(code),
  salted daily. croc's relay learns the first of its three words.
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

Both ends on one machine (Apple M2 Pro), so the network is out of the
picture: what's left is each tool's own overhead. Time from starting the
sender to the receiver finishing, with every byte written and checked.
Median of 3 or more runs.

| | **fsend** | **croc** | **magic-wormhole** | **sendme** | **LocalSend** |
|---|---:|---:|---:|---:|---:|
| **One 1 GiB file** (random data) | | | | | |
| Local network | 0.9 s<br>~1,200 MB/s | 1.9 s<br>~580 MB/s | 21 s<br>~52 MB/s | 25 s<br>~43 MB/s¹ | **0.7 s**<br>~1,500 MB/s⁵ |
| Direct between networks | **19 s**<br>~57 MB/s | 34 s<br>~32 MB/s² | 21 s<br>~52 MB/s³ | 25 s<br>~43 MB/s⁴ | local network only |
| **A folder of 5,000 files of 20 KiB** (102 MB) | | | | | |
| Local network | **1.6 s**<br>~63 MB/s | 9.1 s<br>~11 MB/s | 5.8 s<br>~18 MB/s | 35 s<br>~3 MB/s | 2.3 s<br>~45 MB/s⁵ |
| Direct between networks | **2.7 s**<br>~38 MB/s | 9.8 s<br>~10 MB/s, relayed² | 5.8 s<br>~18 MB/s³ | 35 s<br>~3 MB/s⁴ | local network only |


- **Local network:** fsend, croc and magic-wormhole use TCP, LocalSend
  HTTPS, sendme QUIC.
- **Direct between networks**, forced on one machine: fsend with
  `--mode direct` (QUIC), croc with Tailscale's WireGuard.
- Random data, so compression doesn't help anyone.
- Between two real machines, the network and disks add to these times.

¹ Median of 7 runs. 3 were much slower (22, 9, 9 MB/s), probably through
iroh's relay.
² croc sends files of 128 MiB or more over Tailscale's WireGuard
(`--transport derp`; every run reported `path=direct`), and smaller
transfers through its relay (measured with a relay on the same machine).
³ Same connection as on the local network. magic-wormhole can't punch
through NAT: between networks it's direct only if one side accepts
incoming connections.
⁴ Same QUIC path as on the local network.
⁵ `localsend-cli`, driven through a pty. Its time starts when the device
is picked, so it leaves out the startup and discovery the others
include. The folder went as 5,000 files.

Measured on 16 November 2026: croc v11.6.5, magic-wormhole 0.24.0,
sendme v0.37.1, LocalSend CLI v1.18.2. fsend re-measured on 21 November
2026 with this repository's code. croc
v11.5.5 failed 2 of 3 runs, so the table uses v11.6.5.

## Emulated networks

On one machine there is no network to slow anything down. To see how
the tools behave on a real one, the Mac's loopback is shaped with pf and
dummynet ([`scripts/bench/shape.sh`](../scripts/bench/shape.sh)): its
MTU is set to 1,500 bytes, and only the benchmark's own traffic is
delayed, rate-limited and dropped. Each run is timed from starting the
sender to the receiver finishing, every byte checked;
[`scripts/bench/transfer.sh`](../scripts/bench/transfer.sh) reproduces
one run and reports both sides' peak memory.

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

Median of 3 runs, peak memory as sender / receiver. Measured on
20 November 2026 on the same Mac as above, with fsend from this
repository and croc v11.6.5.

**LAN:**

| | **fsend** | **croc** |
|---|---:|---:|
| One 1 GiB file (random) | **16.4 s**, **34 / 31 MiB** | 37.6 s, 37 / 34 MiB |
| 657 MB of source code | **2.3 s**, 50 / 31 MiB | 15.1 s, 40 / 34 MiB |
| 10,939 files (139 MB) | **3.5 s**, 63 / 50 MiB | 37.5 s, 57 / 55 MiB |

fsend's sender uses more memory on compressible data. It adds
compressors, up to four, for as long as the network waits on
them, which is where its speed on text comes from.

**Internet, 0.1% loss** (re-measured on 21 November 2026 with eight
connections, mean of 2 runs, both tools in the same session):

| | **fsend** | **croc** |
|---|---:|---:|
| One 256 MiB file (random) | **24.7 s**, 45 / 36 MiB | 30.4 s, **34 / 33 MiB** |
| 657 MB of source code | **12.9 s**, 55 / 40 MiB | 46.5 s, **35 / 34 MiB** |
| 10,939 files (139 MB) | **4.8 s**, 64 / 65 MiB | 45.1 s, **56 / 56 MiB** |

A single loss-based connection is capped by packet loss: at 0.1% loss
and a 30 ms round trip, one connection gets about 1.7 MB/s however fast
the link is. fsend's direct route therefore spreads each transfer over
eight QUIC connections that join the first one's authenticated session.
croc opens four TCP connections.

**Internet, no loss:**

| | **fsend** | **croc** |
|---|---:|---:|
| One 256 MiB file (random) | **25.0 s**, 44 / 35 MiB | 27.4 s, **33 / 32 MiB** |
| 657 MB of source code | **12.9 s**, 50 / 38 MiB | 42.8 s, **36 / 34 MiB** |
| 10,939 files (139 MB) | **4.5 s**, 64 / 63 MiB | 42.2 s, **55 / 56 MiB** |

## Memory

Peak resident memory while sending one 1 GiB file, both ends on one
machine, median of 5 runs (`/usr/bin/time -l`):

| | **fsend** | **croc** | **magic-wormhole** | **sendme** |
|---|:---:|:---:|:---:|:---:|
| Sender / receiver | 34 / 35 MiB | 37 / 34 MiB | 65 / 65 MiB¹ | **20 / 18 MiB** |

¹ Including the Python 3.14 interpreter.

fsend's figure includes the memory-hard Argon2id stretch of the share
code (8 MiB, [Security](security.md#share-codes)). LocalSend is a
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
- **croc** [v11.5.5](https://github.com/schollz/croc/tree/v11.5.5):
  `src/codephrase/codephrase.go` (word list, room hash),
  `src/croc/tailcat_negotiation.go` (128 MiB threshold),
  `src/tcp/defaults.go` (join caps), `disco.json` (relay ports).
- **croc PQ** [`schollz/pqpake` v0.1.0](https://github.com/schollz/pqpake):
  README (draft-04 suites, application-level final confirmation,
  unaudited research software).
- **magic-wormhole** [0.24.0](https://github.com/magic-wormhole/magic-wormhole/tree/0.24.0):
  `cli/cli.py`, `cli/public_relay.py`; its
  [threat model](https://magic-wormhole.readthedocs.io/en/latest/attacks.html)
  notes the 16-bit default has no rate limiting.
- **sendme** [v0.37.1](https://github.com/n0-computer/sendme/tree/v0.37.1):
  `src/main.rs`, `Cargo.toml`, iroh's default relays.
- **LocalSend** [v1.18.2](https://github.com/localsend/localsend/tree/v1.18.2):
  `app/lib/provider/network/webrtc/signaling_provider.dart`
  (`webRTCEnabled = false`: internet transfer is not enabled),
  `packages/core/src/http/client/` (rustls with the `ring` provider,
  certificate pinned to the announced fingerprint),
  `packages/core/src/http/server/mod.rs` (receive PIN), and
  `CODE_SIGNING.md` (Windows signing via SignPath).

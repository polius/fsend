# Security

## In short

- Files are encrypted end to end, with TLS 1.3 and a post-quantum key
  exchange.
- The share code authenticates both sides through CPaceOQUAKE, a hybrid
  post-quantum PAKE, bound to the TLS session. A man in the middle, even
  the server, can't get in.
- The optional `--password` is a high-entropy PSK and an independent
  second factor.
- The pairing server receives only an opaque room ID derived from the
  code's first four letters — never the literal room, the 6-letter PAKE
  secret, password, file names or contents. The room ID is prefix/log
  hygiene, not secrecy: its 18-bit room space is enumerable. The relay sees
  only encrypted data and its size/timing.
- The code is the first secret: whoever uses it first receives the
  transfer. Add `--password` for a second, independent factor.
- Use `--local` for a transfer that never contacts the server, relay,
  or update checker.

## Encryption and authentication

Every route runs **TLS 1.3** between the two devices, never ending at
the server. On the local network that's TLS over TCP (QUIC as a
fallback). Across the internet it's QUIC.

TLS alone authenticates nothing: the sender's certificate is
self-signed and not checked. Authentication comes from **CPaceOQUAKE**
(draft-vos-cfrg-pqpake-04): CPace (CPACE-X25519-SHA512) composed with
OQUAKE over ML-BUA-sKEM-1024. Both sides prove they know the code without
sending it; the optional password adds a separate PSK check on top. The
composition is post-quantum if either CPace or OQUAKE holds.

**Binding.** CPaceOQUAKE uses the TLS exporter (RFC 5705) as its session id.
Both sides then exchange confirmation tags over the exporter, the PAKE
transcript and the direction. A man in the middle has a different TLS
session with each side, so the tags can't match, and the handshake fails
(`E022`) before any data moves.

**Order.** The receiver sends its tag first, and the sender answers only
a correct one. So every guess against a sender is a wrong tag that the
sender sees and counts. A peer that leaves without a tag learns nothing.

**`--password`** is a second, symmetric factor. The sender draws a fresh
nonce; both sides derive a key with Argon2id over the password and the
session binding, then exchange role-separated HMAC tags. The password
never crosses the wire. An attacker who knows the code can attack the
password offline, so its entropy is the limit; the generated 256-bit
default makes that infeasible, and a quantum attacker gains nothing extra
against it. The sender's bare `-p`/`--password`
suggests a 32-byte password (43 base64url characters, 256 bits); press
Enter to use it. Pass the same value on the receiver. The sender allows
3 attempts per pairing; password failures share the code's 20-attempt
failure budget, so a code dies after at most 20 wrong password attempts
across pairings. A custom password is only as strong as its entropy.

If the receiver has a password and the sender claims none, the receiver
aborts: a sender cannot skip the second factor by pretending it is not
there.

## Post-quantum posture

**Encryption.** The TLS key exchange between the devices is
**SecP384r1MLKEM1024** (P-384 plus ML-KEM-1024, FIPS 203). It's the only
option offered, so there's no classical fallback to downgrade to, and
the group the handshake actually settled on is checked after the
handshake on both the control and data connections — a session that
somehow negotiated anything else is refused before the PAKE. A passive
recorder cannot decrypt the transfer with a future quantum computer.
ML-KEM-1024 is chosen over 768 because the draft's conservative
attacker-chosen-seed term leaves roughly 104-bit quantum security for
1024 versus about 75 for 768.

**Authentication without a password.** The six-letter PAKE secret
(23^6 ≈ 1.48×10^8, ~27.1 bits) runs CPaceOQUAKE: CPace over X25519
composed with OQUAKE over ML-BUA-sKEM-1024. OQUAKE keeps the PAKE
post-quantum even if X25519 falls, so an active quantum attacker cannot
test guesses offline against the OQUAKE component. The sender's and
receiver's 20-attempt caps bound one side's online guessing budget to
20 / 23^6 ≈ 1.35×10^-7 per pairing attempt; the four-letter room provides
collision-resistant rendezvous space, not secret entropy.

**Authentication with a password.** The generated password is 32 random
bytes (256 bits). It is used as a symmetric PSK — Argon2id over the
password and session binding, then HMAC tags — not as a PAKE. It is a
second, independent factor: even an attacker who breaks the code PAKE has
to guess the password, and 256 bits is infeasible (~128-bit quantum
margin). The receiver refuses a sender that claims no password when it
expects one.

**Status.** CPaceOQUAKE is new and has not been independently audited.
The implementation and vectors are in the repository; the public audit has
not been performed.

**Not covered.** The HTTPS connection to the pairing server uses Go's
defaults, and the server sees metadata. The TLS certificate is Ed25519,
self-signed and unverified; identity comes from the code and password,
not the certificate. A custom password is only as strong as its entropy.

## Keys and integrity

- **Fresh identity per session.** The sender makes a new Ed25519 key and
  a one-hour self-signed certificate, kept in memory only.
- **TCP route.** The file data travels on a second TLS connection. It
  counts only after both sides send a tag tying it to the session.
- **Integrity.** TLS protects every byte in transit. Each file also
  carries a BLAKE3 root (1 MiB blocks, plus the size). The receiver
  recomputes it and rejects a mismatch (`E011`). A resumed file's
  existing part is checked the same way. A clean transfer confirms it in
  the summary (`All files transferred · 12 files verified (BLAKE3)`),
  on both ends when both are 1.20.

## What the pairing server can see

The server introduces two devices, then steps aside
([why a server](architecture.md#why-a-server)). Every send registers
with it, even on one network, unless you use `--local`. `--local` also
skips the relay and the update check, so a local transfer makes no
outbound call at all.

| | Server sees |
|---|---|
| File contents, names, sizes, hashes | Never |
| Device names | Never |
| The share code's 6-letter PAKE secret | Never |
| Opaque room ID derived from the 4-letter room | Yes, in signaling/memory while a sender waits; never literal in URL paths or the mDNS name (LAN uses a separate room-only hash). Literal room is not sent. Not secret: 18-bit room space |
| `--password` | Never |
| Session ID, ICE credentials, role tokens | Yes, in memory, while the session lasts |
| Your public IP | Yes, in memory. Not logged by default. |
| Your local addresses | Yes, the ones offered for a direct connection. Link-local, VPN, container and VM interfaces are never sent. |
| Your fsend version | Yes |
| Relayed data | Only as encrypted bytes, with their size and timing |

After the first handshake, the two devices re-pair under a room derived
from their session secret with a 256-bit secret. It can't be linked to
the original code, and room collisions are harmless because the resume
secret is full-strength.

**What it writes to disk:** almost nothing.

- No database. Sessions live in memory and expire within an hour.
- No line per transfer. At the default log level: startup, shutdown,
  errors, and one line per failed request (route and status, no IP or
  room ID). `FSEND_LOG_LEVEL=debug` adds IPs and room IDs.
- Metrics, if enabled, are totals only, on a separate port.

Don't want to trust the public server? [Run your own](self-hosting.md).

## Share codes

A code like `abc-defg-jkm` has about **45 bits**: ten letters from a
23-letter alphabet (no `i`, `l`, `o`), split into two parts.

- **Room (first 4 letters).** `abcd`: 23^4 = 279,841 rooms (~18.1 bits).
  The client sends `SHA-256("fsend-room-id" + room)` truncated to 128
  bits as an opaque room ID — never the literal room. Join requests carry it
  in the JSON body, so it is not in URL paths or ordinary proxy logs.
  This is prefix/log hygiene, not secrecy: the 18-bit room space is
  trivially enumerable and precomputable. The server keeps a bounded list
  of waiting senders per room ID, only while at least one is waiting; an
  empty lookup creates nothing. A sender leaves the room
  while tentatively paired and returns on release or expiry; a confirmed
  pair or cancellation stays out, and rooms/sessions expire within an hour.
- **PAKE secret (remaining 6 letters).** `efgjkm`: 23^6 ≈ 1.48×10^8
  (~27.1 bits). Only the two devices know it; it is the CPaceOQUAKE
  secret and never reaches the server. The server has no verifier for
  it, so it cannot mount an offline attack or impersonate a peer without
  an online PAKE guess. A malicious server can return fake candidates, so
  the receiver also caps its candidate PAKE handshakes.
- **LAN discovery does not expose the secret.** The mDNS name and LAN port
  are derived from the 4-letter room with a fast domain-separated SHA-256,
  never from the PAKE secret. A passive LAN observer sees an opaque
  `fsend-<hex>.local` name and port; the 18-bit room space is enumerable,
  so this is mailbox/prefix hygiene, not secrecy, but it is not an offline
  verifier for the six-letter secret. Different rooms get different names.
  Senders sharing a room share the name and deterministic LAN port, so one
  gets the LAN shortcut and the others fall back to the server (the
  1,000-port range also has a 1-in-1,000 cross-room port collision, which
  falls back the same way). `--local` with two senders in one room can
  only reach the one that holds the port; use the server path or a fresh
  code for that collision.
- **Candidate trials handle collisions.** A receiver asks for a room's
  candidate list (bounded by `FSEND_SERVER_MAX_WAITERS_PER_ROOM`, default
  16, shuffled, and capped client-side at 64 per lookup) and tries its
  secret, hedging a slow candidate after 1.5s (at most eight concurrent
  trials; each trial is capped at 25s and a trial pass at 90s, enough to
  scan a default 16-slot room even if every candidate stalls). A wrong
  candidate fails PAKE, is released back into the room, and its sender
  keeps waiting; a pair removes that sender from the room tentatively, and
  the sender confirms PAKE to keep it out. A tentative pairing that never
  confirms expires back into the room after 45 seconds, so a stalled
  receiver can't hide a sender. The receiver starts at most 20 candidate
  PAKE handshakes per receive attempt, reserving each before Dial so
  hedged concurrency cannot overshoot. At 1,000,000 concurrent
  senders the average is about 1.8 wrong-candidate attempts per join. The
  4-letter room space stays comfortable at roughly a million concurrent
  senders (the default global session cap is 100,000); around ten million
  the collision rate would call for a longer code format.
- **One receiver.** Once a pair succeeds, both sides switch to a resume
  key from their session secret (a derived 4-letter room plus a 256-bit
  secret), so only the original receiver can reconnect. A late receiver
  with the original code sees an empty room (`E002`), unless another
  sender is waiting there.
- **Resume from the same device only.** The receiver keeps the resume
  key in its config folder (mode `0600`, up to 24 hours). Someone else
  with the code can't take over a dropped transfer.
- **Time-limited.** Each wait lasts up to an hour. The code dies when the
  sender exits.
- **Limits are on by default, including on self-hosted servers.** The
  server allows 60 new sessions, join lookups, and pair attempts per minute
  per IPv4 address or IPv6 /64 (4× per /48), 16 waiting senders per room,
  240 joins/pair attempts per room per minute, 100,000 joins globally per
  minute, and 100,000 active sessions globally. Every limit can be raised or
  disabled (`0`) by the operator. It trusts `X-Forwarded-For` only from proxies in
  `FSEND_SERVER_TRUSTED_PROXIES`.
- **The sender's attempt budget is per code and never resets.** The
  sender reserves each PAKE confirmation check before evaluating it — from
  the local listener or a candidate paired through the server — so at most
  20 guesses are evaluated even when handshakes run concurrently. After 8
  failed PAKEs it warns and keeps waiting; once 20 failures are charged —
  or a 21st evaluation is blocked — it stops the pairing round (`E046`) and
  the code is dead. A reconnect, listener
  restart, re-announcement, or releasing a wrong candidate does not reset
  the count; it lives on the send session, keyed by the six-letter secret,
  not the connection or the client IP. Version and group mismatches are
  not guesses and are not counted. The receiver separately starts at most
  20 candidate PAKE handshakes per receive attempt. A full budget against
  one side gives worst-case online guess probability
  20 / 23^6 ≈ 1.35×10^-7; the same secret attacked from both sides is
  bounded by roughly twice that (~2.7×10^-7).
- **Not the encryption key.** The code drives the PAKE; the optional
  password drives the PSK. Neither crosses the network, and neither feeds
  the TLS encryption keys.
- **Chosen by fsend.** You can't pick your own code.

**What this does not fix.** The room ID is effectively public to the
server: its 18-bit preimage space is trivially enumerable (hashing only
keeps the literal prefix out of memory/logs/URLs), and someone who knows a
room can ask the server for its candidate session IDs/ICE credentials
(rate-limited) or try to pair candidates. They still lack
the 6-letter PAKE secret, and each guess is an online PAKE failure
bounded by the sender's and receiver's 20-attempt caps and the server's
per-IP/per-room limits. A wrong candidate also burns one of the sender's
20 attempts, so an attacker in the same room can burn availability
(forcing a new code) but cannot buy more guesses or kill the sender before
the cap; a 45-second tentative lease bounds one stalled pairing (an
attacker who can pair candidates repeatedly can still burn availability,
as above). The server stores only room IDs
and sessions in memory; there is no offline verifier for the full code. A
passive mDNS observer sees an opaque room-derived name (the 18-bit room
space is enumerable), the sender's IP, and activity, but no verifier for the
PAKE secret; on-link answer filtering drops answers pointing off-link.

## Local-only transfers

`--local` uses mDNS discovery and a direct TCP/QUIC connection. It
disables the pairing server, the relay/STUN path, and the update check,
so nothing leaves the local network. It requires mDNS to work and both
devices to be on the same network; if the sender isn't found, fsend fails
rather than falling back to the server.

## The relay

The relay forwards encrypted data. Its protections stop abuse; secrecy
comes from the encryption.

- **Needs a session.** An allocation requires a session's role token,
  and returns a random 128-bit relay token.
- **Return-routability.** Over UDP, a peer registers only by echoing a
  cookie (an HMAC over a server secret, a 30-second epoch, the token and
  its address). A spoofed address never sees the cookie, so the relay
  can't be aimed at someone else. Replies don't amplify and are rate
  limited.
- **Two peers per allocation.** A third is refused.
- **TCP fallback** (`/v1/relay/ws`) authenticates with the role token.

A malicious relay can drop, delay or watch the volume of traffic. It
can't read it, change it, or pretend to be a peer.

## The resume key

- It's derived from a secret only the two devices hold, not from the
  code.
- The receiver stores it unencrypted (mode `0600`) in its config folder.
  Anyone who can read that folder could already run fsend as you.
- The sender keeps it in memory only.

## Release integrity

Each release includes:

- `checksums.txt`: SHA-256 of every archive, package and install script.
- `checksums.txt.sigstore.json`: a keyless Sigstore signature, made by
  the release workflow.
- GitHub build attestations for every archive, binary, `checksums.txt`
  and installer. Linux packages are covered through `checksums.txt`.
- An SBOM per archive.
- Reproducible builds: CI rebuilds and checks the bytes match.

To verify a download:

```sh
# 1. checksums.txt was signed by fsend's release workflow
cosign verify-blob --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp '^https://github\.com/polius/fsend/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  checksums.txt

# 2. the file matches checksums.txt
sha256sum --ignore-missing -c checksums.txt     # macOS: shasum -a 256 --ignore-missing -c checksums.txt

# or, instead of both: check the build provenance
gh attestation verify fsend_<version>_linux_amd64.tar.gz --repo polius/fsend
```

What's checked for you:

- **Install scripts** check the archive against `checksums.txt`. With
  `cosign` installed, they also require a valid signature (a missing
  bundle is refused, not downgraded to checksum-only). Without cosign they
  print a notice and only prove the download is intact, not who built it.
- **`fsend --update`** verifies the release signature over `checksums.txt`
  and the new install script before running it. When `cosign` is installed,
  a bad or missing signature aborts; when `cosign` is not installed, it
  prints a notice and continues with checksum verification.
- **Homebrew:** `gh attestation verify "$(brew --prefix)/bin/fsend" --repo polius/fsend`.

**The install address.** `getfsend.alzina.dev` only redirects to the
latest release's `install.sh` (and `/windows` to `install.ps1`). Whoever
controls that domain controls what the one-line install runs. To trust
GitHub alone, use
`https://github.com/polius/fsend/releases/latest/download/install.sh`
directly.

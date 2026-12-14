# Security

## In short

- Files are encrypted end to end, with TLS 1.3 and a post-quantum key
  exchange.
- The share code authenticates both sides through CPaceOQUAKE, a hybrid
  post-quantum PAKE, bound to the TLS session. A man in the middle, even
  the server, can't get in.
- The optional `--password` is a high-entropy PSK and an independent
  second factor.
- The pairing server never sees the code, password, file names or contents;
  the relay sees only encrypted data and its size/timing.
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
3 attempts per pairing and 3 pairings per send: at most 9 guesses. A
custom password is only as strong as its entropy.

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

**Authentication without a password.** The 45-bit code runs CPaceOQUAKE:
CPace over X25519 composed with OQUAKE over ML-BUA-sKEM-1024. OQUAKE keeps
the PAKE post-quantum even if X25519 falls, so an active quantum attacker
cannot test code guesses offline against the OQUAKE component. The 45 bits
still bound online guessing, as before.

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
| The share code | Never, only a value derived from it (the slot) |
| `--password` | Never |
| Slot, session ID, role tokens | Yes, in memory, while the session lasts |
| Your public IP | Yes, in memory. Not logged by default. |
| Your local addresses | Yes, the ones offered for a direct connection. Link-local, VPN, container and VM interfaces are never sent. |
| Your fsend version | Yes |
| Relayed data | Only as encrypted bytes, with their size and timing |

After the first handshake, the two devices re-pair under a slot derived
from their session secret. It can't be linked to the code.

**What it writes to disk:** almost nothing.

- No database. Sessions live in memory and expire within an hour.
- No line per transfer. At the default log level: startup, shutdown,
  errors, and one line per failed request (route and status, no IP or
  slot). `FSEND_LOG_LEVEL=debug` adds IPs and slots.
- Metrics, if enabled, are totals only, on a separate port.

Don't want to trust the public server? [Run your own](self-hosting.md).

## Share codes

A code like `abc-defg-jkm` has about **45 bits**: three groups of letters
from a 23-letter alphabet (no `i`, `l`, `o`).

- **The server sees a slot, not the code.** The slot is argon2id of the
  code (8 MiB, 5 passes, a little above one of OWASP's recommended
  settings), salted with the UTC day, cut to 16 bytes with HKDF.
  Reversing it means about 2^44 argon2id runs, far more than fit in the
  hour a code lives, and the daily salt makes precomputed tables useless
  after midnight. The mDNS name on the local network costs the same to
  reverse. Up to 1.17 the stretch used 64 MiB and 2 passes: each guess
  cost about three times as much, and fsend's memory peak was more than
  twice as high.
- **One receiver.** After the handshake, both sides switch to a resume
  key from their session secret. The code is marked used for 10 minutes
  (`E003`, then `E002`). A receiver that joins but never finishes the
  handshake doesn't use up the code.
- **Resume from the same device only.** The receiver keeps the resume
  key in its config folder (mode `0600`, up to 24 hours). Someone else
  with the code can't take over a dropped transfer.
- **Time-limited.** Each wait lasts up to an hour. The code dies when the
  sender exits.
- **Rate-limited.** The public server allows 30 new sessions and joins
  per minute per IPv4 address or IPv6 /64 (4× that per /48). It trusts
  `X-Forwarded-For` only from proxies in `FSEND_SERVER_TRUSTED_PROXIES`.
  On your own server the defaults are 5 open sessions and 30 new
  sessions/joins per minute per address (set either to `0` to disable the
  cap).
- **Three failed guesses end the code.** The sender counts every failed
  PAKE it sees for the code — on the local listener or on a live relay
  slot — and the third one stops
  the pairing round (`E046`): the listener closes, the code is dead, and
  you start a new transfer. A reconnect, a listener restart, or a
  re-announcement does not reset the count; it lives on the send session,
  keyed by the code, not on the connection or the client IP. Version and
  group mismatches are not guesses and are not counted. This is a hard
  availability trade: someone on the LAN can burn the three tries and
  force a new code, but cannot buy more guesses.
- **Not the encryption key.** The code drives the PAKE; the optional
  password drives the PSK. Neither crosses the network, and neither feeds
  the TLS encryption keys.
- **Chosen by fsend.** You can't pick your own code.

**What this does not fix.** A wrong code against the relay produces an
unknown slot, so the probe gets a 404 and never reaches the sender: those
joins are bounded by the server's per-network rate limit, not by the
three-try cap. And anyone who holds an argon2id-derived verifier can
attack the code offline — the relay holds `Slot(code, epoch)`, and the
mDNS name is an independent argon2id stretch of the same code. The bound
there is 45 bits of entropy, the ~6.7 ms cost of one argon2id guess, and
the one-hour window. It is out of reach for one machine, but it is a
residual, not zero, and CPaceOQUAKE does not remove it. The LAN name is
the price of serverless discovery.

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
  only prove the download is intact, not who built it.
- **`fsend --update`** verifies the release signature over `checksums.txt`
  and the new install script before running it. When `cosign` is installed,
  a bad or missing signature aborts; when `cosign` is not installed, it
  warns and continues with checksum verification.
- **Homebrew:** `gh attestation verify "$(brew --prefix)/bin/fsend" --repo polius/fsend`.

**The install address.** `getfsend.alzina.dev` only redirects to the
latest release's `install.sh` (and `/windows` to `install.ps1`). Whoever
controls that domain controls what the one-line install runs. To trust
GitHub alone, use
`https://github.com/polius/fsend/releases/latest/download/install.sh`
directly.

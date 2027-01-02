# Security

## In short

- Files are encrypted end to end, with TLS 1.3 and a post-quantum key
  exchange.
- The share code authenticates both sides through CPaceOQUAKE, a hybrid
  post-quantum PAKE, bound to the TLS session. A man in the middle, even
  the server, can't get in.
- The share code is also the seed of a code-derived ML-DSA-87 identity.
  Create, Join, and every signaling message (ICE credentials, candidates,
  control) are signed end to end; the server cannot forge or modify them.
- The optional `--password` is a high-entropy PSK and an independent
  second factor, applied after the code handshake. It is never folded into
  the code, key derivation, slot, or PAKE.
- The pairing server never sees the code, password, file names or contents;
  the relay sees only encrypted data and its size/timing.
- Default codes are 16 Crockford characters (80 bits); `--code-length=32`
  generates 32 characters (160 bits) for deployments that want a long-term
  margin against an untrusted server retaining the public-key verifier.
- Use `--local` for a transfer that never contacts the server, relay,
  or update checker.

## Encryption and authentication

Every route runs **TLS 1.3** between the two devices, never ending at
the server. On the local network that's TLS over TCP (QUIC as a
fallback). Across the internet it's QUIC. The TLS key exchange is
**SecP384r1MLKEM1024** on both control and data connections; no
classical fallback is offered.

TLS alone authenticates nothing: the sender's certificate is
self-signed and not checked. Authentication comes from **CPaceOQUAKE**
(draft-vos-cfrg-pqpake-04): CPace (CPACE-X25519-SHA512) composed with
OQUAKE over ML-BUA-sKEM-1024. Both sides prove they know the full
selected canonical code without sending it; the optional password adds a
separate PSK check on top. The composition is post-quantum if either
CPace or OQUAKE holds.

**Binding.** CPaceOQUAKE uses the TLS exporter (RFC 5705) as its session
id. Both sides then exchange confirmation tags over the exporter, the PAKE
transcript and the direction. A man in the middle has a different TLS
session with each side, so the tags can't match, and the handshake fails
before any data moves.

**Signed rendezvous and signaling.** A code determines an ML-DSA-87
(FIPS 204) keypair in the client; the server slot is a 32-byte SHA-256
hash of the public key. The public key itself is sent once in Create and
stored by the server for verifying later signatures; both clients derive
it locally from the code. The sender signs Create over the slot, sender
nonce, and raw sender signaling bytes. The receiver signs Join over the
slot, session ID, epoch, server challenge, receiver nonce, and raw
receiver signaling bytes. Every signaling envelope
(ICE credentials/candidates/control) is signed over slot, session ID,
epoch, role, sequence, kind, and raw body. Peers verify these signatures
before parsing or using any value; server verification is only an
honest-server abuse control, not trust. A Join challenge is fresh per
epoch and single-use, and sequence numbers are strictly increasing, so
replayed or reordered envelopes are rejected. Signaling payloads are
**signed, not encrypted**: the server sees their contents (ICE
credentials, candidates, control messages) and metadata. It cannot alter
or forge them.

**`--password`** is a second, symmetric factor. The sender draws a fresh
nonce; both sides derive a key with Argon2id over the password and the
session binding, then exchange role-separated HMAC tags. The password
never crosses the wire and is not an input to the code-derived key or
the server slot. The receiver discovers the sender first, then can prompt
for or retry the password; a missing password and a wrong password are
distinct errors. An attacker who knows the code can attack the password
offline, so its entropy is the limit; the generated 256-bit default makes
that infeasible. The sender allows 3 password attempts per pairing/send;
a custom password is only as strong as its entropy.

If the receiver has a password and the sender claims none, the receiver
aborts: a sender cannot skip the second factor by pretending it is not
there.

## Post-quantum posture

**Encryption.** The device-to-device TLS key exchange is
**SecP384r1MLKEM1024** (P-384 plus ML-KEM-1024, FIPS 203). It is the only
option offered, and the negotiated group is checked after the handshake
on both control and data connections. A passive recorder cannot decrypt
the transfer with a future quantum computer. ML-KEM-1024 is chosen over
768 because the draft's conservative attacker-chosen-seed term leaves
roughly 104-bit quantum security for 1024 versus about 75 for 768.

**Authentication without a password.** The full canonical code runs
CPaceOQUAKE: CPace over X25519 composed with OQUAKE over ML-BUA-sKEM-1024.
OQUAKE keeps the code PAKE post-quantum even if X25519 falls, so an
active quantum attacker cannot test code guesses offline against the
OQUAKE component. The code length bounds online guessing.

**Authentication with a password.** The generated password is 32 random
bytes (256 bits), used as a symmetric PSK — Argon2id over the password and
session binding, then HMAC tags — not as a PAKE. Even an attacker who
breaks the code PAKE has to guess the password. The receiver refuses a
sender that claims no password when it expects one.

**Post-quantum signatures.** Create, Join, and signaling are signed with
**ML-DSA-87** (FIPS 204, NIST category 5), matching ML-KEM-1024 and
CNSA 2.0. Its private key is derived from the code through Argon2id. The
ephemeral self-signed TLS certificate also uses ML-DSA-87; it is not
trusted, only used as a transport carrier. There is no classical signing
fallback; clients and servers share one signature suite.

**Status.** CPaceOQUAKE is new and has not been independently audited.
The implementation and vectors are in the repository; an independent
review remains a release gate.

## Keys and integrity

- **Code-derived identity.** For canonical code `C`, `master =
  Argon2id(C, SHA-256("fsend-master-salt-v1")[:16], 32 MiB, time=3,
  lanes=4, 32 bytes)`. `sign_seed = HKDF-SHA256(master, SHA-256(
  "fsend-kdf-salt-v1"), "fsend-sign-v1", 32)`; the ML-DSA-87 keypair comes
  from that seed, and `slot = SHA-256("fsend-slot-v1" || public key)`.
  Parameters are fixed protocol-wide, with no clock or UTC-day salt, and
  the derivation is cached once per process. The password is never an
  input.
- **Slot is a verifier, not a capability.** The server slot is the
  SHA-256 hash of the ML-DSA-87 public key; the public key itself is sent
  once on Create and stored on the server. Knowing the slot or public key
  does not let an attacker Join or sign anything; possessing the code
  lets them derive the private key and is authorization to disrupt the
  transfer.
- **Fresh transport identity per session.** The sender makes a new
  ML-DSA-87 transport key and one-hour self-signed certificate, kept in
  memory only.
- **TCP route.** File data travels on a second TLS connection that counts
  only after both sides send a tag tying it to the session.
- **Integrity.** TLS protects every byte in transit. Each file also
  carries a BLAKE3 root (1 MiB blocks, plus the size). The receiver
  recomputes it and rejects a mismatch (`E011`). A resumed file's existing
  part is checked the same way.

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
| The share code | Never |
| `--password` | Never |
| Slot (SHA-256 of the ML-DSA-87 public key), public key (sent once on Create), session ID, signed Create/Join/signaling blobs | Yes, in memory, while the session lasts |
| ICE candidates and control signaling | Yes, readable but signed; the server cannot alter them undetected |
| Bearer role tokens | Only SHA-256 hashes in memory; raw tokens appear transiently on live request headers |
| Your public IP | Yes, in memory; rate-limit key only |
| Your local addresses | Yes, the ones offered for a direct connection. Link-local, VPN, container and VM interfaces are never sent. |
| Your fsend version | Yes |
| Relayed data | Only as encrypted bytes, with their size and timing |

After the first handshake, the two devices re-pair under a resume key
derived from their session binding. It cannot be linked to the code.

**What it writes to disk:** almost nothing.

- No database. Sessions live in memory and expire within an hour.
- No line per transfer. Access logs carry route and status metadata only —
  never paths, IP addresses, tokens, bodies, signatures, slots, codes, or
  `Authorization` headers at any log level. Documented deployment
  requirement: TLS-terminating reverse proxies must not log request bodies
  or `Authorization` headers.
- Metrics, if enabled, are totals only, on a separate port.

Don't want to trust the public server? [Run your own](self-hosting.md).

## Share codes

A code is Crockford Base32 (`0-9 A-Z` without `I`, `L`, `O`, `U`), 16
characters (`XXXX-XXXX-XXXX-XXXX`, 80 bits) by default or 32 characters
(`XXXX-XXXX-XXXX-XXXX-XXXX-XXXX-XXXX-XXXX`, 160 bits) with
`--code-length=32`. Input is case-insensitive and accepts spaces or
hyphens; other characters (including I/L/O/U and old 10-letter codes)
are rejected. A truncated 32-character code is a different valid 16
character code with a different slot, not a downgrade.

- **The server sees a public-key verifier, not the code.** Each guess of
  the code requires one Argon2id (32 MiB, 3 passes, 4 lanes) plus ML-DSA-87
  key generation. The first check is 80 bits in default mode, or 160 bits
  in 32-character mode.
- **Server verifier retention is an accepted limitation.** An honest
  server deletes session state at TTL and never logs the slot; a malicious
  or compromised server can retain the public key and test code guesses
  offline indefinitely. Use `--code-length=32` when that matters, and
  prefer your own server or `--local` for high-assurance transfers.
- **Local discovery is independently derived.** mDNS name and port come
  from `HKDF-SHA256(master, kdf_salt, "fsend-landisc-v1", 18)`:
  `fsend-<16 hex>.local`, port `50000 + uint16_be(bytes[16:18]) % 1000`.
  It never depends on the password, so the receiver can discover the
  sender before prompting. The name is an opaque memory-hard verifier.
- **One receiver, one epoch at a time.** A sender has one waiting session
  per slot. Join requires a fresh server challenge and a signed Join; a
  second Join while paired/confirmed or with a stale challenge conflicts.
  A paired-unconfirmed epoch auto-requeues after 45 seconds (or on explicit
  release), incrementing the epoch, issuing a new challenge, and
  invalidating the old receiver token. Once confirmed the session lasts
  until delete or its TTL.
- **Generic absence.** Join challenge returns a generic 404 whether a slot
  is absent, paired, confirmed, or expired; late receivers get `E002`.
- **Time-limited.** Each wait lasts up to an hour. The code dies when the
  sender exits.
- **Rate-limited.** Deployments can cap new sessions per IP/minute,
  join/challenge requests per IP/minute and globally, concurrent sessions
  per IP, and total waiting sessions. The public server's limits are
  documented in [Self-hosting](self-hosting.md). `X-Forwarded-For` is
  trusted only from configured proxies.
- **No hard PAKE-failure kill switch.** Failed PAKE handshakes are bounded
  by handshake/accept timeouts, session TTLs, requeue/backoff, and server
  rate limits. A code holder can still disrupt the transfer; an attacker
  without the code cannot pass the PAKE, but can force timeouts/DoS
  against a listener (availability is not protected). Password failures
  remain separately capped at 3 attempts per send.
- **Code holder disruption is accepted.** Anyone with the full code can
  derive the signing key and act as either role or disrupt the transfer;
  possessing the slot/public key alone grants none of that.
- **Password separation.** Someone who knows the code but not the password
  can pass the code PAKE and burn password attempts; this is an accepted
  DoS trade-off. A malicious server alone cannot reach the password gate
  without the code.
- **Not the encryption key.** The code drives the PAKE and signing
  identity; the password drives the separate PSK. Neither crosses the
  network or directly feeds TLS encryption keys.

## Resume key

After a successful PAKE, both peers derive a resume key from the session
binding `B`:

```text
rendezvous = 16 Crockford chars from HMAC-SHA256(B, "fsend-resume-rendezvous-v3")[0:16],
             each byte mod 32 mapped to the Crockford alphabet
secret     = HMAC-SHA256(B, "fsend-resume-secret-v3")  // 32 bytes / 256 bits
resume_input = LP("fsend-resume-master-v1") || LP(rendezvous_ASCII) || LP(secret)
resume_master = Argon2id(resume_input, master_salt, 32 MiB, time=3, lanes=4, 32 bytes)
resume_sign_seed = HKDF-SHA256(resume_master, kdf_salt, "fsend-resume-sign-v1", 32)
resume_sk/pk = ML-DSA-87(resume_sign_seed); resume_slot = SHA-256("fsend-slot-v1" || pk)
resume_pake_secret = secret (32 raw bytes)
```

- Only the two original peers know `B`, so someone who read the code over
  a shoulder cannot take over a dropped transfer.
- The resume record is version 3 and old records are discarded. The
  receiver stores it unencrypted (mode `0600`) in its config folder; anyone
  who can read that folder could already run fsend as you. The sender
  keeps it in memory only.
- Resume uses the same signed Create/Join/signaling protocol and mDNS
  derivation from `resume_master`; it never uses the password.

## Local-only transfers

`--local` uses mDNS discovery and a direct TCP/QUIC connection. It
disables the pairing server, the relay/STUN path, and the update check,
so nothing leaves the local network. It requires mDNS to work and both
devices to be on the same network; if the sender isn't found, fsend fails
rather than falling back to the server.

## The relay

The relay forwards encrypted data. Its protections stop abuse; secrecy
comes from the encryption.

- **Needs a session.** An allocation requires a session's 32-byte bearer
  role token (stored hashed on the server), and returns a random 128-bit
  relay token.
- **Return-routability.** Over UDP, a peer registers only by echoing a
  cookie (an HMAC over a server secret, a 30-second epoch, the token and
  its address). A spoofed address never sees the cookie, so the relay
  can't be aimed at someone else. Replies don't amplify and are rate
  limited.
- **Two peers per allocation.** A third is refused.
- **TCP fallback** (`/v1/relay/ws`) authenticates with the role token.

A malicious relay can drop, delay or watch the volume of traffic. It
can't read it, change it, or pretend to be a peer.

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

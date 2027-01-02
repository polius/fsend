# Version compatibility

Release notes for every version are on
[GitHub Releases](https://github.com/polius/fsend/releases).

## Between two devices

Both devices need the same wire protocol and the same code stretch:

| Sender ↓ / receiver → | 1.0 – 1.5 | 1.6 – 1.15 | 1.16 – 1.17 | 1.18 – 1.21 | 1.22 – 1.25 | protocol 5 (this release) |
|---|---|---|---|---|---|---|
| **1.0 – 1.5** (protocol 1) | ✅ | ❌ | ❌ | ❌ | ❌ | ❌ |
| **1.6 – 1.15** (protocol 2) | ❌ | ✅ | ❌ | ❌ | ❌ | ❌ |
| **1.16 – 1.17** (protocol 3) | ❌ | ❌ | ✅ | ❌ | ❌ | ❌ |
| **1.18 – 1.21** (protocol 3, 8 MiB stretch) | ❌ | ❌ | ❌ | ✅ | ❌ | ❌ |
| **1.22 – 1.25** (protocol 4) | ❌ | ❌ | ❌ | ❌ | ✅ | ❌ |
| **protocol 5** (this release) | ❌ | ❌ | ❌ | ❌ | ❌ | ✅ |

Within a group, every pair works. Across groups the transfer fails
before any data moves:

- **Protocol 5 (this release) with an older release:** protocol 5 uses
  16/32-character Crockford codes, code-derived ML-DSA-87 authentication,
  signed Create/Join/signaling, and CPaceOQUAKE — a hard cut. It does not
  pair with an older peer or talk to an older pairing server. Both devices
  and the server must be updated. Old clients get `E060` from a new
  server; a new client talking to an old server gets `E064`. Old
  10-letter codes are rejected with `E004`. There is no fallback.
- **1.18–1.21 with an older version:** 1.18 derives the meeting point from
  the code with a lighter stretch (8 MiB of memory instead of 64), so
  they never find each other. The receiver gets `E002`.
- **1.16–1.17 with an older version:** they never find each other. The
  receiver gets `E002` (from 1.17, it mentions the version).
- **1.6–1.15 with 1.0–1.5:** `E034` on the newer side.

Fix: run `fsend --update` on the older device.

**Password-protected transfers** also require both builds to understand
the v2 password handshake (`CapPasswordPSK`). A new sender with a password
refuses an old receiver, and a new receiver with a password refuses an old
sender; there is no CPace password fallback. Transfers without a password
are unaffected.

## With a pairing server

| Client ↓ / server → | 1.15 or older | 1.16 – 1.21 (protocol 3) | 1.22 – 1.25 (protocol 4) | protocol 5 (this release) |
|---|---|---|---|---|
| **1.15 or older** | ✅ | ❌ refused (`E060`, or `E099` on old clients) | ❌ refused | ❌ refused (`E060`) |
| **1.16 – 1.21** | ⚠️ direct works, the relay fails (`E042`) | ✅ | ❌ refused (`E060`) | ❌ refused (`E060`) |
| **1.22 – 1.25** | ✅ (if both peers run 1.22–1.25) | ✅ (if both peers run 1.22–1.25) | ✅ | ❌ refused (`E060`) |
| **protocol 5** (this release) | ❌ refused (`E064`) | ❌ refused (`E064`) | ❌ refused (`E064`) | ✅ |

- A protocol 5 server refuses older clients (`E060`). A protocol 5 client
  refuses older servers (`E064`) because the v5 signed API and slot format
  are incompatible; update the server with the clients. Old resume records
  are versioned and discarded when incompatible.
- Self-hosting? Update the server together with your clients.
- A server can also refuse versions below a minimum
  (`FSEND_MIN_CLIENT_VERSION`, see [Self-hosting](self-hosting.md)).

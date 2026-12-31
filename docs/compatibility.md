# Version compatibility

Release notes for every version are on
[GitHub Releases](https://github.com/polius/fsend/releases).

## Between two devices

Both devices need the same wire protocol and the same room/PAKE-secret rendezvous scheme:

| Sender ↓ / receiver → | 1.0 – 1.5 | 1.6 – 1.15 | 1.16 – 1.17 | 1.18 – 1.21 | 1.22 – 1.25 | 1.26+ |
|---|---|---|---|---|---|---|
| **1.0 – 1.5** (protocol 1) | ✅ | ❌ | ❌ | ❌ | ❌ | ❌ |
| **1.6 – 1.15** (protocol 2) | ❌ | ✅ | ❌ | ❌ | ❌ | ❌ |
| **1.16 – 1.17** (protocol 3) | ❌ | ❌ | ✅ | ❌ | ❌ | ❌ |
| **1.18 – 1.21** (protocol 3, 8 MiB stretch) | ❌ | ❌ | ❌ | ✅ | ❌ | ❌ |
| **1.22 – 1.25** (protocol 4) | ❌ | ❌ | ❌ | ❌ | ✅ | ❌ |
| **1.26+** (protocol 5) | ❌ | ❌ | ❌ | ❌ | ❌ | ✅ |

Within a group, every pair works. Across groups the transfer fails
before any data moves:

- **1.22–1.25 with an older release:** 1.22 uses protocol 4 and CPaceOQUAKE,
  a hard cut. It does not pair with an older peer. Both devices must be
  updated; update the pairing server too, because a 1.22+ server refuses
  older clients. The transfer fails with `E034` (or `E060` on the server
  path). There is no classical fallback.
- **1.26+ (protocol 5, room split) with protocol 4 or older:** the code is
  split into a 4-letter room and a 6-letter PAKE secret, and the pairing
  server speaks candidate lists instead of slots. Protocol 5 peers do not
  pair with older releases, a new server refuses older clients (`E060`), and
  a new client talking to an old server fails with `E064` (the join 404 also
  maps to E064 via the protocol response header). Update both devices and
  the server together; there is no mixed-version fallback.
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

| Client ↓ / server → | 1.15 or older | 1.16 – 1.21 (protocol 3) | 1.22 – 1.25 (protocol 4) | 1.26+ (protocol 5) |
|---|---|---|---|---|
| **1.15 or older** | ✅ | ❌ refused (`E060`, or `E099` on old clients) | ❌ refused | ❌ refused |
| **1.16 – 1.21** | ⚠️ direct works, the relay fails (`E042`) | ✅ | ❌ refused (`E060`) | ❌ refused |
| **1.22 – 1.25** | ✅ (if both peers run 1.22–1.25) | ✅ (if both peers run 1.22–1.25) | ✅ | ❌ refused (`E060`) |
| **1.26+** | ❌ refused (`E064`) | ❌ refused (`E064`) | ❌ refused (`E064`) | ✅ |

- A 1.22+ server refuses older clients (`E060`). A protocol-4 client can
  still use protocol-3 servers for signaling, but protocol 5 cannot mix
  with older servers (`E064`); update the server with the clients to avoid
  mixed-version outages.
- Self-hosting? Update the server together with your clients.
- A server can also refuse versions below a minimum
  (`FSEND_MIN_CLIENT_VERSION`, see [Self-hosting](self-hosting.md)).

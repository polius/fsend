# How it works

When you send, fsend tries two paths at once:

1. **The local network.** The sender listens and announces itself over
   mDNS.
2. **The pairing server.** The sender registers there too.

The receiver asks the local network first and the server 300 ms later.
Whichever path pairs first wins.

The default server is `fsend.alzina.dev`. You can
[run your own](self-hosting.md).

## Why a server?

On one network, devices find each other over mDNS. Across the internet
they can't: NATs hide them. The server is a meeting point where both
sides get introduced.

They meet using an opaque **room ID** derived client-side from the first
four letters of the code (`abcd` from `abc-defg-jkm` via SHA-256, truncated
to 128 bits). The literal room is not sent and never appears in a URL or
proxy log; the server keeps a short list of waiting senders per room ID,
and the receiver gets that candidate list in a POST body. The room ID is
18-bit-space hygiene, not secrecy. The remaining six letters are the **PAKE secret**; they
never leave the two devices. A receiver tries candidates in a shuffled order and
keeps the first PAKE match, hedging a slow candidate after 1.5s (at most
eight at once), so a room collision does not kill either sender. The server never learns the PAKE
secret or anything about your files
([Security](security.md#what-the-pairing-server-can-see)).

The server has two jobs:

- **Pairing:** always, for transfers between networks.
- **Relay:** only when no direct path exists. It forwards encrypted data
  it can't read.

On one network, neither is needed. Local transfers work even with the
server offline.

## Same network

```
   Sender                                              Receiver
     │  listens + announces over mDNS                     │
     │  (also registers with the server)                  │  asks over mDNS
     │ ◄──────────── found each other over mDNS ────────► │
     │ ═══════════════ direct local transfer ═══════════► │
```

- The sender announces an opaque room-derived mDNS name (a fast hash of
  the 4-letter room, never the PAKE secret); the receiver queries that
  name. The name contains no literal room or secret, and is not an offline
  verifier for the secret; the 18-bit room space is enumerable, like the
  server room ID. Senders sharing a room share the LAN name/port, so one
  gets the LAN shortcut and the others fall back to the server.
- The receiver connects over **TCP** first, the fastest route on a
  local link. If TCP doesn't connect within 300 ms, it uses **QUIC**.
- Both run the same TLS 1.3 and PAKE check; with `--password`, a
  symmetric PSK gate follows.
- The data never touches the server.

If mDNS is blocked (Wi-Fi client isolation, a firewall), the devices pair
through the server instead. They can still connect directly across the
local network.

## Different networks

The receiver joins the server, where the sender is waiting. Both share
their possible addresses (ICE candidates) through it, then try to
connect.

```
   Sender               Pairing server               Receiver
     │ ── register room ID ► │ ◄────────── join room ID ─ │
     │                     │ ── candidates ──────────► │
     │ ◄── pair + peer ICE ─│ ◄── pick candidate ─────── │
     │ ── addresses ──────► │ ◄───────── addresses ──── │
     │ ◄── peer address ── │ ── peer address ────────► │
     │                                                  │
     │ ════════ direct, through both NATs (QUIC) ═════► │   usual case
     │ ═══════► relay (encrypted) ═══════►              │   fallback
```

The pairing server only carries a room ID's candidate list, never the
literal room or the PAKE secret. The receiver establishes each candidate's data path and runs CPaceOQUAKE with its six-letter secret; a wrong candidate fails PAKE, is released back into the room, and the sender keeps waiting. Pairing is tentative until the sender confirms PAKE succeeded; an unconfirmed pairing expires back into the room after 45 seconds, so a stalled receiver cannot hide a sender. A pair removes that sender from the room immediately, and the confirmation keeps it out. Resumed transfers use a binding-derived room and a full-strength resume secret.

- **Direct:** the NATs are hole-punched, and the data goes straight
  between the two devices. The slower connection sets the speed.
- **Relay:** if no direct path is found within 5 seconds, the server
  forwards the encrypted data. Its bandwidth sets the speed.
- **Relay over TCP:** if UDP gets no answer within 2 seconds, both sides
  reach the relay over a WebSocket on HTTPS (TCP 443). This works on
  networks that allow only HTTPS, but it's slower.

The relay over TCP doesn't help when an HTTPS proxy intercepts traffic
(`E047`), the server is too old (`E042`), or the server has its relay
turned off.

### Rooms and collisions

The room has 23^4 = 279,841 values (~18 bits), so two unrelated senders
occasionally share one. The server's room index holds only rooms that
currently have a waiting sender (bounded by a per-room waiter cap and a
global cap), and a receiver is given up to that many candidates. It
tries candidates in a shuffled order with its six-letter secret, hedging
slow ones after 1.5s (at most eight concurrent; one trial 25s, one pass
90s, enough to scan a default 16-slot room even if every candidate stalls);
the wrong senders see a failed PAKE (counted against their per-code
budget), get released back into the room, and keep waiting for their own
receiver. At 1,000,000 concurrent senders the average is about 1.8
wrong-candidate attempts per join, far below the hard cap of 20. A sender
warns after 8 failures (chosen so benign collisions at that scale produce
a warning well under 0.1% of the time) and stops at 20; the receiver
starts at most 20 candidate PAKE handshakes per receive attempt.
Wrong candidates already tried are not re-paired on join retries, so a
receiver with a typo cannot repeatedly burn the same sender's budget. A
longer code would be needed around 10,000,000 concurrent senders; the
10-letter format remains the compatibility boundary.

For speeds on each route, see the [FAQ](faq.md#how-fast-is-it).

## If the connection drops

fsend retries in place and continues from what the receiver already has.
If that fails, both sides look for each other again. After the first
handshake they use a resume key instead of the code — a derived 4-letter
room with a 256-bit secret — so only the original receiver can
reconnect.

## If the server is down

Local transfers keep working. The sender shows:

```
! Server unavailable; retrying
  Until then, only receivers on your local network can connect.
```

It keeps retrying in the background. To use another server:
`fsend --connect <host>`. To never contact a server at all, use
`--local`: it skips the pairing server, relay/STUN, and update check.

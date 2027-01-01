# CPaceOQUAKE wire integration

**Status: implemented and enabled; not audited.** The old CPace
authentication code has been removed. The default `go build`, release
binaries, Docker image, and packages all use CPaceOQUAKE, on every release
architecture. The functional matrix, native timing status, and residual
risk are recorded in the release notes.

## Wire shape

| Item | Value |
|---|---|
| suite tag | `'Q'` (the old CPace flow uses `'C'`) |
| suite version | 1 |
| wire protocol | `0x04` (hard cut; no protocol 3 peer) |
| exporter label | `EXPORTER-fsend-channel-binding-v4` |
| public context | `cpaceoquake.EncodePublicContext(exporter, "fsend receiver", "fsend sender")` |
| msg1 | 34 bytes: `'Q'`, 1, `Ya` |
| msg2 | 1694 bytes: `'Q'`, 1, `Yb`, `oquake_init` |
| msg3 | 1600 bytes: `ct || h` |
| msg4 | 32-byte sender confirmation tag |

The 2-byte suite/version header replaces CPaceOQUAKE's `lv_encode(Ya)`
and `lv_encode(Yb)` prefixes on the wire, so msg1 is the same 34 bytes as
in the old CPace flow and the first byte is the only discriminator.

`public_context` uses Appendix C.1's four-byte big-endian lengths. The
CPaceOQUAKE DST comes from `cpaceoquake.DST()`. The exporter label is
bumped from the old CPace flow because the binding input changed; the
control PAKE, the data tag, and the stripe/lane keys all use the same
`exporterLabel` (v4).

## Order and guess accounting

The receiver (CPace initiator) sends msg1. The sender reads it before
writing msg2. The receiver reads msg2, sends msg3 (`h`), and only then
does the sender verify `h` and send msg4. A wrong `h` returns
`ErrPeerAuthFailed` and sends no msg4; the sender's budget counts it. A
missing msg4 is `ErrUnconfirmed` on the receiver. A protocol 2 or 3 peer,
a wrong suite version, or a group mismatch returns
`ErrIncompatibleVersion` and counts zero guesses. Malformed framing that
never reaches the PAKE is returned as `ErrPeerAuthFailed` plus
`ErrMalformedPake`; the listener penalty skips `ErrMalformedPake`, so
malformed junk frames do not slow the listener. A malformed frame that did
reach the PAKE (bad share, bad `h`, bad msg4) counts as a failed PAKE for
the listener penalty.

msg4 is an HMAC-SHA256 over the final CPaceOQUAKE key, the TLS exporter,
the sender-to-receiver direction label, and the length-prefixed
msg1/msg2/msg3. The receiver verifies it in constant time. `h` remains the
first wire-visible confirmation; `key1` is never confirmed or used alone.

QUIC does not announce an opened stream until it carries data. Because
the sender reads msg1 first, the sender writes one prelude byte (`0xA5`)
and the receiver consumes it before the PAKE. It is not part of any PAKE
message. If the receiver instead reads a protocol 2 or 3 framed message,
it classifies it as `ErrIncompatibleVersion` before sending msg1, rather
than desynchronising. An old CPace sender connecting to a CPaceOQUAKE
receiver therefore gets a clean version rejection on the receiver side
too.

The TCP data connection is bound to the control session through the same
`sessionBinding`; the e2e suite covers the TCP route as well as QUIC.

## Evidence

```sh
go test -count=1 ./internal/quicconn
go test -race -count=1 ./internal/quicconn
go test -count=1 ./test/e2e
go test -count=1 ./...
```

- `TestHandshake_Agrees`: a real QUIC/TLS handshake produces matching
  session bindings.
- `TestHandshake_WrongCodeRejected`: a wrong code fails both ends.
- `TestSender_NoMsg4WithoutMsg3`: a peer that withholds msg3 gets no
  msg4 and is not counted.
- `TestSender_WrongHCountsAndNoMsg4`: a wrong `h` is counted once, and
  the sender closes without msg4.
- `TestSender_RightHSendsMsg4`: a correct `h` gets the expected msg4
  tag.
- `TestSender_OldPeerNoPenalty`: an old peer is rejected with
  `ErrIncompatibleVersion` and does not touch the budget.
- `TestSender_MalformedNoPenalty`: malformed framing returns
  `ErrMalformedPake` and does not touch the budget or listener penalty.
- `TestReceiver_BadMsg4Rejected`, `TestReceiver_MissingMsg4Unconfirmed`,
  `TestReceiver_GoodMsg4Accepted`: the real receiver's msg4 paths against
  a raw sender.
- `TestReceiver_ReflectedHRejected`: reflecting msg3's `h` back as msg4
  does not authenticate.
- `TestPakeWriteErrorClassification`: a remote handshake-failed close on
  the msg3 write is `ErrPeerAuthFailed`; a generic transport error is
  `ErrUnconfirmed`.
- `TestReadFramedPake`, `TestReadPakePrelude`: empty/oversized/truncated
  frames and protocol 2/3/current-before-prelude classification.
- `TestSender_RightHSendsMsg4` checks an independently constructed HMAC
  and that mutating msg1, msg2, msg3, or the exporter changes the
  expected tag.
- `TestCheckPakeHeader`, `FuzzCheckPakeHeader`; `TestEncodePublicContext`,
  `TestMessageCodec`, and `TestRevisionAndDST` in `internal/cpaceoquake`.
- `go test ./test/e2e` exercises the released binary end to end.
- Full `go test ./...` is green, including the race detector on
  `internal/quicconn`.

## Limitations

- The old CPace authentication has been removed; there is no in-tree
  classical build. A CPaceOQUAKE peer rejects older peers by design, so
  the only rollback is an older release binary.
- CPaceOQUAKE builds for every release target. Functional unit+e2e
  coverage is native on linux amd64/arm64 and QEMU-run on 386, armv6,
  armv7, and riscv64. Native microarchitectural timing evidence exists on
  amd64/arm64; the other targets are covered by source/assembly review,
  which found no secret-dependent division in the fsend code or ML-KEM.
  That is not the same as a native dudect run, and the gap remains.
- Old peers are rejected as `ErrIncompatibleVersion` before the PAKE; the
  tests keep that classification.
- The CPaceOQUAKE integration is not audited. Shipping it is a maintainer
  risk-acceptance decision; an independent audit remains recommended.

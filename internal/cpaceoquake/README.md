# CPaceOQUAKE

**Status: implemented and tested against the draft vectors; not
independently audited; part of the default CPaceOQUAKE authentication path.**

## What it is

CPaceOQUAKE (`draft-vos-cfrg-pqpake-04`, Section 7) runs CPace (Appendix B)
and then OQUAKE, sequentially:

- Stage 1 is CPace over X25519/SHA-512 with empty associated data. Its
  `CI` is `secret_context` and its `SID` is `public_context`.
- Stage 2 is OQUAKE with `public_context = th1` and
  `secret_context = key1` (the CPace ISK).
- The final key is `KDF.Expand(KDF.Extract(key2, DST || "CPaceOQUAKE" ||
  th2 || key1), DST || "key", 32)`.

**Roles:** the receiver (fsend's pairing client) is the CPace initiator;
the sender is the CPace responder. OQUAKE's roles are the opposite: the
sender runs `OQUAKE.Init` and the receiver runs `OQUAKE.Respond`. Do not
copy v3's sender-as-initiator mapping.

The first wire-visible confirmation is OQUAKE's `h` in msg3. `key1` is
never confirmed or used alone. The fsend integration adds msg4 as the
sender's confirmation after it verifies `h`.

## Messages

| Message | Contents | Size |
|---|---|---:|
| msg1 | `lv_encode(Ya)` | 34 |
| msg2 | `lv_encode(Yb) || oquake_init` | 1694 |
| msg3 | OQUAKE `ct || h` | 1600 |

## API

```go
const Revision = "draft-vos-cfrg-pqpake-04"
func DST() []byte
func EncodePublicContext(sid, initiator, responder []byte) []byte
func Init(dst, prs, publicContext, secretContext []byte, rnd io.Reader) (*State, []byte, error)
func Respond(dst, prs, publicContext, secretContext, msg1 []byte, rnd io.Reader) (*State, []byte, error)
func InitiatorFinish(st *State, msg2 []byte) (key, msg3, th []byte, err error)
func ResponderFinish(st *State, msg3 []byte) (key, th []byte, ok bool, err error)
func Msg1FromShare(share []byte) ([]byte, error)
func Msg1Share(msg1 []byte) ([]byte, error)
func Msg2FromParts(share, oquakeInit []byte) ([]byte, error)
func Msg2Parts(msg2 []byte) ([]byte, []byte, error)
func (s *State) Destroy()
```

`DST()` returns the draft's CPaceOQUAKE domain-separation tag. It returns
a copy, so callers cannot modify the suite constant.
`EncodePublicContext` is Appendix C.1. The message helpers build and
split the draft's `lv_encode(share)` framing; the fsend wire layer uses
them instead of hard-coding draft sizes. `Init` is the
client/receiver. `Respond` is the server/sender. `InitiatorFinish`
returns the client key, msg3, and OQUAKE's transcript hash.
`ResponderFinish` returns the server key, the transcript hash, and
`ok=false` (with a nil key) when the OQUAKE confirmation did not match.

See [DRAFT.md](DRAFT.md) for the section-to-package map and
[MIGRATING.md](MIGRATING.md) for the draft-update checklist.

## Evidence

Run from the repository root:

```sh
go test -count=1 ./internal/cpaceoquake
go test -race -count=1 ./internal/cpaceoquake
go test -run '^$' -fuzz='^FuzzRespond$' -fuzztime=20s ./internal/cpaceoquake
go test -run '^$' -fuzz='^FuzzInitiatorFinish$' -fuzztime=20s ./internal/cpaceoquake
go test -run '^$' -fuzz='^FuzzResponderFinish$' -fuzztime=20s ./internal/cpaceoquake
```

- **E.4 vector:** `testdata/cpaceoquake-x25519-mlbuaskem1024.json` is the
  published symmetric vector from the draft authors' PoC at
  `1d8cc01e56dfe3d92a6d768aaa720a4615bb305f`. The test reproduces msg1,
  msg2, msg3, the CPace ISK, the CPace transcript hash, OQUAKE's
  encapsulated key, the final key, and the final transcript hash, byte for
  byte.
- **Python differential:** 16 random cases with random PRS, contexts,
  CPace scalars, keygen seed, Kemeleon multipliers, `r`, and encapsulation
  randomness. Every case matched msg1, msg2, msg3, key, th, and the CPace
  ISK. Corpus SHA-256:
  `70c2b8606cba12361d62ed7fc4abcca4ce7d38682412c636071c0c8f619f6121`
  (not checked in).
- **Wrong password / tamper:** a wrong-password responder and a flipped
  msg3 confirmation are both rejected with `ok=false`.
- **Neutral element:** a 32-byte zero `Ya` is rejected, not accepted as a
  shared point.
- **Fuzz:** 7.1M `Respond`, 95k `InitiatorFinish`, and 763k
  `ResponderFinish` executions in 20 seconds each, no panic. Race detector
  clean.
- **No Zig symmetric differential:** the Zig implementation's symmetric
  path hard-codes the CPaceOQUAKE+ DST. It is not a conformance target for
  this DST. The Python E.4 vector is the anchor; the Zig suite is only used
  for the OQUAKE/ML-BUA-sKEM layers.

The 16-case Go run is opt-in:

```sh
CPACEOQUAKE_DIFFERENTIAL=/path/to/corpus.txt \
  go test -run TestDifferentialExtended ./internal/cpaceoquake
```

## Constant-time notes

- CPace's ISK is derived by `internal/pake`; the generator and scalar
  multiplication are the existing constant-time X25519/SHA-512 code.
- OQUAKE's `h` is compared with `crypto/subtle.ConstantTimeCompare`; a
  failure makes `ResponderFinish` return `ok=false` and a nil key.
- `key1` is used only as OQUAKE's `secret_context` and in the final KDF;
  it is never sent or confirmed.
- The client state keeps `prs` for OQUAKE.Respond; the server state does
  not retain the password or the secret context. `Destroy` clears the
  password, key1, and CPace state; the CPace private scalar and the
  expanded ML-KEM key cannot be zeroized through the standard library.

## Limitations

- The fsend wire integration, the 2-byte suite tag, msg4, and the guess
  accounting live in `../quicconn`; they are not part of this package.
- The CPace `Params.Rand` field is a deterministic-test hook; production
  callers leave it nil.
- The draft's UC proof is classical-ROM; see the plan's proof caveats.
- No public audit has been performed. fsend v1.22.0 ships with that risk
  accepted and documented in `docs/security.md`.

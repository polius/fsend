# Gate 1 report: constant-time Kemeleon-1024

**Status: PASSED, with the limitations listed below.** All four acceptance
criteria in `fsend-final-plan.md` §5.4 are met and none of the §5.5 kill
criteria holds. This is not an audit and does not authorize a production
release on its own; fsend v1.22.0 ships with the audit gap explicitly
accepted and documented in `docs/security.md`.

The code is part of the default CPaceOQUAKE authentication path.

This is our own Go implementation. `draft-vos-cfrg-pqpake` is the IETF
specification, not a library: the repository imports no third-party PAKE
package and vendors no protocol code.

## Profile

`draft-irtf-cfrg-kemeleon-02` with the profile `draft-vos-cfrg-pqpake`
uses for ML-KEM-1024:

| Item | Value |
|---|---|
| security parameter `t` | 132 |
| polynomials `k` | 4 |
| encoded polynomial | 391 bytes, little-endian |
| encoded key `upk` | 1596 bytes (`4 × 391 + 32` rho) |
| ML-KEM-1024 key `ek` | 1568 bytes |
| secret coins | 144 bytes (`4 × 36`) |
| internal width | 98 × 32-bit limbs |
| `q^n` | 94 × 32-bit limbs |

The padding draw is retry-free: one 288-bit uniform sample is scaled by the
public interval size. There is no rejection loop and no division by `q^n`.

## 5.4 acceptance criteria

### 1. Appendix E.1.2, byte-for-byte — pass

`TestAppendixE12` reproduces the E.1.2 `upk` from the listed `ek` and `coins`
with `EncodeEk`, and recovers the listed `ek` from `upk` with `DecodeEk`.

The fixture in `vectors_test.go` was copied from the C reference's
`test_vectors.h`, whose `gen_vectors.py` derives it from
`draft-vos-cfrg-pqpake-03`, Appendix E.1.2. To avoid trusting that copy
alone, the `upk` was also matched against the plain text of
`draft-vos-cfrg-pqpake-04` Appendix E.1.2 and against
`poc/vectors/ml-bua-skem.json` in the draft authors' repository. Both list
the same 1596-byte string. The check-in fixture is not fetched at test time.

### 2. Differential against Python and Zig — pass

`testdata/differential.txt` holds 32 vectors: 30 random keys, one all-zero
key, and one all-`q-1` key. Each vector is `ek coins eek`. All of the
following produced the same `eek` bytes for every vector:

- **Python oracle**, `chris-wood/draft-pqpake` `poc/kemeleon.py` at
  `1d8cc01e56dfe3d92a6d768aaa720a4615bb305f`. It uses arbitrary-precision
  integers and shares no arithmetic with this package. This is the file's
  source.
- **C oracle**, `afonsoarriaga/kemeleon` at
  `274dc2825fb930e364edaf8b0783f1f6fd05308f`. It uses 98 × 32-bit limbs and
  the same retry-free profile. Its output matched the Python output on all
  32 vectors.
- **Zig oracle**, `neudinger/CpaceOQUAKEplus` at
  `709981f2aada97df10af90defc420d0ac15e33af`, built with Zig 0.17.1. It
  uses 49 × 64-bit limbs and a *different* padding reduction (a 576-bit
  sample modulo the interval). A test-only bridge in the throwaway clone
  exposed `kemeleonEncodeT`/`kemeleonDecodeT`; the algorithm was not
  modified. For each vector the Python oracle's padding multiplier `m` was
  supplied as the 576-bit sample (`m < interval`, so the Zig reduction
  returns `m`). The Zig encoder reproduced all 32 `eek` values, and its
  decoder returned the original `ek` for each.

`TestDifferentialCorpus` checks the Go port against this corpus.

A second, transient corpus of 512 vectors (510 random plus all-zero and
all-`q-1`) was generated the same way. Python produced the expected bytes;
the C oracle, the Zig oracle, and the Go port each reproduced all 512. The Go
run used `TestDifferentialExtended` with `KEMELEON_DIFFERENTIAL`; the corpus
is not checked in (it is 3.3 MB), but its SHA-256 is
`cf1f09c9bcc76b74e5b9dc2da0cf8aa077c8123cde645e022f010932e1839839`.

The oracles were validated against E.1.2 or their own suites before being
used:

- C: `make kemeleon_test && ./kemeleon_test` prints
  `draft-vos-cfrg-pqpake test vectors: ok`.
- Python: `python3 kemeleon.py` exits 0; separately,
  `EncodeEkDerand` with the E.1.2 coins-derived multipliers reproduces the
  published `upk`, and `DecodeEk` returns the published `ek`.
- Zig: `zig build test-reference` under Zig 0.17.0 exits 0 with
  `verified 104 per-polynomial seeds (4 historical ML-KEM fixtures)`.
  (The differential harness itself was built with 0.17.1; its dependency
  check only affects the upstream test runner.)

Additional reliability tests:

- `TestRealMLKEMKey` encodes/decode 8 keys from
  `crypto/mlkem.GenerateKey1024`, and checks the decoded bytes are accepted
  by `mlkem.NewEncapsulationKey1024`.
- `TestDecodeBoundaries` covers the all-zero and all-`0xff` (largest
  3128-bit) encodings.
- `FuzzEncodeEk` ran 20.2 million executions and `FuzzDecodeEk` 7.5 million,
  with no panic and no round-trip change.
- `TestEncodeDecodeRoundTrip` and `TestDecodeArbitraryBytes` cover random and
  boundary coefficients, zero/`0xff`/random coins, and arbitrary 1596-byte
  strings.

### 3. dudect — pass with a documented harness adaptation

The harness is checked in at `testdata/dudect/`. It builds a c-archive of
`EncodeEk`/`DecodeEk` and links it to
`oreparaz/dudect` at `dc269651fb2567e46755cfb2a13d3875592968b5`.

Upstream dudect is x86-only (`RDTSC`/`_mm_mfence`). On this arm64 machine the
two x86 intrinsics are compiled only on x86 and `cpucycles()` uses
`CLOCK_MONOTONIC_RAW`; the statistical tests are unchanged. This is the only
modification to dudect.

The run includes three controls:

- a deliberately leaky function, which must be detected;
- an encode placebo where both classes receive identical coins;
- a decode placebo where both classes receive identical encodings.

The placebos are necessary: an early decode harness let the compiler turn the
class bit into a choice of *input address* (`CSEL`), and dudect flagged both
the real target and its identical-data placebo at `t ≈ 10.4`. With both inputs
loaded unconditionally into one fixed buffer, that bias disappeared. Without
the placebo this would have been misread as a decode leak.

Results (180 s per target):

| Target | Measurements | max t | Verdict |
|---|---:|---:|---|
| leaky control | 0.02 M | 1943.04 | **LEAKAGE_FOUND** (expected) |
| encode placebo | 1.88 M | 1.35 | no evidence |
| `EncodeEk` (different secret coins) | 2.68 M | 1.10 | no evidence |
| decode placebo | 0.40 M | 2.53 | no evidence |
| `DecodeEk` (different encodings) | 0.81 M | 1.88 | no evidence |

dudect reports `LEAKAGE_FOUND` at `|t| > 10` and "definitely" at `|t| > 500`.
Every real target stayed below 2.0, and both placebos below 2.6, so the
detector's own bias is far from the verdict threshold. Each target ran for
the 180 s limit; "no evidence" here means no verdict within that budget, not
a proof of constant time.

`EncodeEk` is the secret-bearing direction (the coins are secret).
`DecodeEk` operates on the public encoded key in CPaceOQUAKE; it is
measured for completeness.

### 3b. ctgrind-style Valgrind Memcheck — pass

The harness is checked in at `testdata/ctgrind/`. It runs stock Valgrind
3.19.0 Memcheck in a throwaway Linux arm64 container
(`golang:1.27.5-bookworm`), links the Go c-archive into a C driver, marks the
144 coin bytes with `VALGRIND_MAKE_MEM_UNDEFINED`, and calls `EncodeEk`.
Memcheck reports any conditional branch or memory address that depends on
them. This is the ctgrind technique; modern Memcheck implements the client
requests without the historical patch.

Controls in the same binary:

| Mode | What it does | Client-request-origin errors |
|---|---|---:|
| `noop` | empty Go call | 0 |
| `branch` | loops on a secret bit | 1 `UninitCondition` |
| `index` | indexes a table by a secret byte | 1 `UninitValue` |
| `copy` | XORs secret bytes into a global, no branch | 0 |
| `encode` | `EncodeEk` with secret coins | **0** |
| `decode` | `DecodeEk` with public encodings | **0** |

The two positive controls prove the taint crosses the cgo boundary and is
reported with origin "client request"; the `copy` control proves that merely
reading and mixing secret bytes is not reported. For `encode` and `decode`,
Valgrind still attributes a handful of stack-origin errors to Kemeleon
function names because Go switches stacks; their origin is "stack
allocation" or an invalid read/write of the Go stack, not the coins. No
`UninitCondition` with a client-request origin appears in either mode.

```sh
./internal/kemeleon/testdata/ctgrind/run.sh
```

### 4. Assembly check — pass, by inspection

Built with Go 1.27.5 `darwin/arm64`:

```sh
go test -c -o /tmp/kemeleon.test ./internal/kemeleon
go tool objdump -s 'kemeleon\.(EncodeEk|DecodeEk|vectorEncode|vectorDecode)' /tmp/kemeleon.test
```

- Every conditional branch in `vectorEncode`/`vectorDecode` tests a public
  loop counter, a public array bound, or the stack limit. The `BCS`/`BCC` in
  `addMQN` are the `j < 94` bound and the `i+j < 98` loop condition, not
  coefficient data.
- `divd` compiles to `UBFX`/`EOR`/`SUB`/`AND`; the Barrett correction is a
  mask, not a branch.
- No load or store is indexed by a coefficient, a coin byte, or any value
  derived from them. Indices are loop counters and fixed offsets.
- `EncodeEk`'s one value-dependent branch is the final `bad >> 31` validity
  check. Its input is the encapsulation key, which is public, and the full
  encoding has already run at that point.
- `DecodeEk` is total: every 1596-byte string decodes.

This is a manual inspection of one compiler version, not an automated proof.
The Go compiler may change code generation between releases, so the toolchain
must be pinned for any future re-validation.

## 5.5 kill criteria

None holds.

- **Secret-dependent rejection:** there is no rejection loop. The draw is one
  uniform reduction over a public interval.
- **E.1.2 mismatch:** none, in either direction.
- **Detectable timing leak in the tested classes:** no such evidence in
  `EncodeEk` or `DecodeEk`, with the negative control and both placebos
  behaving as required.

## Residual risk and non-claims

- The package is **not audited**. "Passed Gate 1" means the specific §5.4
  checks were run; it is not a statement that the construction is safe.
- Valgrind is stock Memcheck, not the historical ctgrind patch; the positive
  controls validate the technique. Go's stack switching produces stack-origin
  false positives, which are distinguished by origin.
- The assembly check is manual and specific to Go 1.27.5/arm64.
- dudect measures a cgo bridge, not an in-process Go call. The control runs
  show the harness can detect a large leak and that its bias is below the
  verdict threshold, but it cannot rule out a very small effect.
- The caller owns the coins buffer; Go cannot promise it is wiped.
- `DecodeEk` handles public data in CPaceOQUAKE. A hypothetical decode leak
  would not expose the share code (80-bit default, 160-bit optional), but it is measured anyway.
- Passing Gate 1 does not authorize CPaceOQUAKE on its own. CPaceOQUAKE
  also needs the gate-by-gate implementation and the integration evidence;
  a public audit remains outstanding and is an accepted risk for v1.22.0.

## Commands

```sh
go test -count=1 ./internal/kemeleon
go test -race -count=1 ./internal/kemeleon
go test -run '^$' -fuzz='^FuzzEncodeEk$' -fuzztime=20s ./internal/kemeleon
go test -run '^$' -fuzz='^FuzzDecodeEk$' -fuzztime=20s ./internal/kemeleon
KEMELEON_DIFFERENTIAL=/path/to/large_corpus.txt \
  go test -run TestDifferentialExtended ./internal/kemeleon
./internal/kemeleon/testdata/dudect/run.sh 180
./internal/kemeleon/testdata/ctgrind/run.sh

# Oracles (separate checkouts)
(cd afonsoarriaga-kemeleon && make kemeleon_test && ./kemeleon_test)
(cd draft-pqpake/poc && python3 kemeleon.py)
(cd CpaceOQUAKEplus && zig build test-reference)   # Zig 0.17.0
```

## Hashes

| Artifact | Revision / hash |
|---|---|
| Go toolchain | `go1.27.5 darwin/arm64` |
| `afonsoarriaga/kemeleon` | `274dc2825fb930e364edaf8b0783f1f6fd05308f` |
| `chris-wood/draft-pqpake` | `1d8cc01e56dfe3d92a6d768aaa720a4615bb305f` |
| `neudinger/CpaceOQUAKEplus` | `709981f2aada97df10af90defc420d0ac15e33af` |
| Zig | `0.17.1` (differential harness), `0.17.0` (upstream tests) |
| Valgrind | `3.19.0` (Linux arm64 container) |
| Go container | `golang:1.27.5-bookworm` |
| `oreparaz/dudect` | `dc269651fb2567e46755cfb2a13d3875592968b5` |
| `testdata/differential.txt` | `0eac9e0950e8044c5c4b8f3822c871c375f42a710645382374807dd55ee184ca` |
| 512-vector corpus (not checked in) | `cf1f09c9bcc76b74e5b9dc2da0cf8aa077c8123cde645e022f010932e1839839` |
| `vectors_test.go` | `6a816ba03c8402b29009780fb0a026b4ef01c8fb0a7731f41c10fefaff8d2350` |

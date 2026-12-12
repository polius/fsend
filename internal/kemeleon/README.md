# Kemeleon-1024 (Gate 1)

**Status: Gate 1 acceptance criteria met — see [GATE1.md](GATE1.md) for the
evidence and the limitations.** This is not an audit. The package is behind
the `kemeleon` build tag and is absent from every normal build. Do not enable
v5 on the strength of it: the plan still requires a public audit before v5
is merged or released.

## What it is

Kemeleon encodes an ML-KEM-1024 encapsulation key as a random-looking
bytestring (`draft-irtf-cfrg-kemeleon-02`, Section 4.2). CPaceOQUAKE needs it
so the PAKE transcript does not become a validity oracle over the 45-bit
share code. The encoding only works if it is constant-time: a rejection loop
or a secret-indexed table would leak the key and defeat the construction.

This is the `t = 132` profile that `draft-vos-cfrg-pqpake` uses:

- four polynomials, 391 bytes each (little-endian), plus the 32-byte `rho`;
- 36 secret coin bytes per polynomial (144 total);
- encoded key: 1596 bytes; decapsulation key input: 1568 bytes;
- 98 × 32-bit limbs, retry-free padding draw (one 288-bit uniform sample,
  scaled by the public interval).

## Provenance

- Algorithm: `draft-irtf-cfrg-kemeleon-02`.
- Profile and test vector: `draft-vos-cfrg-pqpake`, Appendix E.1.2
  (ML-BUA-sKEM-1024).
- Ported from `https://github.com/afonsoarriaga/kemeleon` at
  `274dc2825fb930e364edaf8b0783f1f6fd05308f` (Apache-2.0). That revision
  removes the divisions by `q^n` (draft-kemeleon issue #18), which is why the
  Go code tests a single bit instead of dividing.
- Arithmetic oracles: `chris-wood/draft-pqpake` `poc/kemeleon.py` at
  `1d8cc01e56dfe3d92a6d768aaa720a4615bb305f` and
  `neudinger/CpaceOQUAKEplus` at
  `709981f2aada97df10af90defc420d0ac15e33af`.

This is an independent implementation. It imports no third-party PAKE
library and vendors no protocol code. `draft-vos-cfrg-pqpake` is the
specification we implement, not a dependency; the C Kemeleon reference is
the port source and an arithmetic oracle, and no C code ships.

## Verification

```sh
go test -tags kemeleon -count=1 ./internal/kemeleon
go test -tags kemeleon -race -count=1 ./internal/kemeleon
go test -tags kemeleon -run '^$' -fuzz='^FuzzEncodeEk$' -fuzztime=20s ./internal/kemeleon
go test -tags kemeleon -run '^$' -fuzz='^FuzzDecodeEk$' -fuzztime=20s ./internal/kemeleon
./internal/kemeleon/testdata/dudect/run.sh 180
./internal/kemeleon/testdata/ctgrind/run.sh
```

The tests cover the E.1.2 vector in both directions, 32 checked-in
differential vectors (30 random plus all-zero and all-`q-1`) against the
Python, C, and Zig implementations, real `crypto/mlkem` keys, boundary
encodings, round trips, invalid coefficients, size errors, and arbitrary-byte
decoding. A 512-vector extended run is described in [GATE1.md](GATE1.md).

## Constant-time design

- Every loop bound is a public constant. There is no rejection loop; the
  padding draw is a uniform reduction over a public range.
- No table or slice is indexed by a coefficient, a coin, or any value derived
  from them. The only indices are loop counters and fixed offsets.
- `divd` uses a mask (`0 - (1 ^ ((s-d) >> 31))`), not a branch, to correct the
  Barrett estimate.
- `EncodeEk` runs the full encoding even when an input coefficient is
  invalid, then reports `ErrInvalidKey`. That branch is on the encapsulation
  key, which is public, and the work before it is flat.
- `DecodeEk` is total: every 1596-byte string decodes to a valid key.

## Limitations

Full detail is in [GATE1.md](GATE1.md). In short:

- No public audit.
- The Valgrind run is ctgrind-style Memcheck in a container, with positive
  controls; Go's stack switching produces stack-origin false positives that
  are filtered by origin. It is not the historical patched ctgrind.
- The assembly check is a manual inspection of Go 1.27.5 on arm64; pin the
  toolchain for any re-validation.
- dudect runs through a cgo bridge, not an in-process call, and cannot rule
  out a very small effect.
- Go cannot promise that the caller-owned `coins` buffer is wiped.

## Fixture generation

- `vectors_test.go` is copied from the C reference's `test_vectors.h`, which
  `gen_vectors.py` derives from `draft-vos-cfrg-pqpake-03` Appendix E.1.2.
  The `upk` was also matched against the draft-04 text and the authors'
  `poc/vectors/ml-bua-skem.json`.
- `testdata/differential.txt`: the Python PoC's `kemeleon.EncodeEkDerand` on
  32 keys, with `m` sampled in `[0, MaxM]` and the coin bytes inverted from
  `m` (`R = ceil(m * 2^288 / (MaxM + 1))`). The C and Zig implementations
  reproduced every line before it was checked in. Commands and hashes are in
  [GATE1.md](GATE1.md).

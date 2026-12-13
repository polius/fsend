# dudect harness for Kemeleon-1024

This directory is test tooling, not part of the package. `go list ./...` and
`go build ./...` ignore `testdata`.

`run.sh` builds a c-archive of `EncodeEk`/`DecodeEk`, links it against dudect,
and runs five targets:

| Target | Input | Expectation |
|---|---|---|
| `leaky` | branch on a class byte | `LEAKAGE_FOUND` |
| `enc_placebo` | identical coins in both classes | clean |
| `enc_real` | two different coin sets | clean |
| `dec_placebo` | identical encodings in both classes | clean |
| `dec_real` | two different encodings | clean |

The placebos are the important control. An early decode harness let the
compiler turn the class bit into a choice of input array (`CSEL`), so the two
classes read different cache lines. dudect flagged that harness *and* its
identical-data placebo at `t ≈ 10.4`. The current harness reads both inputs
on every iteration and decodes from one fixed buffer; that bias is gone.

Usage (from the repository root):

```sh
./internal/kemeleon/testdata/dudect/run.sh 180
```

`secs` is the per-target time limit, enforced inside the harness. Recorded
results and the exact upstream dudect revision are in
[`../../GATE1.md`](../../GATE1.md).

## dudect patch

Upstream `oreparaz/dudect` uses `RDTSC` and is x86-only. `dudect.h` here is
revision `dc269651fb2567e46755cfb2a13d3875592968b5` with two changes:

1. `<emmintrin.h>`/`<x86intrin.h>` are included only on x86.
2. `cpucycles()` uses `clock_gettime(CLOCK_MONOTONIC_RAW)` off x86.

The statistical tests, thresholds, and class handling are untouched.

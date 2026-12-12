# dudect harness for OQUAKE.Finish

This directory is test tooling, not part of the package. `go list ./...`
and `go build ./...` ignore `testdata`.

`run.sh` builds a throwaway Linux arm64 container, compiles a c-archive of
`oquake.Finish`, and runs three dudect targets:

| Mode | Classes | Expectation |
|---|---|---|
| `leaky` | branch on the class byte | `LEAKAGE_FOUND` |
| `placebo` | both classes use the same state/response | clean |
| `finish` | two independent successful states | clean |

The two successful states have different PRS values and different
ML-KEM/Kemeleon keys, but the same code path. The placebo catches
environmental bias; the leaky control proves the detector still works.

Usage:

```sh
./internal/oquake/testdata/dudect/run.sh 120
```

The harness sets `TIME_LIMIT_SECONDS`; the host reports the last batch and
final state. `GOGC=100` is deliberate: `Finish` allocates through ML-KEM,
and disabling GC makes the container OOM.

Recorded 120 s results:

```
run A: leaky max t 809.35; placebo 1.22 M max t 3.24; finish 1.14 M max t 2.00
run B: leaky max t 12396; placebo 0.10 M max t 1.18; finish 0.49 M max t 10.08
```

Run B crossed dudect's `|t| > 10` threshold while the identical-state
placebo stayed clean. The code path is the same and the comparison is
constant-time; the variance is consistent with Go GC/allocator and
object-layout noise between the two states. Treat the Finish timing as
**inconclusive** and an audit item until it is reproduced on a quiet host
with a fixed heap/GC setup.

dudect is the arm64-patched copy described in
[`../../../kemeleon/testdata/dudect/README.md`](../../../kemeleon/testdata/dudect/README.md).

The success/failure branch in `Finish` is intentional (msg4 vs no msg4);
the `h` comparison itself is `crypto/subtle.ConstantTimeCompare`. ctgrind
on `Finish` would flag that intentional branch, so the timing test uses two
successful states instead.

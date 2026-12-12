# dudect harness for OQUAKE.Finish

This directory is test tooling, not part of the package. `go list ./...`
and `go build ./...` ignore `testdata`.

`run.sh` builds a throwaway Linux arm64 container and runs a control matrix
over `oquake.Finish`, `mlbuaskem.Decaps`, and
`mlkem.NewDecapsulationKey1024`:

| Mode | Classes | Purpose |
|---|---|---|
| `leaky` | branch on the class byte | positive control |
| `placebo` | same state for both classes | environmental bias |
| `layout` | identical values in distinct objects | object/GC noise |
| `same` | same password, different keypairs | key/ciphertext effect |
| `diff` | same keypair, different passwords | password effect |
| `ct` | same keypair, different ciphertexts | attacker-controlled input |
| `decaps` | two keypairs, ML-KEM decaps only | isolate the stdlib |
| `decapsct` | one keypair, two ciphertexts, decaps only | isolate the ciphertext |
| `expand` | two different `d` seeds, key expansion only | isolate key expansion |
| `expandct` | one seed, expanded twice | expansion control |
| `expandz` | same `d`, different `z` | isolate the secret implicit-rejection key |

Usage:

```sh
./internal/oquake/testdata/dudect/run.sh 60 same
./internal/oquake/testdata/dudect/run.sh 120 expand
```

The harness sets `TIME_LIMIT_SECONDS`, prints dudect's full report, and the
final state. `GOGC=100` is deliberate: `Finish` allocates through ML-KEM,
and disabling GC makes the container OOM.

## What the matrix found

The first two-keypair `Finish` runs were inconsistent: clean at 1.14 M
samples (t=2.00), then t=10.08 at 0.49 M. The controls isolated it:

| Comparison | max t | Result |
|---|---:|---|
| layout | 0.83 | clean |
| different password | 2.01 | clean |
| different ciphertext (`Finish`) | 1.35 | clean |
| different ciphertext (decaps) | 3.00 | clean |
| different keypairs (`Finish`) | 7.65 | elevated |
| key expansion, same seed | 1.57 | clean |
| key expansion, different `d` | 10.83 | flagged |
| key expansion, same `d` / different `z` | 1.53 | clean |

The signal follows the keypair, not the password or the ciphertext. The
cause is `mlkem.NewDecapsulationKey1024(seed)`: in Go 1.27.5 its timing
varies with the seed. `mlbuaskem.Decaps` called it on every `Finish`.

The seed is `d || z`. Different `d` flags; same `d` / different `z` is
clean. `d` determines rho and sigma. Source inspection shows the only
variable-time operation is `sampleNTT`'s FIPS 203 rejection loop on rho;
`samplePolyCBD` (the secret s/e sampling from sigma) is fixed-work, and the
NTT/multiplication path has no data-dependent branches. rho is published in
the encapsulation key, so this is **public-data-dependent**, not a leak of
the secret s/e/z path.

The fix caches the expanded key in `mlbuaskem.KeyPair` and the OQUAKE
state; `Finish` calls `Decapsulate` on the cached key. After the fix:

```
same (two keypairs)       7.14 M   max t 1.82   clean
ct (same key, two cts)    7.96 M   max t 0.72   clean
```

`expand` and `decaps` still flag because they deliberately expand a seed on
every call and hit the public-rho rejection loop. That is a Go 1.27.5
standard-library timing observation for the audit and upstream, not a
secret-dependent leak in fsend. The stateless `mlbuaskem.Decaps` API has
the same caveat; reuse a `KeyPair`.

dudect is the arm64-patched copy described in
[`../../../kemeleon/testdata/dudect/README.md`](../../../kemeleon/testdata/dudect/README.md).

The success/failure branch in `Finish` is intentional (msg4 vs no msg4);
the `h` comparison itself is `crypto/subtle.ConstantTimeCompare`. ctgrind
on `Finish` would flag that intentional branch, so the timing test uses
successful states instead.

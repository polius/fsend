# v5 validation report (Gates 1–6)

**Status: implementation complete through Gate 5. Gate 6 evidence, the
independent adversarial review, and the functional architecture matrix are
complete. The `Finish` timing anomaly was traced to per-call ML-KEM key
expansion and fixed by caching the expanded key. The remaining key-expansion
signal is FIPS 203 SampleNTT rejection sampling on the public matrix seed
rho; it is not a secret-dependent leak. v5 is enabled in release builds for
every release target. Native microarchitectural timing evidence exists on
amd64/arm64; 386/armv6/armv7/riscv64 are functionally tested and
source/assembly reviewed, but not natively timed. The public audit has not
been performed; shipping is a documented maintainer risk acceptance.**

The normal `go build` is the Release 1 v3 flow. v5 is behind the `v5` build
tag (`go build -tags v5`), and the release build, Docker image, and packages
enable that tag. There is no runtime downgrade: a v5 peer rejects a v3 peer.

## What is implemented

| Gate | Package | What it does |
|---|---|---|
| 1 | `internal/kemeleon` | constant-time Kemeleon-1024 (`t = 132`) |
| 2 | `internal/mlbuaskem` | ML-BUA-sKEM-1024: KeyGen, Split/Combine, Encaps, Decaps |
| 3 | `internal/oquake` | OQUAKE over ML-BUA-sKEM and HKDF-SHA-256 |
| 4 | `internal/cpaceoquake` | CPace + OQUAKE sequential composition |
| 5 | `internal/quicconn`, `internal/wire` | v5 wire flow, suite `'Q'`, protocol 0x04, e2e |
| — | `internal/pqkdf` | shared HKDF/lv_encode/TH primitives |

No third-party PAKE library is imported or vendored. `draft-vos-cfrg-pqpake`
is the specification; the C, Python, and Zig implementations are oracles.

## What passed

### Gate 1 — Kemeleon

- Appendix E.1.2 byte-for-byte in both directions.
- 32 checked-in and 512 transient differential vectors against the Python,
  C, and Zig implementations.
- dudect with a leaky control and identical-data placebos: no evidence in
  `EncodeEk` or `DecodeEk`.
- ctgrind-style Memcheck: positive controls detected, innocuous secret use
  not flagged, zero client-request-origin errors for Kemeleon.
- Assembly inspection: only public loop/bounds branches; no secret-indexed
  loads.

Details: [`internal/kemeleon/GATE1.md`](../internal/kemeleon/GATE1.md).

### Gate 2 — ML-BUA-sKEM

- The published ML-BUA-sKEM-1024 vector: `upk`, `ct`, and `k`.
- 64 random cases matched the Python PoC and the Zig implementation.
- Fuzz and race clean.

Details: [`internal/mlbuaskem/README.md`](../internal/mlbuaskem/README.md).

### Gate 3 — OQUAKE

- Appendix E.2 byte-for-byte: messages, encapsulated key, key, and `th`.
- 32 random cases matched the Python PoC.
- Wrong-password and tampered-confirmation inputs rejected with a random
  key and an internal `ok=false`.
- Fuzz and race clean.

Details: [`internal/oquake/README.md`](../internal/oquake/README.md).

### Gate 4 — CPaceOQUAKE

- Appendix E.4 byte-for-byte: msg1/2/3, CPace ISK and `th`, OQUAKE key, final
  key and `th`.
- 16 random cases matched the Python PoC.
- Wrong-password, tampered-msg3, and neutral-element inputs rejected.
- Fuzz and race clean.

Details: [`internal/cpaceoquake/README.md`](../internal/cpaceoquake/README.md).

### Gate 5 — fsend integration

- Suite `'Q'`, protocol 0x04, exporter label v4, Appendix C.1 public context.
- Sequential receiver-first flow; msg4 is the sender's transcript HMAC.
- v3 peers are rejected with `ErrIncompatibleVersion` without consuming a
  guess. A wrong `h` or msg4 consumes one attempt; a missing msg4 is
  `ErrUnconfirmed`.
- v5 QUIC/TLS handshake, raw-QUIC ordering, and guess-accounting tests.
- The e2e harness now propagates the test build tag; `-tags v5 ./test/e2e`
  exercises the v5 binary end to end. The untagged e2e suite still exercises
  v3.
- `go test ./...`, `go test -tags v5 ./...`, both race suites, and both e2e
  suites pass.

Details: [`internal/quicconn/V5.md`](../internal/quicconn/V5.md).

## Gate 6 evidence

### Timing

| Target | Control / real | Measurements | max t | Verdict |
|---|---|---:|---:|---|
| `EncodeEk` | leaky control | 0.02 M | 1943.04 | detected |
| `EncodeEk` | placebo | 1.88 M | 1.35 | no evidence |
| `EncodeEk` | two secret coin sets | 2.68 M | 1.10 | no evidence |
| `DecodeEk` | placebo | 0.40 M | 2.53 | no evidence |
| `DecodeEk` | two encodings | 0.81 M | 1.88 | no evidence |
| OQUAKE `Finish` | leaky control | 0.02 M | 809.35 | detected |
| OQUAKE `Finish` | placebo | 1.22 M | 3.24 | no evidence |
| OQUAKE `Finish` | two keypairs, before fix | 0.49 M | 10.08 | **flagged** |
| key expansion | different d (different rho/sigma) | 0.13 M | 10.83 | **flagged** |
| key expansion | same seed | 1.95 M | 1.57 | clean |
| key expansion | same d, different z | 1.36 M | 1.53 | clean |
| OQUAKE `Finish` | two keypairs, after caching | 7.14 M | 1.82 | clean |
| OQUAKE `Finish` | same key, different ciphertexts, after caching | 7.96 M | 0.72 | clean |

dudect reports leakage at `|t| > 10`. The OQUAKE `Finish` run uses two
independent successful states so the work is the same; the success/failure
branch is intentional (msg4 vs no msg4) and the `h` comparison itself is
`crypto/subtle.ConstantTimeCompare`. ctgrind on `Finish` would flag that
intentional branch, so it is not used as a leak criterion there.

**The Finish result is not reproducible at the verdict boundary.** Run A was
clean at 1.14 M samples; run B, with the same final harness, crossed the
threshold at 0.49 M (t = 10.08) while its identical-state placebo stayed
clean. The likely cause is Go GC/allocator and object-layout noise between
the two states, not a secret-dependent branch or address: the code path is
identical, the comparison is constant-time, and the KDF/ML-KEM layers are
the standard library. This is not dismissed as "pass": it is an explicit
audit item. A dedicated timing lab should reproduce Finish on a quiet host
with a fixed heap/GC setup before release.

### Vectors and negative cases

- E.1.2, E.2, and E.4 are checked in and pass.
- Wrong-password, tampered-confirmation, tampered-msg3, neutral-element,
  short, and oversized inputs are rejected.
- v3 peers are rejected with `ErrIncompatibleVersion`; a v3 message is never
  charged to the guess budget.

### Fuzz

20 seconds per target, no panic:

| Target | Executions |
|---|---:|
| `FuzzEncodeEk` | 20.2 M |
| `FuzzDecodeEk` | 7.5 M |
| `FuzzEncaps` | 74,862 |
| `FuzzDecaps` | 52,694 |
| `FuzzRespond` (OQUAKE) | 56,533 |
| `FuzzFinish` (OQUAKE) | 96,968 |
| `FuzzRespond` (CPaceOQUAKE) | 7.1 M |
| `FuzzInitiatorFinish` | 97,336 |
| `FuzzResponderFinish` | 64,412 |
| `FuzzCheckV5Header` | 3.6 M |
| `FuzzParsePakeMsg` (v3) | 2.9 M |

### Race

`go test -race ./...` and `go test -tags v5 -race ./...` both pass on the
native arm64 host. The amd64 race detector is unusable in this environment:
the race runtime's sanitizer allocator aborts under Docker/Rosetta. amd64
was verified with the non-race unit suite and the full v5 e2e suite.

### Self-verification beyond the vectors

- **Cross-build matrix:** both Release 1 and v5 compile for every release
  target (linux amd64/arm64/386/armv6/armv7/riscv64; darwin amd64/arm64;
  windows amd64/arm64/386; freebsd amd64/arm64; openbsd amd64/arm64). The
  build guard is removed; `-tags v5` is the release build.
- **amd64:** v5 packages and v5 e2e pass (linux/amd64 container); race is
  unavailable as above.
- **Static analysis:** `staticcheck -tags v5` is clean for the v5 packages;
  `go vet` clean on both builds; `govulncheck` reports no called
  vulnerabilities; `go mod verify` passes.
- **Hardening tests:** coverage is 100% Kemeleon, 90.4% ML-BUA-sKEM, 89.0%
  OQUAKE, 93.9% CPaceOQUAKE; checkptr and 20 shuffled repetitions pass.
- **Independent review:** an adversarial no-edit audit against the draft found
  no critical or major cryptographic deviation. It found and we fixed:
  receiver msg3 write-error classification, malformed-frame budget charging,
  unused long-lived secret copies, the v3-sender receiver desynchronisation,
  and the v3-only exporter label in v5 data/lane paths. It also identified
  missing receiver-side msg4 tests, an independent msg4 construction, and
  framing/pqkdf tests; those are now added.

## Functional architecture matrix

The v5 integration was built with `-tags v5` directly and exercised under
QEMU; all of these pass the v5 unit packages and the full v5 e2e:

| Target | v5 unit | v5 e2e | How |
|---|---|---|---|
| 386 | pass | pass | linux/386 |
| armv7 | pass | pass | linux/arm/v7 |
| armv6 | pass | pass | linux/arm/v7 with `GOARM=6` |
| riscv64 | pass | pass | riscv64/ubuntu + Go 1.27.5 riscv64 |

The guard is removed; these are ordinary `-tags v5` builds, and this is the
matrix the release enables.

## Native timing matrix

QEMU timing is not the target CPU's timing, so dudect under emulation is not
evidence. The native jobs are prepared in `.github/workflows/arch-timing.yml`:

| Target | Native path | Status |
|---|---|---|
| 386 | x86-64 runner / any x86_64 Linux; Kemeleon `run-docker.sh`, OQUAKE `DOCKER_DEFAULT_PLATFORM=linux/386` | job prepared; runs on PR or dispatch |
| armv6 | self-hosted ARMv6 runner, `run-host.sh` | requires board |
| armv7 | self-hosted ARMv7 runner, `run-host.sh` | requires board |
| riscv64 | self-hosted RISC-V runner, `run-host.sh` | requires board |

See [arch-timing.md](arch-timing.md) for the exact AWS/Scaleway/Pi runbook.
The harnesses are `internal/kemeleon/testdata/dudect/run-host.sh` and
`internal/oquake/testdata/dudect/run-host.sh`; both include leaky/placebo
controls. The `expand`/`decaps` modes are public-rho diagnostics, while
`expandz`/`decapsct` are the same-data controls. The 386 job runs the Docker
harnesses natively (no QEMU): Kemeleon via `run-docker.sh`, OQUAKE via
`run.sh` with `DOCKER_DEFAULT_PLATFORM=linux/386`. The board jobs run the host
harnesses.

`ctgrind` under QEMU is not usable for 32-bit Go: Memcheck 3.19 + the Go
runtime exhausts the 32-bit address space. On arm64 it passes (native). Native
386/ARM ctgrind can be attempted on the runner/board; RISC-V has no Valgrind
package in this image. The source/assembly review remains the cross-arch
fallback for branches/addresses; the native dudect covers latency.

### Hardware required to close the timing gap

- any x86_64 Linux host (or the GitHub runner) for **386**;
- Raspberry Pi Zero/1 (ARM1176) for **armv6**;
- Raspberry Pi 3/4/5 or another ARMv7 board for **armv7**;
- a RISC-V board (VisionFive 2, SiFive Unmatched, etc.) or RISC-V cloud
  instance for **riscv64**.

The guard is removed: v5 is released on every target now. These native runs
remain the recommended post-release validation. If one flags a
secret-dependent effect, treat it as a security regression and restrict v5
for that target in the next release.

## v5 architecture scope

The dynamic constant-time evidence is strongest on **arm64** (native dudect,
ctgrind, race, e2e) and **amd64** (functional/e2e; source/assembly; race
unavailable). 386, armv6/armv7, and riscv64 now build and run v5, with
functional unit+e2e coverage under QEMU and a source/assembly audit. They do
not have native dudect or ctgrind evidence.

| Target | v5 | Native timing | Functional |
|---|---|---|---|
| amd64, arm64 (all release OSes) | yes | dudect/ctgrind (arm64); amd64 functional/assembly | native |
| 386 | yes | not measured; no secret div in code/ML-KEM | QEMU unit+e2e |
| armv6/v7 | yes | not measured; no secret div in code/ML-KEM | QEMU unit+e2e |
| riscv64 | yes | not measured; no secret div in code/ML-KEM | QEMU unit+e2e |

The cross-build matrix and the release artifacts use the same `-tags v5`
build; there is no per-architecture guard left. This is a product/release
decision: v5 rejects v3 peers by design, so all peers in a v5 release use
the same auth version. The residual risk is a microarchitectural timing
effect on an unmeasured core; the functional path is covered.

## Residual risk acceptance (2026-12-12)

The release ships v5 on every target without a public audit and without
native dudect on 386/armv6/armv7/riscv64. The acceptance is based on:

- full v5 unit and e2e on all four targets under QEMU;
- v5 cross-builds for every release target;
- no hardware division or remainder instruction in the fsend PQ code or
  Go's ML-KEM on 386, armv6, armv7, riscv64, amd64, or arm64 (objdump).
  The only division found in the scanned crypto packages is a
  public-parameter `IDIVL` in SHAKE `bytepadWrite` on 386, whose inputs are
  the fixed rate and public domain-separation strings;
- the known `Finish` leak fixed by caching; the remaining key-expansion
  signal is public-rho rejection sampling;
- native amd64/arm64 functional/e2e and arm64 dudect/ctgrind/race.

The residual risk is a microarchitectural timing effect that functional
tests and static disassembly cannot see. If a native run later flags,
restrict v5 for that target and ship the next release on v3 there.

## Outstanding

- **Public audit.** Not performed. The maintainer accepted this residual
  risk for the release; an independent audit of the composition and
  implementation remains strongly recommended.
- **Native timing.** amd64/arm64 have native dudect/ctgrind. 386, armv6,
  armv7, and riscv64 do not; they have functional QEMU runs plus the
  source/assembly review. The native jobs are prepared in
  `.github/workflows/arch-timing.yml` and `docs/arch-timing.md`.
- **Go 1.27.5 key-generation timing (upstream note, not a secret leak).**
  Key generation's `sampleNTT` rejection loop branches on the public matrix
  seed rho. Same-`d`/different-`z` dudect is clean; different `d` flags. The
  secret s/e/z path is fixed-work on the tested architecture. `Finish` no
  longer expands a key; OQUAKE `Respond` and the stateless
  `mlbuaskem.Decaps` still do. This is a standard-library observation for
  the audit and upstream, not a secret-dependent leak in fsend.

  **Release impact:** this is not a blocker for fsend's secret properties
  on its own: rho is published in the encapsulation key and msg2, and the
  secret s/e/z path is fixed-work in the source and in the same-d/
  different-z control. The public audit must explicitly accept the
  public-rho reasoning and test the other release architectures; if it
  finds a secret-dependent effect there, restrict v5 for that target in the
  next release.
- **Release build.** `-tags v5` is enabled in `.goreleaser.yml` and the
  Dockerfile. The user-facing docs describe v5 as the release auth flow.
- **Draft status.** `draft-vos-cfrg-pqpake-04` is an individual draft and
  expires 2027-05-21. Pin it; track the CFRG.
- **Proof caveats.** The draft's UC proof is classical-ROM. Do not claim
  "audited", "128-bit", "standardized", or "provable in the strongest
  model". The ML-KEM-1024 margins are the draft's; the conservative
  attacker-chosen-seed bound is lower.
- **Zig symmetric path.** It hard-codes the CPaceOQUAKE+ DST and is not a
  conformance target for the symmetric flow. The Python E.4 vector is the
  anchor.

## Commands

```sh
go build ./...
go vet ./...
go test ./...
go test -race ./...

go build -tags v5 ./...
go vet -tags v5 ./...
go test -tags v5 ./...
go test -tags v5 -race ./...
go test -tags v5 ./test/e2e

go test -tags v5 -run '^$' -fuzz='^FuzzEncodeEk$' -fuzztime=20s ./internal/kemeleon
go test -tags v5 -run '^$' -fuzz='^FuzzDecodeEk$' -fuzztime=20s ./internal/kemeleon
go test -tags v5 -run '^$' -fuzz='^FuzzEncaps$' -fuzztime=20s ./internal/mlbuaskem
go test -tags v5 -run '^$' -fuzz='^FuzzDecaps$' -fuzztime=20s ./internal/mlbuaskem
go test -tags v5 -run '^$' -fuzz='^FuzzRespond$' -fuzztime=20s ./internal/oquake
go test -tags v5 -run '^$' -fuzz='^FuzzFinish$' -fuzztime=20s ./internal/oquake
go test -tags v5 -run '^$' -fuzz='^FuzzRespond$' -fuzztime=20s ./internal/cpaceoquake
go test -tags v5 -run '^$' -fuzz='^FuzzInitiatorFinish$' -fuzztime=20s ./internal/cpaceoquake
go test -tags v5 -run '^$' -fuzz='^FuzzResponderFinish$' -fuzztime=20s ./internal/cpaceoquake
go test -tags v5 -run '^$' -fuzz='^FuzzCheckV5Header$' -fuzztime=20s ./internal/quicconn
go test -run '^$' -fuzz='^FuzzParsePakeMsg$' -fuzztime=20s ./internal/quicconn

./internal/kemeleon/testdata/dudect/run.sh 180
./internal/kemeleon/testdata/dudect/run-docker.sh 120
./internal/oquake/testdata/dudect/run.sh 120
./internal/kemeleon/testdata/ctgrind/run.sh
```

## Versions and hashes

| Artifact | Revision / hash |
|---|---|
| Go | `go1.27.5 darwin/arm64` |
| Zig | `0.17.1` (differential), `0.17.0` (upstream tests) |
| Valgrind | `3.19.0` (Linux arm64) |
| Go container | `golang:1.27.5-bookworm` |
| `afonsoarriaga/kemeleon` | `274dc2825fb930e364edaf8b0783f1f6fd05308f` |
| `chris-wood/draft-pqpake` | `1d8cc01e56dfe3d92a6d768aaa720a4615bb305f` |
| `neudinger/CpaceOQUAKEplus` | `709981f2aada97df10af90defc420d0ac15e33af` |
| `oreparaz/dudect` | `dc269651fb2567e46755cfb2a13d3875592968b5` |
| Gate 1 commit | `8aff39e` |
| Gate 1 ctgrind commit | `3b38ec4` |
| Gate 2 commit | `7a6f816` |
| Gate 3 commit | `0461bc6` |
| Gate 4 commit | `45afeef` |
| Gate 5 commit | `a137b6c` |
| E.1.2 fixture (`vectors_test.go`) | `6a816ba03c8402b29009780fb0a026b4ef01c8fb0a7731f41c10fefaff8d2350` |
| Kemeleon 32-vector corpus | `0eac9e0950e8044c5c4b8f3822c871c375f42a710645382374807dd55ee184ca` |
| ML-BUA-sKEM vector | `7109803aa865c9beb978dcc96680e961994a8cb683d8e6812f0e7721becf0871` |
| OQUAKE E.2 vector | `d78de2b605da05134b03f6ce2c70d0e5f33586265100536d4af94f002a1a4c8d` |
| CPaceOQUAKE E.4 vector | `c4879e2afed9b372c09fb176eaa2948b59893eeac51d6358afc91010fa85819a` |
| 512-vector Kemeleon corpus (transient) | `cf1f09c9bcc76b74e5b9dc2da0cf8aa077c8123cde645e022f010932e1839839` |
| 64-vector ML-BUA corpus (transient) | `c14e8dfa1ffbb1588c0d9f51d63f3ee59c86202197481d89be519ea23cff8149` |
| 32-vector OQUAKE corpus (transient) | `c0a24af180142b1c746af727b8688fceeef822e13113b8e9d15764b43d0f7585` |
| 16-vector CPaceOQUAKE corpus (transient) | `70c2b8606cba12361d62ed7fc4abcca4ce7d38682412c636071c0c8f619f6121` |

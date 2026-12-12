# Native timing runbook (386 / armv6 / armv7 / riscv64)

QEMU timing is not valid: it measures the emulator, not the target CPU. These
are the native paths for the timing harnesses. The architecture guard has
been removed and v5 ships on every target; these runs are the post-release
validation that closes the remaining evidence gap.

## Provider summary (checked December 2026)

AWS has **no native ARMv6, ARMv7, or RISC-V EC2 instance**. It does have
everything needed for 386, and its A1 family can run an ARMv7 userland on a
Cortex-A72. Real ARMv6/ARMv7 boards and real RISC-V hardware come from
Raspberry Pi hosting or Scaleway/Cloud-V.

| Target | Cheapest real option | Approx. cost | Notes |
|---|---|---|---|
| 386 | GitHub x86-64 runner, or any x86_64 EC2 | $0 (CI) / cents | i386 executes natively on x86_64 |
| armv7 | AWS `a1.medium` (Cortex-A72, AArch32) | ~$0.026–0.033/h | one ARMv7-A core model only |
| armv7 | hosted Pi 3B+ (Cortex-A53 in AArch32) | ~$3.14/mo | shared board; run controls |
| armv6 | hosted Pi Zero / Pi 1 (ARM1176) | ~$2.50/mo | must be original Zero, not Zero 2 W |
| riscv64 | Scaleway EM-RV1 (TH1520, 4×C910) | €0.042/h (~€1/day) | **bare metal**, best timing option |
| riscv64 | Cloud-V real RISC-V boards/CI | free for OSS | RISE / RISC-V International funded |

A full first pass is under $10 if the RISC-V run is hourly and the Pi hosts
are cancelled after the run.

## 386 — AWS x86_64 or GitHub x86_64

AWS does not need a 32-bit instance: an x86_64 Linux host runs i386 code
natively. A `t3.micro`/`c7i.large` with Ubuntu 24.04, Docker, and this repo is
enough. The legacy t1/m1 32-bit AMIs are unnecessary.

```sh
DOCKER_DEFAULT_PLATFORM=linux/386 ./internal/kemeleon/testdata/dudect/run.sh 120
DOCKER_DEFAULT_PLATFORM=linux/386 ./internal/oquake/testdata/dudect/run.sh 120 same
DOCKER_DEFAULT_PLATFORM=linux/386 ./internal/oquake/testdata/dudect/run.sh 120 ct
```

The GitHub-hosted `x86-32` job in `.github/workflows/arch-timing.yml` does the
same on `ubuntu-latest`, natively.

## armv7

AWS has **no ARMv7-only EC2 instance**. The A1 family (`a1.medium`, 1 vCPU,
2 GiB, ~$0.026–0.033/h, active in 9 regions in 2026) is an ARMv8 Cortex-A72.
A72 implements AArch32 at EL0, so an ARMv7 userland can execute natively if
the kernel has `CONFIG_COMPAT` and no `qemu-arm` binfmt handler intercepts it.
That is a real ARMv7-A execution, but it is one microarchitecture, not
evidence for Cortex-A7/A9/A15 devices.

```sh
# on a1.medium, Ubuntu 24.04 arm64
getconf LONG_BIT                       # 64 (host)
ls /proc/sys/fs/binfmt_misc/           # qemu-arm must NOT be registered
docker run --rm --platform linux/arm/v7 debian:bookworm getconf LONG_BIT
# must print 32 quickly; if it is slow or qemu-arm exists, you are emulating
```

If the container is native, run the same `DOCKER_DEFAULT_PLATFORM=linux/arm/v7`
commands as the 386 section. If `CONFIG_COMPAT` is absent, the container
prints `exec format error`; use a real board instead of fighting the kernel.

Preferred for coverage: Raspberry Pi 3/4/5 with a 32-bit OS (Cortex-A53/A72 in
AArch32), or a Pi 2 (Cortex-A7, the older ARMv7 core). Hosted options:
RPiServers.com Pi 3B+ (~$3.14/mo) and Mythic Beasts Pi 3/4 (~£5.75–7.25/mo).
These are shared boards, so expect noise; run the placebo/leaky controls and
repeat a flagged run before believing it.

```sh
# on the board, with Go 1.27.5 and cc
./internal/kemeleon/testdata/dudect/run-host.sh 120
./internal/oquake/testdata/dudect/run-host.sh 120
```

Record the core model (`lscpu`), not just "armv7".

## armv6

AWS has **no ARMv6 EC2 instance**. The target is ARM1176 (Raspberry Pi 1 /
original Pi Zero), not an A72 in AArch32 and not a Pi Zero 2 W (that is a
Cortex-A53, i.e. ARMv8/ARMv7, not ARMv6).

Options:

- hosted original Pi Zero: RPiServers.com lists a 512 MB Pi Zero at ~$2.50/mo;
  confirm it is the ARM1176 model, not a Zero 2 W;
- buy a Pi Zero v1.3 / Pi 1 (~$10–15) and run it locally;
- use Raspberry Pi OS 32-bit and `go1.27.5.linux-armv6l.tar.gz`.

A 1 GHz single core is slow; allow 10–30 minutes and pass a larger time limit:

```sh
GOARM=6 ./internal/kemeleon/testdata/dudect/run-host.sh 600
GOARM=6 ./internal/oquake/testdata/dudect/run-host.sh 600
```

If someone runs `GOARM=6` on an A72, record it as an instruction-set test, not
as ARM1176 microarchitectural evidence.

## riscv64

AWS has **no native RISC-V EC2 instance**. Its RISC-V offerings are FPGAs
(F1/FireSim) and simulators (MachineWare SIM-V); neither is valid for
microarchitectural timing.

Scaleway's **EM-RV1** is real, currently orderable RISC-V bare metal:
T-Head TH1520, 4× C910 RV64GCV at 1.85 GHz, 16 GB RAM, 128 GB eMMC,
€0.042/h or €15.99/mo excluding VAT, in `fr-par-2` only. Because it is bare
metal, it is the best available timing target. Start it by the hour, run, and
delete it.

```sh
# Ubuntu/Debian riscv64, Go 1.27.5 riscv64, cc
./internal/kemeleon/testdata/dudect/run-host.sh 120
./internal/oquake/testdata/dudect/run-host.sh 120
```

**Cloud-V** (10xEngineers, funded by RISE and RISC-V International) gives
open-source projects free access to real boards (Milk-V, VisionFive 2, etc.)
by SSH or as GitHub Actions runners. That is a good zero-cost alternative if
you do not want a Scaleway account; the board model must be recorded because
U74 and C910 are different microarchitectures.

A VisionFive 2 (JH7110 U74) or SiFive board is an equivalent alternative. If
more than one core model is used, record each separately.

## Self-hosted GitHub runners

The workflow jobs expect labels `armv6`, `armv7`, and `riscv64`. Install the
GitHub Actions runner on the board or cloud instance with the matching label;
`workflow_dispatch` with the `arch` input selects the job. The host harnesses
need Go 1.27.5, `cc`, and the repo; no Docker.

## Reading cloud timing results

- Prefer bare metal (Scaleway EM-RV1) over a VM. On a VM, pin to one vCPU,
  keep the instance otherwise idle, and repeat each mode at least twice.
- dudect's own controls are the first line of defence: the leaky build must
  flag, and the placebo/layout builds must stay clean. A clean leaky control
  means the run is invalid, not that the code is safe.
- Record max t, sample count, core model, host/VM, Go version, and commit.

## What counts as a pass

- leaky control: flagged;
- placebo / layout / same-data controls: clean;
- Finish same-key/different-ciphertext: clean;
- Finish same-password/different-keypair: clean after the cached-key fix;
- `expand`/`decaps` public-rho diagnostics: a flag is expected and must be
  reported as public-rho, not as a secret-dependent leak;
- `expandz`/`decapsct`: clean.

A flagged run is a security regression: restrict v5 for that target in the
next release and record the result here.

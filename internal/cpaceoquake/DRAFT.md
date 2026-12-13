# Draft map

This directory is the top of fsend's implementation of
`draft-vos-cfrg-pqpake-04`. Use this map when a new draft revision lands.

| Draft | Implementation |
|---|---|
| Appendix B, CPace (`draft-irtf-cfrg-cpace-21`) | `../pake` |
| Section 4.2.1, ML-BUA-sKEM-1024 | `../mlbuaskem` |
| Kemeleon profile (`draft-irtf-cfrg-kemeleon-02`) | `../kemeleon` |
| Section 6, OQUAKE | `../oquake` |
| Section 7, CPaceOQUAKE | this package |
| Appendix C.1, public context | `EncodePublicContext` in this package |
| Appendix E.1, E.2, E.4 vectors | `../kemeleon/testdata`, `../oquake/testdata`, `testdata` |
| CPaceOQUAKE DST | `DST()` in this package |

The fsend wire format, suite tag, suite version, confirmation tags, and
guess accounting are **not** part of the draft. They live in
`../quicconn` and `cmd/fsend`.

## Boundaries

- The draft packages are `pake`, `pqkdf`, `kemeleon`, `mlbuaskem`,
  `oquake`, and `cpaceoquake`.
- They may import each other. They must not import any other
  `github.com/polius/fsend` package. `boundary_test.go` enforces this.
- Draft constants and message codecs belong in this package or the
  component package, not in the wire layer.

## Supported revision

`Revision` in `cpaceoquake.go` names the revision. fsend supports one
revision at a time and makes a hard cut on a wire-incompatible change; it
does not negotiate between draft revisions.

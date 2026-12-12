# ctgrind-style Memcheck for Kemeleon-1024

This directory is test tooling, not part of the package. `go list ./...` and
`go build ./...` ignore `testdata`, and this directory has its own `go.mod`.

`run.sh` builds a throwaway Linux arm64 image with Go 1.27.5 and Valgrind
3.19.0, then runs six modes:

| Mode | Purpose |
|---|---|
| `noop` | baseline (empty Go call) |
| `branch` | positive control: loop on a secret bit |
| `index` | positive control: table lookup by a secret byte |
| `copy` | negative control: XOR secret bytes, no branch/address |
| `encode` | `EncodeEk` with secret coins |
| `decode` | `DecodeEk` with public encodings |

The C driver marks the 144 coin bytes with `VALGRIND_MAKE_MEM_UNDEFINED`
before the call. Memcheck reports a conditional jump or a memory address that
depends on them. This is the ctgrind technique; modern Memcheck implements the
client requests without the historical patch.

The script parses the XML reports and fails unless:

- both positive controls are reported with origin "client request";
- the copy control and the no-op report no client-request-origin errors;
- `encode` and `decode` report no client-request-origin errors.

Go's runtime switches stacks, so Valgrind also reports stack-origin errors
attributed to Kemeleon function names. Those are filtered by origin; the
positive controls show that real client-request taint is reported.

Usage:

```sh
./internal/kemeleon/testdata/ctgrind/run.sh
```

The built image is removed afterwards. The `golang:1.27.5-bookworm` base image
is removed too if it was not present before the run. Docker's builder cache is
not touched.

Recorded result:

```
noop    client-request-origin errors: none
branch  client-request-origin errors: {'UninitCondition': 1}
index   client-request-origin errors: {'UninitValue': 1}
copy    client-request-origin errors: none
encode  client-request-origin errors: none
decode  client-request-origin errors: none
ctgrind: controls behaved as required; Kemeleon shows no secret-dependent branch or address
```

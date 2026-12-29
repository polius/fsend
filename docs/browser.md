# Browser client

`fsend server` can serve a small same-origin web client at `/browser/`. The
client is the fsend Go library compiled to WebAssembly, running inside the
browser tab. It talks to the server for pairing and carries QUIC over the
server's WebSocket relay; the payload stays end-to-end encrypted between
the browser and the other peer.

```
Browser tab                         fsend server                    Other peer
  web UI  ──►  fsend.wasm           /v1/session, /v1/relay/*       fsend CLI/app
  (Go + JS)     │  HTTPS pairing  ─►                                  │
                └─ WebSocket relay ◄── encrypted QUIC datagrams ─────►┘
```

## Build and run

The generated `fsend.wasm` and `wasm_exec.js` are not committed. Build them
into the server package first, then build the server binary so it embeds
them:

```sh
./scripts/build-web.sh
go build -o fsend ./cmd/fsend

FSEND_SERVER_ADDR=:8080 FSEND_RELAY_ADDR=:8443 ./fsend server
```

Open <http://localhost:8080/browser/>. Sending from the browser gives a
share code the CLI receives with `fsend --yes <code>`. Receiving a CLI
sender's code shows a browser confirmation and then a download link.

A server password (`FSEND_SERVER_PASSWORD`) works: the page's connection
field sends it in `X-Fsend-Auth`, and the server mints a single-use,
30-second ticket for the browser's WebSocket upgrade (browsers cannot set
custom headers on WebSocket connections).

## Use it from another web page

`fsend.js` is an ES module wrapping the WASM client:

```js
import { createFSend } from "./fsend.js";

const fsend = await createFSend({ server: "https://fsend.example" });

const task = fsend.send({
  data: new Uint8Array(await file.arrayBuffer()),
  name: file.name,
  serverPassword: "",
  onCode: (code) => console.log("share code:", code),
  onProgress: (n) => console.log("sent", n),
});
// task.cancel(); cancels an in-flight transfer
const sent = await task.result;
```

`receive({ code, accept(offer), onProgress })` resolves with
`{ data, name, isText, size, fileCount }`, where `data` is a `Uint8Array`.
`accept` must return a boolean synchronously. `server` defaults to the
page's origin.

## Current limitations

- Relay-only: browsers have no raw UDP/mDNS, so both peers must reach the
  same fsend server and traffic goes through its WebSocket relay.
- The browser page sends one file or text at a time. Receiving a folder or
  several files gives a tar download. Transfers are held in memory, so
  very large files are constrained by the browser.
- There is no resume/retry after a dropped connection or page reload.
- The page is served same-origin, so no CORS headers or third-party origin
  policy are included yet.
- The `fsend.wasm` client covers `pkg/fsend`'s relay path, not LAN/ICE or
  the CLI's restart/resume machinery.

## Verification

```sh
go test ./pkg/fsend ./internal/server ./internal/relay ./internal/signaling
go test ./...          # includes the existing CLI/server end-to-end suite

# Real browser end-to-end (Chromium via Playwright):
./scripts/build-web.sh
go build -o fsend ./cmd/fsend
(cd test/browser && npm ci && npx playwright install chromium)
FSEND_BIN="$PWD/fsend" node test/browser/e2e.mjs
```

CI runs the browser end-to-end job in `checks.yml` after building the
WASM client and server binary.

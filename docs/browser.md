# Browser library

`web/` contains the fsend browser library: a small ES-module API backed by the
existing fsend Go protocol/crypto/transfer engine compiled to WebAssembly.

It is a library, not a website. Host apps provide their own UI; the library
handles pairing, transport, transfer, verification and automatic destination
storage.

```
Browser app
  └─ web/fsend.js
       ├─ Go/WASM fsend engine (PAKE, QUIC, transfer, verification)
       ├─ WebRTC DataChannel  → direct ICE path whenever possible
       ├─ WebSocket relay     → fallback
       └─ automatic sink      → FS Access / OPFS / memory
```

## Build

```sh
./scripts/build-web.sh
```

This builds `web/fsend.wasm` and copies the matching `wasm_exec.js`. The
generated files are git-ignored; serve `web/` (including
`web/opfs-writer-worker.js` and `web/vendor/client-zip.min.js`) from your site
or package those files with your app.

The fsend signaling server must be reachable by the page. Its API allows
cross-origin browser requests (CORS with header auth/tickets; no cookies) and
WebSocket relay upgrades authenticate by single-use ticket, so the library can
be hosted on any origin.

## Usage

```js
import { createFSend } from "./web/fsend.js";

const fsend = await createFSend({
  server: "https://fsend.example", // omit for the default server
  serverPassword: "optional",
});

// Send a single file, multiple files, a folder selection, or text.
const task = fsend.send(fileOrFileList, {
  onCode: (code) => console.log("share code:", code),
  onProgress: ({ path, transferred, total, overallTransferred, overallTotal }) => {},
});
const { code } = await task;

// Receive: files/folders are saved/downloaded automatically; text is returned.
const result = await fsend.receive(code, {
  accept: (offer) => true, // offer: { text, entries, totalBytes }
  onProgress: (p) => {},
  onText: (text) => {},
});
// result = { files: [{ path, size }], text: string | null }
```

Pass an `AbortSignal` as `signal` to cancel a send or receive:

```js
const ac = new AbortController();
const sending = fsend.send(files, { onCode: showCode, signal: ac.signal });
ac.abort(); // rejects with AbortError
```

`send()` accepts a `File`, `FileList`, `File[]`, or a string (text). Folder
structure is read from each file's `webkitRelativePath` (or `name` at the top
level).

`receive()` has no custom sink option. It chooses automatically:

1. **File System Access** when `showDirectoryPicker` is available and called
   during a user gesture; files stream directly into the picked directory.
2. **OPFS** staging otherwise (large files stay on disk; Safari uses a worker
   sync writer); completed files are downloaded automatically, with a zip
   download for folders/multiple files.
3. **Memory** fallback when OPFS is unavailable (small files/text).

For text transfers, only `result.text`/`onText` is used.

## Transport and security

- Browser connections try a direct WebRTC DataChannel (ICE with the server's
  existing STUN endpoint) first. If ICE cannot establish, they fall back to the
  server's existing WebSocket relay automatically.
- The deterministic handshake has the **receiver offer** and the **sender
  answer**, so no glare negotiation is needed.
- QUIC still runs end-to-end inside the WebRTC DataChannel: fsend's existing
  CPace/TLS binding, transfer verification and encryption are unchanged.
  WebRTC DTLS is only an additional link layer; the server never sees plaintext.
- The signaling server carries only opaque, bounded SDP/ICE messages through
  the authenticated per-session signal mailbox.
- Native↔native fsend transfers keep the existing LAN/ICE/relay paths.

## Verification

```sh
go test ./pkg/fsend ./internal/webrtc ./internal/server ./internal/signaling
go test ./... # full CLI/server suite

./scripts/build-web.sh
go build -o fsend ./cmd/fsend
(cd test/browser && npm ci && npx playwright install chromium firefox webkit)
FSEND_BIN="$PWD/fsend" node test/browser/e2e.mjs
```

The browser e2e suite runs across Chromium, Firefox and WebKit and verifies:
wrong server password, browser→CLI text/folder/single-file, CLI→browser
text/single-file/folder (byte-for-byte downloads/zip), browser→browser,
declined offers, direct-path assertion (no relay allocation), relay fallback
when WebRTC is unavailable, and the memory/OPFS/File System Access sink paths.

## Current limitations

- Mid-transfer reconnect/resume (for example after a network drop or page
  reload) is not implemented yet in the browser library; fsend's CLI continues
  to support retry/resume.
- Direct fallback to the relay still works when ICE fails, including networks
  that block UDP.
- A browser still needs a reachable signaling server; it cannot perform LAN
  discovery or raw UDP sockets without WebRTC/ICE.
- Browser file/folder persistence is subject to the browser's storage quota
  and user permissions.

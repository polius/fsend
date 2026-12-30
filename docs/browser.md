# Browser library

ES-module browser library backed by the existing Go protocol/crypto/transfer
engine compiled to WebAssembly. The host app provides UI; the library handles
pairing, WebRTC direct/relay transport, transfer, verification, resume and
automatic storage.

```text
fsend.js          public API, main-thread WebRTC, delivery
fsend-worker.js   worker: Go/WASM, WebRTC bridge, OPFS/IndexedDB/memory storage
fsend.wasm        Go engine (PAKE, QUIC, transfer, verification, resume)
wasm_exec.js      Go WASM runtime loader
vendor/client-zip.min.js
```

The engine runs in a Web Worker so hashing, crypto and transfer never block
the page's main thread.

## Setup

Your app imports only `fsend.js`. Serve the other files together with it in
the same relative layout.

**Option A — release bundle:** new releases attach `fsend-web_<version>.tar.gz`.
Extract it and serve the `fsend-web/` directory:

```text
fsend-web/
  fsend.js
  fsend-worker.js
  vendor/client-zip.min.js
  fsend.wasm
  wasm_exec.js
  README.md
  LICENSE
```

The asset is covered by `checksums.txt`, its Sigstore signature and the GitHub
build attestation.

**Option B — source build:**

```sh
./scripts/build-web.sh
```

This generates `web/fsend.wasm` and `web/wasm_exec.js` (git-ignored); deploy
them with committed `web/fsend.js`, `web/fsend-worker.js` and
`web/vendor/client-zip.min.js`.

### Hosting

- `.js`: `text/javascript; charset=utf-8`
- `.wasm`: `application/wasm`
- HTTPS or `http://localhost` required (WebRTC, OPFS, Web Crypto, module workers).
- Serve `fsend.wasm` with Brotli/gzip and long-lived immutable caching
  (~20 MB raw, ~3.5 MB Brotli, ~5 MB gzip). It loads lazily on first transfer.
- Strict CSP: allow `worker-src 'self'`,
  `script-src 'self' 'wasm-unsafe-eval'`, and your fsend server/WebSocket
  origin in `connect-src`.
- Point `server` at an `fsend server` instance (or omit for the default).
  Cross-origin pages are supported via CORS and single-use WebSocket tickets.

## Quick start

```html
<!doctype html>
<meta charset="utf-8">
<input id="files" type="file" multiple>
<button id="send">Send</button>
<pre id="code"></pre>
<script type="module">
  import { FSend } from "/fsend/fsend.js"; // where you served fsend.js

  const fsend = new FSend({
    server: "https://fsend.example", // optional; default fsend server
    serverPassword: "optional",      // for password-protected servers
  });

  document.querySelector("#send").onclick = async () => {
    const { code } = await fsend.send(document.querySelector("#files").files, {
      onCode: (c) => (document.querySelector("#code").textContent = c),
      onProgress: (p) => console.log(p.overallTransferred, p.overallTotal),
    });
    console.log("sent", code);
  };
</script>
```

If the bundle lives at `/assets/fsend/`, import
`"/assets/fsend/fsend.js"`; all other files resolve relative to it. Only set
`baseURL`, `workerURL`, `wasmURL` or `wasmExecURL` on `new FSend({...})` if you
split files across URLs.

## Usage

```js
const fsend = new FSend({ server: "https://fsend.example" });

// Send: File, FileList, File[], or a string (text).
const { code } = await fsend.send(fileOrFileList, {
  onCode: (code) => console.log("share code:", code),
  onProgress: (p) => console.log(p.path, p.transferred, p.total),
});

// Receive: files are saved/downloaded automatically; text is returned.
const result = await fsend.receive(code, {
  accept: async (offer) => true, // offer: { text, totalBytes, entries, files, peer, route, ... }
  onProgress: (p) => console.log(p.overallTransferred, p.overallTotal),
  onText: (text) => console.log("text:", text),
});
// result = { files: [{ path, size }], text: string | null }
```

- Folder paths come from `webkitRelativePath`; `accept` may return a boolean or
  `Promise<boolean>`.
- `Progress`: `{ path, transferred, total, overallTransferred, overallTotal }`.
- Cancel with `signal: abortController.signal`; rejects with `AbortError` and
  cleans up active receive state/resume key.

```js
const ac = new AbortController();
const task = fsend.send(files, { signal: ac.signal, onCode: console.log });
ac.abort();
await task.catch((err) => console.log(err.name)); // AbortError
```

### Delivery and retries

`receive()` picks storage automatically: File System Access from a user
gesture, otherwise resumable OPFS staging + download/zip, then IndexedDB and
memory fallbacks.

Retries are transparent:

- In-session drops reconnect automatically.
- Receiver reload: call `receive(code)` again; partial bytes and resume key are
  reused.
- Sender reload: re-select the same files/folder and call `send()` again; the
  library matches server/path/size/mtime and reuses the share code and resume
  key. If no receiver reconnects within 10 seconds it falls back to a fresh
  code.

```js
// After a sender page reload, with the same files re-selected:
await fsend.send(fileInput.files, {
  onCode: (code) => console.log("resumed/fresh code:", code),
});
```

Interrupted sender state lasts up to 24 hours and is cleared on completion or
cancellation. A plain browser file input cannot be reopened automatically: the
host re-selects files or reopens persistent File System Access handles. A send
interrupted before its first PAKE pairing starts with a fresh code.

## Transport and security

Direct WebRTC DataChannel is attempted first; ICE failure falls back to the
WebSocket relay automatically (receiver offers, sender answers). QUIC runs
end-to-end inside the DataChannel: CPaceOQUAKE PAKE, post-quantum TLS, BLAKE3
verification and resume are unchanged; the server sees only encrypted data and
signaling metadata.

## Headless Go API

Native Go/mobile/desktop clients use the same engine:

```go
res, err := fsend.Send(ctx, fsend.SendOptions{
    Paths:          []string{"/path/to/file-or-folder"}, // or Stream: r
    Server:         "https://fsend.example",
    ServerPassword: "optional",
    LocalOnly:      false, // true: LAN mDNS only, no server
    OnCode:         func(code string) {},
    OnProgress:     func(p fsend.Progress) {},
})

recv, err := fsend.Receive(ctx, fsend.ReceiveOptions{
    Code:           code,
    TargetDir:      "/path/to/downloads", // or Sink: io.Writer
    Accept:         func(offer fsend.Offer) bool { return true },
    OnProgress:     func(p fsend.Progress) {},
})
```

`ValidateCode`/`GenerateCode` are exported; `Offer` and results include peer,
route, files/statuses, bytes and verified counts. Browser/advanced embedders
use `FileSource`, `FileSink` and `ResumableSink`.

## Verification

```sh
go test ./...
./scripts/build-web.sh
go build -o fsend ./cmd/fsend
(cd test/browser && npm ci && npx playwright install chromium firefox webkit)
FSEND_BIN="$PWD/fsend" node test/browser/e2e.mjs
```

The e2e suite runs in Chromium, Firefox and WebKit across browser↔CLI,
browser↔browser, direct/relay paths, storage backends, resume on reload,
cancellation and cleanup.

## Limitations

- Sender page reload needs the host to re-select/reopen source files.
- A reachable signaling server is required (no browser raw LAN mDNS/UDP).
- Storage is subject to browser quota/permissions; OPFS is unavailable in
  headless WebKit, hence the IndexedDB fallback.

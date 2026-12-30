# Browser library

`web/` contains the fsend browser library: a small ES-module API backed by the
existing fsend Go protocol/crypto/transfer engine compiled to WebAssembly.

It is a library, not a website. Host apps provide their own UI; the library
handles pairing, transport, transfer, verification, resume and automatic
destination storage.

```
Browser page (main thread)
  └─ fsend.js                  public API, WebRTC PeerConnection, delivery
       ├─ vendor/client-zip.min.js  zip download for multi-file/folder
       └─ fsend-worker.js      dedicated worker hosting the Go/WASM engine
            ├─ Go/WASM fsend core (PAKE, QUIC, transfer, verification, resume)
            ├─ WebSocket relay / signaling
            └─ resumable OPFS / IndexedDB / memory storage
```

The WASM engine runs in a Web Worker so crypto, compression, hashing and
transfer work never block the host page's main thread. The main thread keeps
only the browser-required pieces: `RTCPeerConnection`/`RTCDataChannel`, File
System Access, download triggering and host callbacks. Multiple pages or
workers can run in parallel, and multiple jobs can share one worker.

## Installation

Your app imports only **`fsend.js`**. The other files are loaded automatically
by `fsend.js` and its worker, but they must be served together with the same
relative layout.

### Option A — release bundle (recommended)

New releases attach a ready-to-host archive `fsend-web_<version>.tar.gz` to
the GitHub release. Extract it and serve the `fsend-web/` directory:

```
fsend-web/
  fsend.js
  fsend-worker.js
  vendor/client-zip.min.js
  fsend.wasm
  wasm_exec.js
  README.md
  LICENSE
  vendor/README.md
```

The release asset is covered by `checksums.txt`, its Sigstore signature, and
the GitHub build attestation.

### Option B — build from source

From the repository root:

```sh
./scripts/build-web.sh
```

This builds `web/fsend.wasm` and copies the matching `wasm_exec.js`. Deploy
these files together from your site:

```
web/fsend.js
web/fsend-worker.js
web/vendor/client-zip.min.js
web/fsend.wasm
web/wasm_exec.js
```

The generated `fsend.wasm` and `wasm_exec.js` are git-ignored. The release
pipeline runs `scripts/build-web-release.sh` with the release version metadata
and attaches the resulting `fsend-web_<version>.tar.gz` archive to future
GitHub releases.

## Quick start

1. Copy/serve the files above (the release bundle is enough).
2. Put them on an HTTPS origin (or `http://localhost` during development).
3. Import `fsend.js` and create an `FSend` instance:

```html
<!doctype html>
<meta charset="utf-8">
<input id="files" type="file" multiple>
<button id="send">Send</button>
<pre id="code"></pre>
<script type="module">
  import { FSend } from "/fsend/fsend.js"; // path to where you served the bundle

  const fsend = new FSend({
    server: "https://fsend.example", // your fsend server; omit for default
    serverPassword: "optional",      // only for password-protected servers
  });

  document.querySelector("#send").onclick = async () => {
    const { code } = await fsend.send(document.querySelector("#files").files, {
      onCode: (code) => {
        document.querySelector("#code").textContent = code;
      },
      onProgress: (p) => console.log(p.overallTransferred, p.overallTotal),
    });
    console.log("sent", code);
  };
</script>
```

The import path is relative to your page. If the bundle is served at
`/assets/fsend/`, use `import { FSend } from "/assets/fsend/fsend.js"`; all
other files resolve relative to `fsend.js`, so they do not need separate
configuration. Only if you deliberately split the files across URLs, set
`baseURL`, `workerURL`, `wasmURL`, or `wasmExecURL` on `new FSend({...})`.

### Hosting requirements

Serve these MIME types:

| File | Content-Type |
|---|---|
| `fsend.js`, `fsend-worker.js`, `wasm_exec.js`, `vendor/client-zip.min.js` | `text/javascript; charset=utf-8` |
| `fsend.wasm` | `application/wasm` |

- Use HTTPS (or localhost): WebRTC, OPFS, Web Crypto and module workers
  require a secure context.
- Serve `fsend.wasm` with Brotli or gzip (`Content-Encoding`) and long-lived
  immutable/versioned caching. The raw module is ~20 MB (~3.5 MB Brotli, ~5 MB
  gzip). `new FSend()` loads it lazily on the first `send()` or `receive()`;
  the library respects normal HTTP caching.
- If you use a strict CSP, allow the worker and WASM (`worker-src 'self'`,
  `script-src 'self' 'wasm-unsafe-eval'`) and your signaling server/WebSocket
  origin in `connect-src`.
- No server-side endpoint needs to be added to your app. Point `server` at an
  `fsend server` instance: browser requests use CORS, and WebSocket relay
  upgrades authenticate with single-use tickets. The page may be hosted on a
  different origin from the fsend server.

## Usage

```js
import { FSend } from "./fsend.js"; // or wherever you serve the bundle

const fsend = new FSend({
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
  accept: (offer) => true, // may return a boolean or Promise<boolean>
  onProgress: (p) => {},
  onText: (text) => {},
});
// result = { files: [{ path, size }], text: string | null }
```

`send()` accepts a `File`, `FileList`, `File[]`, or a string (text). Folder
structure is read from each file's `webkitRelativePath` (or `name` at the top
level).

Pass an `AbortSignal` as `signal` to cancel a send or receive:

```js
const ac = new AbortController();
const sending = fsend.send(files, { onCode: showCode, signal: ac.signal });
ac.abort(); // rejects with AbortError
```

Cancelling an active receive also aborts the transfer and clears its staged
partials and resume key.

`accept` may be synchronous or asynchronous. It runs on the main thread with
the offer object; the engine waits for the Promise result.

### Retrying after reload

Retries are transparent to the host API:

- A network drop while the sender page stays open reconnects automatically.
- After a sender page reload, the browser has lost the `File` objects. The
  host just lets the user re-select the same files/folder (or reopen persistent
  File System Access handles) and calls `fsend.send()` normally. The library
  matches the interrupted send's persisted metadata (server, paths, sizes and
  modification times), automatically reuses its share code and PAKE-derived
  resume key, and the receiver reconnects to its existing partial.

```js
// After reload + user re-selects the same files:
await fsend.send(fileInput.files, {
  server: "https://fsend.example",
  onCode: (code) => {
    // same code as before the reload if the receiver reconnected;
    // a fresh code if the old receiver was gone
  },
  onProgress: (p) => {},
});
```

Interrupted sender state is kept in this browser for up to 24 hours and is
removed on completion or cancellation. If no receiver reconnects to the saved
resume key within 10 seconds, the library falls back to a fresh send/code
automatically.

### Automatic storage and delivery

`receive()` has no custom sink option. It chooses automatically:

1. **File System Access** when `showDirectoryPicker` is available and called
   during a user gesture; files are copied directly into the picked directory
   on the main thread.
2. **OPFS** resumable staging in the worker; completed files are downloaded
   automatically, with a zip download for folders/multiple files.
3. **IndexedDB** fallback when OPFS is unavailable/broken (for example some
   WebKit builds); it provides the same resumable partial storage.
4. **Memory** fallback when both OPFS and IndexedDB are unavailable.

For text transfers, only `result.text`/`onText` is used.

## Resume and retries

- **Receiver reconnect/reload:** partial files are stored durably (OPFS,
  falling back to IndexedDB) keyed by server and original code. After a
  connection drop or receiver page reload, `receive(code)` reuses the verified
  partial prefix and the PAKE-derived resume key; only the missing tail is
  transferred. The original receiver's resume key is persisted through the
  main thread's localStorage.
- **Sender reconnect:** after a drop, the sender re-pairs on the PAKE-derived
  resume rendezvous and re-offers the files automatically while the page stays
  alive.
- **Sender page reload:** interrupted file sends persist their share code,
  resume key and source metadata. Once the host re-supplies the same files
  through a normal `send()` call, the library reuses that state automatically.
  Plain browser `<input type="file">` objects cannot be reopened automatically
  after a reload, so the host must re-select files or reopen persistent File
  System Access handles. If the saved receiver does not reconnect within 10
  seconds, the send falls back to a fresh code. The CLI sender resumes across
  process restarts from its original files.
- Progress/text/files streams that cannot be resumed are restarted or fail as
  appropriate; file/folder transfers use the resumable path.

## Transport and security

- Browser connections try a direct WebRTC DataChannel (ICE with the server's
  existing STUN endpoint) first. If ICE cannot establish, they fall back to the
  server's existing WebSocket relay automatically.
- The deterministic handshake has the **receiver offer** and the **sender
  answer**, so no glare negotiation is needed.
- QUIC still runs end-to-end inside the WebRTC DataChannel: fsend's existing
  CPaceOQUAKE PAKE, post-quantum TLS, transfer verification and encryption are
  unchanged. WebRTC DTLS is only an additional link layer; the server never
  sees plaintext.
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
text/single-file/folder (byte-for-byte downloads/zip), async offer acceptance,
concurrent sends in one worker, browser→browser, declined offers, direct-path
assertion (no relay allocation), relay fallback when WebRTC is unavailable,
OPFS/IndexedDB receiver page-reload resume with partial byte verification,
browser sender reload resume after re-supplying the file, memory sink fallback,
File System Access delivery, cancellation of waiting sends and active receives
with cleanup, and the worker-isolated engine.

## Headless Go API

Native Go, mobile and desktop clients can embed the same engine without the
CLI or JS bridge:

```go
res, err := fsend.Send(ctx, fsend.SendOptions{
    Paths:          []string{"/path/to/file-or-folder"},
    Server:         "https://fsend.example",
    ServerPassword: "optional",
    Password:       "optional-transfer-password",
    LocalOnly:      false, // true: LAN mDNS only, no server
    OnCode:         func(code string) {},
    OnPeer:         func(peer, route string, accepted bool) {},
    OnProgress:     func(p fsend.Progress) {},
})

recv, err := fsend.Receive(ctx, fsend.ReceiveOptions{
    Code:           code,
    TargetDir:      "/path/to/downloads", // or Sink: io.Writer
    PromptPassword: func(attempt int) (string, error) { return "", nil },
    Overwrite:      false,
    Accept:         func(offer fsend.Offer) bool { return true },
    OnProgress:     func(p fsend.Progress) {},
})
```

- `Send` accepts `Paths` or a raw `Stream`.
- `Receive` writes into `TargetDir` or streams to `Sink io.Writer`.
- `ValidateCode` / `GenerateCode` are available for UIs.
- `Offer` includes peer, display name, route, password presence, files,
  statuses and total bytes; results include peer, route, file/byte/verified
  counts.
- `LocalOnly` uses LAN mDNS + QUIC and never contacts a server.
- Browser/advanced embedders use the lower-level `FileSource`, `FileSink` and
  `ResumableSink` hooks; the JS library uses these behind `new FSend()`.

## Current limitations

- A browser sender page reload cannot reopen the old `File` object by itself;
  the host re-supplies the sources through a normal `send()` call (see above).
  A send interrupted before the first PAKE pairing has no persisted sender
  resume key and starts with a fresh code.
- Direct fallback to the relay still works when ICE fails, including networks
  that block UDP.
- A browser still needs a reachable signaling server; it cannot perform LAN
  discovery or raw UDP sockets without WebRTC/ICE.
- Browser file/folder persistence is subject to the browser's storage quota
  and user permissions. Headless WebKit currently lacks OPFS, which is why the
  library has the IndexedDB fallback.
- Raw WASM size is ~20 MB (compressed ~3.5–5 MB); hosts should serve Brotli or
  gzip with long-lived caching and may preload on user intent.

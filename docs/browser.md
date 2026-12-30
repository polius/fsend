# Browser library

`fsend` can be used as an ES-module browser library. The existing Go
protocol, crypto, transfer and resume engine runs in a Web Worker as
WebAssembly, so hashing and transfer work stays off the page's main thread.
The host page only provides UI, while the library handles pairing, WebRTC
direct/relay transport, verification, resume and automatic storage.

## Setup

Your app imports only `fsend.js`. Serve the other files next to it in the
same layout:

```text
fsend.js
fsend-worker.js
fsend.wasm
wasm_exec.js
vendor/client-zip.min.js
```

**Option A — release bundle:** new releases attach `fsend-web_<version>.tar.gz`.
Extract it and serve the `fsend-web/` directory.

**Option B — build from source:**

```sh
./scripts/build-web.sh
```

This generates `web/fsend.wasm` and `web/wasm_exec.js` (git-ignored). Deploy
them with the committed JS files and `web/vendor/client-zip.min.js`.

### Hosting

- Serve `.js` as `text/javascript; charset=utf-8` and `.wasm` as
  `application/wasm`.
- Use HTTPS or `http://localhost` (WebRTC, OPFS, Web Crypto and module workers
  require a secure context).
- Serve `fsend.wasm` with Brotli or gzip and long-lived immutable caching
  (~20 MB raw, ~3.5 MB Brotli, ~5 MB gzip). It loads lazily on first use.
- For strict CSP, allow `worker-src 'self'`, `script-src 'self'
  'wasm-unsafe-eval'`, and your fsend server/WebSocket origin in `connect-src`.
- Point `server` at an `fsend server` instance, or omit it for the default
  public server. Cross-origin pages are supported via CORS.

## Complete example

This single page sends files or text and receives either. Save it next to the
served bundle and open it over HTTPS or `http://localhost`.

```html
<!doctype html>
<meta charset="utf-8">
<title>fsend browser example</title>

<input id="files" type="file" multiple>
<button id="send-files">Send files</button>

<textarea id="text" placeholder="Text to send"></textarea>
<button id="send-text">Send text</button>

<hr>

<input id="code" placeholder="Paste share code">
<button id="receive">Receive</button>

<pre id="status"></pre>

<script type="module">
  import { FSend } from "/fsend/fsend.js"; // path where you served fsend.js

  const fsend = new FSend({
    server: "https://fsend.example", // optional; omit for the default server
    serverPassword: "",              // optional; only for protected servers
  });

  const status = document.querySelector("#status");
  const codeInput = document.querySelector("#code");
  const log = (message) => (status.textContent += message + "\n");
  const onCode = (code) => {
    codeInput.value = code;
    log("Share code: " + code);
  };
  const onProgress = (p) => log(`Progress: ${p.overallTransferred}/${p.overallTotal}`);

  document.querySelector("#send-files").onclick = async () => {
    try {
      await fsend.send(document.querySelector("#files").files, { onCode, onProgress });
      log("Files sent.");
    } catch (err) {
      log("Send failed: " + err.message);
    }
  };

  document.querySelector("#send-text").onclick = async () => {
    try {
      await fsend.send(document.querySelector("#text").value, { onCode, onProgress });
      log("Text sent.");
    } catch (err) {
      log("Send failed: " + err.message);
    }
  };

  document.querySelector("#receive").onclick = async () => {
    try {
      const result = await fsend.receive(codeInput.value, {
        accept: () => true, // optional consent hook
        onProgress,
        onText: (text) => log("Received text:\n" + text),
      });
      if (result.files.length) {
        log("Received files: " + result.files.map((file) => file.path).join(", "));
      }
    } catch (err) {
      log("Receive failed: " + err.message);
    }
  };
</script>
```

Received files are saved automatically: a single file downloads directly,
multiple files/folders download as a zip, or the browser writes into a
directory picked with File System Access when available. Received text is
passed to `onText` and returned as `result.text`.

To send a folder, add `webkitdirectory` to the file input. Folder paths are
read from `webkitRelativePath`. To cancel, pass `signal: abortController.signal`
to `send()` or `receive()`; the promise rejects with `AbortError` and cleans up
active state.

### Reload and resume

The library retries in-session drops automatically. After a receiver page
reload, call `receive(code)` again to reuse partial bytes. After a sender page
reload, re-select the same files and call `send()` again: it reuses the share
code and resume state, or falls back to a fresh code after 10 seconds. A plain
file input cannot reopen files by itself, so the host must re-select them.

## Headless Go API

Native Go, mobile and desktop clients can use the same engine without the JS
bridge (`pkg/fsend`):

```go
res, err := fsend.Send(ctx, fsend.SendOptions{
    Paths: []string{"/path/to/file-or-folder"}, // or Stream: r
    Server: "https://fsend.example",
    OnCode: func(code string) {},
})

recv, err := fsend.Receive(ctx, fsend.ReceiveOptions{
    Code: code,
    TargetDir: "/path/to/downloads", // or Sink: io.Writer
    Accept: func(offer fsend.Offer) bool { return true },
})
```

`LocalOnly`, `PromptPassword`, `Overwrite`, `OnProgress` and result metadata
are also available.

## Verification

```sh
go test ./...
./scripts/build-web.sh
go build -o fsend ./cmd/fsend
(cd test/browser && npm ci && npx playwright install chromium firefox webkit)
FSEND_BIN="$PWD/fsend" node test/browser/e2e.mjs
```

The e2e suite runs in Chromium, Firefox and WebKit, covering browser↔CLI and
browser↔browser transfers, direct/relay paths, storage backends, reload resume
and cancellation.

## Limitations

- Sender reload requires the host to re-select/reopen source files.
- A reachable signaling server is required; browsers cannot use raw LAN mDNS.
- Storage follows browser quota/permissions; WebKit may use IndexedDB instead
  of OPFS.

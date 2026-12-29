// fsend browser library: the Go/WASM fsend engine behind a small API.
//
//   import { createFSend } from "./fsend.js";
//   const fsend = await createFSend();
//   const { code } = await fsend.send(file, { onCode });
//   const result = await fsend.receive(code);

import { createAutoSink } from "./auto-sink.js";

function loadScript(src) {
  return new Promise((resolve, reject) => {
    const el = document.createElement("script");
    el.src = src;
    el.onload = () => resolve();
    el.onerror = () => reject(new Error(`failed to load ${src}`));
    document.head.appendChild(el);
  });
}

function abortError() {
  if (typeof DOMException === "function") return new DOMException("cancelled", "AbortError");
  const err = new Error("cancelled");
  err.name = "AbortError";
  return err;
}

function startJob(exportName, payload, opts) {
  return new Promise((resolve, reject) => {
    let settled = false;
    let id = "";
    let onAbort = null;
    const finish = (ok, value) => {
      if (settled) return;
      settled = true;
      if (onAbort && opts.signal) opts.signal.removeEventListener("abort", onAbort);
      if (ok) resolve(value);
      else reject(value);
    };
    payload.onDone = (out) => {
      if (out && out.ok) {
        finish(true, out);
        return;
      }
      const message = out && out.error ? String(out.error) : "fsend failed";
      const err = new Error(message);
      if (message.includes("context canceled")) err.name = "AbortError";
      finish(false, err);
    };
    if (opts.signal) {
      if (opts.signal.aborted) {
        finish(false, abortError());
        return;
      }
      onAbort = () => {
        if (id) globalThis.__fsendCancel(id);
      };
      opts.signal.addEventListener("abort", onAbort, { once: true });
    }
    id = globalThis[exportName](payload);
  });
}

function normalizeSources(input) {
  const list = input instanceof File ? [input] : Array.from(input || []);
  if (!list.length) throw new Error("fsend.send: no files to send");
  return list.map((file) => {
    if (!(file instanceof Blob)) throw new Error("fsend.send: expected File/Blob");
    const path = (file.webkitRelativePath || file.name || "file").replaceAll("\\", "/");
    return {
      path,
      size: file.size,
      lastModified: file.lastModified || Date.now(),
      file,
    };
  });
}

export async function createFSend(options = {}) {
  const base = options.baseURL ? new URL(options.baseURL, globalThis.location?.href) : new URL(".", import.meta.url);
  const wasmExecURL = options.wasmExecURL ?? new URL("wasm_exec.js", base);
  const wasmURL = options.wasmURL ?? new URL("fsend.wasm", base);

  if (!globalThis.Go) await loadScript(wasmExecURL.href);
  const go = new globalThis.Go();
  const response = await fetch(wasmURL, { cache: "no-store" });
  if (!response.ok) throw new Error(`loading ${wasmURL}: HTTP ${response.status}`);
  const { instance } = await WebAssembly.instantiateStreaming(response, go.importObject);

  let resolveReady, rejectReady;
  const ready = new Promise((resolve, reject) => {
    resolveReady = resolve;
    rejectReady = reject;
  });
  globalThis.__fsendReady = () => resolveReady();
  go.run(instance).catch((err) => rejectReady(err));
  await ready;
  delete globalThis.__fsendReady;

  const defaults = {
    server: options.server ?? "",
    serverPassword: options.serverPassword ?? "",
    deviceName: options.deviceName ?? "browser",
  };

  return {
    async send(input, opts = {}) {
      let payload;
      try {
        if (typeof input === "string") {
          payload = { text: input, files: [] };
        } else {
          payload = { text: null, files: normalizeSources(input) };
        }
      } catch (err) {
        throw err;
      }
      const out = await startJob(
        "__fsendStartSend",
        {
          text: payload.text,
          files: payload.files,
          server: opts.server ?? defaults.server,
          serverPassword: opts.serverPassword ?? defaults.serverPassword,
          password: opts.password ?? "",
          deviceName: opts.deviceName ?? defaults.deviceName,
          onCode: opts.onCode ? (code) => opts.onCode(code) : undefined,
          onProgress: opts.onProgress ? (p) => opts.onProgress(p) : undefined,
        },
        opts,
      );
      return { code: out.code };
    },

    async receive(code, opts = {}) {
      if (typeof code !== "string" || !code.trim()) throw new Error("fsend.receive: code is required");
      const sink = createAutoSink();
      const out = await startJob(
        "__fsendStartReceive",
        {
          code: code.trim().toLowerCase(),
          server: opts.server ?? defaults.server,
          serverPassword: opts.serverPassword ?? defaults.serverPassword,
          password: opts.password ?? "",
          deviceName: opts.deviceName ?? defaults.deviceName,
          accept: opts.accept ? (offer) => !!opts.accept(offer) : undefined,
          onProgress: opts.onProgress ? (p) => opts.onProgress(p) : undefined,
          sink: sink.toGo(),
        },
        opts,
      );
      const result = {
        files: out.files || [],
        text: out.text || null,
      };
      if (result.text && opts.onText) opts.onText(result.text);
      return result;
    },
  };
}

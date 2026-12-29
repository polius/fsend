// Small ES-module wrapper around fsend.wasm. Other pages can import
// createFSend() and call send/receive without knowing about the Go runtime.
//
//   import { createFSend } from "./fsend.js";
//   const fsend = await createFSend();
//   const task = fsend.send({ data, name, onCode, onProgress });
//   const result = await task.result;

function loadScript(src) {
  return new Promise((resolve, reject) => {
    const el = document.createElement("script");
    el.src = src;
    el.onload = () => resolve();
    el.onerror = () => reject(new Error(`failed to load ${src}`));
    document.head.appendChild(el);
  });
}

export async function createFSend(options = {}) {
  const base = options.baseURL ? new URL(options.baseURL, globalThis.location?.href) : new URL(".", import.meta.url);
  const wasmExecURL = options.wasmExecURL ?? new URL("wasm_exec.js", base);
  const wasmURL = options.wasmURL ?? new URL("fsend.wasm", base);

  if (!globalThis.Go) {
    await loadScript(wasmExecURL.href);
  }
  const go = new globalThis.Go();
  const response = await fetch(wasmURL, { cache: "no-store" });
  if (!response.ok) {
    throw new Error(`loading ${wasmURL}: HTTP ${response.status}`);
  }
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
    server: options.server ?? globalThis.location?.origin ?? "",
    serverPassword: options.serverPassword ?? "",
    deviceName: options.deviceName ?? "web browser",
  };

  function start(exportName, opts, mapResult) {
    let resolve, reject;
    const result = new Promise((res, rej) => {
      resolve = res;
      reject = rej;
    });
    let finished = false;
    const id = globalThis[exportName]({
      data: opts.data,
      code: opts.code ?? "",
      name: opts.name ?? "",
      isText: !!opts.isText,
      server: opts.server ?? defaults.server,
      serverPassword: opts.serverPassword ?? defaults.serverPassword,
      password: opts.password ?? "",
      deviceName: opts.deviceName ?? defaults.deviceName,
      onCode: opts.onCode ? (c) => opts.onCode(c) : undefined,
      onPeer: opts.onPeer ? (n) => opts.onPeer(n) : undefined,
      onProgress: opts.onProgress ? (n) => opts.onProgress(n) : undefined,
      accept: opts.accept ? (offer) => !!opts.accept(offer) : undefined,
      onDone: (out) => {
        finished = true;
        if (out && out.ok) {
          resolve(mapResult ? mapResult(out) : out);
        } else {
          const err = new Error(out?.error || "transfer failed");
          if (String(out?.error || "").includes("context canceled")) err.name = "AbortError";
          reject(err);
        }
      },
    });
    return {
      id,
      result,
      cancel() {
        if (!finished && id) globalThis.__fsendCancel(id);
      },
    };
  }

  return {
    send(opts) {
      return start("__fsendStartSend", opts, (out) => ({ code: out.code, peer: out.peer ?? "" }));
    },
    receive(opts) {
      return start("__fsendStartReceive", opts, (out) => ({
        data: out.data,
        name: out.name,
        isText: !!out.isText,
        size: out.size,
        fileCount: out.fileCount,
      }));
    },
  };
}

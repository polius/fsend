// Automatic browser destination: File System Access when a user gesture can
// open a directory picker, otherwise OPFS staging, otherwise memory.
// Completed files are delivered automatically (single download, or a zip
// for folders/multiple files) through the browser download mechanism.

import { downloadZip } from "./vendor/client-zip.min.js";

const WORKER_URL = new URL("./opfs-writer-worker.js", import.meta.url);
const KEEP_DELIVERED_MS = 10 * 60 * 1000;

function token() {
  return Math.random().toString(36).slice(2, 10);
}

function splitPath(p) {
  return String(p).replaceAll("\\", "/").split("/").filter((s) => s && s !== "." && s !== "..");
}

function baseName(p) {
  const parts = splitPath(p);
  return parts[parts.length - 1] || "fsend-received";
}

function triggerDownload(blob, name, mime) {
  const typed = mime && blob.type !== mime ? blob.slice(0, blob.size, mime) : blob;
  const url = URL.createObjectURL(typed);
  const a = document.createElement("a");
  a.href = url;
  a.download = name;
  document.body.appendChild(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 60_000);
}

function memoryBackend() {
  const files = new Map();
  return {
    kind: "memory",
    async openDir() {},
    async openFile(path) {
      const entry = { parts: [] };
      files.set(path, entry);
      return {
        async write(chunk) {
          entry.parts.push(chunk.slice());
        },
        async close() {
          entry.blob = new Blob(entry.parts);
          entry.parts = [];
        },
        async abort() {
          files.delete(path);
        },
      };
    },
    async finish() {
      const list = [...files.entries()].map(([path, e]) => ({
        path,
        blob: e.blob ?? new Blob(e.parts),
      }));
      if (!list.length) return;
      if (list.length === 1) {
        const { path, blob } = list[0];
        triggerDownload(blob, baseName(path));
        return;
      }
      const entries = list.map(({ path, blob }) => ({
        name: path,
        input: blob,
        lastModified: new Date(),
        size: blob.size,
      }));
      const zip = await downloadZip(entries).blob();
      triggerDownload(zip, "fsend-download.zip", "application/zip");
    },
    async abort() {
      files.clear();
    },
  };
}

function fsBackend(rootHandle) {
  async function ensureDir(path) {
    let dir = rootHandle;
    for (const segment of splitPath(path)) {
      dir = await dir.getDirectoryHandle(segment, { create: true });
    }
    return dir;
  }
  return {
    kind: "fs-access",
    async openDir(path) {
      await ensureDir(path);
    },
    async openFile(path) {
      const parts = splitPath(path);
      const name = parts.pop() || "fsend-received";
      let dir = rootHandle;
      for (const segment of parts) {
        dir = await dir.getDirectoryHandle(segment, { create: true });
      }
      const handle = await dir.getFileHandle(name, { create: true });
      const writable = await handle.createWritable();
      return {
        async write(chunk) {
          await writable.write(chunk);
        },
        async close() {
          await writable.close();
        },
        async abort() {
          try {
            await writable.abort();
          } catch {}
        },
      };
    },
    async finish() {},
    async abort() {},
  };
}

function openSyncWriter(name) {
  if (typeof Worker !== "function") return Promise.reject(new Error("Web Workers are not available."));
  const worker = new Worker(WORKER_URL, { type: "module" });
  let seq = 0;
  let stopped = false;
  const pending = new Map();
  const stop = (reason = "OPFS writer stopped.") => {
    if (stopped) return;
    stopped = true;
    for (const p of pending.values()) p.reject(new Error(reason));
    pending.clear();
    try {
      worker.terminate();
    } catch {}
  };
  worker.onmessage = (ev) => {
    const { id, ok, error } = ev.data || {};
    const p = pending.get(id);
    if (!p) return;
    pending.delete(id);
    if (ok) p.resolve();
    else p.reject(new Error(error || "OPFS write failed."));
  };
  worker.onerror = () => stop("OPFS writer failed to start.");
  const call = (msg) =>
    new Promise((resolve, reject) => {
      if (stopped) return reject(new Error("OPFS writer stopped."));
      const id = ++seq;
      pending.set(id, { resolve, reject });
      worker.postMessage({ ...msg, id });
    });
  let at = 0;
  return call({ op: "open", name }).then(
    () => ({
      async write(chunk) {
        await call({ op: "write", bytes: chunk, at });
        at += chunk.byteLength;
      },
      async close() {
        try {
          await call({ op: "close" });
        } finally {
          stop();
        }
      },
      async abort() {
        try {
          await call({ op: "abort" });
        } catch {}
        stop();
      },
    }),
    (err) => {
      stop();
      throw err;
    },
  );
}

async function makeOpfsWriter(handle, name) {
  if (typeof handle.createWritable === "function") {
    try {
      const writable = await handle.createWritable();
      return {
        write: (chunk) => writable.write(chunk),
        close: () => writable.close(),
        abort: async () => {
          try {
            await writable.abort();
          } catch {}
        },
      };
    } catch {}
  }
  return openSyncWriter(name);
}

async function opfsBackend() {
  const root = await navigator.storage.getDirectory();
  const prefix = `fsend-${Date.now().toString(36)}-${token()}-`;
  let seq = 0;
  const files = new Map(); // path -> { name, handle }
  const scheduleRemove = (name) => {
    setTimeout(() => root.removeEntry(name).catch(() => {}), KEEP_DELIVERED_MS);
  };
  return {
    kind: "opfs",
    async openDir() {},
    async openFile(path) {
      const name = `${prefix}${seq++}.part`;
      const handle = await root.getFileHandle(name, { create: true });
      const writer = await makeOpfsWriter(handle, name);
      files.set(path, { name, handle });
      return {
        async write(chunk) {
          await writer.write(chunk);
        },
        async close() {
          await writer.close();
        },
        async abort() {
          try {
            await writer.abort();
          } catch {}
          files.delete(path);
          await root.removeEntry(name).catch(() => {});
        },
      };
    },
    async finish() {
      if (!files.size) return;
      if (files.size === 1) {
        const [path, { name, handle }] = [...files.entries()][0];
        const file = await handle.getFile();
        triggerDownload(file, baseName(path));
        scheduleRemove(name);
        return;
      }
      const entries = [];
      for (const [path, { name, handle }] of files) {
        const file = await handle.getFile();
        entries.push({
          name: path,
          input: file.stream(),
          lastModified: new Date(file.lastModified || Date.now()),
          size: file.size,
        });
      }
      const zipName = `${prefix}bundle.zip`;
      const zipHandle = await root.getFileHandle(zipName, { create: true });
      const zipWriter = await makeOpfsWriter(zipHandle, zipName);
      const reader = downloadZip(entries).body.getReader();
      try {
        for (;;) {
          const { value, done } = await reader.read();
          if (done) break;
          await zipWriter.write(value);
        }
        await zipWriter.close();
      } catch (err) {
        await zipWriter.abort().catch(() => {});
        await root.removeEntry(zipName).catch(() => {});
        throw err;
      }
      const zipFile = await zipHandle.getFile();
      triggerDownload(zipFile, "fsend-download.zip", "application/zip");
      scheduleRemove(zipName);
      for (const { name } of files.values()) scheduleRemove(name);
    },
    async abort() {
      for (const { name } of files.values()) {
        await root.removeEntry(name).catch(() => {});
      }
      files.clear();
    },
  };
}

class AutoSink {
  constructor() {
    this.fsPicker = null;
    this.backendPromise = null;
    this.aborted = false;
    // Must run synchronously inside receive()'s user gesture.
    if (
      typeof window !== "undefined" &&
      typeof window.showDirectoryPicker === "function" &&
      typeof navigator !== "undefined" &&
      navigator.userActivation?.isActive
    ) {
      try {
        this.fsPicker = window.showDirectoryPicker({ id: "fsend", mode: "readwrite" });
      } catch {
        this.fsPicker = null;
      }
    }
  }

  async ensureBackend() {
    if (!this.backendPromise) {
      this.backendPromise = (async () => {
        if (this.fsPicker) {
          try {
            const handle = await this.fsPicker;
            if (handle) return fsBackend(handle);
          } catch {}
        }
        if (
          typeof navigator !== "undefined" &&
          navigator.storage &&
          typeof navigator.storage.getDirectory === "function"
        ) {
          try {
            return await opfsBackend();
          } catch {}
        }
        return memoryBackend();
      })();
    }
    return this.backendPromise;
  }

  async openDir(path) {
    if (this.aborted) throw new Error("receive cancelled");
    const b = await this.ensureBackend();
    await b.openDir(path);
  }

  async openFile(path, size, modTime) {
    if (this.aborted) throw new Error("receive cancelled");
    const b = await this.ensureBackend();
    return b.openFile(path, size, modTime);
  }

  async finish() {
    if (this.aborted || !this.backendPromise) return;
    const b = await this.backendPromise;
    await b.finish();
  }

  async abort(reason) {
    if (this.aborted) return;
    this.aborted = true;
    if (!this.backendPromise) return;
    try {
      const b = await this.backendPromise;
      await b.abort(reason);
    } catch {}
  }

  toGo() {
    return {
      openDir: (path) => this.openDir(path),
      openFile: (path, size, modTime) => this.openFile(path, size, modTime),
      finish: () => this.finish(),
      abort: (reason) => this.abort(reason),
    };
  }
}

export function createAutoSink() {
  return new AutoSink();
}

// Worker-side resumable destination storage: OPFS first, IndexedDB fallback
// (notably where OPFS is unavailable), then memory. Completed files are
// handed back to the main thread for user-visible delivery.

const KEEP_DELIVERED_MS = 10 * 60 * 1000;
const SYNC_FLUSH_BYTES = 512 * 1024;

function splitPath(p) {
  return String(p).replaceAll("\\", "/").split("/").filter((s) => s && s !== "." && s !== "..");
}

function baseName(p) {
  const parts = splitPath(p);
  return parts[parts.length - 1] || "fsend-received";
}

async function sha256Hex(text) {
  if (typeof crypto !== "undefined" && crypto.subtle) {
    const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(text));
    return Array.from(new Uint8Array(digest))
      .map((b) => b.toString(16).padStart(2, "0"))
      .join("");
  }
  let h1 = 0x811c9dc5;
  let h2 = 0x01000193;
  for (let i = 0; i < text.length; i++) {
    h1 = Math.imul(h1 ^ text.charCodeAt(i), 0x01000193) >>> 0;
    h2 = Math.imul(h2 ^ text.charCodeAt(i + 7), 0x01000193) >>> 0;
  }
  return h1.toString(16).padStart(8, "0") + h2.toString(16).padStart(8, "0");
}

async function metaName(path, size, modTime) {
  return (await sha256Hex(`${path}\0${size}\0${modTime}`)) + ".part";
}

function doneName(name) {
  return `${name}.done`;
}

// ---- OPFS backend -----------------------------------------------------------

async function openHandleWriter(handle, offset, keepExisting) {
  try {
    const access = await handle.createSyncAccessHandle();
    access.truncate(offset);
    access.flush();
    let at = offset;
    let unflushed = 0;
    return {
      async write(chunk) {
        const buf = chunk instanceof Uint8Array ? chunk : new Uint8Array(chunk);
        const n = access.write(buf, { at });
        if (typeof n === "number" && n !== buf.byteLength) {
          throw new Error(`short OPFS write: ${n} of ${buf.byteLength}`);
        }
        at += buf.byteLength;
        unflushed += buf.byteLength;
        if (unflushed >= SYNC_FLUSH_BYTES) {
          access.flush();
          unflushed = 0;
        }
      },
      async truncate(n) {
        access.truncate(n);
        access.flush();
        at = Math.min(at, n);
        unflushed = 0;
      },
      async close() {
        try {
          access.flush();
        } finally {
          access.close();
        }
      },
      async abort() {
        try {
          access.flush();
        } catch {}
        try {
          access.close();
        } catch {}
      },
    };
  } catch (syncErr) {
    if (typeof handle.createWritable !== "function") throw syncErr;
    let writable;
    try {
      writable = keepExisting
        ? await handle.createWritable({ keepExistingData: true })
        : await handle.createWritable();
      await writable.truncate(offset);
    } catch {
      throw syncErr;
    }
    let at = offset;
    return {
      async write(chunk) {
        await writable.write({ type: "write", position: at, data: chunk });
        at += chunk.byteLength;
      },
      async truncate(n) {
        await writable.truncate(n);
        at = Math.min(at, n);
      },
      close: () => writable.close(),
      abort: async () => {
        try {
          await writable.abort();
        } catch {}
      },
    };
  }
}

async function writeSmallFile(dir, dirName, name, text) {
  const handle = await dir.getFileHandle(name, { create: true });
  const writer = await openHandleWriter(handle, 0, false);
  try {
    await writer.write(new TextEncoder().encode(text));
    await writer.close();
  } catch (err) {
    await writer.abort().catch(() => {});
    throw err;
  }
}

async function createOpfsBackend(key) {
  const root = await navigator.storage.getDirectory();
  const dirName = `fsend-${(await sha256Hex(key)).slice(0, 24)}`;
  const dir = await root.getDirectoryHandle(dirName, { create: true });
  const complete = new Map();
  const dirs = new Set();

  return {
    kind: "opfs",
    async openDir(path) {
      dirs.add(path);
      await writeSmallFile(dir, dirName, `dir-${await sha256Hex(path)}.dir`, JSON.stringify({ path }));
    },
    async listDirs() {
      const out = new Set(dirs);
      if (typeof dir.entries === "function") {
        try {
          for await (const [name, handle] of dir.entries()) {
            if (!name.endsWith(".dir") || handle.kind !== "file") continue;
            try {
              const rec = JSON.parse(await (await handle.getFile()).text());
              if (rec && typeof rec.path === "string") out.add(rec.path);
            } catch {}
          }
        } catch {}
      }
      return out;
    },
    async openPartial(path, size, modTime) {
      const name = await metaName(path, size, modTime);
      try {
        const handle = await dir.getFileHandle(name);
        const file = await handle.getFile();
        return {
          size: file.size,
          async read(offset, length) {
            return new Uint8Array(await file.slice(offset, offset + length).arrayBuffer());
          },
          async close() {},
        };
      } catch {
        return null;
      }
    },
    async openPartialWriter(path, size, modTime, offset, resume) {
      const name = await metaName(path, size, modTime);
      const handle = await dir.getFileHandle(name, { create: true });
      const writer = await openHandleWriter(handle, resume ? offset : 0, resume);
      return {
        write: (chunk) => writer.write(chunk),
        truncate: (n) => writer.truncate(n),
        close: () => writer.close(),
        abort: () => writer.abort(),
      };
    },
    async commitPartial(path, size, modTime) {
      const name = await metaName(path, size, modTime);
      await writeSmallFile(dir, dirName, doneName(name), JSON.stringify({ path, size, modTime }));
      complete.set(path, { size, modTime });
    },
    async discardPartial(path, size, modTime) {
      const name = await metaName(path, size, modTime);
      await dir.removeEntry(name).catch(() => {});
      await dir.removeEntry(doneName(name)).catch(() => {});
      complete.delete(path);
    },
    async isComplete(path, size, modTime) {
      const name = await metaName(path, size, modTime);
      try {
        await dir.getFileHandle(doneName(name));
        const file = await (await dir.getFileHandle(name)).getFile();
        return file.size === size;
      } catch {
        return false;
      }
    },
    async listComplete() {
      const out = new Map();
      if (typeof dir.entries === "function") {
        try {
          for await (const [name, handle] of dir.entries()) {
            if (!name.endsWith(".done") || handle.kind !== "file") continue;
            try {
              const rec = JSON.parse(await (await handle.getFile()).text());
              if (!rec || typeof rec.path !== "string") continue;
              const part = await (await dir.getFileHandle(name.slice(0, -".done".length))).getFile();
              if (part.size !== rec.size) continue;
              out.set(rec.path, { size: rec.size, modTime: rec.modTime });
            } catch {}
          }
        } catch {}
      }
      for (const [path, meta] of complete) {
        if (!out.has(path)) out.set(path, meta);
      }
      return out;
    },
    async getBlob(path, size, modTime) {
      const name = await metaName(path, size, modTime);
      return (await dir.getFileHandle(name)).getFile();
    },
    async removeAll() {
      try {
        await root.removeEntry(dirName, { recursive: true });
      } catch {}
    },
  };
}

// ---- IndexedDB backend ------------------------------------------------------

async function createIdbBackend(key) {
  const db = await new Promise((resolve, reject) => {
    const req = indexedDB.open("fsend-browser-v1", 1);
    req.onupgradeneeded = () => {
      if (!req.result.objectStoreNames.contains("entries")) {
        req.result.createObjectStore("entries");
      }
    };
    req.onsuccess = () => resolve(req.result);
    req.onerror = () => reject(req.error || new Error("IndexedDB open failed"));
    req.onblocked = () => reject(new Error("IndexedDB blocked"));
  });
  const storeName = "entries";
  const ns = await sha256Hex(key);
  const pPrefix = `p|${ns}|`;
  const dPrefix = `d|${ns}|`;
  const rPrefix = `r|${ns}|`;
  const pKey = (name) => pPrefix + name;
  const dKey = (name) => dPrefix + name;
  const rKey = (id) => rPrefix + id;
  const chunkPrefix = (name) => pKey(name) + "|";
  const complete = new Map();

  const reqP = (req) =>
    new Promise((resolve, reject) => {
      req.onsuccess = () => resolve(req.result);
      req.onerror = () => reject(req.error || new Error("IndexedDB request failed"));
    });
  const txP = (tx) =>
    new Promise((resolve, reject) => {
      tx.oncomplete = () => resolve();
      tx.onerror = () => reject(tx.error || new Error("IndexedDB transaction failed"));
      tx.onabort = () => reject(tx.error || new Error("IndexedDB transaction aborted"));
    });
  const getRec = async (k) => {
    const tx = db.transaction(storeName, "readonly");
    return reqP(tx.objectStore(storeName).get(k));
  };
  const putRec = async (k, v) => {
    const tx = db.transaction(storeName, "readwrite");
    tx.objectStore(storeName).put(v, k);
    await txP(tx);
  };
  const delRec = async (k) => {
    const tx = db.transaction(storeName, "readwrite");
    tx.objectStore(storeName).delete(k);
    await txP(tx);
  };
  const listEntries = (prefix) =>
    new Promise((resolve, reject) => {
      const tx = db.transaction(storeName, "readonly");
      const range = IDBKeyRange.bound(prefix, prefix + "\uffff");
      const req = tx.objectStore(storeName).openCursor(range);
      const out = [];
      req.onsuccess = () => {
        const cursor = req.result;
        if (!cursor) {
          resolve(out);
          return;
        }
        out.push([String(cursor.key), cursor.value]);
        cursor.continue();
      };
      req.onerror = () => reject(req.error || new Error("IndexedDB cursor failed"));
    });
  const deletePrefix = (prefix) =>
    new Promise((resolve, reject) => {
      const tx = db.transaction(storeName, "readwrite");
      const range = IDBKeyRange.bound(prefix, prefix + "\uffff");
      const req = tx.objectStore(storeName).openCursor(range);
      req.onsuccess = () => {
        const cursor = req.result;
        if (!cursor) return;
        cursor.delete();
        cursor.continue();
      };
      tx.oncomplete = () => resolve();
      tx.onerror = () => reject(tx.error || new Error("IndexedDB delete failed"));
      tx.onabort = () => reject(tx.error || new Error("IndexedDB delete aborted"));
    });

  const chunkOffsets = (name, entries) => {
    const prefix = chunkPrefix(name);
    return entries.map(([key, value]) => ({
      offset: Number(key.slice(prefix.length)),
      bytes: value instanceof ArrayBuffer ? value : new Uint8Array(value).buffer,
    }));
  };
  const partialSize = async (name) => {
    const chunks = chunkOffsets(name, await listEntries(chunkPrefix(name)));
    let end = 0;
    for (const chunk of chunks) end = Math.max(end, chunk.offset + chunk.bytes.byteLength);
    return end;
  };
  const truncateChunks = async (name, n) => {
    const prefix = chunkPrefix(name);
    const chunks = chunkOffsets(name, await listEntries(prefix));
    if (!chunks.length) return;
    const tx = db.transaction(storeName, "readwrite");
    const store = tx.objectStore(storeName);
    for (const chunk of chunks) {
      const key = prefix + String(chunk.offset).padStart(16, "0");
      if (chunk.offset >= n) {
        store.delete(key);
      } else if (chunk.offset + chunk.bytes.byteLength > n) {
        store.put(chunk.bytes.slice(0, n - chunk.offset), key);
      }
    }
    await txP(tx);
  };

  return {
    kind: "indexeddb",
    async openDir(path) {
      await putRec(rKey(await sha256Hex(path)), { path });
    },
    async listDirs() {
      const out = new Set();
      for (const [, rec] of await listEntries(rPrefix)) {
        if (rec && typeof rec.path === "string") out.add(rec.path);
      }
      return out;
    },
    async openPartial(path, size, modTime) {
      const name = await metaName(path, size, modTime);
      const chunks = chunkOffsets(name, await listEntries(chunkPrefix(name)));
      if (!chunks.length) return null;
      let total = 0;
      for (const chunk of chunks) total = Math.max(total, chunk.offset + chunk.bytes.byteLength);
      return {
        size: total,
        async read(offset, length) {
          const end = Math.min(total, offset + length);
          const out = new Uint8Array(Math.max(0, end - offset));
          for (const chunk of chunks) {
            const start = Math.max(offset, chunk.offset);
            const stop = Math.min(end, chunk.offset + chunk.bytes.byteLength);
            if (start >= stop) continue;
            out.set(
              new Uint8Array(chunk.bytes, start - chunk.offset, stop - start),
              start - offset,
            );
          }
          return out;
        },
        async close() {},
      };
    },
    async openPartialWriter(path, size, modTime, offset, resume) {
      const name = await metaName(path, size, modTime);
      const prefix = chunkPrefix(name);
      let at = resume ? offset : 0;
      await truncateChunks(name, at);
      return {
        async write(chunk) {
          const u8 = chunk instanceof Uint8Array ? chunk : new Uint8Array(chunk);
          const copy = u8.slice();
          await putRec(prefix + String(at).padStart(16, "0"), copy.buffer);
          at += copy.byteLength;
        },
        async truncate(n) {
          await truncateChunks(name, n);
          at = n;
        },
        async close() {},
        async abort() {
          await deletePrefix(prefix);
        },
      };
    },
    async commitPartial(path, size, modTime) {
      const name = await metaName(path, size, modTime);
      await putRec(dKey(name), { path, size, modTime, name });
      complete.set(path, { size, modTime });
    },
    async discardPartial(path, size, modTime) {
      const name = await metaName(path, size, modTime);
      await deletePrefix(chunkPrefix(name));
      await delRec(dKey(name));
      complete.delete(path);
    },
    async isComplete(path, size, modTime) {
      const name = await metaName(path, size, modTime);
      const done = await getRec(dKey(name));
      if (!done) return false;
      return (await partialSize(name)) === size;
    },
    async listComplete() {
      const out = new Map();
      for (const [, rec] of await listEntries(dPrefix)) {
        if (!rec || typeof rec.path !== "string" || typeof rec.name !== "string") continue;
        try {
          if ((await partialSize(rec.name)) !== rec.size) continue;
          out.set(rec.path, { size: rec.size, modTime: rec.modTime });
        } catch {}
      }
      for (const [path, meta] of complete) {
        if (!out.has(path)) out.set(path, meta);
      }
      return out;
    },
    async getBlob(path, size, modTime) {
      const name = await metaName(path, size, modTime);
      const chunks = chunkOffsets(name, await listEntries(chunkPrefix(name)));
      let total = 0;
      for (const chunk of chunks) total = Math.max(total, chunk.offset + chunk.bytes.byteLength);
      const buf = new Uint8Array(total);
      for (const chunk of chunks) {
        buf.set(new Uint8Array(chunk.bytes), chunk.offset);
      }
      return new File([buf], baseName(path));
    },
    async removeAll() {
      await deletePrefix(pPrefix);
      await deletePrefix(dPrefix);
      await deletePrefix(rPrefix);
      complete.clear();
    },
  };
}

// ---- Memory backend ---------------------------------------------------------

function createMemoryBackend() {
  const files = new Map(); // path -> { meta, size, modTime, blob, complete }
  const dirs = new Set();
  const keyOf = (size, modTime) => `${size}:${modTime}`;
  return {
    kind: "memory",
    async openDir(path) {
      dirs.add(path);
    },
    async listDirs() {
      return new Set(dirs);
    },
    async openPartial(path, size, modTime) {
      const e = files.get(path);
      if (!e || e.meta !== keyOf(size, modTime)) return null;
      const blob = e.blob;
      return {
        size: blob.size,
        async read(offset, length) {
          return new Uint8Array(await blob.slice(offset, offset + length).arrayBuffer());
        },
        async close() {},
      };
    },
    async openPartialWriter(path, size, modTime, offset, resume) {
      const meta = keyOf(size, modTime);
      let e = files.get(path);
      if (!resume || !e || e.meta !== meta) {
        e = { meta, size, modTime, blob: new Blob([]), complete: false };
        files.set(path, e);
      } else {
        e.blob = e.blob.slice(0, offset);
      }
      e.size = size;
      e.modTime = modTime;
      e.complete = false;
      return {
        async write(chunk) {
          const u8 = chunk instanceof Uint8Array ? chunk : new Uint8Array(chunk);
          e.blob = new Blob([e.blob, u8]);
        },
        async truncate(n) {
          e.blob = e.blob.slice(0, n);
        },
        async close() {},
        async abort() {
          files.delete(path);
        },
      };
    },
    async commitPartial(path, size, modTime) {
      const e = files.get(path) || { size, modTime, blob: new Blob([]) };
      e.complete = true;
      e.size = size;
      e.modTime = modTime;
      files.set(path, e);
    },
    async discardPartial(path) {
      files.delete(path);
    },
    async isComplete(path, size, modTime) {
      const e = files.get(path);
      return !!e && e.meta === keyOf(size, modTime) && e.blob.size === size;
    },
    async listComplete() {
      const out = new Map();
      for (const [path, e] of files) {
        if (e.complete) out.set(path, { size: e.size, modTime: e.modTime });
      }
      return out;
    },
    async getBlob(path) {
      const e = files.get(path);
      if (!e) throw new Error(`stored file missing: ${path}`);
      return new File([e.blob], baseName(path));
    },
    async removeAll() {
      files.clear();
      dirs.clear();
    },
  };
}

// ---- Auto sink --------------------------------------------------------------

class AutoSink {
  constructor({ key = "default" } = {}) {
    this.key = key;
    this.backendPromise = null;
    this.completed = new Map();
    this.dirs = new Set();
    this.deliver = null;
    this.aborted = false;
  }

  async ensureBackend() {
    if (!this.backendPromise) {
      this.backendPromise = (async () => {
        try {
          if (typeof navigator !== "undefined" && navigator.storage && navigator.storage.getDirectory) {
            return await createOpfsBackend(this.key);
          }
        } catch {}
        try {
          if (typeof indexedDB !== "undefined") return await createIdbBackend(this.key);
        } catch {}
        return createMemoryBackend();
      })();
    }
    return this.backendPromise;
  }

  async openDir(path) {
    if (this.aborted) throw new Error("receive cancelled");
    this.dirs.add(String(path));
    const b = await this.ensureBackend();
    await b.openDir(String(path));
  }

  async openPartial(path, size, modTime) {
    if (this.aborted) throw new Error("receive cancelled");
    const b = await this.ensureBackend();
    return b.openPartial(path, size, modTime);
  }

  async openPartialWriter(path, size, modTime, offset, resume) {
    if (this.aborted) throw new Error("receive cancelled");
    const b = await this.ensureBackend();
    return b.openPartialWriter(path, size, modTime, offset, resume);
  }

  async commitPartial(path, size, modTime) {
    if (this.aborted) throw new Error("receive cancelled");
    const b = await this.ensureBackend();
    await b.commitPartial(path, size, modTime);
    this.completed.set(path, { size, modTime });
  }

  async discardPartial(path, size, modTime) {
    const b = await this.ensureBackend();
    await b.discardPartial(path, size, modTime);
    this.completed.delete(path);
  }

  async isComplete(path, size, modTime) {
    const b = await this.ensureBackend();
    return b.isComplete(path, size, modTime);
  }

  // Legacy sink path for raw streams.
  async openFile(path, size, modTime) {
    const w = await this.openPartialWriter(path, size, modTime, 0, false);
    const self = this;
    return {
      write: (chunk) => w.write(chunk),
      async close() {
        await w.close();
        await self.commitPartial(path, size, modTime);
      },
      async abort() {
        await w.abort();
        await self.discardPartial(path, size, modTime);
      },
    };
  }

  async finish() {
    if (this.aborted) return;
    const b = await this.ensureBackend();
    const completed = new Map();
    for (const [path, meta] of await b.listComplete()) completed.set(path, meta);
    for (const [path, meta] of this.completed) completed.set(path, meta);
    if (!completed.size) return;
    const files = [];
    for (const [path, meta] of completed) {
      const blob = await b.getBlob(path, meta.size, meta.modTime);
      files.push({ path, blob });
    }
    const dirSet = new Set(await b.listDirs());
    for (const d of this.dirs) dirSet.add(d);
    if (typeof this.deliver !== "function") throw new Error("receive delivery is unavailable");
    await this.deliver(files, [...dirSet]);
    setTimeout(() => b.removeAll().catch(() => {}), KEEP_DELIVERED_MS);
  }

  async abort() {
    this.aborted = true;
    try {
      const b = await this.ensureBackend();
      await b.removeAll();
    } catch {}
  }

  toGo() {
    return {
      openDir: (path) => this.openDir(path),
      openFile: (path, size, modTime) => this.openFile(path, size, modTime),
      openPartial: (path, size, modTime) => this.openPartial(path, size, modTime),
      openPartialWriter: (path, size, modTime, offset, resume) =>
        this.openPartialWriter(path, size, modTime, offset, resume),
      commitPartial: (path, size, modTime) => this.commitPartial(path, size, modTime),
      discardPartial: (path, size, modTime) => this.discardPartial(path, size, modTime),
      isComplete: (path, size, modTime) => this.isComplete(path, size, modTime),
      finish: () => this.finish(),
      abort: (reason) => this.abort(reason),
    };
  }
}

export function createAutoSink(options = {}) {
  return new AutoSink(options);
}

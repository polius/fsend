// Dedicated worker hosting the Go/WASM fsend engine. The main thread keeps
// the page responsive and owns RTCPeerConnection, downloads, and File System
// Access delivery; this worker owns signaling, crypto, QUIC, transfer and
// resumable OPFS/IndexedDB staging.

// ---- Worker-side resumable storage (OPFS / IndexedDB / memory) -------------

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

function createAutoSink(options = {}) {
  return new AutoSink(options);
}

// ---- Worker-side engine -----------------------------------------------------

let nextPcId = 1;
let nextDcId = 1;
let nextReqId = 1;

const shimPCs = new Map();
const shimDCs = new Map();
const pendingCalls = new Map();
const pendingAccept = new Map();
const pendingDeliver = new Map();
const pendingStorage = new Map();
const jobs = new Map();

function post(msg, transfer) {
  if (transfer && transfer.length) self.postMessage(msg, transfer);
  else self.postMessage(msg);
}

// ---- Minimal RTCPeerConnection shim (proxied to the main thread) -----------

class ShimDC {
  constructor(pc, id, label) {
    this.pc = pc;
    this.id = id;
    this.label = label;
    this.readyState = "connecting";
    this.binaryType = "blob";
    this.onmessage = null;
    this.onopen = null;
    this.onclose = null;
    this.onerror = null;
  }
  send(data) {
    if (this.readyState !== "open") throw new Error("DataChannel is not open");
    let u8;
    if (data instanceof Uint8Array) u8 = data;
    else if (data instanceof ArrayBuffer) u8 = new Uint8Array(data);
    else u8 = new Uint8Array(data);
    let buf;
    if (u8.byteOffset === 0 && u8.byteLength === u8.buffer.byteLength) buf = u8.buffer;
    else buf = u8.buffer.slice(u8.byteOffset, u8.byteOffset + u8.byteLength);
    post({ type: "rtc-dc-send", pcId: this.pc.id, dcId: this.id, buf }, [buf]);
  }
  close() {
    post({ type: "rtc-dc-close", pcId: this.pc.id, dcId: this.id });
  }
}

class ShimPC {
  constructor(cfg) {
    this.id = "pc" + nextPcId++;
    this.__fsendClosed = false;
    this.connectionState = "new";
    this.localDescription = null;
    this.ondatachannel = null;
    this.onicecandidate = null;
    this.onconnectionstatechange = null;
    shimPCs.set(this.id, this);
    post({ type: "rtc-new", pcId: this.id, cfg: cfg || {} });
  }
  _call(method, args) {
    return new Promise((resolve, reject) => {
      const reqId = nextReqId++;
      pendingCalls.set(reqId, { resolve, reject });
      post({ type: "rtc-call", reqId, pcId: this.id, method, args });
    });
  }
  createDataChannel(label, opts) {
    const dcId = "dc" + nextDcId++;
    const dc = new ShimDC(this, dcId, label);
    shimDCs.set(dcId, dc);
    post({ type: "rtc-dc-create", pcId: this.id, dcId, label, opts: opts || {} });
    return dc;
  }
  createOffer() {
    return this._call("createOffer", []).then((r) => ({ type: r.type, sdp: r.sdp }));
  }
  createAnswer() {
    return this._call("createAnswer", []).then((r) => ({ type: r.type, sdp: r.sdp }));
  }
  setLocalDescription(desc) {
    return this._call("setLocalDescription", [desc]).then((r) => {
      if (r.localDescription) this.localDescription = r.localDescription;
    });
  }
  setRemoteDescription(desc) {
    return this._call("setRemoteDescription", [desc]).then(() => {});
  }
  addIceCandidate(cand) {
    return this._call("addIceCandidate", [cand]).then(() => {});
  }
  close() {
    this.__fsendClosed = true;
    post({ type: "rtc-close", pcId: this.id });
    shimPCs.delete(this.id);
    for (const [dcId, dc] of shimDCs) {
      if (dc.pc === this) shimDCs.delete(dcId);
    }
  }
}
globalThis.RTCPeerConnection = ShimPC;

function handleRtcMessage(msg) {
  switch (msg.type) {
    case "rtc-resp": {
      const p = pendingCalls.get(msg.reqId);
      if (!p) return;
      pendingCalls.delete(msg.reqId);
      if (msg.ok) p.resolve(msg.result || {});
      else p.reject(new Error(msg.error || "WebRTC call failed"));
      return;
    }
    case "rtc-event": {
      const pc = shimPCs.get(msg.pcId);
      if (!pc) return;
      if (msg.event === "icecandidate") {
        if (msg.candidate && typeof pc.onicecandidate === "function") {
          const candidate = msg.candidate;
          pc.onicecandidate({ candidate: { toJSON: () => candidate } });
        }
      } else if (msg.event === "connectionstatechange") {
        pc.connectionState = msg.state;
        if (typeof pc.onconnectionstatechange === "function") pc.onconnectionstatechange({});
      }
      return;
    }
    case "rtc-datachannel": {
      const pc = shimPCs.get(msg.pcId);
      if (!pc) return;
      const dc = new ShimDC(pc, msg.dcId, msg.label);
      dc.readyState = msg.readyState || "connecting";
      shimDCs.set(msg.dcId, dc);
      if (typeof pc.ondatachannel === "function") pc.ondatachannel({ channel: dc });
      return;
    }
    case "rtc-dc-event": {
      const dc = shimDCs.get(msg.dcId);
      if (!dc) return;
      if (msg.event === "open") {
        dc.readyState = "open";
        if (typeof dc.onopen === "function") dc.onopen({});
      } else if (msg.event === "close") {
        dc.readyState = "closed";
        if (typeof dc.onclose === "function") dc.onclose({});
      } else if (msg.event === "error") {
        dc.readyState = "closed";
        if (typeof dc.onerror === "function") dc.onerror({ error: new Error(msg.message || "DataChannel error") });
      }
      return;
    }
    case "rtc-dc-message": {
      const dc = shimDCs.get(msg.dcId);
      if (!dc) return;
      if (typeof dc.onmessage === "function") dc.onmessage({ data: msg.buf });
      return;
    }
  }
}

// ---- Main-thread RPC helpers ----------------------------------------------

function rpc(map, type, payload) {
  return new Promise((resolve, reject) => {
    const reqId = nextReqId++;
    map.set(reqId, { resolve, reject });
    post({ type, reqId, ...payload });
  });
}

globalThis.__fsendStorage = {
  load(key) {
    return rpc(pendingStorage, "storage-load", { key }).then((res) => (res && res.value !== undefined ? res.value : null));
  },
  save(key, value) {
    return rpc(pendingStorage, "storage-save", { key, value }).then(() => undefined);
  },
  forget(key) {
    return rpc(pendingStorage, "storage-forget", { key }).then(() => undefined);
  },
};

function acceptOffer(jobId, offer) {
  const obj = {
    text: !!offer.text,
    textSize: Number(offer.textSize || 0),
    totalBytes: Number(offer.totalBytes || 0),
    peer: String(offer.peer || ""),
    displayName: String(offer.displayName || ""),
    route: String(offer.route || ""),
    hasPassword: !!offer.hasPassword,
    fileCount: Number(offer.fileCount || 0),
    entries: Array.from(offer.entries || []).map((e) => ({
      path: String(e.path),
      kind: String(e.kind),
      size: Number(e.size || 0),
    })),
    files: Array.from(offer.files || []).map((f) => ({
      path: String(f.path),
      size: Number(f.size || 0),
      status: String(f.status || ""),
    })),
  };
  return rpc(pendingAccept, "api-accept", { jobId, offer: obj }).then((res) => !!(res && res.accepted));
}

function deliverFiles(jobId, files, dirs) {
  return rpc(pendingDeliver, "sink-deliver", {
    jobId,
    files: files.map((file) => ({ path: file.path, blob: file.blob })),
    dirs,
  }).then((res) => {
    if (!res || !res.ok) throw new Error((res && res.error) || "file delivery failed");
  });
}

// ---- Go/WASM bridge --------------------------------------------------------

function normalizeDone(out) {
  if (!out) return { ok: false, error: "empty result" };
  const res = { ok: !!out.ok };
  if (out.error !== undefined) res.error = String(out.error);
  if (out.code !== undefined) res.code = String(out.code);
  if (out.text !== undefined && out.text !== null) res.text = String(out.text);
  if (out.files) {
    res.files = Array.from(out.files).map((f) => ({ path: String(f.path), size: Number(f.size) }));
  }
  return res;
}

function finishJob(jobId, out) {
  jobs.delete(jobId);
  post({ type: "api-done", jobId, out: normalizeDone(out) });
}

function startSend(msg) {
  const opts = {
    text: msg.text,
    files: msg.files || [],
    server: msg.server,
    serverPassword: msg.serverPassword,
    password: msg.password,
    deviceName: msg.deviceName,
    resumeCode: msg.resumeCode || "",
    onCode: (code) => post({ type: "api-code", jobId: msg.jobId, code: String(code) }),
    onProgress: (p) =>
      post({
        type: "api-progress",
        jobId: msg.jobId,
        p: {
          path: String(p.path || ""),
          transferred: Number(p.transferred || 0),
          total: Number(p.total || 0),
          overallTransferred: Number(p.overallTransferred || 0),
          overallTotal: Number(p.overallTotal || 0),
        },
      }),
    onDone: (out) => finishJob(msg.jobId, out),
  };
  const id = globalThis.__fsendStartSend(opts);
  jobs.set(msg.jobId, id);
}

function startReceive(msg) {
  const sink = createAutoSink({ key: msg.sinkKey || "default" });
  sink.deliver = (files, dirs) => deliverFiles(msg.jobId, files, dirs);
  const opts = {
    code: msg.code,
    server: msg.server,
    serverPassword: msg.serverPassword,
    password: msg.password,
    deviceName: msg.deviceName,
    sink: sink.toGo(),
    accept: msg.hasAccept ? (offer) => acceptOffer(msg.jobId, offer) : undefined,
    onProgress: (p) =>
      post({
        type: "api-progress",
        jobId: msg.jobId,
        p: {
          path: String(p.path || ""),
          transferred: Number(p.transferred || 0),
          total: Number(p.total || 0),
          overallTransferred: Number(p.overallTransferred || 0),
          overallTotal: Number(p.overallTotal || 0),
        },
      }),
    onDone: (out) => finishJob(msg.jobId, out),
  };
  const id = globalThis.__fsendStartReceive(opts);
  jobs.set(msg.jobId, id);
}

async function boot(msg) {
  await import(msg.wasmExecURL);
  if (typeof Go !== "function") throw new Error("wasm_exec.js did not define Go");
  const go = new Go();
  const response = await fetch(msg.wasmURL);
  if (!response.ok) throw new Error(`loading ${msg.wasmURL}: HTTP ${response.status}`);
  const { instance } = await WebAssembly.instantiateStreaming(response, go.importObject);
  let resolveReady;
  const ready = new Promise((resolve) => {
    resolveReady = resolve;
  });
  globalThis.__fsendReady = () => resolveReady();
  go.run(instance).catch((err) => post({ type: "worker-error", error: String(err) }));
  await ready;
  post({ type: "worker-ready" });
}

self.onmessage = (ev) => {
  const msg = ev.data || {};
  if (typeof msg.type === "string" && msg.type.startsWith("rtc-")) {
    handleRtcMessage(msg);
    return;
  }
  switch (msg.type) {
    case "boot":
      boot(msg).catch((err) => post({ type: "worker-error", error: String(err) }));
      break;
    case "send":
      startSend(msg);
      break;
    case "receive":
      startReceive(msg);
      break;
    case "cancel": {
      const id = jobs.get(msg.jobId);
      if (id !== undefined && globalThis.__fsendCancel) globalThis.__fsendCancel(id);
      break;
    }
    case "storage-res": {
      const p = pendingStorage.get(msg.reqId);
      if (!p) return;
      pendingStorage.delete(msg.reqId);
      if (msg.error) p.reject(new Error(msg.error));
      else p.resolve(msg);
      break;
    }
    case "api-accept-res": {
      const p = pendingAccept.get(msg.reqId);
      if (!p) return;
      pendingAccept.delete(msg.reqId);
      if (msg.error) p.reject(new Error(msg.error));
      else p.resolve(msg);
      break;
    }
    case "sink-deliver-res": {
      const p = pendingDeliver.get(msg.reqId);
      if (!p) return;
      pendingDeliver.delete(msg.reqId);
      if (msg.error) p.reject(new Error(msg.error));
      else p.resolve(msg);
      break;
    }
  }
};

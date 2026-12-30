// fsend browser library: the Go/WASM fsend engine runs in a dedicated worker;
// the main thread keeps the page responsive and owns WebRTC, downloads and
// File System Access delivery.
//
//   import { FSend } from "./fsend.js";
//   const fsend = new FSend();
//   const { code } = await fsend.send(file, { onCode });
//   const result = await fsend.receive(code);

import { downloadZip } from "./vendor/client-zip.min.js";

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

async function ensureDir(rootHandle, path) {
  let dir = rootHandle;
  for (const segment of splitPath(path)) {
    dir = await dir.getDirectoryHandle(segment, { create: true });
  }
  return dir;
}

async function copyIntoDirectory(rootHandle, path, blob) {
  const parts = splitPath(path);
  const name = parts.pop() || "fsend-received";
  const dir = await ensureDir(rootHandle, parts.join("/"));
  const handle = await dir.getFileHandle(name, { create: true });
  const writable = await handle.createWritable();
  const reader = blob.stream().getReader();
  try {
    for (;;) {
      const { value, done } = await reader.read();
      if (done) break;
      await writable.write(value);
    }
    await writable.close();
  } catch (err) {
    await writable.abort().catch(() => {});
    throw err;
  }
}

export async function deliverFiles({ files, dirs = [], picker = null }) {
  if (!files || !files.length) return;
  if (picker) {
    let handle = null;
    try {
      handle = await picker;
    } catch {
      handle = null;
    }
    if (handle) {
      for (const file of files) {
        await copyIntoDirectory(handle, file.path, file.blob);
      }
      for (const dir of dirs) {
        await ensureDir(handle, dir);
      }
      return;
    }
  }
  if (files.length === 1) {
    const [file] = files;
    triggerDownload(file.blob, baseName(file.path));
    return;
  }
  const entries = files.map((file) => ({
    name: file.path,
    input: file.blob.stream(),
    lastModified: new Date(file.blob.lastModified || Date.now()),
    size: file.blob.size,
  }));
  const zip = await downloadZip(entries).blob();
  triggerDownload(zip, "fsend-download.zip", "application/zip");
}

const SENDER_RESUME_PREFIX = "fsend.resume.sender.";

function abortError() {
  if (typeof DOMException === "function") return new DOMException("cancelled", "AbortError");
  const err = new Error("cancelled");
  err.name = "AbortError";
  return err;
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

function createRTCBridge(worker) {
  const pcs = new Map();
  const dcs = new Map();
  let nextDcId = 1;

  const bindDC = (pcId, dcId, dc) => {
    dcs.set(dcId, { pcId, dc });
    dc.binaryType = "arraybuffer";
    dc.onopen = () => worker.postMessage({ type: "rtc-dc-event", pcId, dcId, event: "open" });
    dc.onclose = () => worker.postMessage({ type: "rtc-dc-event", pcId, dcId, event: "close" });
    dc.onerror = () =>
      worker.postMessage({ type: "rtc-dc-event", pcId, dcId, event: "error", message: "DataChannel error" });
    dc.onmessage = (ev) => {
      if (ev.data instanceof ArrayBuffer) {
        worker.postMessage({ type: "rtc-dc-message", pcId, dcId, buf: ev.data }, [ev.data]);
      }
    };
    if (dc.readyState === "open") {
      queueMicrotask(() => worker.postMessage({ type: "rtc-dc-event", pcId, dcId, event: "open" }));
    }
  };

  const setupPC = (pcId, pc) => {
    pcs.set(pcId, pc);
    pc.onicecandidate = (ev) => {
      if (!ev.candidate) return;
      let candidate;
      try {
        candidate = ev.candidate.toJSON();
      } catch {
        candidate = {
          candidate: ev.candidate.candidate,
          sdpMid: ev.candidate.sdpMid,
          sdpMLineIndex: ev.candidate.sdpMLineIndex,
          usernameFragment: ev.candidate.usernameFragment,
        };
      }
      worker.postMessage({ type: "rtc-event", pcId, event: "icecandidate", candidate });
    };
    pc.onconnectionstatechange = () =>
      worker.postMessage({
        type: "rtc-event",
        pcId,
        event: "connectionstatechange",
        state: pc.connectionState,
      });
    pc.ondatachannel = (ev) => {
      const dc = ev.channel;
      const dcId = "dc" + nextDcId++;
      worker.postMessage({
        type: "rtc-datachannel",
        pcId,
        dcId,
        label: dc.label,
        readyState: dc.readyState,
      });
      bindDC(pcId, dcId, dc);
    };
  };

  const handle = (msg) => {
    switch (msg.type) {
      case "rtc-new": {
        try {
          const ctor = globalThis.RTCPeerConnection;
          if (typeof ctor !== "function") throw new Error("RTCPeerConnection is not available");
          setupPC(msg.pcId, new ctor(msg.cfg || {}));
        } catch {
          // The next rtc-call reports the real error and the Go transport
          // falls back to the relay.
        }
        return;
      }
      case "rtc-call": {
        (async () => {
          try {
            const pc = pcs.get(msg.pcId);
            if (!pc) throw new Error("RTCPeerConnection is unavailable");
            const args = msg.args || [];
            let result = {};
            switch (msg.method) {
              case "createOffer": {
                const offer = await pc.createOffer();
                result = { type: offer.type, sdp: offer.sdp };
                break;
              }
              case "createAnswer": {
                const answer = await pc.createAnswer();
                result = { type: answer.type, sdp: answer.sdp };
                break;
              }
              case "setLocalDescription": {
                await pc.setLocalDescription(args[0]);
                const local = pc.localDescription;
                result = {
                  localDescription: local ? { type: local.type, sdp: local.sdp } : null,
                };
                break;
              }
              case "setRemoteDescription":
                await pc.setRemoteDescription(args[0]);
                break;
              case "addIceCandidate":
                await pc.addIceCandidate(args[0]);
                break;
              default:
                throw new Error("unsupported WebRTC method: " + msg.method);
            }
            worker.postMessage({ type: "rtc-resp", reqId: msg.reqId, ok: true, result });
          } catch (e) {
            worker.postMessage({
              type: "rtc-resp",
              reqId: msg.reqId,
              ok: false,
              error: String((e && e.message) || e),
            });
          }
        })();
        return;
      }
      case "rtc-dc-create": {
        const pc = pcs.get(msg.pcId);
        if (!pc) {
          worker.postMessage({
            type: "rtc-dc-event",
            pcId: msg.pcId,
            dcId: msg.dcId,
            event: "error",
            message: "RTCPeerConnection is unavailable",
          });
          return;
        }
        try {
          bindDC(msg.pcId, msg.dcId, pc.createDataChannel(msg.label, msg.opts || {}));
        } catch (e) {
          worker.postMessage({
            type: "rtc-dc-event",
            pcId: msg.pcId,
            dcId: msg.dcId,
            event: "error",
            message: String((e && e.message) || e),
          });
        }
        return;
      }
      case "rtc-dc-send": {
        const entry = dcs.get(msg.dcId);
        if (!entry) return;
        try {
          entry.dc.send(msg.buf);
        } catch (e) {
          worker.postMessage({
            type: "rtc-dc-event",
            pcId: entry.pcId,
            dcId: msg.dcId,
            event: "error",
            message: String((e && e.message) || e),
          });
        }
        return;
      }
      case "rtc-dc-close": {
        const entry = dcs.get(msg.dcId);
        if (entry) {
          try {
            entry.dc.close();
          } catch {}
        }
        return;
      }
      case "rtc-close": {
        const pc = pcs.get(msg.pcId);
        if (pc) {
          try {
            pc.close();
          } catch {}
          pcs.delete(msg.pcId);
        }
        for (const [dcId, entry] of dcs) {
          if (entry.pcId === msg.pcId) dcs.delete(dcId);
        }
        return;
      }
    }
  };

  const close = () => {
    for (const pc of pcs.values()) {
      try {
        pc.close();
      } catch {}
    }
    pcs.clear();
    dcs.clear();
  };

  return { handle, close };
}

function createImpl(options = {}) {
  const base = options.baseURL ? new URL(options.baseURL, globalThis.location?.href) : new URL(".", import.meta.url);
  const workerURL = options.workerURL ?? new URL("fsend-worker.js", base);
  const wasmExecURL = options.wasmExecURL ?? new URL("wasm_exec.js", base);
  const wasmURL = options.wasmURL ?? new URL("fsend.wasm", base);

  const defaults = {
    server: options.server ?? "",
    serverPassword: options.serverPassword ?? "",
    deviceName: options.deviceName ?? "browser",
  };

  let worker = null;
  let rtc = null;
  let workerReady = false;
  let bootPromise = null;
  let resolveBoot = null;
  let rejectBoot = null;
  let nextJobId = 1;
  const jobs = new Map();

  const failWorker = (err) => {
    const reject = rejectBoot;
    resolveBoot = null;
    rejectBoot = null;
    bootPromise = null;
    workerReady = false;
    if (rtc) {
      rtc.close();
      rtc = null;
    }
    if (worker) {
      try {
        worker.terminate();
      } catch {}
      worker = null;
    }
    if (reject) reject(err);
    for (const [jobId, job] of jobs) {
      cleanupJob(jobId, job);
      job.reject(err);
    }
  };

  const cleanupJob = (jobId, job) => {
    jobs.delete(jobId);
    if (job.onAbort && job.opts.signal) {
      job.opts.signal.removeEventListener("abort", job.onAbort);
    }
  };

  const storageRequest = (msg) => {
    let value;
    let error = null;
    try {
      const storage = globalThis.localStorage;
      if (!storage) throw new Error("localStorage unavailable");
      if (msg.type === "storage-load") value = storage.getItem(msg.key);
      else if (msg.type === "storage-save") storage.setItem(msg.key, msg.value);
      else if (msg.type === "storage-forget") storage.removeItem(msg.key);
    } catch (e) {
      error = String((e && e.message) || e);
    }
    const reply = { type: "storage-res", reqId: msg.reqId };
    if (error) reply.error = error;
    else reply.value = value === undefined ? null : value;
    worker.postMessage(reply);
  };

  const acceptRequest = async (msg) => {
    let accepted = false;
    let error = null;
    try {
      const job = jobs.get(msg.jobId);
      accepted = job && typeof job.opts.accept === "function" ? !!(await job.opts.accept(msg.offer)) : true;
    } catch (e) {
      error = String((e && e.message) || e);
    }
    const reply = { type: "api-accept-res", reqId: msg.reqId, accepted };
    if (error) reply.error = error;
    worker.postMessage(reply);
  };

  const deliverRequest = async (msg) => {
    try {
      const job = jobs.get(msg.jobId);
      await deliverFiles({
        files: msg.files || [],
        dirs: msg.dirs || [],
        picker: job ? job.picker : null,
      });
      worker.postMessage({ type: "sink-deliver-res", reqId: msg.reqId, ok: true });
    } catch (e) {
      worker.postMessage({
        type: "sink-deliver-res",
        reqId: msg.reqId,
        ok: false,
        error: String((e && e.message) || e),
      });
    }
  };

  const dispatch = (msg) => {
    if (typeof msg.type === "string" && msg.type.startsWith("rtc-")) {
      if (rtc) rtc.handle(msg);
      return;
    }
    switch (msg.type) {
      case "worker-ready": {
        workerReady = true;
        const resolve = resolveBoot;
        resolveBoot = null;
        rejectBoot = null;
        if (resolve) resolve();
        return;
      }
      case "worker-error": {
        failWorker(new Error(msg.error || "fsend worker failed"));
        return;
      }
      case "storage-load":
      case "storage-save":
      case "storage-forget":
        storageRequest(msg);
        return;
      case "api-accept":
        acceptRequest(msg);
        return;
      case "sink-deliver":
        deliverRequest(msg);
        return;
      case "api-code": {
        const job = jobs.get(msg.jobId);
        if (job && typeof job.opts.onCode === "function") job.opts.onCode(msg.code);
        return;
      }
      case "api-progress": {
        const job = jobs.get(msg.jobId);
        if (job && typeof job.opts.onProgress === "function") job.opts.onProgress(msg.p);
        return;
      }
      case "api-done": {
        const job = jobs.get(msg.jobId);
        if (!job) return;
        cleanupJob(msg.jobId, job);
        const out = msg.out || {};
        if (out.ok) {
          job.resolve(out);
        } else {
          const message = out.error ? String(out.error) : "fsend failed";
          const err = new Error(message);
          if (job.aborted || message.includes("context canceled")) err.name = "AbortError";
          job.reject(err);
        }
        return;
      }
    }
  };

  const ensureWorker = () => {
    if (worker && workerReady) return Promise.resolve();
    if (bootPromise) return bootPromise;
    try {
      worker = new Worker(workerURL, { type: "module" });
    } catch (err) {
      return Promise.reject(err);
    }
    rtc = createRTCBridge(worker);
    worker.onmessage = (ev) => dispatch(ev.data || {});
    worker.onerror = (ev) => failWorker(new Error((ev && ev.message) || "fsend worker failed"));
    bootPromise = new Promise((resolve, reject) => {
      resolveBoot = resolve;
      rejectBoot = reject;
    });
    worker.postMessage({
      type: "boot",
      wasmExecURL: wasmExecURL.href,
      wasmURL: wasmURL.href,
    });
    return bootPromise;
  };

  const startJob = (jobId, payload, opts, picker = null) => {
    return new Promise((resolve, reject) => {
      const job = { resolve, reject, opts, picker, aborted: false, onAbort: null };
      jobs.set(jobId, job);
      if (opts.signal) {
        if (opts.signal.aborted) {
          cleanupJob(jobId, job);
          reject(abortError());
          return;
        }
        job.onAbort = () => {
          job.aborted = true;
          if (worker) worker.postMessage({ type: "cancel", jobId });
        };
        opts.signal.addEventListener("abort", job.onAbort, { once: true });
      }
      worker.postMessage({ ...payload, jobId });
    });
  };

  const findPendingSender = (server, files) => {
    try {
      const storage = globalThis.localStorage;
      if (!storage) return "";
      const wanted = files
        .map((f) => ({
          path: f.path,
          size: Number(f.size || 0),
          modTime: Math.floor(Number(f.lastModified || 0) / 1000),
        }))
        .sort((a, b) => (a.path < b.path ? -1 : a.path > b.path ? 1 : 0));
      const wantedKey = JSON.stringify(wanted);
      const now = Date.now();
      let best = null;
      const keys = [];
      for (let i = 0; i < storage.length; i++) {
        const key = storage.key(i);
        if (key && key.startsWith(SENDER_RESUME_PREFIX)) keys.push(key);
      }
      for (const key of keys) {
        try {
          const rec = JSON.parse(storage.getItem(key) || "null");
          if (!rec || typeof rec.code !== "string") continue;
          if (rec.saved && now - rec.saved * 1000 > 24 * 60 * 60 * 1000) {
            storage.removeItem(key);
            continue;
          }
          if ((rec.server || "") !== server) continue;
          const have = (rec.files || [])
            .map((f) => ({ path: String(f.path), size: Number(f.size || 0), modTime: Number(f.modTime || 0) }))
            .sort((a, b) => (a.path < b.path ? -1 : a.path > b.path ? 1 : 0));
          if (JSON.stringify(have) !== wantedKey) continue;
          if (!best || (rec.saved || 0) > (best.saved || 0)) best = rec;
        } catch {}
      }
      return best ? best.code : "";
    } catch {
      return "";
    }
  };

  const runSend = async (input, opts) => {
    let payload;
    if (typeof input === "string") {
      payload = { text: input, files: [] };
    } else {
      payload = { text: null, files: normalizeSources(input) };
    }
    const server = opts.server ?? defaults.server;
    const resumeCode = payload.files.length ? findPendingSender(server, payload.files) : "";
    if (opts.signal?.aborted) throw abortError();
    await ensureWorker();
    if (opts.signal?.aborted) throw abortError();
    const out = await startJob(
      "j" + nextJobId++,
      {
        type: "send",
        text: payload.text,
        files: payload.files.map((f) => ({
          path: f.path,
          size: f.size,
          lastModified: f.lastModified,
          file: f.file,
        })),
        server,
        serverPassword: opts.serverPassword ?? defaults.serverPassword,
        password: opts.password ?? "",
        deviceName: opts.deviceName ?? defaults.deviceName,
        resumeCode,
      },
      opts,
    );
    return { code: out.code };
  };

  return {
    send: (input, opts = {}) => runSend(input, opts),

    receive: async (code, opts = {}) => {
      if (typeof code !== "string" || !code.trim()) throw new Error("fsend.receive: code is required");
      if (opts.signal?.aborted) throw abortError();
      const codeStr = code.trim().toLowerCase();
      const server = opts.server ?? defaults.server;
      let picker = null;
      if (
        typeof window !== "undefined" &&
        typeof window.showDirectoryPicker === "function" &&
        typeof navigator !== "undefined" &&
        navigator.userActivation?.isActive
      ) {
        try {
          picker = window.showDirectoryPicker({ id: "fsend", mode: "readwrite" });
          picker.catch(() => {});
        } catch {
          picker = null;
        }
      }
      await ensureWorker();
      if (opts.signal?.aborted) throw abortError();
      const out = await startJob(
        "j" + nextJobId++,
        {
          type: "receive",
          code: codeStr,
          server,
          serverPassword: opts.serverPassword ?? defaults.serverPassword,
          password: opts.password ?? "",
          deviceName: opts.deviceName ?? defaults.deviceName,
          sinkKey: `${server}|${codeStr}`,
          hasAccept: typeof opts.accept === "function",
        },
        opts,
        picker,
      );
      const result = {
        files: out.files || [],
        text: out.text || null,
      };
      if (result.text && typeof opts.onText === "function") opts.onText(result.text);
      return result;
    },
  };
}

export class FSend {
  constructor(options = {}) {
    const impl = createImpl(options);
    this.send = impl.send;
    this.receive = impl.receive;
  }
}

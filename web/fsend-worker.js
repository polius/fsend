// Dedicated worker hosting the Go/WASM fsend engine. The main thread keeps
// the page responsive and owns RTCPeerConnection, downloads, and File System
// Access delivery; this worker owns signaling, crypto, QUIC, transfer and
// resumable OPFS/IndexedDB staging.

import { createAutoSink } from "./auto-sink.js";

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

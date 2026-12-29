// Drives the real browser client against a local fsend server and CLI.
//
//   ./scripts/build-web.sh && go build -o fsend ./cmd/fsend
//   cd test/browser && npm ci && npx playwright install chromium
//   FSEND_BIN=../../fsend node e2e.mjs
//
// Covers: browser page loading the WASM client, server-password errors,
// browser -> CLI text and binary sends, CLI -> browser binary and text
// receives (including byte-for-byte verification), and declining an
// incoming offer.

import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { createHash, randomBytes } from "node:crypto";
import dgram from "node:dgram";
import fs from "node:fs/promises";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import process from "node:process";
import { setTimeout as sleep } from "node:timers/promises";
import { chromium } from "playwright";

const fsendBin = process.env.FSEND_BIN || process.argv[2];
assert.ok(fsendBin, "set FSEND_BIN or pass the fsend binary path");
const serverPassword = "browser-e2e-server-password-1234";
const codeRe = /[a-hjkmnp-z]{3}-[a-hjkmnp-z]{4}-[a-hjkmnp-z]{3}/;

const root = await fs.mkdtemp(path.join(os.tmpdir(), "fsend-browser-e2e-"));
const serverConfigDir = path.join(root, "server-config");
const clientConfigDir = path.join(root, "client-config");
await fs.mkdir(serverConfigDir, { recursive: true });
await fs.mkdir(clientConfigDir, { recursive: true });

function freeTcpPort() {
  return new Promise((resolve, reject) => {
    const srv = net.createServer();
    srv.once("error", reject);
    srv.listen(0, "127.0.0.1", () => {
      const port = srv.address().port;
      srv.close(() => resolve(port));
    });
  });
}

function freeUdpPort() {
  return new Promise((resolve, reject) => {
    const srv = dgram.createSocket("udp4");
    srv.once("error", reject);
    srv.bind(0, "127.0.0.1", () => {
      const port = srv.address().port;
      srv.close(() => resolve(port));
    });
  });
}

function startProc(args, { env, input } = {}) {
  const proc = spawn(fsendBin, args, {
    env,
    stdio: ["pipe", "pipe", "pipe"],
  });
  let out = "";
  let err = "";
  proc.stdout.on("data", (d) => (out += d));
  proc.stderr.on("data", (d) => (err += d));
  proc.stdin.end(input ?? "");
  const exit = new Promise((resolve) => {
    proc.once("error", (e) => resolve({ code: -1, signal: null, error: e }));
    proc.once("exit", (code, signal) => resolve({ code, signal }));
  });
  return {
    proc,
    exit,
    output: () => out + err,
    stdout: () => out,
    stderr: () => err,
  };
}

async function runCli(args, { env, timeoutMs = 30000 } = {}) {
  const h = startProc(args, { env });
  const timer = setTimeout(() => h.proc.kill("SIGKILL"), timeoutMs);
  const res = await h.exit;
  clearTimeout(timer);
  return { ...res, output: h.output(), stdout: h.stdout(), stderr: h.stderr() };
}

async function waitForCode(h, timeoutMs = 15000) {
  const start = Date.now();
  while (Date.now() - start < timeoutMs) {
    const m = h.output().match(codeRe);
    if (m) return m[0];
    if (h.proc.exitCode !== null) {
      throw new Error(`CLI exited before printing a code:\n${h.output()}`);
    }
    await sleep(50);
  }
  throw new Error(`timed out waiting for a share code:\n${h.output()}`);
}

async function waitForServer(url, server) {
  const start = Date.now();
  while (Date.now() - start < 15000) {
    if (server.proc.exitCode !== null) {
      throw new Error(`server exited early:\n${server.output()}`);
    }
    try {
      const resp = await fetch(`${url}/healthz`);
      if (resp.ok) return;
    } catch {
      // not listening yet
    }
    await sleep(100);
  }
  throw new Error(`server did not become healthy:\n${server.output()}`);
}

async function browserSend(page, { text, filePath }) {
  await page.fill("#server-password", serverPassword);
  await page.evaluate(() => {
    document.getElementById("send-code").textContent = "";
    document.getElementById("send-code").hidden = true;
    const st = document.getElementById("send-status");
    st.textContent = "";
    st.className = "status";
  });
  if (filePath) {
    await page.setInputFiles("#send-file", filePath);
    await page.fill("#send-text", "");
  } else {
    await page.setInputFiles("#send-file", []);
    await page.fill("#send-text", text);
  }
  await page.click("#send-btn");
  await page.waitForFunction(
    (re) => new RegExp(re).test(document.getElementById("send-code").textContent),
    codeRe.source,
    { timeout: 15000 },
  );
  return page.evaluate(() => document.getElementById("send-code").textContent);
}

async function waitForBrowserSendDone(page, timeoutMs = 20000) {
  await page.waitForFunction(
    () => {
      const st = document.getElementById("send-status");
      return st.classList.contains("ok") || st.classList.contains("err");
    },
    undefined,
    { timeout: timeoutMs },
  );
  return page.evaluate(() => ({
    status: document.getElementById("send-status").textContent,
    ok: document.getElementById("send-status").classList.contains("ok"),
  }));
}

async function browserReceive(page, code, { accept = true } = {}) {
  await page.fill("#server-password", serverPassword);
  await page.fill("#recv-code", code);
  await page.evaluate(() => {
    document.getElementById("recv-download").innerHTML = "";
    document.getElementById("recv-preview").textContent = "";
    document.getElementById("recv-preview").hidden = true;
    const st = document.getElementById("recv-status");
    st.textContent = "";
    st.className = "status";
  });
  const dialogPromise = page.waitForEvent("dialog", { timeout: 20000 });
  await page.click("#recv-btn");
  const dialog = await dialogPromise;
  if (accept) {
    await dialog.accept();
  } else {
    await dialog.dismiss();
  }
  await page.waitForFunction(
    () => {
      const st = document.getElementById("recv-status");
      return st.textContent.startsWith("Received ") || st.classList.contains("err");
    },
    undefined,
    { timeout: 20000 },
  );
  return page.evaluate(async () => {
    const st = document.getElementById("recv-status");
    const a = document.querySelector("#recv-download a");
    let download = null;
    if (a) {
      const buf = await (await fetch(a.href)).arrayBuffer();
      const digest = await crypto.subtle.digest("SHA-256", buf);
      const sha256 = Array.from(new Uint8Array(digest))
        .map((b) => b.toString(16).padStart(2, "0"))
        .join("");
      download = { name: a.getAttribute("download"), size: buf.byteLength, sha256 };
    }
    return {
      status: st.textContent,
      ok: !st.classList.contains("err"),
      preview: document.getElementById("recv-preview").textContent,
      download,
    };
  });
}

const sha256 = (buf) => createHash("sha256").update(buf).digest("hex");

let server;
let browser;
try {
  const httpPort = await freeTcpPort();
  const udpPort = await freeUdpPort();
  const baseURL = `http://127.0.0.1:${httpPort}`;
  const clientEnv = {
    ...process.env,
    XDG_CONFIG_HOME: clientConfigDir,
    FSEND_SERVER: baseURL,
    FSEND_SERVER_PASSWORD: serverPassword,
    FSEND_NO_UPDATE_CHECK: "1",
    FSEND_NO_CLIPBOARD: "1",
    FSEND_PLAIN: "1",
  };

  server = startProc(["server"], {
    env: {
      ...process.env,
      XDG_CONFIG_HOME: serverConfigDir,
      FSEND_SERVER_ADDR: `127.0.0.1:${httpPort}`,
      FSEND_RELAY_ADDR: `127.0.0.1:${udpPort}`,
      FSEND_SERVER_PASSWORD: serverPassword,
      FSEND_LOG_LEVEL: "error",
    },
  });
  await waitForServer(baseURL, server);

  browser = await chromium.launch({
    headless: true,
    args: process.platform === "linux" ? ["--no-sandbox"] : [],
  });
  const page = await browser.newPage();
  const pageErrors = [];
  page.on("pageerror", (err) => pageErrors.push(err));

  await page.goto(`${baseURL}/browser/`, { waitUntil: "load" });
  await page.waitForFunction(
    () => typeof globalThis.__fsendStartSend === "function",
    undefined,
    { timeout: 20000 },
  );
  assert.equal(await page.title(), "fsend browser");

  // Wrong server password: visible error, no code leaked.
  await page.fill("#server-password", "wrong-password");
  await page.fill("#send-text", "must not send");
  await page.setInputFiles("#send-file", []);
  await page.click("#send-btn");
  await page.waitForFunction(
    () => document.getElementById("send-status").classList.contains("err"),
    undefined,
    { timeout: 10000 },
  );
  const wrongPw = await page.evaluate(() => ({
    status: document.getElementById("send-status").textContent,
    code: document.getElementById("send-code").textContent,
  }));
  assert.match(wrongPw.status, /server password required/i);
  assert.equal(wrongPw.code, "");
  console.log("ok: wrong server password is rejected");

  // Browser -> CLI text.
  const browserText = "text sent from the browser e2e client";
  const textCode = await browserSend(page, { text: browserText });
  const textRecv = await runCli(["--yes", textCode], { env: clientEnv });
  assert.equal(textRecv.code, 0, textRecv.output);
  assert.ok(textRecv.output.includes(browserText), textRecv.output);
  const textSend = await waitForBrowserSendDone(page);
  assert.ok(textSend.ok, textSend.status);
  console.log("ok: browser -> CLI text");

  // Browser -> CLI binary file.
  const upload = randomBytes(64 * 1024 + 17);
  const uploadPath = path.join(root, "browser-upload.bin");
  await fs.writeFile(uploadPath, upload);
  const outDir = path.join(root, "cli-out");
  await fs.mkdir(outDir, { recursive: true });
  const fileCode = await browserSend(page, { filePath: uploadPath });
  const fileRecv = await runCli(["--yes", "--out", outDir, fileCode], { env: clientEnv });
  assert.equal(fileRecv.code, 0, fileRecv.output);
  const got = await fs.readFile(path.join(outDir, "browser-upload.bin"));
  assert.equal(sha256(got), sha256(upload));
  const fileSend = await waitForBrowserSendDone(page);
  assert.ok(fileSend.ok, fileSend.status);
  console.log("ok: browser -> CLI binary file (sha256 verified)");

  // CLI -> browser binary file.
  const download = randomBytes(80 * 1024 + 3);
  const downloadPath = path.join(root, "cli-send.bin");
  await fs.writeFile(downloadPath, download);
  const sender = startProc(["--server", baseURL, downloadPath], { env: clientEnv });
  const downloadCode = await waitForCode(sender);
  const received = await browserReceive(page, downloadCode);
  assert.ok(received.ok, received.status);
  assert.deepEqual(received.download, {
    name: "cli-send.bin",
    size: download.length,
    sha256: sha256(download),
  });
  const senderDone = await sender.exit;
  assert.equal(senderDone.code, 0, sender.output());
  console.log("ok: CLI -> browser binary file (sha256 verified)");

  // CLI -> browser text stream.
  const cliText = "text sent from the CLI e2e sender";
  const textSender = startProc(
    ["--server", baseURL, "--text", cliText],
    { env: clientEnv },
  );
  const cliTextCode = await waitForCode(textSender);
  const textIncoming = await browserReceive(page, cliTextCode);
  assert.ok(textIncoming.ok, textIncoming.status);
  assert.equal(textIncoming.preview, cliText);
  assert.equal((await textSender.exit).code, 0, textSender.output());
  console.log("ok: CLI -> browser text stream");

  // Receiver can decline an offer; the sender exits non-zero.
  const declineSender = startProc(["--server", baseURL, downloadPath], { env: clientEnv });
  const declineCode = await waitForCode(declineSender);
  const declined = await browserReceive(page, declineCode, { accept: false });
  assert.equal(declined.ok, false);
  assert.equal(declined.download, null);
  const declineExit = await declineSender.exit;
  assert.notEqual(declineExit.code, 0);
  console.log("ok: browser can decline an incoming offer");

  assert.deepEqual(pageErrors, [], pageErrors.map(String).join("\n"));
  console.log("browser e2e passed");
} catch (err) {
  console.error("browser e2e failed:", err);
  if (server) console.error("server output:\n" + server.output());
  process.exitCode = 1;
} finally {
  if (browser) await browser.close().catch(() => {});
  if (server) {
    server.proc.kill("SIGTERM");
    await Promise.race([server.exit, sleep(2000)]);
    if (server.proc.exitCode === null) server.proc.kill("SIGKILL");
  }
  await fs.rm(root, { recursive: true, force: true }).catch(() => {});
}

// End-to-end test of the browser library against the real fsend CLI and
// server, run in real Chromium/Firefox/WebKit with Playwright.
//
//   ./scripts/build-web.sh && go build -o fsend ./cmd/fsend
//   cd test/browser && npm ci && npx playwright install chromium firefox webkit
//   FSEND_BIN=../../fsend node e2e.mjs

import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { createHash, randomBytes } from "node:crypto";
import dgram from "node:dgram";
import fs from "node:fs/promises";
import http from "node:http";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import process from "node:process";
import { setTimeout as sleep } from "node:timers/promises";
import { fileURLToPath } from "node:url";
import { chromium, firefox, webkit } from "playwright";

const here = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(here, "../..");
const fsendBin = process.env.FSEND_BIN || path.resolve(repoRoot, "fsend");
const serverPassword = "browser-e2e-server-password-1234";
const codeRe = /[a-hjkmnp-z]{3}-[a-hjkmnp-z]{4}-[a-hjkmnp-z]{3}/;

const browsers = (process.env.BROWSERS || "chromium,firefox,webkit")
  .split(",")
  .map((s) => s.trim())
  .filter(Boolean);
const fallbackBrowsers = new Set((process.env.FALLBACK_BROWSERS || "chromium").split(","));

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

const contentTypes = {
  ".html": "text/html; charset=utf-8",
  ".js": "text/javascript; charset=utf-8",
  ".wasm": "application/wasm",
};

function startStaticServer() {
  return new Promise((resolve) => {
    const srv = http.createServer(async (req, res) => {
      try {
        const url = new URL(req.url, "http://localhost");
        const rel = decodeURIComponent(url.pathname).replace(/^\/+/, "");
        if (rel.includes("..")) {
          res.writeHead(400).end();
          return;
        }
        const file = path.join(repoRoot, rel);
        const data = await fs.readFile(file);
        const ext = path.extname(file);
        res.writeHead(200, {
          "Content-Type": contentTypes[ext] || "application/octet-stream",
          "Cache-Control": "no-store",
        });
        res.end(data);
      } catch {
        res.writeHead(404).end();
      }
    });
    srv.listen(0, "127.0.0.1", () => resolve({ srv, port: srv.address().port }));
  });
}

function startProc(args, { env, input } = {}) {
  const proc = spawn(fsendBin, args, { env, stdio: ["pipe", "pipe", "pipe"] });
  let out = "";
  let err = "";
  proc.stdout.on("data", (d) => (out += d));
  proc.stderr.on("data", (d) => (err += d));
  proc.stdin.end(input ?? "");
  const exit = new Promise((resolve) => {
    proc.once("error", (e) => resolve({ code: -1, signal: null, error: e }));
    proc.once("exit", (code, signal) => resolve({ code, signal }));
  });
  return { proc, exit, output: () => out + err };
}

async function runCli(args, { env, timeoutMs = 30000 } = {}) {
  const h = startProc(args, { env });
  const timer = setTimeout(() => h.proc.kill("SIGKILL"), timeoutMs);
  const res = await h.exit;
  clearTimeout(timer);
  return { ...res, output: h.output() };
}

async function waitForCode(h, timeoutMs = 20000) {
  const start = Date.now();
  while (Date.now() - start < timeoutMs) {
    const m = h.output().match(codeRe);
    if (m) return m[0];
    if (h.proc.exitCode !== null) throw new Error(`CLI exited before printing a code:\n${h.output()}`);
    await sleep(50);
  }
  throw new Error(`timed out waiting for a share code:\n${h.output()}`);
}

async function waitForServer(url, server) {
  const start = Date.now();
  while (Date.now() - start < 15000) {
    if (server.proc.exitCode !== null) throw new Error(`server exited early:\n${server.output()}`);
    try {
      const resp = await fetch(`${url}/healthz`);
      if (resp.ok) return;
    } catch {}
    await sleep(100);
  }
  throw new Error(`server did not become healthy:\n${server.output()}`);
}

const sha256 = (buf) => createHash("sha256").update(buf).digest("hex");

async function openPage(context, pageURL) {
  const page = await context.newPage();
  const pageErrors = [];
  page.on("pageerror", (err) => {
    pageErrors.push(err);
    if (process.env.DEBUG_PAGEERRORS) console.log("pageerror:", String(err).split("\n")[0]);
  });
  await page.goto(pageURL, { waitUntil: "load" });
  await page.waitForFunction(() => !!window.fsend, undefined, { timeout: 30000 });
  await page.evaluate(() => {
    // Exercise the automatic OPFS/memory path unless a test enables FS Access.
    window.showDirectoryPicker = undefined;
  });
  return { page, pageErrors };
}

async function browserSend(page, input, opts) {
  return page.evaluate(
    async ({ input, opts }) => {
      window.__sendDone = null;
      window.__code = null;
      const payload =
        typeof input === "string"
          ? input
          : input.map((f) => {
              const data =
                f.base64 !== undefined
                  ? Uint8Array.from(atob(f.base64), (ch) => ch.charCodeAt(0))
                  : (f.text ?? "");
              const file = new File([data], f.name, { lastModified: Date.now() });
              if (f.path) Object.defineProperty(file, "webkitRelativePath", { value: f.path });
              return file;
            });
      window.fsend
        .send(payload, {
          ...opts,
          onCode: (c) => {
            window.__code = c;
          },
        })
        .then((r) => {
          window.__sendDone = { ok: true, r };
        })
        .catch((e) => {
          window.__sendDone = { ok: false, error: String(e) };
        });
      const start = Date.now();
      while (!window.__code && !window.__sendDone && Date.now() - start < 15000) {
        await new Promise((r) => setTimeout(r, 50));
      }
      return { code: window.__code, done: window.__sendDone };
    },
    { input, opts },
  );
}

async function waitBrowserSend(page, timeoutMs = 30000) {
  return page.evaluate(
    async (timeoutMs) => {
      const start = Date.now();
      while (!window.__sendDone && Date.now() - start < timeoutMs) {
        await new Promise((r) => setTimeout(r, 50));
      }
      return window.__sendDone;
    },
    timeoutMs,
  );
}

async function startBrowserReceive(page, code, serverURL, opts = {}) {
  return page.evaluate(
    ({ code, serverURL, opts }) => {
      window.__recvDone = null;
      window.fsend
        .receive(code, {
          server: serverURL,
          serverPassword: opts.serverPassword,
          accept: opts.accept === false ? () => false : undefined,
        })
        .then((r) => {
          window.__recvDone = { ok: true, r };
        })
        .catch((e) => {
          window.__recvDone = { ok: false, error: String(e) };
        });
    },
    { code, serverURL, opts },
  );
}

async function waitBrowserReceive(page, timeoutMs = 40000) {
  return page.evaluate(
    async (timeoutMs) => {
      const start = Date.now();
      while (!window.__recvDone && Date.now() - start < timeoutMs) {
        await new Promise((r) => setTimeout(r, 50));
      }
      return window.__recvDone;
    },
    timeoutMs,
  );
}

let server;
let staticServer;
let browser;
try {
  const httpPort = await freeTcpPort();
  const udpPort = await freeUdpPort();
  const serverURL = `http://127.0.0.1:${httpPort}`;
  const clientEnv = {
    ...process.env,
    XDG_CONFIG_HOME: clientConfigDir,
    FSEND_SERVER: serverURL,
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
      FSEND_LOG_LEVEL: "debug",
    },
  });
  await waitForServer(serverURL, server);

  staticServer = await startStaticServer();
  const pageURL = `http://127.0.0.1:${staticServer.port}/test/browser/page.html`;

  const relayAllocCount = async () => server.output().split("/v1/relay/allocate").length - 1;

  const browserTypes = { chromium, firefox, webkit };

  for (const browserName of browsers) {
    if (!browserTypes[browserName]) throw new Error(`unknown browser ${browserName}`);
    console.log(`\n=== ${browserName} ===`);
    browser = await browserTypes[browserName].launch({
      headless: true,
      args: browserName === "chromium" ? ["--no-sandbox"] : [],
    });
    const context = await browser.newContext({ acceptDownloads: true });
    const { page, pageErrors } = await openPage(context, pageURL);

    // Wrong server password.
    const wrong = await browserSend(page, "must fail", {
      server: serverURL,
      serverPassword: "wrong-password",
    });
    assert.equal(wrong.code, null);
    assert.equal(wrong.done.ok, false);
    assert.match(wrong.done.error, /server password required/i);
    console.log("ok: wrong server password rejected");

    // Browser -> CLI text.
    const beforeAlloc = await relayAllocCount();
    const textInput = `text from ${browserName} browser e2e`;
    const sentText = await browserSend(page, textInput, {
      server: serverURL,
      serverPassword,
    });
    assert.ok(sentText.code, JSON.stringify(sentText));
    let recv = await runCli(["--yes", sentText.code], { env: clientEnv });
    assert.equal(recv.code, 0, recv.output);
    assert.ok(recv.output.includes(textInput), recv.output);
    assert.match(recv.output, /direct over internet/, recv.output);
    assert.equal((await waitBrowserSend(page)).ok, true);
    assert.equal(await relayAllocCount(), beforeAlloc, "direct transfer should not allocate relay");
    console.log("ok: browser -> CLI text (direct)");

    // Browser -> CLI folder (multiple files with webkitRelativePath).
    const uploadDir = path.join(root, `upload-${browserName}`);
    const upA = randomBytes(32 * 1024 + 5);
    const upB = randomBytes(24 * 1024 + 7);
    const sentFolder = await browserSend(
      page,
      [
        { name: "a.bin", path: "upload/one.bin", base64: upA.toString("base64") },
        { name: "b.bin", path: "upload/nested/two.bin", base64: upB.toString("base64") },
      ],
      { server: serverURL, serverPassword },
    );
    assert.ok(sentFolder.code);
    recv = await runCli(["--yes", "--out", uploadDir, sentFolder.code], { env: clientEnv });
    assert.equal(recv.code, 0, recv.output);
    assert.equal(sha256(await fs.readFile(path.join(uploadDir, "upload/one.bin"))), sha256(upA));
    assert.equal(sha256(await fs.readFile(path.join(uploadDir, "upload/nested/two.bin"))), sha256(upB));
    assert.match(recv.output, /direct over internet/, recv.output);
    assert.equal((await waitBrowserSend(page)).ok, true);
    assert.equal(await relayAllocCount(), beforeAlloc);
    console.log("ok: browser -> CLI folder (direct)");

    // Browser -> CLI single file.
    const singleBytes = randomBytes(48 * 1024 + 11);
    const singleDir = path.join(root, `single-${browserName}`);
    const sentSingle = await browserSend(
      page,
      [{ name: "single.bin", base64: singleBytes.toString("base64") }],
      { server: serverURL, serverPassword },
    );
    assert.ok(sentSingle.code);
    recv = await runCli(["--yes", "--out", singleDir, sentSingle.code], { env: clientEnv });
    assert.equal(recv.code, 0, recv.output);
    assert.equal(sha256(await fs.readFile(path.join(singleDir, "single.bin"))), sha256(singleBytes));
    assert.equal((await waitBrowserSend(page)).ok, true);
    console.log("ok: browser -> CLI single file (direct)");

    // CLI -> browser text.
    const cliText = `text from CLI to ${browserName}`;
    const cliTextSender = startProc(["--server", serverURL, "--text", cliText], { env: clientEnv });
    const cliTextCode = await waitForCode(cliTextSender);
    await startBrowserReceive(page, cliTextCode, serverURL, { serverPassword });
    let browserRecv = await waitBrowserReceive(page);
    assert.equal(browserRecv.ok, true, JSON.stringify(browserRecv));
    assert.equal(browserRecv.r.text, cliText);
    assert.equal((await cliTextSender.exit).code, 0, cliTextSender.output());
    assert.match(cliTextSender.output(), /direct over internet/, cliTextSender.output());
    console.log("ok: CLI -> browser text (direct)");

    // CLI -> browser single file (auto OPFS -> download).
    const dlBytes = randomBytes(96 * 1024 + 13);
    const dlSource = path.join(root, `cli-single-${browserName}.bin`);
    await fs.writeFile(dlSource, dlBytes);
    const cliFileSender = startProc(["--server", serverURL, dlSource], { env: clientEnv });
    const cliFileCode = await waitForCode(cliFileSender);
    const downloadPromise = page.waitForEvent("download", { timeout: 30000 });
    await startBrowserReceive(page, cliFileCode, serverURL, { serverPassword });
    const download1 = await downloadPromise;
    browserRecv = await waitBrowserReceive(page);
    assert.equal(browserRecv.ok, true, JSON.stringify(browserRecv));
    assert.equal(browserRecv.r.files.length, 1);
    assert.equal(browserRecv.r.files[0].path, path.basename(dlSource));
    const saved1 = path.join(root, `saved-${browserName}-single.bin`);
    await download1.saveAs(saved1);
    assert.equal(sha256(await fs.readFile(saved1)), sha256(dlBytes));
    assert.equal((await cliFileSender.exit).code, 0, cliFileSender.output());
    assert.match(cliFileSender.output(), /direct over internet/, cliFileSender.output());
    console.log("ok: CLI -> browser single file (direct, download verified)");

    // CLI -> browser folder (tar expanded on the fly -> OPFS -> zip download).
    const folderSrc = path.join(root, `cli-folder-${browserName}`);
    await fs.mkdir(path.join(folderSrc, "sub"), { recursive: true });
    const f1 = randomBytes(40 * 1024 + 1);
    const f2 = Buffer.from(`nested file ${browserName}\n`);
    await fs.writeFile(path.join(folderSrc, "one.bin"), f1);
    await fs.writeFile(path.join(folderSrc, "sub/two.txt"), f2);
    const cliFolderSender = startProc(["--server", serverURL, folderSrc], { env: clientEnv });
    const cliFolderCode = await waitForCode(cliFolderSender);
    const zipDownloadPromise = page.waitForEvent("download", { timeout: 30000 });
    await startBrowserReceive(page, cliFolderCode, serverURL, { serverPassword });
    const download2 = await zipDownloadPromise;
    browserRecv = await waitBrowserReceive(page);
    assert.equal(browserRecv.ok, true, JSON.stringify(browserRecv));
    assert.equal(browserRecv.r.files.length, 2);
    const savedZip = path.join(root, `saved-${browserName}.zip`);
    await download2.saveAs(savedZip);
    const folderBase = path.basename(folderSrc);
    const zipOne = execFileSync("unzip", ["-p", savedZip, `${folderBase}/one.bin`]);
    const zipTwo = execFileSync("unzip", ["-p", savedZip, `${folderBase}/sub/two.txt`]);
    assert.equal(sha256(zipOne), sha256(f1));
    assert.equal(zipTwo.toString(), f2.toString());
    assert.equal((await cliFolderSender.exit).code, 0, cliFolderSender.output());
    assert.match(cliFolderSender.output(), /direct over internet/, cliFolderSender.output());
    console.log("ok: CLI -> browser folder (direct, zip verified)");

    // Browser -> browser file transfer in a second tab.
    const page2 = await openPage(context, pageURL);
    const b2bBytes = randomBytes(20 * 1024 + 3);
    const b2bSent = await browserSend(
      page,
      [{ name: "tab.bin", base64: b2bBytes.toString("base64") }],
      { server: serverURL, serverPassword },
    );
    assert.ok(b2bSent.code);
    const b2bDownloadPromise = page2.page.waitForEvent("download", { timeout: 30000 });
    await startBrowserReceive(page2.page, b2bSent.code, serverURL, { serverPassword });
    const download3 = await b2bDownloadPromise;
    const b2bRecv = await waitBrowserReceive(page2.page);
    assert.equal(b2bRecv.ok, true, JSON.stringify(b2bRecv));
    const savedB2b = path.join(root, `saved-b2b-${browserName}.bin`);
    await download3.saveAs(savedB2b);
    assert.equal(sha256(await fs.readFile(savedB2b)), sha256(b2bBytes));
    assert.equal((await waitBrowserSend(page)).ok, true);
    console.log("ok: browser -> browser file (direct)");

    // Declining an incoming offer.
    const declineSender = startProc(["--server", serverURL, dlSource], { env: clientEnv });
    const declineCode = await waitForCode(declineSender);
    await startBrowserReceive(page, declineCode, serverURL, { serverPassword, accept: false });
    const declined = await waitBrowserReceive(page);
    assert.equal(declined.ok, false);
    assert.notEqual((await declineSender.exit).code, 0);
    console.log("ok: browser declined incoming offer");

    // Forced relay fallback (disable WebRTC in the browser page).
    if (fallbackBrowsers.has(browserName)) {
      const pageRelay = await context.newPage();
      await pageRelay.goto(pageURL, { waitUntil: "load" });
      await pageRelay.waitForFunction(() => !!window.fsend);
      await pageRelay.evaluate(() => {
        window.showDirectoryPicker = undefined;
        window.RTCPeerConnection = undefined;
      });
      const fallback = await browserSend(pageRelay, `relay fallback ${browserName}`, {
        server: serverURL,
        serverPassword,
      });
      assert.ok(fallback.code);
      const fallbackRecv = await runCli(["--yes", fallback.code], { env: clientEnv });
      assert.equal(fallbackRecv.code, 0, fallbackRecv.output);
      assert.ok(fallbackRecv.output.includes(`relay fallback ${browserName}`), fallbackRecv.output);
      assert.match(fallbackRecv.output, /relay over internet/, fallbackRecv.output);
      assert.equal((await waitBrowserSend(pageRelay)).ok, true);
      console.log("ok: WebRTC failure falls back to WebSocket relay (browser sender)");

      const relaySender = startProc(["--server", serverURL, dlSource], { env: clientEnv });
      const relayCode = await waitForCode(relaySender);
      const relayDownloadPromise = pageRelay.waitForEvent("download", { timeout: 30000 });
      await startBrowserReceive(pageRelay, relayCode, serverURL, { serverPassword });
      const relayDownload = await relayDownloadPromise;
      const relayRecv = await waitBrowserReceive(pageRelay);
      assert.equal(relayRecv.ok, true, JSON.stringify(relayRecv));
      const relaySaved = path.join(root, `saved-relay-${browserName}.bin`);
      await relayDownload.saveAs(relaySaved);
      assert.equal(sha256(await fs.readFile(relaySaved)), sha256(dlBytes));
      assert.equal((await relaySender.exit).code, 0, relaySender.output());
      assert.match(relaySender.output(), /relay over internet/, relaySender.output());
      await pageRelay.close();
      console.log("ok: WebRTC failure falls back to WebSocket relay (browser receiver)");
    }

    // Memory fallback sink (hide OPFS + FS Access).
    if (browserName === "chromium") {
      const pageMem = await context.newPage();
      await pageMem.goto(pageURL, { waitUntil: "load" });
      await pageMem.waitForFunction(() => !!window.fsend);
      await pageMem.evaluate(() => {
        window.showDirectoryPicker = undefined;
        Object.defineProperty(navigator, "storage", { value: {}, configurable: true });
      });
      const cliMemSender = startProc(["--server", serverURL, dlSource], { env: clientEnv });
      const cliMemCode = await waitForCode(cliMemSender);
      const memDownloadPromise = pageMem.waitForEvent("download", { timeout: 30000 });
      await startBrowserReceive(pageMem, cliMemCode, serverURL, { serverPassword });
      const memDownload = await memDownloadPromise;
      const memRecv = await waitBrowserReceive(pageMem);
      assert.equal(memRecv.ok, true, JSON.stringify(memRecv));
      const savedMem = path.join(root, "saved-memory.bin");
      await memDownload.saveAs(savedMem);
      assert.equal(sha256(await fs.readFile(savedMem)), sha256(dlBytes));
      await cliMemSender.exit;
      await pageMem.close();
      console.log("ok: memory sink fallback");
    }

    // File System Access backend through a stubbed directory picker on an
    // actual user gesture (writes directly into the picked directory handle).
    if (browserName === "chromium") {
      const pageFs = await context.newPage();
      await pageFs.goto(pageURL, { waitUntil: "load" });
      await pageFs.waitForFunction(() => !!window.fsend);
      await pageFs.evaluate(({ serverURL, serverPassword }) => {
        window.showDirectoryPicker = async () => navigator.storage.getDirectory();
        const btn = document.createElement("button");
        btn.id = "fs-recv";
        btn.textContent = "receive";
        btn.style.display = "block";
        document.body.appendChild(btn);
        window.__fsStart = (code) => {
          window.__fsDone = null;
          window.fsend
            .receive(code, { server: serverURL, serverPassword })
            .then((r) => {
              window.__fsDone = { ok: true, r };
            })
            .catch((e) => {
              window.__fsDone = { ok: false, error: String(e) };
            });
        };
        btn.addEventListener("click", () => window.__fsStart(window.__fsCode));
      }, { serverURL, serverPassword });
      const cliFsSender = startProc(["--server", serverURL, dlSource], { env: clientEnv });
      const cliFsCode = await waitForCode(cliFsSender);
      await pageFs.evaluate((code) => {
        window.__fsCode = code;
      }, cliFsCode);
      await pageFs.click("#fs-recv");
      const fsResult = await pageFs.evaluate(async () => {
        const start = Date.now();
        while (!window.__fsDone && Date.now() - start < 30000) {
          await new Promise((r) => setTimeout(r, 50));
        }
        return window.__fsDone;
      });
      assert.equal(fsResult?.ok, true, JSON.stringify(fsResult));
      const fsBytes = await pageFs.evaluate(async (name) => {
        const root = await navigator.storage.getDirectory();
        const handle = await root.getFileHandle(name);
        const file = await handle.getFile();
        const buf = new Uint8Array(await file.arrayBuffer());
        return { size: buf.length, bytes: Array.from(buf) };
      }, path.basename(dlSource));
      assert.equal(sha256(Buffer.from(fsBytes.bytes)), sha256(dlBytes));
      assert.equal((await cliFsSender.exit).code, 0, cliFsSender.output());
      await pageFs.close();
      console.log("ok: File System Access sink adapter");

      const cancel = await page.evaluate(
        async ({ serverURL, serverPassword }) => {
          const ac = new AbortController();
          let code = null;
          const sending = window.fsend.send("cancel me", {
            server: serverURL,
            serverPassword,
            signal: ac.signal,
            onCode: (c) => {
              code = c;
            },
          });
          const start = Date.now();
          while (!code && Date.now() - start < 5000) await new Promise((r) => setTimeout(r, 20));
          ac.abort();
          try {
            await sending;
            return { code, aborted: false };
          } catch (e) {
            return { code, aborted: e.name === "AbortError" };
          }
        },
        { serverURL, serverPassword },
      );
      assert.ok(cancel.code);
      assert.equal(cancel.aborted, true);
      console.log("ok: AbortSignal cancels a waiting send");
    }

    assert.deepEqual(pageErrors, [], pageErrors.map(String).join("\n"));
    await context.close();
    await browser.close();
    browser = null;
  }

  console.log("\nbrowser e2e passed");
} catch (err) {
  console.error("browser e2e failed:", err);
  if (server) console.error("server output:\n" + server.output().slice(-6000));
  process.exitCode = 1;
} finally {
  if (browser) await browser.close().catch(() => {});
  if (staticServer) staticServer.srv.close();
  if (server) {
    server.proc.kill("SIGTERM");
    await Promise.race([server.exit, sleep(2000)]);
    if (server.proc.exitCode === null) server.proc.kill("SIGKILL");
  }
  await fs.rm(root, { recursive: true, force: true }).catch(() => {});
}

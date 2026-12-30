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

async function startGeneratedBrowserSend(page, size, serverURL, serverPassword) {
  return page.evaluate(
    async ({ size, serverURL, serverPassword }) => {
      const data = new Uint8Array(size);
      for (let off = 0; off < size; off += 65536) {
        crypto.getRandomValues(data.subarray(off, Math.min(off + 65536, size)));
      }
      const digest = await crypto.subtle.digest("SHA-256", data);
      const hash = Array.from(new Uint8Array(digest))
        .map((b) => b.toString(16).padStart(2, "0"))
        .join("");
      const file = new File([data], "resume-b2b.bin", { lastModified: 1700000000 });
      window.__sendCode = null;
      window.__sendDone = null;
      window.fsend
        .send(file, {
          server: serverURL,
          serverPassword,
          onCode: (code) => {
            window.__sendCode = code;
          },
        })
        .then((r) => {
          window.__sendDone = { ok: true, r };
        })
        .catch((e) => {
          window.__sendDone = { ok: false, error: String(e) };
        });
      const start = Date.now();
      while (!window.__sendCode && !window.__sendDone && Date.now() - start < 15000) {
        await new Promise((r) => setTimeout(r, 20));
      }
      return { code: window.__sendCode, hash, size };
    },
    { size, serverURL, serverPassword },
  );
}

async function startBrowserReceive(page, code, serverURL, opts = {}) {
  return page.evaluate(
    ({ code, serverURL, opts }) => {
      window.__recvDone = null;
      window.__lastOffer = null;
      window.fsend
        .receive(code, {
          server: serverURL,
          serverPassword: opts.serverPassword,
          accept:
            opts.accept === false
              ? () => false
              : opts.acceptAsync
                ? async (offer) => {
                    window.__lastOffer = offer;
                    await new Promise((r) => setTimeout(r, 10));
                    return true;
                  }
                : undefined,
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

    // Two concurrent sends from the same page/worker.
    const multiCodes = await page.evaluate(
      async ({ serverURL, serverPassword }) => {
        window.__multiCodes = [null, null];
        window.__multiDone = [null, null];
        const start = (i, text) =>
          window.fsend
            .send(text, {
              server: serverURL,
              serverPassword,
              onCode: (code) => {
                window.__multiCodes[i] = code;
              },
            })
            .then((r) => {
              window.__multiDone[i] = { ok: true, r };
            })
            .catch((e) => {
              window.__multiDone[i] = { ok: false, error: String(e) };
            });
        Promise.all([start(0, `multi one ${Math.random()}`), start(1, `multi two ${Math.random()}`)]);
        const wait = Date.now();
        while ((!window.__multiCodes[0] || !window.__multiCodes[1]) && Date.now() - wait < 15000) {
          await new Promise((r) => setTimeout(r, 20));
        }
        return [...window.__multiCodes];
      },
      { serverURL, serverPassword },
    );
    assert.ok(multiCodes[0] && multiCodes[1], JSON.stringify(multiCodes));
    assert.notEqual(multiCodes[0], multiCodes[1]);
    const multiResults = await Promise.all(
      multiCodes.map((c, i) =>
        runCli(["--yes", "--out", path.join(root, `${browserName}-multi-${i}`), c], { env: clientEnv }),
      ),
    );
    for (const res of multiResults) {
      assert.equal(res.code, 0, res.output);
      assert.match(res.output, /multi (one|two) /, res.output);
    }
    const multiDone = await page.evaluate(async () => {
      const start = Date.now();
      while (!window.__multiDone.every(Boolean) && Date.now() - start < 30000) {
        await new Promise((r) => setTimeout(r, 20));
      }
      return window.__multiDone;
    });
    assert.equal(multiDone.every((r) => r && r.ok), true, JSON.stringify(multiDone));
    console.log("ok: concurrent sends share one worker");

    // CLI -> browser single file (auto OPFS -> download).
    const dlBytes = randomBytes(96 * 1024 + 13);
    const dlSource = path.join(root, `cli-single-${browserName}.bin`);
    await fs.writeFile(dlSource, dlBytes);
    const cliFileSender = startProc(["--server", serverURL, dlSource], { env: clientEnv });
    const cliFileCode = await waitForCode(cliFileSender);
    const downloadPromise = page.waitForEvent("download", { timeout: 30000 });
    await startBrowserReceive(page, cliFileCode, serverURL, { serverPassword, acceptAsync: true });
    const download1 = await downloadPromise;
    browserRecv = await waitBrowserReceive(page);
    assert.equal(browserRecv.ok, true, JSON.stringify(browserRecv));
    assert.equal(browserRecv.r.files.length, 1);
    assert.equal(browserRecv.r.files[0].path, path.basename(dlSource));
    const offered = await page.evaluate(() => window.__lastOffer);
    assert.equal(offered?.entries?.length, 1, JSON.stringify(offered));
    assert.equal(offered.entries[0].path, path.basename(dlSource));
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

    // Browser sender page reload mid-transfer: durable sender state lets
    // the host re-supply the same file and resume with the same code.
    {
      const senderSize = 8 * 1024 * 1024 + 123;
      const senderName = "sender-resume.bin";
      const senderLastModified = 1700000000000;
      const senderSeed = 0x1234abcd;
      const senderPage = await openPage(context, pageURL);
      const senderReloaded = senderPage.page.waitForEvent("load", { timeout: 60000 });
      const started = await senderPage.page.evaluate(
        async ({ serverURL, serverPassword, size, name, lastModified, seed }) => {
          const data = new Uint8Array(size);
          let x = seed >>> 0;
          for (let i = 0; i < size; i += 4) {
            x ^= x << 13;
            x ^= x >>> 17;
            x ^= x << 5;
            const v = x >>> 0;
            data[i] = v;
            if (i + 1 < size) data[i + 1] = v >>> 8;
            if (i + 2 < size) data[i + 2] = v >>> 16;
            if (i + 3 < size) data[i + 3] = v >>> 24;
          }
          const digest = await crypto.subtle.digest("SHA-256", data);
          const hash = Array.from(new Uint8Array(digest))
            .map((b) => b.toString(16).padStart(2, "0"))
            .join("");
          const file = new File([data], name, { lastModified });
          window.__senderCode = null;
          window.__senderReloaded = false;
          window.__senderDone = null;
          window.fsend
            .send(file, {
              server: serverURL,
              serverPassword,
              onCode: (code) => {
                window.__senderCode = code;
              },
              onProgress: (p) => {
                if (!window.__senderReloaded && p.overallTransferred >= 3 * 1024 * 1024) {
                  window.__senderReloaded = true;
                  setTimeout(() => location.reload(), 0);
                }
              },
            })
            .then((r) => {
              window.__senderDone = { ok: true, r };
            })
            .catch((e) => {
              window.__senderDone = { ok: false, error: String(e) };
            });
          const wait = Date.now();
          while (!window.__senderCode && !window.__senderDone && Date.now() - wait < 15000) {
            await new Promise((r) => setTimeout(r, 20));
          }
          return { code: window.__senderCode, hash, size };
        },
        {
          serverURL,
          serverPassword,
          size: senderSize,
          name: senderName,
          lastModified: senderLastModified,
          seed: senderSeed,
        },
      );
      assert.ok(started.code, JSON.stringify(started));
      const senderOut = path.join(root, `sender-reload-${browserName}`);
      const senderReceiver = startProc(["--yes", "--out", senderOut, started.code], {
        env: { ...clientEnv, FSEND_QUIC_IDLE_TIMEOUT: "3s" },
      });
      await senderReloaded;
      await senderPage.page.waitForFunction(() => !!window.fsend, undefined, { timeout: 30000 });
      const pending = await senderPage.page.evaluate(() => window.fsend.pendingSends());
      const pendingEntry = pending.find((p) => p.code === started.code);
      assert.ok(pendingEntry, JSON.stringify(pending));
      assert.equal(pendingEntry.files.length, 1, JSON.stringify(pendingEntry));
      assert.equal(pendingEntry.files[0].path, senderName);
      assert.equal(pendingEntry.files[0].size, senderSize);
      const resumed = await senderPage.page.evaluate(
        async ({ code, serverURL, serverPassword, size, name, lastModified, seed }) => {
          const data = new Uint8Array(size);
          let x = seed >>> 0;
          for (let i = 0; i < size; i += 4) {
            x ^= x << 13;
            x ^= x >>> 17;
            x ^= x << 5;
            const v = x >>> 0;
            data[i] = v;
            if (i + 1 < size) data[i + 1] = v >>> 8;
            if (i + 2 < size) data[i + 2] = v >>> 16;
            if (i + 3 < size) data[i + 3] = v >>> 24;
          }
          const file = new File([data], name, { lastModified });
          window.__resumedDone = null;
          window.fsend
            .resumeSend(code, file, {
              server: serverURL,
              serverPassword,
              onCode: (c) => {
                window.__resumedCode = c;
              },
            })
            .then((r) => {
              window.__resumedDone = { ok: true, r };
            })
            .catch((e) => {
              window.__resumedDone = { ok: false, error: String(e) };
            });
          const wait = Date.now();
          while (!window.__resumedDone && Date.now() - wait < 60000) {
            await new Promise((r) => setTimeout(r, 50));
          }
          const remaining = await window.fsend.pendingSends();
          return { done: window.__resumedDone, code: window.__resumedCode, remaining };
        },
        {
          code: started.code,
          serverURL,
          serverPassword,
          size: senderSize,
          name: senderName,
          lastModified: senderLastModified,
          seed: senderSeed,
        },
      );
      assert.equal(resumed.done?.ok, true, JSON.stringify(resumed));
      assert.equal(resumed.code, started.code);
      assert.equal(resumed.remaining.some((p) => p.code === started.code), false, JSON.stringify(resumed.remaining));
      const senderExit = await Promise.race([senderReceiver.exit, sleep(60000).then(() => ({ code: -1 }))]);
      assert.equal(senderExit.code, 0, senderReceiver.output());
      const received = path.join(senderOut, senderName);
      assert.equal(sha256(await fs.readFile(received)), started.hash);
      await senderPage.page.close();
      console.log("ok: browser sender resumes after page reload with re-supplied file");
    }

    // CLI -> browser receiver page reload mid-transfer: the OPFS partial
    // and resume key survive the reload and the transfer resumes in place.
    {
      const resumeBytes = randomBytes(16 * 1024 * 1024 + 12345);
      const resumeSrc = path.join(root, `resume-${browserName}.bin`);
      await fs.writeFile(resumeSrc, resumeBytes);
      const resumeSender = startProc(["--server", serverURL, resumeSrc], {
        env: { ...clientEnv, FSEND_QUIC_IDLE_TIMEOUT: "3s" },
      });
      const resumeCode = await waitForCode(resumeSender);
      const resumeDirName =
        "fsend-" +
        createHash("sha256").update(`${serverURL}|${resumeCode}`).digest("hex").slice(0, 24);
      const resumePage = await openPage(context, pageURL);
      const reloaded = resumePage.page.waitForEvent("load", { timeout: 60000 });
      await resumePage.page.evaluate(
        ({ code, serverURL, serverPassword }) => {
          window.__resumeReloaded = false;
          window.fsend
            .receive(code, {
              server: serverURL,
              serverPassword,
              onProgress: (p) => {
                if (!window.__resumeReloaded && p.transferred >= 1024 * 1024) {
                  window.__resumeReloaded = true;
                  setTimeout(() => location.reload(), 0);
                }
              },
            })
            .catch(() => {});
        },
        { code: resumeCode, serverURL, serverPassword },
      );
      await reloaded;
      await resumePage.page.waitForFunction(() => !!window.fsend, undefined, { timeout: 30000 });
      const persisted = await resumePage.page.evaluate(
        async ({ dirName, key }) => {
          let opfs = 0;
          try {
            const root = await navigator.storage.getDirectory();
            const dir = await root.getDirectoryHandle(dirName);
            if (typeof dir.entries === "function") {
              for await (const [name, handle] of dir.entries()) {
                if (handle.kind !== "file" || !name.endsWith(".part")) continue;
                const file = await handle.getFile();
                if (file.size > opfs) opfs = file.size;
              }
            }
          } catch {}
          if (opfs >= 1024 * 1024) return { kind: "opfs", bytes: opfs };
          try {
            const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(key));
            const ns = Array.from(new Uint8Array(digest))
              .map((b) => b.toString(16).padStart(2, "0"))
              .join("");
            const db = await new Promise((resolve, reject) => {
              const req = indexedDB.open("fsend-browser-v1", 1);
              req.onsuccess = () => resolve(req.result);
              req.onerror = () => reject(req.error);
            });
            const entries = await new Promise((resolve, reject) => {
              const tx = db.transaction("entries", "readonly");
              const range = IDBKeyRange.bound(`p|${ns}|`, `p|${ns}|\uffff`);
              const req = tx.objectStore("entries").openCursor(range);
              const out = [];
              req.onsuccess = () => {
                const cursor = req.result;
                if (!cursor) return resolve(out);
                let size = 0;
                if (cursor.value instanceof ArrayBuffer) size = cursor.value.byteLength;
                else if (cursor.value && cursor.value.byteLength) size = cursor.value.byteLength;
                out.push({ key: String(cursor.key), size });
                cursor.continue();
              };
              req.onerror = () => reject(req.error);
            });
            const bytes = entries.reduce((n, e) => n + e.size, 0);
            return { kind: "indexeddb", bytes };
          } catch (e) {
            return { kind: "error", bytes: opfs, error: String(e) };
          }
        },
        { dirName: resumeDirName, key: `${serverURL}|${resumeCode}` },
      );
      assert.ok(
        persisted.bytes >= 1024 * 1024,
        `expected durable partial storage, got ${JSON.stringify(persisted)}`,
      );
      const resumeDownloadPromise = resumePage.page.waitForEvent("download", { timeout: 60000 });
      await resumePage.page.evaluate(
        ({ code, serverURL, serverPassword }) => {
          window.__resumeFirstProgress = null;
          window.__resumeDone = null;
          window.fsend
            .receive(code, {
              server: serverURL,
              serverPassword,
              onProgress: (p) => {
                if (window.__resumeFirstProgress === null) window.__resumeFirstProgress = p;
              },
            })
            .then((r) => {
              window.__resumeDone = { ok: true, r };
            })
            .catch((e) => {
              window.__resumeDone = { ok: false, error: String(e) };
            });
        },
        { code: resumeCode, serverURL, serverPassword },
      );
      const resumeDownload = await resumeDownloadPromise;
      const resumeResult = await resumePage.page.evaluate(async () => {
        const start = Date.now();
        while (!window.__resumeDone && Date.now() - start < 60000) {
          await new Promise((r) => setTimeout(r, 50));
        }
        return { done: window.__resumeDone, first: window.__resumeFirstProgress };
      });
      assert.equal(resumeResult.done?.ok, true, JSON.stringify(resumeResult));
      assert.ok(
        resumeResult.first && resumeResult.first.transferred >= 1024 * 1024,
        `expected receive to resume from a partial offset, got ${JSON.stringify(resumeResult.first)}`,
      );
      const savedResume = path.join(root, `saved-resume-${browserName}.bin`);
      await resumeDownload.saveAs(savedResume);
      assert.equal(sha256(await fs.readFile(savedResume)), sha256(resumeBytes));
      assert.equal((await resumeSender.exit).code, 0, resumeSender.output());
      await resumePage.page.close();
      console.log(`ok: CLI -> browser resumes after receiver page reload (${persisted.kind} partial)`);
    }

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
      const noStorageWorker = new URL("/test/browser/no-storage-worker.js", pageURL);
      await pageMem.goto(`${pageURL}?worker=${encodeURIComponent(noStorageWorker.pathname)}`, { waitUntil: "load" });
      await pageMem.waitForFunction(() => !!window.fsend);
      await pageMem.evaluate(() => {
        window.showDirectoryPicker = undefined;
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

      // Cancelling an active receive aborts it and clears staged partials and
      // the resume key.
      const cancelBytes = randomBytes(16 * 1024 * 1024 + 7);
      const cancelSrc = path.join(root, "cancel-receive.bin");
      await fs.writeFile(cancelSrc, cancelBytes);
      const cancelSender = startProc(["--server", serverURL, cancelSrc], {
        env: { ...clientEnv, FSEND_QUIC_IDLE_TIMEOUT: "3s" },
      });
      const cancelCode = await waitForCode(cancelSender);
      const cancelReceive = await page.evaluate(
        async ({ serverURL, serverPassword, code }) => {
          const ac = new AbortController();
          const p = window.fsend
            .receive(code, {
              server: serverURL,
              serverPassword,
              signal: ac.signal,
              onProgress: (pr) => {
                if (!ac.signal.aborted && pr.transferred >= 1024 * 1024) ac.abort();
              },
            })
            .then(() => ({ ok: true }))
            .catch((e) => ({ ok: false, name: e.name, error: String(e) }));
          const start = Date.now();
          while (!ac.signal.aborted && Date.now() - start < 30000) {
            await new Promise((r) => setTimeout(r, 20));
          }
          if (!ac.signal.aborted) ac.abort();
          const res = await p;
          return { res, aborted: ac.signal.aborted };
        },
        { serverURL, serverPassword, code: cancelCode },
      );
      if (cancelSender.proc.exitCode === null) cancelSender.proc.kill("SIGKILL");
      await cancelSender.exit;
      assert.equal(cancelReceive.res.ok, false, JSON.stringify(cancelReceive));
      assert.equal(cancelReceive.res.name, "AbortError", JSON.stringify(cancelReceive));
      const cancelDirName =
        "fsend-" +
        createHash("sha256").update(`${serverURL}|${cancelCode}`).digest("hex").slice(0, 24);
      const cleanup = await page.evaluate(async ({ dirName }) => {
        let opfsGone = false;
        try {
          const root = await navigator.storage.getDirectory();
          await root.getDirectoryHandle(dirName);
          opfsGone = false;
        } catch {
          opfsGone = true;
        }
        const resumeKeys = Object.keys(localStorage).filter((k) => k.startsWith("fsend.resume."));
        return { opfsGone, resumeKeys };
      }, { dirName: cancelDirName });
      assert.equal(cleanup.opfsGone, true, JSON.stringify(cleanup));
      assert.deepEqual(cleanup.resumeKeys, [], JSON.stringify(cleanup));
      console.log("ok: AbortSignal cancels an active receive and clears state");

      // Browser -> browser over the relay, with the receiver reloading
      // mid-transfer and resuming from durable storage.
      const relayBefore = await relayAllocCount();
      const bbSender = await openPage(context, pageURL);
      await bbSender.page.evaluate(() => {
        window.RTCPeerConnection = undefined;
      });
      const bbSent = await startGeneratedBrowserSend(
        bbSender.page,
        8 * 1024 * 1024 + 17,
        serverURL,
        serverPassword,
      );
      assert.ok(bbSent.code, JSON.stringify(bbSent));
      const bbReceiver = await openPage(context, pageURL);
      await bbReceiver.page.evaluate(() => {
        window.RTCPeerConnection = undefined;
      });
      const bbReloaded = bbReceiver.page.waitForEvent("load", { timeout: 60000 });
      await bbReceiver.page.evaluate(
        ({ code, serverURL, serverPassword }) => {
          window.__bbReloaded = false;
          window.fsend
            .receive(code, {
              server: serverURL,
              serverPassword,
              onProgress: (p) => {
                if (!window.__bbReloaded && p.transferred >= 1024 * 1024) {
                  window.__bbReloaded = true;
                  setTimeout(() => location.reload(), 0);
                }
              },
            })
            .catch(() => {});
        },
        { code: bbSent.code, serverURL, serverPassword },
      );
      await bbReloaded;
      await bbReceiver.page.waitForFunction(() => !!window.fsend, undefined, { timeout: 30000 });
      await bbReceiver.page.evaluate(() => {
        window.showDirectoryPicker = undefined;
        window.RTCPeerConnection = undefined;
      });
      const bbDownloadP = bbReceiver.page.waitForEvent("download", { timeout: 60000 });
      await bbReceiver.page.evaluate(
        ({ code, serverURL, serverPassword }) => {
          window.__bbDone = null;
          window.__bbFirst = null;
          window.fsend
            .receive(code, {
              server: serverURL,
              serverPassword,
              onProgress: (p) => {
                if (!window.__bbFirst) window.__bbFirst = p;
              },
            })
            .then((r) => {
              window.__bbDone = { ok: true, r };
            })
            .catch((e) => {
              window.__bbDone = { ok: false, error: String(e) };
            });
        },
        { code: bbSent.code, serverURL, serverPassword },
      );
      const bbDownload = await bbDownloadP;
      const bbSaved = path.join(root, "saved-b2b-resume.bin");
      await bbDownload.saveAs(bbSaved);
      assert.equal(sha256(await fs.readFile(bbSaved)), bbSent.hash);
      const bbRecvResult = await bbReceiver.page.evaluate(async () => {
        const start = Date.now();
        while (!window.__bbDone && Date.now() - start < 60000) {
          await new Promise((r) => setTimeout(r, 50));
        }
        return { done: window.__bbDone, first: window.__bbFirst };
      });
      assert.equal(bbRecvResult.done?.ok, true, JSON.stringify(bbRecvResult));
      assert.ok(
        bbRecvResult.first && bbRecvResult.first.transferred >= 1024 * 1024,
        `expected browser->browser resume offset, got ${JSON.stringify(bbRecvResult.first)}`,
      );
      const bbSendDone = await bbSender.page.evaluate(async () => {
        const start = Date.now();
        while (!window.__sendDone && Date.now() - start < 60000) {
          await new Promise((r) => setTimeout(r, 50));
        }
        return window.__sendDone;
      });
      assert.equal(bbSendDone?.ok, true, JSON.stringify(bbSendDone));
      assert.ok((await relayAllocCount()) > relayBefore, "expected relay allocations");
      await bbSender.page.close();
      await bbReceiver.page.close();
      console.log("ok: browser -> browser receiver resume over relay");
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

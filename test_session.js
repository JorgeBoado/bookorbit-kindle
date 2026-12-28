"use strict";
// A real daemon, a file:// Mesquite session, and a synthetic upstream. No credentials or external services.
const assert = require("node:assert/strict");
const fs = require("node:fs");
const http = require("node:http");
const os = require("node:os");
const path = require("node:path");
const { spawn, execFileSync } = require("node:child_process");
const { randomUUID } = require("node:crypto");
const { once } = require("node:events");
const { pathToFileURL } = require("node:url");
const { chromium } = require("playwright-core");
const arm = process.env.BOOKORBIT_SESSION_ARM === "1";
const binary =
  process.env.BOOKORBIT_DAEMON ||
  path.join(
    __dirname,
    arm ? "dist/bookorbit/bin/bookorbitd" : "dist/bookorbitd-host",
  );
const executablePath =
  process.env.CHROME_BIN ||
  ["/usr/bin/google-chrome", "/usr/bin/chromium"].find((f) => fs.existsSync(f));

async function main() {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), "bo-session-"));
  const data = path.join(root, "user"),
    ui = path.join(root, "ui");
  const state = () =>
    JSON.parse(fs.readFileSync(path.join(data, "state.json")));
  const config = () =>
    JSON.parse(fs.readFileSync(path.join(data, "config.json")));
  const session = randomUUID(),
    sessionFile = path.join(root, "session");
  const fakeBook = path.join(root, "synthetic.epub");
  let browser, processHandle, upstream;
  let outage = false,
    access = "first",
    refresh = "r1",
    expired = true,
    renewals = 0,
    transfers = 0;
  const writes = [],
    errors = [];
  const book = {
    id: 10,
    title: "Prueba sin red",
    description: "Edición local",
    authors: ["Autora"],
    files: [{ id: 101, format: "epub", role: "primary" }],
  };
  async function stop() {
    if (
      !processHandle ||
      processHandle.exitCode !== null ||
      processHandle.signalCode !== null
    )
      return;
    const exited = once(processHandle, "exit");
    processHandle.kill("SIGTERM");
    const timer = setTimeout(() => processHandle.kill("SIGKILL"), 5000);
    try {
      await exited;
    } finally {
      clearTimeout(timer);
    }
  }
  async function start() {
    const args = [
      "-addr",
      "127.0.0.1:0",
      "-session-file",
      sessionFile,
      "-data",
      data,
      "-cache",
      path.join(root, "cache"),
    ];
    processHandle = arm
      ? spawn("qemu-arm-static", [binary, ...args])
      : spawn(binary, args);
    const local = await new Promise((resolve, reject) => {
      const timer = setTimeout(
        () => reject(new Error("Local server did not start")),
        10000,
      );
      processHandle.once("error", reject);
      processHandle.once("exit", () => {
        clearTimeout(timer);
        reject(new Error("Daemon stopped before listening"));
      });
      processHandle.stderr.on("data", (chunk) => {
        const match = /listening on (127\.0\.0\.1:\d+)/.exec(String(chunk));
        if (match) {
          clearTimeout(timer);
          resolve("http://" + match[1]);
        }
      });
    });
    // Only the port changes, so parallel CI jobs never use an existing local service.
    const source = fs.readFileSync(path.join(__dirname, "ui/app.js"), "utf8");
    fs.writeFileSync(
      path.join(ui, "app.js"),
      source.replace("http://127.0.0.1:4242", local),
    );
    return local;
  }
  try {
    fs.cpSync(path.join(__dirname, "ui"), ui, { recursive: true });
    fs.writeFileSync(sessionFile, session, { mode: 0o600 });
    fs.writeFileSync(
      path.join(ui, "session.js"),
      "window.BOOKORBIT_LOCAL_SESSION=" + JSON.stringify(session) + ";",
    );
    execFileSync(
      "python3",
      [
        "-c",
        "from test_e2e import make_sample_epub; import sys; make_sample_epub(sys.argv[1])",
        fakeBook,
      ],
      { cwd: __dirname },
    );
    upstream = http.createServer(async (req, res) => {
      const url = new URL(req.url, "http://localhost");
      const route = url.pathname.replace("/api/v1/", "");
      const send = (code, v = {}) => {
        res.writeHead(code, { "Content-Type": "application/json" });
        res.end(JSON.stringify(v));
      };
      try {
        let raw = "";
        for await (const chunk of req) raw += chunk;
        const body = raw ? JSON.parse(raw) : null;
        if (outage) return send(503);
        if (route === "auth/login") {
          assert.equal(body.username, "reader");
          if (body.password !== "demo") return send(401);
          return send(200, { accessToken: access, refreshToken: refresh });
        }
        if (route === "auth/refresh") {
          assert.deepEqual(body, { refreshToken: refresh });
          if (++renewals === 1) return send(503);
          access = "access-" + renewals;
          refresh = "refresh-" + renewals;
          expired = false;
          return send(200, { accessToken: access, refreshToken: refresh });
        }
        if (
          req.headers.authorization !== "Bearer " + access ||
          (expired && route !== "auth/me")
        )
          return send(401);
        if (route === "auth/me")
          return send(200, { id: 5, username: "reader" });
        if (route === "books/query")
          return send(200, {
            items: [book],
            total: 1,
            page: 0,
            size: body.pagination.size,
          });
        if (route === "libraries")
          return send(200, [{ id: 9, name: "Principal" }]);
        if (route === "books/10") return send(200, book);
        if (route === "books/files/101/download") {
          transfers++;
          res.writeHead(200, { "Content-Type": "application/epub+zip" });
          res.end(fs.readFileSync(fakeBook));
          return;
        }
        if (route === "reading-progress" && req.method === "GET")
          return send(200, { items: [] });
        if (route === "reading-progress" && req.method === "PUT") {
          assert.equal(body.writes.length, 1);
          const w = body.writes[0];
          assert.equal(w.fileId, 101);
          writes.push(w);
          return send(200, {
            results: [
              {
                fileId: w.fileId,
                status: "saved",
                progress: {
                  fileId: w.fileId,
                  percentage: w.percentage,
                  text: { ...w.text, updatedAt: w.editedAt },
                },
              },
            ],
          });
        }
        throw new Error("Unexpected route " + route);
      } catch (error) {
        errors.push(error.message);
        return send(500);
      }
    });
    upstream.listen(0, "127.0.0.1");
    await once(upstream, "listening");
    const server = "http://127.0.0.1:" + upstream.address().port;
    let local = await start();
    browser = await chromium.launch({ executablePath, headless: true });
    const page = await browser.newPage({
      viewport: { width: 758, height: 1024 },
    });
    page.setDefaultTimeout(10000);
    page.on("pageerror", (err) => errors.push(err.message));
    await page.route("**/*", (route) => {
      const url = route.request().url();
      if (url.startsWith("file://")) return route.continue();
      if (!url.startsWith(local + "/")) {
        errors.push("unexpected non-local request");
        return route.abort();
      }
      if (url.startsWith(local + "/api/update"))
        return route.fulfill({
          json: { available: false },
          headers: { "Access-Control-Allow-Origin": "null" },
        });
      return route.continue();
    });
    const readerURL = pathToFileURL(path.join(ui, "index.html")).href;
    await page.goto(readerURL);
    await page.fill("#cfg-url", server);
    await page.fill("#cfg-user", "reader");
    await page.fill("#cfg-pass", "demo");
    await page.click("#btn-do-login");
    await page.waitForSelector("#home-grid .book-tile");
    assert.equal(renewals, 2);
    assert.equal(config().refreshToken, refresh);
    await page.click("#btn-settings-top");
    await page.click("#open-server");
    await page.click("#cfg-account-toggle");
    await page.fill("#cfg-pass", "bad");
    await page.click("#btn-do-login");
    await page.waitForFunction(() =>
      document.querySelector("#cfg-status").textContent.includes("Error"),
    );
    assert.equal(config().refreshToken, refresh);
    await page.click("#cfg-check");
    await page.waitForFunction(() =>
      document.querySelector("#cfg-status").textContent.includes("verificada"),
    );
    console.log(
      "Session recovered after 401 and transient refresh failure; rejected replacement kept the verified account",
    );
    await page.click('[data-tab="home"]');
    await page.click("#home-grid .book-tile");
    await page.click("#detail-primary-btn");
    await page.waitForSelector("#epub-columns h1");
    assert.equal(transfers, 1);
    outage = true;
    const localWrite = page.waitForResponse(
      (r) =>
        r.request().method() === "POST" &&
        r.url().includes("/api/sync/progress?sync=0"),
    );
    await page.click("#epub-tap-right");
    assert.equal((await (await localWrite).json()).savedLocal, true);
    await page.click("#epub-tap-center");
    const pending = page.waitForResponse(
      (r) =>
        r.request().method() === "POST" &&
        r.url().includes("/api/sync/progress?sync=1"),
    );
    await page.click("#epub-back-btn");
    const saved = await (await pending).json();
    assert.equal(saved.savedLocal, true);
    assert.equal(saved.syncedRemote, false);
    await page.waitForSelector("#offline-pill");
    const position = Object.values(state().progress)[0];
    assert.ok(position.dirty && position.percentage > 0 && position.cfi);
    assert.equal(writes.length, 0);
    await page.click('[data-tab="downloads"]');
    await page.click("#dl-grid .book-tile");
    await page.click("#detail-primary-btn");
    await page.waitForSelector("#epub-columns h1", { state: "attached" });
    assert.match(
      await page.getAttribute("#epub-columns", "style"),
      /translate3d\(-/,
    );
    console.log(
      "Downloaded a real EPUB, read while disconnected and resumed at the saved text",
    );
    await page.goto("about:blank");
    await stop();
    expired = true;
    outage = false;
    local = await start();
    await page.goto(readerURL);
    await page.waitForSelector("#home-grid .book-tile");
    const flushed = page.waitForResponse(
      (r) =>
        r.request().method() === "POST" && r.url().includes("/api/sync/flush"),
    );
    await page.click("#btn-sync-top");
    assert.equal((await (await flushed).json()).pendingSync, 0);
    await page.waitForFunction(() =>
      document.querySelector("#sync-badge").classList.contains("hidden"),
    );
    assert.equal(renewals, 3);
    assert.equal(writes.length, 1);
    assert.equal(writes[0].text.cfi, position.cfi);
    assert.equal(config().refreshToken, refresh);
    assert.equal(Object.values(state().progress)[0].dirty, false);
    assert.deepEqual(errors, []);
    console.log(
      "Daemon restart, rotation and pending sync succeeded exactly once (" +
        (arm ? "ARMv7" : "host") +
        ")",
    );
  } finally {
    if (browser) await browser.close();
    await stop();
    if (upstream) upstream.close();
    fs.rmSync(root, { recursive: true, force: true });
  }
}
main().catch((e) => {
  console.error(e);
  process.exitCode = 1;
});

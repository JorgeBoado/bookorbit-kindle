"use strict";
// Real layout and DOM events with a synthetic catalog. No account or network required.
const { chromium } = require("playwright-core");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const executablePath =
  process.env.CHROME_BIN ||
  ["/usr/bin/google-chrome", "/usr/bin/chromium"].find((p) => fs.existsSync(p));
const catalog = Array.from({ length: 22 }, (_, i) => ({
  id: i + 1,
  fileId: i + 101,
  title: "La memoria de los días y las noches de verano " + (i + 1),
  authors: ["Lucía López Álvarez"],
  seriesName: "El regreso de los viajeros",
  seriesIndex: i + 1,
  format: i % 2 ? "pdf" : "epub",
  progress: 25,
  readStatus: "reading",
  supported: true,
  downloaded: true,
  description: "Una novela de prueba. ".repeat(20),
}));
const libraries = Array.from({ length: 8 }, (_, i) => ({
  id: i + 1,
  name: "Mis libros favoritos " + (i + 1),
}));
const chapter = {
  index: 0,
  startPct: 0,
  endPct: 60,
  spineCount: 2,
  title: "Capítulo inicial",
  html:
    '<p><a href="#" data-epub-spine="1"><em>Ir a las notas</em></a></p>' +
    "<p>Texto para el lector de prueba. Un lugar de la Mancha.</p>".repeat(90),
};
const replies = {
  "/api/local/101/epub/meta": {
    meta: {
      linearCount: 1,
      spine: [{ cfiStep: 4 }, { cfiStep: 2 }],
      toc: [{ spineIndex: 1, title: "Notas" }],
    },
  },
  "/api/local/101/epub/chapter/0": chapter,
  "/api/local/101/epub/chapter/1": {
    index: 1,
    startPct: 60,
    endPct: 100,
    spineCount: 2,
    title: "Notas",
    html: "<p>Nota final del texto</p>",
  },
  "/api/local/102/pdf/meta": {
    meta: { pageCount: 20, toc: [{ page: 4, title: "Anexo" }] },
  },
  "/api/sync/progress": { savedLocal: true, syncedRemote: true },
  "/api/health": { hasAuth: true, downloads: catalog.length, viewMode: "grid" },
  "/api/home": {
    online: true,
    libraries,
    continueReading: catalog.slice(0, 4),
    recent: catalog.slice(0, 6),
  },
  "/api/config": {
    hasToken: true,
    username: "test",
    serverUrl: "https://example.test",
    reader: {},
    lockscreen: {},
  },
  "/api/stats": {
    today: { seconds: 0, pages: 0 },
    week: { seconds: 0, pages: 0 },
  },
  "/api/libraries": { items: libraries },
  "/api/collections": {
    items: libraries.map((x) => ({
      ...x,
      description: "Una colección de prueba",
    })),
  },
  "/api/downloads": { items: catalog },
  "/api/update": { available: false },
  "/api/marks": { items: [] },
};
async function respond(route) {
  const url = new URL(route.request().url()),
    p = url.pathname;
  if (url.hostname !== "kindle.test") return route.abort();
  if (p.includes("/pdf/page/"))
    return route.fulfill({
      contentType: "image/png",
      body: Buffer.from(
        "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=",
        "base64",
      ),
    });
  if (p === "/api/library") {
    const size = Number(url.searchParams.get("size")),
      page = Number(url.searchParams.get("page"));
    return route.fulfill({
      json: {
        online: true,
        items: catalog.slice(page * size, (page + 1) * size),
        total: catalog.length,
        page,
        size,
      },
    });
  }
  if (p.startsWith("/api/")) return route.fulfill({ json: replies[p] || {} });
  return route.fulfill({
    path: path.join(__dirname, "ui", p === "/" ? "index.html" : p),
  });
}
async function run() {
  const browser = await chromium.launch({ executablePath, headless: true });
  const failures = [];
  try {
    for (const [width, height] of [
      [1236, 1648],
      [1264, 1540],
      [1072, 1448],
      [758, 1024],
      [600, 800],
      [1024, 758],
      [1000, 1200],
    ]) {
      const page = await browser.newPage({
        viewport: { width, height },
        locale: "es-ES",
      });
      page.setDefaultTimeout(4000);
      page.on("pageerror", (err) => failures.push(err.message));
      await page.route("**/*", respond);
      await page.goto("http://kindle.test/");
      await page.waitForSelector("#hero-slot");
      await page.evaluate(() => document.fonts.ready);
      async function inspect(name, selector) {
        await page.waitForSelector(selector);
        const info = await page.evaluate((selector) => {
          const root = document.getElementById("content"),
            pager = root.querySelector(".pager:not(.hidden)");
          const edge = pager
            ? pager.getBoundingClientRect().top
            : root.getBoundingClientRect().bottom;
          const nodes = Array.from(root.querySelectorAll(selector));
          const last = nodes[nodes.length - 1].getBoundingClientRect();
          const overflow = Math.ceil(last.bottom - edge);
          const wide = Math.max(
            0,
            ...Array.from(
              document.querySelectorAll(".topbar,.bottom-nav,.toolbar,.pager"),
            ).map((el) => el.getBoundingClientRect().right - innerWidth),
          );
          return { count: nodes.length, overflow, wide };
        }, selector);
        if (process.env.BOOKORBIT_SCREENSHOTS && width === 600)
          await page.screenshot({ path: "dist/audit/" + name + ".png" });
        if (info.overflow > 1 || info.wide > 1)
          failures.push([width, name, info]);
      }
      await inspect("Home", ".book-tile");
      await page.click('[data-tab="library"]');
      await inspect("Library", ".book-tile");
      assert.equal(await page.locator("#lib-picker option").count(), 9);
      await page.selectOption("#lib-picker", "8");
      await page.click("#lib-next");
      await page.waitForFunction(() =>
        document.querySelector("#lib-pager").textContent.includes("2 /"),
      );
      await page.click("#btn-view-toggle");
      await inspect("List", ".book-row");
      const seen = [];
      do {
        const titles = await page.locator(".row-title").allTextContents();
        seen.push(...titles);
        if (await page.isDisabled("#lib-next")) break;
        await page.keyboard.press("PageDown");
        await page.waitForFunction(
          (title) =>
            document.querySelector(".row-title")?.textContent === title,
          catalog[seen.length].title,
        );
      } while (seen.length < catalog.length);
      assert.deepEqual(
        seen,
        catalog.map((b) => b.title),
      );
      await page.keyboard.press("PageUp");
      await page.waitForFunction(
        () => !document.querySelector("#lib-next").disabled,
      );
      await page.click('[data-tab="collections"]');
      await inspect("Collections", ".list-card");
      await page.click('[data-tab="downloads"]');
      await inspect("Downloads", ".book-row");
      await page.click("#btn-view-toggle");
      await inspect("Offline grid", ".book-tile");
      await page.locator(".book-tile").first().click();
      await page.click("#detail-delete-btn");
      await page.click("#delete-cancel");
      await page.click("#detail-close-btn");
      for (const [index, mode] of [
        [0, "epub"],
        [1, "pdf"],
      ]) {
        await page.locator(".book-tile").nth(index).click();
        await page.click("#detail-primary-btn");
        if (mode === "epub") {
          const note = page.locator("#epub-columns a em");
          await note.waitFor();
          const rect = await note.boundingBox();
          await page.mouse.click(rect.x + 8, rect.y + rect.height / 2);
          await page.waitForSelector("#epub-columns:has-text('Nota final')");
          await page.click("#epub-tap-center");
          await page.click("#epub-sync-btn");
          const sent = page.waitForRequest((r) =>
            r.url().includes("/api/sync/progress"),
          );
          await page.click("#syncNow");
          const progress = (await sent).postDataJSON();
          assert.equal(progress.chapterIndex, 0);
          assert.equal(progress.percentage, 0);
          assert.ok(progress.cfi.includes("/6/4!"), progress.cfi);
          await page.click("#epub-tap-center");
          await page.click("#epub-sync-btn");
          await page.click("#jump");
          await note.waitFor();
        } else {
          await page.waitForSelector("#pdf-img[src]");
          await page.route(
            "**/pdf/page/2?**",
            (route) => route.fulfill({ status: 503, body: "retry" }),
            { times: 1 },
          );
          const saved = [];
          page.on("request", (r) => {
            if (
              r.url().includes("/api/sync/progress") &&
              r.postDataJSON().format === "pdf"
            )
              saved.push(r.postDataJSON().page);
          });
          await page.click("#pdf-tap-right");
          await page.waitForSelector("#pdf-retry");
          assert.deepEqual(saved, []);
          assert.match(await page.getAttribute("#pdf-img", "src"), /page\/1\?/);
          const sent = page.waitForRequest(
            (r) =>
              r.url().includes("/api/sync/progress") &&
              r.postDataJSON().format === "pdf",
          );
          await page.click("#pdf-retry");
          assert.equal((await sent).postDataJSON().page, 2);
          assert.match(await page.getAttribute("#pdf-img", "src"), /page\/2\?/);
        }
        if (mode === "epub") await page.click("#epub-tap-right");
        await page.click("#" + mode + "-tap-center");
        await page.waitForSelector("#" + mode + "-back-btn");
        const clipped = await page
          .locator("#" + mode + "-view button:visible")
          .evaluateAll((buttons) =>
            buttons
              .filter((b) => b.getBoundingClientRect().right > innerWidth + 1)
              .map((b) => b.id),
          );
        if (clipped.length) failures.push([width, mode, clipped]);
        await page.click("#" + mode + "-back-btn");
        await page.waitForSelector("#dl-grid .book-tile");
      }
      await page.click("#btn-settings-top");
      await page.click("#open-server");
      await page.click("#cfg-check");
      await page.waitForFunction(() =>
        document
          .querySelector("#cfg-status")
          .textContent.includes("verificada"),
      );
      await page.close();
    }
    assert.deepEqual(failures, []);
    console.log("Catalog and settings fit all tested viewports");
  } finally {
    await browser.close();
  }
}
run().catch((e) => {
  console.error(e);
  process.exitCode = 1;
});

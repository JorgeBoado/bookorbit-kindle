#!/usr/bin/env python3
"""Optional WebKitGTK smoke test of file:// Mesquite UI and the ARMv7 client."""

import json
from pathlib import Path
import shutil
import subprocess
import tempfile
import uuid

from test_e2e import DIST, daemon_endpoint, make_sample_epub


# Redirect only the startup GitHub check. The real local service handles all
# reader requests, including the session header, pagination and position save.
DRIVER = r"""
window.testErrors = [];
window.addEventListener("error", function(e) { testErrors.push(e.message); });
var originalOpen = XMLHttpRequest.prototype.open;
XMLHttpRequest.prototype.open = function(method, url, async) {
  return originalOpen.call(this, method, url.replace(/\/api\/update$/, "/api/health"), async);
};
window.step = 0;
var timer = setInterval(function() {
  function find(selector) { return document.querySelector(selector); }
  if (!document.body) return;
  if (step === 0 && find("#hero-slot")) {
    step++; find("[data-tab=downloads]").click();
  } else if (step === 1 && find(".book-tile")) {
    step++; find(".book-tile").click();
  } else if (step === 2 && find("#detail-modal:not(.hidden)")) {
    step++; find("#detail-primary-btn").click();
  } else if (step === 3 && find("#epub-columns").textContent.indexOf("Capítulo 1") >= 0) {
    step++; find("#epub-next-ch").click();
  } else if (step === 4 && find("#epub-columns").textContent.indexOf("Capítulo 2") >= 0) {
    step++; clearInterval(timer);
  }
}, 100);
"""
STATUS = """JSON.stringify({
  step: window.step, errors: window.testErrors, size: [innerWidth, innerHeight],
  text: document.body ? document.body.innerText.slice(0, 100) : ""
})"""


def check_reader(ui, state_path):
    # Optional desktop dependencies are only needed when this test runs.
    import gi

    gi.require_version("WebKit2", "4.1")
    gi.require_version("Gtk", "3.0")
    from gi.repository import GLib, Gtk, WebKit2

    window = Gtk.OffscreenWindow()
    window.set_default_size(1236, 1648)
    context = WebKit2.WebContext.new_ephemeral()
    web = WebKit2.WebView.new_with_context(context)
    web.get_settings().set_hardware_acceleration_policy(WebKit2.HardwareAccelerationPolicy.NEVER)
    web.get_user_content_manager().add_script(WebKit2.UserScript.new(
        DRIVER, WebKit2.UserContentInjectedFrames.TOP_FRAME,
        WebKit2.UserScriptInjectionTime.START, None, None,
    ))
    window.add(web)
    window.show_all()

    loop = GLib.MainLoop()
    last = {}
    saved = False

    def inspect(view, job):
        nonlocal saved, last
        try:
            last = json.loads(view.evaluate_javascript_finish(job).to_string())
        except GLib.Error as err:
            last = {"error": str(err)}
            return
        if last.get("errors"):
            loop.quit()
        if last.get("step") == 5:
            progress = json.loads(state_path.read_text())["progress"].get("101", {})
            if progress.get("chapterIndex") == 1 and progress.get("dirty"):
                saved = True
                loop.quit()

    def poll():
        web.evaluate_javascript(STATUS, -1, None, None, None, inspect)
        return True

    GLib.timeout_add(200, poll)
    GLib.timeout_add_seconds(15, loop.quit)
    try:
        web.load_uri((ui / "index.html").as_uri())
        loop.run()
        assert saved and last.get("size") == [1236, 1648] and not last.get("errors"), last
        print(f"WebKitGTK {WebKit2.get_major_version()}.{WebKit2.get_minor_version()} "
              "loaded file://, opened an offline EPUB and saved chapter 2 at 1236x1648")
    finally:
        window.destroy()


def run(root):
    package = Path(DIST) / "bookorbit"
    ui = root / "ui"
    shutil.copytree(package / "ui", ui)
    books = root / "books"
    books.mkdir()
    epub = books / "10_101.epub"
    make_sample_epub(epub)
    book = {
        "fileId": 101, "bookId": 10, "filePath": str(epub), "title": "Prueba sin red",
        "authors": ["Ana"], "format": "epub", "sizeBytes": epub.stat().st_size,
        "downloadedAt": "2026-01-01T10:00:00Z",
    }
    state = root / "state.json"
    state.write_text(json.dumps({"books": {"101": book}, "progress": {}}))
    session = str(uuid.uuid4())
    session_file = root / "session"
    session_file.write_text(session)
    (ui / "session.js").write_text(f'window.BOOKORBIT_LOCAL_SESSION="{session}";\n')
    proc = subprocess.Popen([
        "qemu-arm-static", str(package / "bin/bookorbitd"), "-addr", "127.0.0.1:0",
        "-session-file", str(session_file), "-data", str(root), "-cache", str(root / "cache"),
    ], stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    try:
        endpoint = daemon_endpoint(proc)
        script = ui / "app.js"
        original = script.read_text()
        assert original.count("http://127.0.0.1:4242") == 1
        script.write_text(original.replace("http://127.0.0.1:4242", endpoint))
        check_reader(ui, state)
    finally:
        proc.terminate()
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()
        proc.stdout.close()


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="bo-webkit-") as tmp:
        run(Path(tmp))

"""Execute the generated Kindle script in a synthetic, isolated filesystem."""
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

from kindle import package_update


class TestLauncher(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = root = Path(tmp.name)
        self.user = root / "mnt/us/bookorbit"
        self.local = root / "var/local/bookorbit"
        self.ui = root / "var/local/mesquite/BookOrbit"
        self.pid = root / "tmp/bookorbitd.pid"
        self.log = root / "signals"
        self.script = root / "BookOrbit.sh"
        (root / "tmp").mkdir()
        (root / "tools").mkdir()
        (self.user / "bin").mkdir(parents=True)
        (self.user / "bin/bookorbitd").write_bytes(b"fixture daemon")
        (self.user / "bin/fbink").write_bytes(b"fixture fbink")
        package_update.prepare_ui(package_update.ROOT / "ui", self.user.parent)
        subprocess.run([sys.executable, str(package_update.ROOT / "kindle/make_scriptlet.py"),
                        str(self.script)], check=True, stdout=subprocess.DEVNULL)
        text = self.script.read_text()
        # Redirect all device paths, process inspection and signals to fixtures.
        for prefix in ("/var/local", "/mnt/us", "/tmp/bookorbit", "/proc/"):
            text = text.replace(prefix, str(root) + prefix)
        text = text.replace('kill "', 'mock_signal "')
        self.assertNotIn("killall", text)
        self.script.write_text(text)
        self.uuid = "23456789-0123-4567-89ab-cdef12345678"
        self.write("proc/sys/kernel/random/uuid", self.uuid)
        self.write("proc/4321/cmdline", "mesquite\0-l\0app.bookorbit.kindle\0")
        self.write("proc/4322/cmdline", "mesquite\0-l\0app.other\0")
        self.write("proc/555/exe", "unrelated")
        self.pid.write_text("555")
        self.tool("pidof", 'if [ "$1" = mesquite ]; then echo "4321 4322"; fi')
        self.tool("mock_signal", 'echo "$1" >> "$ROOT/signals"; rm -f "$ROOT/proc/$1/exe"')
        self.tool("sqlite3", 'cat > "$ROOT/registration"')
        self.tool("nohup", r'''
case "$1" in
  */bookorbitd)
    mkdir -p "$ROOT/proc/$$"
    ln -s "$1" "$ROOT/proc/$$/exe"
    echo "start" >> "$ROOT/starts"
    ;;
esac
''')
        self.tool("cp", r'''
if [ "$FAIL_COPY" = "yes" ] && [ "$1" = "$ROOT/mnt/us/bookorbit/ui/style.css" ]; then exit 1; fi
exec /bin/cp "$@"
''')

    def write(self, name, data):
        file = self.root / name
        file.parent.mkdir(parents=True, exist_ok=True)
        file.write_text(data)

    def tool(self, name, script):
        self.write("tools/" + name, "#!/bin/sh\n" + script + "\n")
        (self.root / "tools" / name).chmod(0o755)

    def launch(self, fail=False):
        env = dict(os.environ, PATH=f"{self.root}/tools:/usr/bin:/bin", ROOT=str(self.root),
                   FAIL_COPY="yes" if fail else "no")
        result = subprocess.run(["sh", str(self.script)], env=env, capture_output=True, timeout=20)
        self.assertEqual(result.returncode == 0, not fail, result.stderr)
        self.assertFalse((self.root / "tmp/bookorbit-launch").exists())

    def test_launch_reuse_and_recovery(self):
        # Even a power loss between creating the lock and writing the PID
        # must leave the next launch usable.
        (self.root / "tmp/bookorbit-launch").mkdir()
        self.launch()
        first = self.pid.read_text().strip()
        self.assertNotEqual(first, "555")
        self.assertEqual(self.log.read_text().split(), ["4321"])
        self.assertIn("COMMIT;", (self.root / "registration").read_text())
        self.assertIn(self.uuid, (self.ui / "session.js").read_text())
        self.assertNotIn(self.uuid, (self.user / "ui/session.js").read_text())
        inode = (self.ui / "app.js").stat().st_ino
        self.launch()
        self.assertEqual((self.ui / "app.js").stat().st_ino, inode)
        self.assertEqual((self.root / "starts").read_text().split(), ["start"])
        # An interrupted upgrade left the previous directory out of place.
        self.ui.rename(self.local / "ui.previous")
        (self.user / "ui/style.css").write_text("new CSS")
        (self.user / "bin/bookorbitd").write_bytes(b"replacement daemon")
        self.launch(fail=True)
        self.assertEqual((self.ui / "app.js").stat().st_ino, inode)
        self.assertEqual((self.local / "bookorbitd").read_bytes(), b"fixture daemon")
        self.assertEqual(self.log.read_text().split(), ["4321"])
        (self.local / "local-session").write_text("-" * 36)
        self.launch()
        self.assertEqual(self.log.read_text().split(), ["4321", first, "4321"])
        self.assertEqual((self.ui / "style.css").read_text(), "new CSS")
        self.assertEqual((self.local / "local-session").read_text().strip(), self.uuid)
        self.assertEqual((self.local / "bookorbitd").read_bytes(), b"replacement daemon")
        self.assertEqual((self.local / "ui.previous/app.js").stat().st_ino, inode)


if __name__ == "__main__":
    unittest.main()

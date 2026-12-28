"""USB and update-package tests with a disposable Kindle volume."""
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch
import zipfile

from kindle import install, package_update


class TestInstall(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        base = Path(tmp.name)
        self.dist = base / "test distribution"
        self.root = base / "Kindle volume"
        (self.root / "documents").mkdir(parents=True)
        self.data = self.root / "bookorbit"
        self.daemon = self.dist / "bookorbit/bin/bookorbitd"
        self.pdf = self.daemon.parent / "mupdf"
        self.pdf.mkdir(parents=True)
        for name in ("mutool", "ld-musl-armhf.so.1", "libmupdf.so.24"):
            (self.pdf / name).write_bytes(b"fixture")
        (self.daemon.parent / "fbink").write_bytes(b"fbink")
        self.daemon.write_bytes(b"\x7fELF\x01\x01" + bytes(12) + b"\x28\x00")
        (self.dist / "BookOrbit.sh").write_bytes(b"#!/bin/sh\nexit 0\n")
        package_update.prepare_ui(package_update.ROOT / "ui", self.dist)
        self.ui = self.dist / "bookorbit/ui"
        self.archive = self.dist / "local.zip"

    def seed(self):
        self.originals = {
            "bookorbit/config.json": b'{"username":"fixture"}',
            "bookorbit/state.json": b'{"books":{}}',
            "bookorbit/books/saved.epub": b"offline",
            "bookorbit/marks/1.json": b"[]",
            "bookorbit/covers/2.jpg": b"cover",
            "bookorbit/bin/bookorbitd": b"old",
            "documents/BookOrbit.sh": b"launcher",
            "bookorbit/ui/app.js": b"original",
        }
        for name, value in self.originals.items():
            dest = self.root / name
            dest.parent.mkdir(parents=True, exist_ok=True)
            dest.write_bytes(value)

    def test_new_and_existing_install(self):
        self.assertIsNone(install.install(self.dist, self.root))
        self.assertTrue(install.valid_pdf_bundle(self.data / "bin/mupdf"))
        self.assertIn('"username": ""', (self.data / "config.json").read_text())
        self.seed()
        previous = install.install(self.dist, self.root)
        for name, value in self.originals.items():
            changed = name.startswith(("documents/", "bookorbit/bin/", "bookorbit/ui/"))
            self.assertEqual(((previous if changed else self.root) / name).read_bytes(), value)
        self.assertEqual((self.data / "ui/app.js").read_bytes(), (self.ui / "app.js").read_bytes())

    def test_same_size_pdf_repair_and_preservation(self):
        install.install(self.dist, self.root)
        tool = self.data / "bin/mupdf/mutool"
        original = (self.pdf / "mutool").read_bytes()
        damaged = b"x" * len(original)
        tool.write_bytes(damaged)
        previous = install.install(self.dist, self.root)
        self.assertEqual(tool.read_bytes(), original)
        self.assertEqual((previous / "bookorbit/bin/mupdf/mutool").read_bytes(), damaged)
        previous = install.install(self.dist, self.root)
        self.assertFalse((previous / "bookorbit/bin/mupdf").exists())

    def test_copy_failure_and_incomplete_distribution(self):
        self.seed()
        with patch.object(install, "copy_verified", side_effect=OSError("disk full")):
            with self.assertRaises(OSError):
                install.install(self.dist, self.root)
        (self.pdf / "mutool").unlink()
        with self.assertRaises(ValueError):
            install.install(self.dist, self.root)
        for name, value in self.originals.items():
            self.assertEqual((self.root / name).read_bytes(), value)

    def test_rollback_after_replacing_multiple_components(self):
        self.seed()
        rename = Path.rename
        def fail_final_move(source, dest):
            if ".install-" in str(source) and dest == self.root / "documents/BookOrbit.sh":
                raise OSError("injected final rename failure")
            return rename(source, dest)
        with patch.object(Path, "rename", fail_final_move):
            with self.assertRaisesRegex(OSError, "injected"):
                install.install(self.dist, self.root)
        for name, value in self.originals.items():
            self.assertEqual((self.root / name).read_bytes(), value)
        self.assertFalse((self.data / "bin/mupdf").exists())
        self.assertFalse((self.data / "bin/fbink").exists())
        self.assertFalse(list(self.data.glob(".install-*")))

    def test_package_manifest_reproducibility_and_rejection(self):
        first = package_update.package_update(self.dist, self.archive)
        self.assertEqual(package_update.package_update(self.dist, self.archive), first)
        with zipfile.ZipFile(self.archive) as z:
            self.assertEqual(len(z.namelist()), 12)
            self.assertEqual(set(z.namelist()), set(package_update.client_files(self.dist)))
            self.assertEqual(z.getinfo("documents/BookOrbit.sh").external_attr >> 16, 0o100755)
        previous = self.archive.read_bytes()
        for name, value in [("extra", b"unrelated"), ("app.js", b"changed"),
                            ("session.js", b"window.BOOKORBIT_LOCAL_SESSION='sample';")]:
            with self.subTest(name=name):
                (self.ui / name).write_bytes(value)
                with self.assertRaises(ValueError):
                    package_update.package_update(self.dist, self.archive)
                self.assertEqual(self.archive.read_bytes(), previous)
                package_update.prepare_ui(package_update.ROOT / "ui", self.dist)
        self.daemon.write_bytes(b"desktop build")
        with self.assertRaises(ValueError):
            package_update.package_update(self.dist, self.archive)


if __name__ == "__main__":
    unittest.main()

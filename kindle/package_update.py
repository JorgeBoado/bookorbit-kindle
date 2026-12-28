"""Pack only BookOrbit-owned code and UI for existing ARMv7 installations."""
import argparse
import hashlib
from pathlib import Path
import re
import shutil
import tempfile
import zipfile

ROOT = Path(__file__).resolve().parents[1]
DIST = ROOT / "dist"
UI_FILES = {
    "config.xml", "index.html", "app.js", "session.js", "style.css",
    "assets/inter.ttf", "assets/inter-OFL.txt",
    "assets/libre-baskerville.ttf", "assets/libre-baskerville-OFL.txt",
}
MAX_UPDATE = 24 << 20
MAX_UNPACKED = 32 << 20


def ui_digest(ui):
    digest = hashlib.sha256()
    for name in sorted(UI_FILES):
        digest.update(name.encode("utf-8"))
        digest.update(b"\0")
        digest.update(hashlib.sha256((ui / name).read_bytes()).digest())
    return digest.hexdigest()


def validate_ui(ui, *, staged):
    expected = UI_FILES | ({".version"} if staged else set())
    actual = set()
    for path in ui.rglob("*"):
        if path.is_symlink() or not (path.is_dir() or path.is_file()):
            raise ValueError(f"Unexpected UI entry: {path.name}")
        if path.is_file():
            if not path.stat().st_size:
                raise ValueError(f"Empty UI entry: {path.name}")
            actual.add(path.relative_to(ui).as_posix())
    if actual != expected:
        raise ValueError(f"UI manifest mismatch: {sorted(actual ^ expected)}")
    if b"BOOKORBIT_LOCAL_SESSION" in (ui / "session.js").read_bytes():
        raise ValueError("Expected the unconfigured Mesquite session placeholder")
    if staged and (ui / ".version").read_text().strip() != ui_digest(ui):
        raise ValueError("UI changed after build. Rebuild before packaging.")


def prepare_ui(source, dist):
    validate_ui(source, staged=False)
    target = dist / "bookorbit/ui"
    target.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=target.parent) as tmp:
        stage = Path(tmp) / "ui"
        shutil.copytree(source, stage)
        (stage / ".version").write_text(ui_digest(stage) + "\n")
        validate_ui(stage, staged=True)
        previous = Path(tmp) / "old"
        if target.exists():
            target.rename(previous)
        try:
            stage.rename(target)
        except BaseException:
            if previous.exists():
                previous.rename(target)
            raise


def client_files(dist):
    ui = dist / "bookorbit/ui"
    daemon = dist / "bookorbit/bin/bookorbitd"
    launcher = dist / "BookOrbit.sh"
    validate_ui(ui, staged=True)
    with daemon.open("rb") as stream:
        header = stream.read(20)
    if header[:6] != b"\x7fELF\x01\x01" or header[18:20] != b"\x28\x00":
        raise ValueError("Expected little-endian 32-bit ARM ELF")
    if not launcher.read_bytes().startswith(b"#!/bin/sh\n"):
        raise ValueError("Expected a Kindle launcher with Unix line endings")
    files = {"documents/BookOrbit.sh": launcher, "bookorbit/bin/bookorbitd": daemon}
    for name in sorted(UI_FILES | {".version"}):
        files["bookorbit/ui/" + name] = ui / name
    if sum(f.stat().st_size for f in files.values()) > MAX_UNPACKED:
        raise ValueError("Unpacked update exceeds the Kindle limit")
    return files


def package_update(dist, target):
    files = client_files(dist)
    if target.suffix != ".zip":
        raise ValueError("Expected a .zip output file")
    target.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=target.parent) as tmp:
        archive = Path(tmp) / "client.zip"
        with zipfile.ZipFile(archive, "w") as out:
            for name, file in files.items():
                entry = zipfile.ZipInfo(name)
                entry.create_system = 3
                executable = name in ("documents/BookOrbit.sh", "bookorbit/bin/bookorbitd")
                entry.external_attr = (0o100755 if executable else 0o100644) << 16
                out.writestr(entry, file.read_bytes(), compress_type=zipfile.ZIP_DEFLATED)
        if archive.stat().st_size > MAX_UPDATE:
            raise ValueError("Compressed update exceeds the Kindle limit")
        with zipfile.ZipFile(archive) as check:
            if check.testzip() is not None or set(check.namelist()) != set(files):
                raise ValueError("Incomplete ZIP")
        archive.replace(target)
    return hashlib.sha256(target.read_bytes()).hexdigest()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--prepare-ui", action="store_true")
    mode.add_argument("--output", type=Path, help="Override the package name for local testing")
    args = parser.parse_args()
    if args.prepare_ui:
        prepare_ui(ROOT / "ui", DIST)
        return
    version = re.search(r'const kindleVersion = "(v[0-9.]+)"', (ROOT / "backend/update.go").read_text())[1]
    target = args.output or DIST / f"bookorbit-kindle-{version}-update-armhf.zip"
    print(package_update(DIST, target), target.name)


if __name__ == "__main__":
    main()

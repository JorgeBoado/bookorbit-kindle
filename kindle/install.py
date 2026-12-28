"""Install a local build onto a mounted Kindle, staging all changes first."""
import filecmp
import json
import os
from pathlib import Path
import shutil
import sys
import tempfile

if __package__:
    from .package_update import client_files
else:
    from package_update import client_files


def default_config():
    return {
        "serverUrl": "", "authMode": "password", "apiKey": "", "username": "",
        "accessToken": "", "refreshToken": "", "deviceLabel": "Kindle",
        "reader": {
            "fontFamily": "serif", "fontSize": 40, "lineHeight": 1.58,
            "marginX": 56, "marginY": 40, "pdfCrop": True, "pdfDpi": 170,
            "pdfZoom": 100, "viewMode": "grid",
        },
    }


def populated(path):
    return path.is_file() and path.stat().st_size > 0


def valid_pdf_bundle(bundle):
    return (populated(bundle / "mutool") and populated(bundle / "ld-musl-armhf.so.1")
            and any(populated(p) for p in bundle.glob("libmupdf.so.*")))


def copy_verified(src, dst):
    dst.parent.mkdir(parents=True, exist_ok=True)
    with src.open("rb") as reader, dst.open("xb") as writer:
        shutil.copyfileobj(reader, writer)
        writer.flush()
        os.fsync(writer.fileno())
    if not filecmp.cmp(src, dst, shallow=False):
        raise OSError(f"Could not verify {dst.name}")


def commit(stage, root, names):
    # All paths stay on the Kindle volume. Keep the old client available
    # for recovery even if a disconnect prevents completing rollback.
    backup = Path(tempfile.mkdtemp(prefix=".previous-", dir=root / "bookorbit"))
    changes = []
    try:
        for name in names:
            source, dest, old = stage / name, root / name, backup / name
            old.parent.mkdir(parents=True, exist_ok=True)
            had_old = dest.exists()
            if had_old:
                dest.rename(old)
            changes.append((source, dest, old, had_old))
            source.rename(dest)
    except BaseException as exc:
        failed = []
        for source, dest, old, had_old in reversed(changes):
            try:
                if dest.exists():
                    dest.rename(source)
                if had_old:
                    old.rename(dest)
            except OSError:
                failed.append(dest.name)
        if failed:
            raise OSError(f"Partial rollback ({failed}). Check the previous client in {backup}") from exc
        shutil.rmtree(backup)
        raise
    if not any(had_old for _, _, _, had_old in changes):
        shutil.rmtree(backup)
        return None
    return backup


def install(dist, root):
    if not (root / "documents").is_dir():
        raise ValueError("Kindle mount not found")
    files = client_files(dist)
    pdf = Path("bookorbit/bin/mupdf")
    fbink = Path("bookorbit/bin/fbink")
    if not valid_pdf_bundle(root / pdf) and not valid_pdf_bundle(dist / pdf):
        raise ValueError("MuPDF missing or incomplete. Build the full installation first.")
    if not populated(dist / fbink) and not populated(root / fbink):
        raise ValueError("FBInk missing. Build the full installation first.")
    names = ["bookorbit/ui", "bookorbit/bin/bookorbitd"]
    if valid_pdf_bundle(dist / pdf):
        sources = [p for p in (dist / pdf).rglob("*") if p.is_file()]
        if any(not populated(root / p.relative_to(dist)) or
               (root / p.relative_to(dist)).stat().st_size != p.stat().st_size for p in sources):
            for src in sources:
                files[src.relative_to(dist).as_posix()] = src
            names.append(pdf)
    for name in (fbink, Path("bookorbit/bin/fbink.revision")):
        if populated(dist / name):
            files[name.as_posix()] = dist / name
            names.append(name)
    data = root / "bookorbit"
    for folder in ("bin", "books", "covers"):
        (data / folder).mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=data, prefix=".install-") as tmp:
        stage = Path(tmp)
        for name, src in files.items():
            copy_verified(src, stage / name)
        config = Path("bookorbit/config.json")
        if not (root / config).exists():
            (stage / config).write_text(json.dumps(default_config(), indent=2) + "\n")
            names.append(config)
        names.append("documents/BookOrbit.sh")
        return commit(stage, root, names)


if __name__ == "__main__":
    try:
        previous = install(Path(sys.argv[1]), Path(sys.argv[2]))
        if previous:
            print(f"Previous client saved in {previous}")
    except (OSError, ValueError) as error:
        sys.exit(f"Installation failed: {error}")

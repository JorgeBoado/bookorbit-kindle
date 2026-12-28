#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
DIST_DIR="$ROOT_DIR/dist"

detect_kindle_mount() {
  if [ -n "${1:-}" ]; then
    echo "$1"
    return
  fi
  for candidate in \
    "/run/media/${USER:-root}/Kindle" \
    "/media/${USER:-root}/Kindle" \
    "/mnt/kindle" \
    "/Volumes/Kindle"; do
    if [ -d "$candidate/documents" ]; then
      echo "$candidate"
      return
    fi
  done
  echo ""
}

KINDLE_MOUNT="$(detect_kindle_mount "${1:-}")"

if [ -z "$KINDLE_MOUNT" ] || [ ! -d "$KINDLE_MOUNT/documents" ]; then
  echo "ERROR: Kindle mount not found."
  echo "Usage: $0 /path/to/Kindle"
  exit 1
fi

if [ ! -f "$DIST_DIR/BookOrbit.sh" ] || [ ! -f "$DIST_DIR/bookorbit/bin/bookorbitd" ]; then
  echo "ERROR: Run ./build.sh first."
  exit 1
fi

echo "==> Installing BookOrbit for Kindle to $KINDLE_MOUNT ..."
python3 "$ROOT_DIR/kindle/install.py" "$DIST_DIR" "$KINDLE_MOUNT"

sync
echo "==> Installation complete!"
echo "    - Launcher: $KINDLE_MOUNT/documents/BookOrbit.sh"
echo "    - Config:   $KINDLE_MOUNT/bookorbit/config.json"
echo "    Safely eject your Kindle and tap 'BookOrbit' in your Kindle library."

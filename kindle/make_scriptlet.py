#!/usr/bin/env python3
"""Generate BookOrbit.sh Kindle scriptlet with crisp embedded e-ink cover PNG icon."""
import base64
import math
import os
import struct
import sys
import zlib


def make_png_gray(w: int, h: int, pixels: bytearray) -> bytes:
    def chunk(tag: bytes, data: bytes) -> bytes:
        return struct.pack(">I", len(data)) + tag + data + struct.pack(">I", zlib.crc32(tag + data) & 0xFFFFFFFF)

    raw = bytearray()
    for y in range(h):
        raw.append(0)
        row_start = y * w
        raw.extend(pixels[row_start : row_start + w])

    ihdr = struct.pack(">IIBBBBB", w, h, 8, 0, 0, 0, 0)  # 8-bit grayscale
    return b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", ihdr) + chunk(b"IDAT", zlib.compress(bytes(raw), 9)) + chunk(b"IEND", b"")


def render_bookorbit_icon() -> bytes:
    # 300x450 crisp e-ink cover: orbital rings + centered open book + subtle frame
    w, h = 300, 450
    px = bytearray([255] * (w * h))

    def set_px(x: int, y: int, val: int):
        if 0 <= x < w and 0 <= y < h:
            if val < px[y * w + x]:
                px[y * w + x] = val

    def fill_rect(x0, y0, x1, y1, val):
        for y in range(max(0, y0), min(h, y1)):
            for x in range(max(0, x0), min(w, x1)):
                set_px(x, y, val)

    def draw_circle(cx, cy, r, thickness, val):
        r_out = r + thickness / 2.0
        r_in = max(0.0, r - thickness / 2.0)
        for y in range(max(0, int(cy - r_out - 2)), min(h, int(cy + r_out + 2))):
            for x in range(max(0, int(cx - r_out - 2)), min(w, int(cx + r_out + 2))):
                d = math.hypot(x - cx, y - cy)
                if r_in <= d <= r_out:
                    set_px(x, y, val)

    def fill_circle(cx, cy, r, val):
        for y in range(max(0, int(cy - r - 1)), min(h, int(cy + r + 1))):
            for x in range(max(0, int(cx - r - 1)), min(w, int(cx + r + 1))):
                if math.hypot(x - cx, y - cy) <= r:
                    set_px(x, y, val)

    def draw_ellipse_rot(cx, cy, rx, ry, angle_deg, thickness, val):
        ang = math.radians(angle_deg)
        ca, sa = math.cos(ang), math.sin(ang)
        steps = 720
        for i in range(steps):
            t = 2.0 * math.pi * i / steps
            ex = rx * math.cos(t)
            ey = ry * math.sin(t)
            x = cx + ex * ca - ey * sa
            y = cy + ex * sa + ey * ca
            fill_circle(x, y, thickness / 2.0, val)

    # Outer editorial border
    fill_rect(14, 14, w - 14, 19, 0)
    fill_rect(14, h - 19, w - 14, h - 14, 0)
    fill_rect(14, 14, 19, h - 14, 0)
    fill_rect(w - 19, 14, w - 14, h - 14, 0)

    # Orbital emblem centered at (150, 195)
    cx, cy = 150, 195
    draw_circle(cx, cy, 86, 4.5, 0)
    draw_ellipse_rot(cx, cy, 108, 42, -26, 4.0, 0)
    fill_circle(cx + 88, cy - 42, 11, 0)  # orbiting planet dot

    # Minimal open book inside emblem
    # Left page & right page
    fill_rect(cx - 46, cy - 28, cx - 3, cy + 32, 0)
    fill_rect(cx - 41, cy - 23, cx - 7, cy + 27, 255)
    fill_rect(cx + 3, cy - 28, cx + 46, cy + 32, 0)
    fill_rect(cx + 7, cy - 23, cx + 41, cy + 27, 255)
    # Spine
    fill_rect(cx - 3, cy - 26, cx + 3, cy + 34, 0)
    # Page lines
    for ly in (-12, -2, 8, 18):
        fill_rect(cx - 34, cy + ly, cx - 13, cy + ly + 3, 60)
        fill_rect(cx + 13, cy + ly, cx + 34, cy + ly + 3, 60)

    # Clean bold bitmap title "BOOKORBIT" at bottom
    glyphs = {
        "B": ["11110", "10001", "11110", "10001", "11110"],
        "O": ["01110", "10001", "10001", "10001", "01110"],
        "K": ["10001", "10010", "11100", "10010", "10001"],
        "R": ["11110", "10001", "11110", "10010", "10001"],
        "I": ["11111", "00100", "00100", "00100", "11111"],
        "T": ["11111", "00100", "00100", "00100", "00100"],
    }
    word = "BOOKORBIT"
    scale = 4
    char_w = 5 * scale
    gap = 6
    total_w = len(word) * char_w + (len(word) - 1) * gap
    start_x = (w - total_w) // 2
    start_y = 340
    for idx, ch in enumerate(word):
        g = glyphs[ch]
        gx = start_x + idx * (char_w + gap)
        for ry, row in enumerate(g):
            for rx, bit in enumerate(row):
                if bit == "1":
                    fill_rect(gx + rx * scale, start_y + ry * scale, gx + (rx + 1) * scale, start_y + (ry + 1) * scale, 0)

    # Subtitle bar
    fill_rect(start_x + 28, start_y + 34, w - start_x - 28, start_y + 37, 80)

    return make_png_gray(w, h, px)


SCRIPTLET_TEMPLATE = r"""#!/bin/sh
# Name: BookOrbit
# Author: BookOrbit Kindle
# Icon: data:image/png;base64,{icon_b64}
# DontUseFBInk

APP_ID="app.bookorbit.kindle"
DATA_DIR="/mnt/us/bookorbit"
SRC_UI="$DATA_DIR/ui"
SRC_BIN="$DATA_DIR/bin"
LOCAL_DIR="/var/local/bookorbit"
TARGET_UI="/var/local/mesquite/BookOrbit"
DB="/var/local/appreg.db"
PID_FILE="/tmp/bookorbitd.pid"
LOG_FILE="/tmp/bookorbitd.log"
SESSION_FILE="$LOCAL_DIR/local-session"
SESSION_CHANGED=0
UI_CHANGED=0
BINARY_CHANGED=0
mkdir -p "$LOCAL_DIR" "$DATA_DIR/books" "$DATA_DIR/covers" /tmp/bookorbit_cache || exit 1

# Serialize double taps without leaving a permanent lock after a crash.
LOCK="/tmp/bookorbit-launch"
if ! mkdir "$LOCK" 2>/dev/null; then
    # A previous launch may have stopped between mkdir and writing pid.
    # Give a concurrent launcher one second to finish that small window.
    if [ ! -s "$LOCK/pid" ]; then sleep 1; fi
    owner="$(cat "$LOCK/pid" 2>/dev/null)" || owner=""
    case "$owner" in
        ''|*[!0-9]*) ;;
        *) [ ! -d "/proc/$owner" ] || exit 0 ;;
    esac
    rm -f "$LOCK/pid" && rmdir "$LOCK" && mkdir "$LOCK" || exit 1
fi
STAGE="$LOCAL_DIR/.launch-$$"
cleanup_launch() {
    rm -rf "$STAGE"
    rm -f "$LOCK/pid"
    rmdir "$LOCK" 2>/dev/null || true
}
trap cleanup_launch EXIT
trap 'exit 1' HUP INT TERM
echo "$$" > "$LOCK/pid" || exit 1
mkdir -m 700 "$STAGE" || exit 1

# Validate the complete UUID shape expected by the daemon. A truncated
# installation-local file can be recreated without touching user credentials.
valid_session() {
    case "$1" in
        *[!0-9a-f-]*) return 1 ;;
        ????????-????-????-????-????????????) ;;
        *) return 1 ;;
    esac
    [ "$(printf '%s' "$1" | tr -d '-' | wc -c)" -eq 32 ]
}
SESSION="$(cat "$SESSION_FILE" 2>/dev/null)" || SESSION=""
if ! valid_session "$SESSION"; then
    SESSION="$(cat /proc/sys/kernel/random/uuid)" || exit 1
    valid_session "$SESSION" || exit 1
    (umask 077; printf '%s\n' "$SESSION" > "$STAGE/local-session") || exit 1
    SESSION_CHANGED=1
fi
printf 'window.BOOKORBIT_LOCAL_SESSION = "%s";\n' "$SESSION" > "$STAGE/session.js" || exit 1

# Recover the prior UI if a reboot interrupted the two directory renames.
if [ ! -d "$TARGET_UI" ] && [ -d "$LOCAL_DIR/ui.previous" ]; then
    mv "$LOCAL_DIR/ui.previous" "$TARGET_UI" || exit 1
fi
FILES="app.js style.css config.xml index.html assets/inter.ttf assets/inter-OFL.txt assets/libre-baskerville.ttf assets/libre-baskerville-OFL.txt"
if [ -f "$SRC_UI/.version" ]; then FILES="$FILES .version"; fi
for file in $FILES; do
    [ -s "$SRC_UI/$file" ] || exit 1
    cmp -s "$SRC_UI/$file" "$TARGET_UI/$file" || UI_CHANGED=1
done
if ! cmp -s "$STAGE/session.js" "$TARGET_UI/session.js"; then
    SESSION_CHANGED=1
    UI_CHANGED=1
fi
if [ "$UI_CHANGED" -eq 1 ]; then
    mkdir -p "$STAGE/ui/assets" "$(dirname "$TARGET_UI")" || exit 1
    for file in $FILES; do
        cp "$SRC_UI/$file" "$STAGE/ui/$file" || exit 1
        cmp -s "$SRC_UI/$file" "$STAGE/ui/$file" || exit 1
    done
    mv "$STAGE/session.js" "$STAGE/ui/session.js" || exit 1
fi

# Stage changed executables on ext4 before stopping a working daemon.
[ -s "$SRC_BIN/bookorbitd" ] || exit 1
for tool in bookorbitd fbink; do
    [ -s "$SRC_BIN/$tool" ] || continue
    if [ ! -x "$LOCAL_DIR/$tool" ] || ! cmp -s "$SRC_BIN/$tool" "$LOCAL_DIR/$tool"; then
        cp "$SRC_BIN/$tool" "$STAGE/$tool" || exit 1
        cmp -s "$SRC_BIN/$tool" "$STAGE/$tool" || exit 1
        chmod 755 "$STAGE/$tool" || exit 1
        if [ "$tool" = bookorbitd ]; then BINARY_CHANGED=1; fi
    fi
done

# A reused PID is not evidence that BookOrbit owns a process.
bookorbit_running() {
    case "$1" in ''|*[!0-9]*|0|1) return 1 ;; esac
    case "$(readlink "/proc/$1/exe" 2>/dev/null)" in
        "$LOCAL_DIR/bookorbitd"|"$LOCAL_DIR/bookorbitd (deleted)") return 0 ;;
    esac
    return 1
}
OLD_PID="$(cat "$PID_FILE" 2>/dev/null)" || OLD_PID=""
if ! bookorbit_running "$OLD_PID"; then
    OLD_PID=""
    for pid in $(pidof bookorbitd 2>/dev/null); do
        if bookorbit_running "$pid"; then OLD_PID="$pid"; break; fi
    done
fi
if [ -n "$OLD_PID" ] && { [ "$BINARY_CHANGED" -eq 1 ] || [ "$SESSION_CHANGED" -eq 1 ]; }; then
    kill "$OLD_PID" 2>/dev/null || true
    attempts=0
    while bookorbit_running "$OLD_PID"; do
        [ "$attempts" -lt 10 ] || exit 1
        sleep 1
        attempts=$((attempts+1))
    done
    OLD_PID=""
fi
for tool in bookorbitd fbink local-session; do
    if [ -f "$STAGE/$tool" ]; then mv -f "$STAGE/$tool" "$LOCAL_DIR/$tool" || exit 1; fi
done

if [ "$UI_CHANGED" -eq 1 ]; then
    if [ -d "$TARGET_UI" ]; then
        rm -rf "$LOCAL_DIR/ui.previous" || exit 1
        mv "$TARGET_UI" "$LOCAL_DIR/ui.previous" || exit 1
    fi
    if ! mv "$STAGE/ui" "$TARGET_UI"; then
        if [ -d "$LOCAL_DIR/ui.previous" ]; then mv "$LOCAL_DIR/ui.previous" "$TARGET_UI"; fi
        exit 1
    fi
    # Invalidate this app's webview only, leaving other Mesquite apps alone.
    for pid in $(pidof mesquite 2>/dev/null); do
        args="$(tr '\000' ' ' < "/proc/$pid/cmdline" 2>/dev/null)" || continue
        case "$args" in
            *" -l $APP_ID "*) kill "$pid" 2>/dev/null || true ;;
        esac
    done
fi

if [ -z "$OLD_PID" ]; then
    nohup "$LOCAL_DIR/bookorbitd" \
        -addr 127.0.0.1:4242 \
        -session-file "$SESSION_FILE" \
        -data "$DATA_DIR" \
        -cache /tmp/bookorbit_cache \
        -mupdf "$SRC_BIN/mupdf" \
        -fbink "$LOCAL_DIR/fbink" \
        >"$LOG_FILE" 2>&1 &
    OLD_PID=$!
    sleep 1
    bookorbit_running "$OLD_PID" || exit 1
fi
echo "$OLD_PID" > "$PID_FILE" || exit 1

# Register Mesquite WAF app in appreg.db
sqlite3 -bail "$DB" <<EOF || exit 1
.timeout 3000
BEGIN IMMEDIATE;
INSERT OR IGNORE INTO interfaces(interface) VALUES('application');
INSERT OR IGNORE INTO handlerIds(handlerId) VALUES('$APP_ID');
INSERT OR REPLACE INTO properties(handlerId,name,value) VALUES('$APP_ID','lipcId','$APP_ID');
INSERT OR REPLACE INTO properties(handlerId,name,value) VALUES('$APP_ID','command','/usr/bin/mesquite -l $APP_ID -c file://$TARGET_UI/');
INSERT OR REPLACE INTO properties(handlerId,name,value) VALUES('$APP_ID','supportedOrientation','U');
COMMIT;
EOF

nohup lipc-set-prop com.lab126.appmgrd start app://$APP_ID >/dev/null 2>&1 &
"""


def main():
    out_path = sys.argv[1] if len(sys.argv) > 1 else "dist/BookOrbit.sh"
    os.makedirs(os.path.dirname(os.path.abspath(out_path)), exist_ok=True)
    png = render_bookorbit_icon()
    b64 = base64.b64encode(png).decode("ascii")
    script = SCRIPTLET_TEMPLATE.replace("{icon_b64}", b64)
    with open(out_path, "w", encoding="utf-8", newline="\n") as f:
        f.write(script)
    os.chmod(out_path, 0o755)
    print(f"Generated {out_path} ({len(script)} bytes, icon {len(png)} bytes PNG)")


if __name__ == "__main__":
    main()

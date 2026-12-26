#!/usr/bin/env python3
"""MCP Hub Agent のトレイアイコン (.ico) を生成する。

3種類 (online / paused / offline) × 6サイズ (16, 32, 48, 64, 128, 256) の
マルチサイズ .ico を deploy/windows/icons/ に書き出す。
結果は決定的 (乱数・時刻を使わない)。再生成:

    python3 deploy/windows/icons/generate_icons.py
"""
from __future__ import annotations

import io
import os
import struct
import sys

from PIL import Image, ImageDraw

# 状態ごとの色 (上, 下, アクセント)
PALETTES = {
    "online": ((46, 196, 182), (16, 185, 129), (236, 253, 245)),   # #2EC4B6 → #10B981
    "paused": ((251, 191, 36), (217, 119, 6), (255, 251, 235)),    # #FBBF24 → #D97706 / #F59E0B
    "offline": ((124, 141, 168), (71, 85, 105), (241, 245, 249)),  # slate
}
SIZES = [16, 32, 48, 64, 128, 256]
SUPERSAMPLE = 8


def lerp(a: int, b: int, t: float) -> int:
    return int(round(a + (b - a) * t))


def render_icon(state: str, size: int) -> Image.Image:
    top, bottom, fg = PALETTES[state]
    s = size * SUPERSAMPLE
    img = Image.new("RGBA", (s, s), (0, 0, 0, 0))
    draw = ImageDraw.Draw(img)

    # 角丸スクエアのバッジ
    margin = int(round(s * 0.035))
    radius = int(round(s * 0.23))
    x0, y0, x1, y1 = margin, margin, s - margin - 1, s - margin - 1

    # 角丸マスクを作って縦グラデーションを合成する
    mask = Image.new("L", (s, s), 0)
    ImageDraw.Draw(mask).rounded_rectangle((x0, y0, x1, y1), radius=radius, fill=255)
    grad = Image.new("RGBA", (s, s))
    gp = grad.load()
    for y in range(s):
        t = (y - y0) / max(1, (y1 - y0))
        c = (lerp(top[0], bottom[0], t), lerp(top[1], bottom[1], t), lerp(top[2], bottom[2], t), 255)
        for x in range(s):
            gp[x, y] = c
    img.paste(grad, (0, 0), mask)
    draw = ImageDraw.Draw(img)

    # うっすら内側ハイライト (上面の光)
    hl = int(round(s * 0.06))
    draw.rounded_rectangle((x0 + hl, y0 + hl, x1 - hl, y1 - hl), radius=max(1, radius - hl),
                           outline=(255, 255, 255, 46), width=max(1, int(round(s * 0.012))))

    # ハブ＆スポークのエンブレム (中央のノード + 4方向のノード + スポーク)
    cx = cy = s / 2.0
    # 小さいサイズは線を太く・ノードを大きく (視認性優先)
    if size <= 20:
        node_r = s * 0.095
        out_r = s * 0.085
        dist = s * 0.285
        spoke_w = s * 0.075
    else:
        node_r = s * 0.085
        out_r = s * 0.070
        dist = s * 0.290
        spoke_w = s * 0.060

    col = fg + (255,)
    # 斜め4方向 (X字) のほうが 16px でも潰れにくい
    import math
    for k in range(4):
        ang = math.radians(45 + 90 * k)
        ox = cx + math.cos(ang) * dist
        oy = cy + math.sin(ang) * dist
        draw.line((cx, cy, ox, oy), fill=col, width=int(round(spoke_w)))
        draw.ellipse((ox - out_r, oy - out_r, ox + out_r, oy + out_r), fill=col)
    draw.ellipse((cx - node_r, cy - node_r, cx + node_r, cy + node_r), fill=col)

    return img.resize((size, size), Image.LANCZOS)


def png_bytes(img: Image.Image) -> bytes:
    buf = io.BytesIO()
    img.save(buf, format="PNG", optimize=True)
    return buf.getvalue()


def dib_bytes(img: Image.Image) -> bytes:
    """ICO 用の 32bit BGRA DIB (BITMAPINFOHEADER + XOR + 1bpp AND マスク)。"""
    w, h = img.size
    px = img.load()
    # XOR: 下から上の行順、BGRA
    xor = bytearray()
    for y in range(h - 1, -1, -1):
        for x in range(w):
            r, g, b, a = px[x, y]
            xor += bytes((b, g, r, a))
    # AND マスク: 1 = 透明。32bit アイコンはアルファで合成されるが、互換のため設定する。
    row_bytes = ((w + 31) // 32) * 4
    and_mask = bytearray()
    for y in range(h - 1, -1, -1):
        row = bytearray(row_bytes)
        for x in range(w):
            if px[x, y][3] < 8:
                row[x // 8] |= 0x80 >> (x % 8)
        and_mask += row
    header = struct.pack(
        "<IiiHHIIiiII",
        40,            # biSize
        w,             # biWidth
        h * 2,         # biHeight (XOR + AND)
        1,             # biPlanes
        32,            # biBitCount
        0,             # biCompression = BI_RGB
        len(xor) + len(and_mask),  # biSizeImage
        0, 0, 0, 0,
    )
    return header + bytes(xor) + bytes(and_mask)


def build_ico(images: list[Image.Image]) -> bytes:
    entries = []
    blobs = []
    offset = 6 + 16 * len(images)
    for img in images:
        w, h = img.size
        blob = png_bytes(img) if max(w, h) >= 256 else dib_bytes(img)
        entries.append((w, h, len(blob), offset))
        blobs.append(blob)
        offset += len(blob)
    out = bytearray()
    out += struct.pack("<HHH", 0, 1, len(images))
    for (w, h, size, off) in entries:
        out += struct.pack("<BBBBHHII", 0 if w >= 256 else w, 0 if h >= 256 else h, 0, 0, 1, 32, size, off)
    for b in blobs:
        out += b
    return bytes(out)


def main() -> int:
    here = os.path.dirname(os.path.abspath(__file__))
    targets = [here]
    # cmd/mcphub-agent に埋め込むマスタも同じものを使う (go:embed は親フォルダを参照できないため)
    repo = os.path.abspath(os.path.join(here, "..", "..", ".."))
    embed_dir = os.path.join(repo, "cmd", "mcphub-agent", "icons")
    if os.path.isdir(os.path.join(repo, "cmd", "mcphub-agent")):
        os.makedirs(embed_dir, exist_ok=True)
        targets.append(embed_dir)

    for state in PALETTES:
        images = [render_icon(state, sz) for sz in SIZES]
        data = build_ico(images)
        for d in targets:
            path = os.path.join(d, f"mcphub-{state}.ico")
            with open(path, "wb") as f:
                f.write(data)
            print(f"wrote {path} ({len(data)} bytes)")

    # 確認用のコンタクトシート (任意: 引数 --preview のときだけ)
    if "--preview" in sys.argv:
        sheet = Image.new("RGBA", (64 * 3 + 16 * 3 * 2 + 40, 400), (30, 30, 30, 255))
        x = 10
        for state in PALETTES:
            for sz in [128, 48, 32, 16]:
                img = render_icon(state, sz)
                sheet.alpha_composite(img, (x, 10))
                x += max(sz, 16) + 8
            x += 16
        out = os.path.join(here, "preview-tmp.png")
        sheet.save(out)
        print("preview:", out)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

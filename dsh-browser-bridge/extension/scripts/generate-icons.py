#!/usr/bin/env python3
"""Generate crisp 16x16, 48x48, and 128x128 PNG icons using Python stdlib only."""
import os
import struct
import zlib

OUT_DIR = os.path.join(os.path.dirname(os.path.dirname(os.path.abspath(__file__))), "icons")


def make_png(width: int, height: int, rgba_rows: list[bytes]) -> bytes:
    raw = b"".join(b"\x00" + row for row in rgba_rows)

    def chunk(tag: bytes, data: bytes) -> bytes:
        crc = zlib.crc32(tag + data) & 0xFFFFFFFF
        return struct.pack(">I", len(data)) + tag + data + struct.pack(">I", crc)

    ihdr = struct.pack(">IIBBBBB", width, height, 8, 6, 0, 0, 0)
    return (
        b"\x89PNG\r\n\x1a\n"
        + chunk(b"IHDR", ihdr)
        + chunk(b"IDAT", zlib.compress(raw, 9))
        + chunk(b"IEND", b"")
    )


def render_icon(size: int) -> bytes:
    rows: list[bytes] = []
    radius = size * 0.24
    pad = max(1.0, size * 0.06)
    inner_min = pad
    inner_max = size - 1 - pad

    for y in range(size):
        row = bytearray()
        for x in range(size):
            # Rounded rectangle SDF
            cx = max(inner_min + radius, min(x, inner_max - radius))
            cy = max(inner_min + radius, min(y, inner_max - radius))
            dx = x - cx
            dy = y - cy
            dist = (dx * dx + dy * dy) ** 0.5 - radius
            if dist > 0.7:
                row.extend((0, 0, 0, 0))
                continue
            alpha = 255 if dist <= -0.5 else int(max(0, min(255, (0.7 - dist) / 1.2 * 255)))

            # Subtle vertical blue gradient (#2563EB -> #1D4ED8)
            t = y / max(1, size - 1)
            r = int(37 * (1 - t) + 29 * t)
            g = int(99 * (1 - t) + 78 * t)
            b = int(235 * (1 - t) + 216 * t)

            # Stylized bridge arc + node dots in white
            nx = (x + 0.5) / size
            ny = (y + 0.5) / size
            # Upper bridge arch centered at (0.5, 0.62)
            adx = nx - 0.5
            ady = ny - 0.62
            adist = (adx * adx + ady * ady) ** 0.5
            is_arch = (0.20 <= adist <= 0.30) and (ny <= 0.62)
            # Bridge deck horizontal bar
            is_deck = (0.18 <= nx <= 0.82) and (0.58 <= ny <= 0.66)
            # Left & right pillars / nodes
            is_left_node = ((nx - 0.25) ** 2 + (ny - 0.62) ** 2) ** 0.5 <= 0.085
            is_right_node = ((nx - 0.75) ** 2 + (ny - 0.62) ** 2) ** 0.5 <= 0.085
            # Center beacon dot
            is_beacon = ((nx - 0.50) ** 2 + (ny - 0.36) ** 2) ** 0.5 <= 0.065

            if is_arch or is_deck or is_left_node or is_right_node:
                r, g, b = 255, 255, 255
            elif is_beacon:
                r, g, b = 125, 211, 252

            row.extend((r, g, b, alpha))
        rows.append(bytes(row))
    return make_png(size, size, rows)


def main() -> None:
    os.makedirs(OUT_DIR, exist_ok=True)
    for size in (16, 48, 128):
        path = os.path.join(OUT_DIR, f"icon-{size}.png")
        with open(path, "wb") as f:
            f.write(render_icon(size))
        print(f"generated {path} ({size}x{size})")


if __name__ == "__main__":
    main()

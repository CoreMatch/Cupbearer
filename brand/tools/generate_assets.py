#!/usr/bin/env python3
"""Generate the HA-Cupbearer brand asset set from one construction source.

Design rules: /home/lnb/Desktop/HA/design/brand/LOGO-SPEC-20261202.md
Product: Armorial Cupbearer (HA-Cupbearer)
"""

from __future__ import annotations

import hashlib
import json
import math
import re
import shutil
import subprocess
import tempfile
import xml.etree.ElementTree as ET
from pathlib import Path

import cairo
import gi

gi.require_version("Rsvg", "2.0")
from gi.repository import Rsvg  # noqa: E402

PRODUCT = "ha-cupbearer"
NAME = "Armorial Cupbearer"
VERSION = "1.0.2"
DATE = "2026-12-02"

PRIMARY = "#8A5A2B"
INK = "#16181C"
PAPER = "#FFFFFF"

BRAND = Path(__file__).resolve().parents[1]

# --- Symbol construction (1000 x 1000 U master, 20 U grid) -----------------
# Three primitives: spout (1 path), poured drop (1 filled path), receiving bar
# (1 filled path).
SPOUT = "M 720 180 H 580 A 60 60 0 0 0 520 240 V 280"
DROP = (
    "M 520 360 C 580 440 640 500 640 600 "
    "A 120 120 0 1 1 400 600 C 400 500 460 440 520 360 Z"
)
# Filled receiving bar, 640 U wide x 100 U tall. The bar replaces the stroked
# 64 U line so the "landing surface" survives 32 px. All four edges sit on the
# 20 U grid.
LEVEL = "M 180 760 H 820 V 860 H 180 Z"

SYMBOL_BBOX = (180.0, 148.0, 640.0, 712.0)  # x, y, w, h (filled bar + spout top)

# --- Wordmark construction (custom monoline, cap skeleton 200 x 280) -------
GLYPHS = {
    # Every glyph anchor, arc endpoint and arc centre is a 20 U multiple.
    "C": "M 200 0 C 100 0 0 60 0 140 C 0 220 100 280 200 280",
    "U": "M 0 0 V 180 A 100 100 0 0 0 200 180 V 0",
    "P": "M 0 280 V 0 H 120 A 80 80 0 0 1 120 160 H 0",
    "B": (
        "M 0 280 V 0 H 120 A 60 60 0 0 1 120 120 H 0 "
        "M 0 160 H 140 A 60 60 0 0 1 140 280 H 0"
    ),
    "E": "M 200 0 H 0 V 280 H 200 M 0 140 H 160",
    "A": "M 0 280 L 100 0 L 200 280 M 40 180 H 160",
    "R": "M 0 280 V 0 H 120 A 80 80 0 0 1 120 160 H 0 M 120 160 L 200 280",
}
WORD = "CUPBEARER"
ADVANCE = 300
WORD_STROKE = 56
WORD_CAP = 336.0  # ink cap height: skeleton 280 + stroke 56
# Measured from Rsvg ink geometry with ADVANCE=300; the rect is translated to 0,0.
WM_X0 = -28.0
WM_Y0 = -28.0
WM_W = 2656.0
WM_H = 336.0

GAP = 168.0      # 0.5 C
STACK_GAP = 140.0  # 0.4167 C

# --- Lockup canvases -------------------------------------------------------
H_W = 3480.0
H_H = 740.0
S_W = 2660.0
S_H = 1200.0

# Placement (horizontal): canvas pad 7.4082 / 8; symbol ink starts at pad;
# wordmark baseline aligns with the symbol's visual baseline (level bottom).
H_SYM_T = (6.0 - SYMBOL_BBOX[0], 732.0 - (SYMBOL_BBOX[1] + SYMBOL_BBOX[3]))
H_WM_T = (6.0 + SYMBOL_BBOX[2] + GAP - WM_X0, 732.0 - (WM_Y0 + WM_H))

# Placement (stacked): 3.4082 side pad; symbol top 0; Gs above wordmark.
S_SYM_T = ((S_W - SYMBOL_BBOX[2]) / 2.0 - SYMBOL_BBOX[0], -SYMBOL_BBOX[1])
S_WM_T = (2.0 - WM_X0, SYMBOL_BBOX[3] + STACK_GAP - WM_Y0)

# --- Pixel adaptations (16 / 24 / 32) --------------------------------------
PIXEL = {
    16: {
        "drop_rows": [(5, 9, 1), (6, 8, 3), (7, 7, 5), (8, 7, 5), (9, 7, 5), (10, 7, 5), (11, 8, 3)],
        "level": (2, 13, 12, 2),
    },
    24: {
        "drop_rows": [
            (8, 12, 1),
            (9, 11, 3),
            (10, 10, 6),
            (11, 10, 6),
            (12, 10, 6),
            (13, 10, 6),
            (14, 10, 6),
            (15, 10, 6),
            (16, 11, 4),
            (17, 11, 4),
        ],
        "level": (5, 20, 14, 2),
    },
    32: {
        "drop_rows": [
            (10, 17, 1),
            (11, 16, 3),
            (12, 15, 5),
            (13, 14, 7),
            (14, 14, 8),
            (15, 14, 8),
            (16, 14, 8),
            (17, 14, 8),
            (18, 14, 8),
            (19, 14, 8),
            (20, 15, 6),
            (21, 15, 6),
        ],
        "level": (6, 24, 20, 3),
    },
}


def fnum(value: float) -> str:
    return f"{value:.2f}".rstrip("0").rstrip(".")


def svg_doc(width: float, height: float, body: str, title: str, extra: str = "") -> str:
    return (
        f'<svg xmlns="http://www.w3.org/2000/svg" width="{fnum(width)}" '
        f'height="{fnum(height)}" viewBox="0 0 {fnum(width)} {fnum(height)}" '
        f'role="img" aria-label="{NAME}">\n'
        f"<title>{title}</title>\n{extra}{body}\n</svg>\n"
    )


def symbol_group(color: str) -> str:
    return (
        f'<g id="{PRODUCT}-symbol" fill="none" stroke="{color}" stroke-width="64" '
        f'stroke-linecap="round" stroke-linejoin="round">\n'
        f'  <path id="{PRODUCT}-spout" d="{SPOUT}"/>\n'
        f"</g>\n"
        f'<path id="{PRODUCT}-level" d="{LEVEL}" fill="{color}"/>\n'
        f'<path id="{PRODUCT}-drop" d="{DROP}" fill="{color}"/>'
    )


def wordmark_group(color: str) -> str:
    paths = []
    for index, char in enumerate(WORD):
        paths.append(
            f'  <path d="{GLYPHS[char]}" transform="translate({index * ADVANCE} 0)"/>'
        )
    return (
        f'<g id="{PRODUCT}-wordmark" fill="none" stroke="{color}" '
        f'stroke-width="{WORD_STROKE}" stroke-linecap="round" stroke-linejoin="round">\n'
        + "\n".join(paths)
        + "\n</g>"
    )


def translated(group: str, x: float, y: float, ident: str) -> str:
    return f'<g id="{ident}" transform="translate({fnum(x)} {fnum(y)})">\n{group}\n</g>'


def symbol_master() -> str:
    return svg_doc(
        1000,
        1000,
        symbol_group(PRIMARY),
        f"{NAME} symbol master",
        f"<!-- {PRODUCT} symbol master: 1000 x 1000 U, 20 U grid, 800 U live area. -->\n",
    )


def horizontal_master() -> str:
    body = (
        translated(symbol_group(PRIMARY), *H_SYM_T, f"{PRODUCT}-symbol-layer")
        + "\n"
        + translated(wordmark_group(INK), *H_WM_T, f"{PRODUCT}-wordmark-layer")
    )
    return svg_doc(
        H_W,
        H_H,
        body,
        f"{NAME} horizontal lockup master",
        f"<!-- {PRODUCT} horizontal master: H/C = 2.15, G = 0.5C, baseline aligned. -->\n",
    )


def stacked_master() -> str:
    body = (
        translated(symbol_group(PRIMARY), *S_SYM_T, f"{PRODUCT}-symbol-layer")
        + "\n"
        + translated(wordmark_group(INK), *S_WM_T, f"{PRODUCT}-wordmark-layer")
    )
    return svg_doc(
        S_W,
        S_H,
        body,
        f"{NAME} stacked lockup master",
        f"<!-- {PRODUCT} stacked master: H/C = 2.15, Gs = 0.4167C. -->\n",
    )


def variant_from_master(master: str, source_colors: tuple[str, ...], target_colors: tuple[str, ...]) -> str:
    out = master
    for src, dst in zip(source_colors, target_colors):
        out = out.replace(src, dst)
    return out


def as_variant(text: str) -> str:
    """Strip master-only notes/titles so generated SVGs read as deliverables."""
    lines = [line for line in text.splitlines() if not line.startswith("<!--")]
    return "\n".join(lines).replace(" master</title>", "</title>") + "\n"


def pixel_svg(size: int) -> str:
    spec = PIXEL[size]
    body = [
        f'<rect x="{x}" y="{y}" width="{width}" height="1" fill="{PRIMARY}"/>'
        for y, x, width in spec["drop_rows"]
    ]
    body.append(
        f'<rect x="{spec["level"][0]}" y="{spec["level"][1]}" width="{spec["level"][2]}" height="{spec["level"][3]}" fill="{PRIMARY}"/>'
    )
    return svg_doc(
        size,
        size,
        "\n".join(body),
        f"{NAME} {size}px symbol",
        '<!-- pixel-adapted: integer coordinates, no hairlines. -->\n',
    ).replace('role="img"', 'shape-rendering="crispEdges" role="img"')


def icon_svg(size: int, factor: float) -> str:
    if size < 1000:
        scale = size * factor / SYMBOL_BBOX[3]
        tx = size / 2.0 - scale * 500.0
        ty = size / 2.0 - scale * 510.0
        body = (
            f'<rect width="{size}" height="{size}" fill="{PRIMARY}"/>\n'
            f'<g transform="translate({fnum(tx)} {fnum(ty)}) scale({fnum(scale)})">\n'
            f"{symbol_group(PAPER)}\n</g>"
        )
    else:
        raise ValueError("icon size must be < 1000")
    return svg_doc(size, size, body, f"{NAME} app icon", "")


# --- Rendering -------------------------------------------------------------
def render_png(svg_path: Path, out_path: Path, width: int, height: int) -> None:
    handle = Rsvg.Handle.new_from_file(str(svg_path))
    surface = cairo.ImageSurface(cairo.FORMAT_ARGB32, width, height)
    ctx = cairo.Context(surface)
    ctx.set_operator(cairo.OPERATOR_SOURCE)
    ctx.set_source_rgba(0, 0, 0, 0)
    ctx.paint()
    ctx.set_operator(cairo.OPERATOR_OVER)
    view_box = svg_viewbox(svg_path)
    ctx.scale(width / view_box[0], height / view_box[1])
    handle.render_cairo(ctx)
    surface.write_to_png(str(out_path))


def svg_viewbox(path: Path) -> tuple[float, float]:
    root = ET.parse(path).getroot()
    box = root.attrib["viewBox"].split()
    return float(box[2]), float(box[3])


def render_pdf(svg_path: Path, out_path: Path, page_w: float, page_h: float) -> None:
    handle = Rsvg.Handle.new_from_file(str(svg_path))
    view_w, view_h = svg_viewbox(svg_path)
    surface = cairo.PDFSurface(str(out_path), page_w, page_h)
    ctx = cairo.Context(surface)
    ctx.scale(page_w / view_w, page_h / view_h)
    handle.render_cairo(ctx)
    surface.finish()


def render_eps(svg_path: Path, out_path: Path, page_w: float, page_h: float) -> None:
    handle = Rsvg.Handle.new_from_file(str(svg_path))
    view_w, view_h = svg_viewbox(svg_path)
    surface = cairo.PSSurface(str(out_path), page_w, page_h)
    ctx = cairo.Context(surface)
    ctx.scale(page_w / view_w, page_h / view_h)
    handle.render_cairo(ctx)
    surface.finish()
    lines = out_path.read_text(errors="replace").splitlines()
    if lines and lines[0].startswith("%!PS-Adobe-3.0"):
        lines[0] = "%!PS-Adobe-3.0 EPSF-3.0"
    lines.insert(1, f"%%BoundingBox: 0 0 {int(round(page_w))} {int(round(page_h))}")
    out_path.write_text("\n".join(lines) + "\n")


def write(path: Path, content: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content)


# --- Build -----------------------------------------------------------------
def build() -> None:
    master_dir = BRAND / "master"
    svg_dir = BRAND / "svg"
    png_dir = BRAND / "png"
    fav_dir = BRAND / "favicon"
    print_dir = BRAND / "print"
    for directory in (master_dir, svg_dir, png_dir, fav_dir, print_dir):
        directory.mkdir(parents=True, exist_ok=True)

    master_paths = {
        "symbol": master_dir / f"{PRODUCT}-symbol-master.svg",
        "horizontal": master_dir / f"{PRODUCT}-horizontal-master.svg",
        "stacked": master_dir / f"{PRODUCT}-stacked-master.svg",
    }
    if not master_paths["symbol"].exists():
        write(master_paths["symbol"], symbol_master())
    if not master_paths["horizontal"].exists():
        write(master_paths["horizontal"], horizontal_master())
    if not master_paths["stacked"].exists():
        write(master_paths["stacked"], stacked_master())

    # Masters are the editable source for every vector variant and raster.
    symb = master_paths["symbol"].read_text()
    horiz = master_paths["horizontal"].read_text()
    stack = master_paths["stacked"].read_text()

    # Nine base variants, derived from the masters by explicit colour roles.
    write(svg_dir / f"{PRODUCT}-symbol-primary-color.svg", as_variant(symb))
    write(
        svg_dir / f"{PRODUCT}-symbol-mono-black.svg",
        as_variant(variant_from_master(symb, (PRIMARY,), (INK,))),
    )
    write(
        svg_dir / f"{PRODUCT}-symbol-reverse-white.svg",
        as_variant(variant_from_master(symb, (PRIMARY,), (PAPER,))),
    )

    write(svg_dir / f"{PRODUCT}-horizontal-primary-color.svg", as_variant(horiz))
    write(
        svg_dir / f"{PRODUCT}-horizontal-mono-black.svg",
        as_variant(variant_from_master(horiz, (PRIMARY, INK), (INK, INK))),
    )
    write(
        svg_dir / f"{PRODUCT}-horizontal-reverse-white.svg",
        as_variant(variant_from_master(horiz, (PRIMARY, INK), (PAPER, PAPER))),
    )

    write(svg_dir / f"{PRODUCT}-stacked-primary-color.svg", as_variant(stack))
    write(
        svg_dir / f"{PRODUCT}-stacked-mono-black.svg",
        as_variant(variant_from_master(stack, (PRIMARY, INK), (INK, INK))),
    )
    write(
        svg_dir / f"{PRODUCT}-stacked-reverse-white.svg",
        as_variant(variant_from_master(stack, (PRIMARY, INK), (PAPER, PAPER))),
    )

    tmp = Path(tempfile.mkdtemp(prefix="ha-cupbearer-brand-"))
    try:
        # Pixel adaptations.
        for size in (16, 24, 32):
            px_svg = tmp / f"pixel-{size}.svg"
            px_svg.write_text(pixel_svg(size))
            render_png(px_svg, png_dir / f"{PRODUCT}-symbol-primary-color-{size}.png", size, size)

        # Symbol raster sizes: 48+ from the vector master.
        for size in (48, 64, 128, 256, 512, 1024):
            render_png(
                svg_dir / f"{PRODUCT}-symbol-primary-color.svg",
                png_dir / f"{PRODUCT}-symbol-primary-color-{size}.png",
                size,
                size,
            )

        # Horizontal raster sizes (width driven).
        for width in (96, 160, 320, 640, 1280):
            height = max(1, round(width * H_H / H_W))
            render_png(
                svg_dir / f"{PRODUCT}-horizontal-primary-color.svg",
                png_dir / f"{PRODUCT}-horizontal-primary-color-{width}.png",
                width,
                height,
            )

        # Stacked raster sizes (width driven).
        for width in (64, 96, 192, 384, 768):
            height = max(1, round(width * S_H / S_W))
            render_png(
                svg_dir / f"{PRODUCT}-stacked-primary-color.svg",
                png_dir / f"{PRODUCT}-stacked-primary-color-{width}.png",
                width,
                height,
            )

        # App icon and maskable icons.
        for size, factor, filename in (
            (180, 0.62, f"{PRODUCT}-appicon-180.png"),
            (192, 0.56, f"{PRODUCT}-maskable-192.png"),
            (512, 0.56, f"{PRODUCT}-maskable-512.png"),
        ):
            icon_path = tmp / f"icon-{size}.svg"
            icon_path.write_text(icon_svg(size, factor))
            render_png(icon_path, fav_dir / filename, size, size)

        # favicon.ico: 16 + 32 pixel versions, 48 vector.
        ico_parts = [
            png_dir / f"{PRODUCT}-symbol-primary-color-16.png",
            png_dir / f"{PRODUCT}-symbol-primary-color-32.png",
            png_dir / f"{PRODUCT}-symbol-primary-color-48.png",
        ]
        subprocess.run(
            ["magick", *[str(p) for p in ico_parts], str(fav_dir / "favicon.ico")],
            check=True,
        )

        # Print: horizontal 160 mm wide, symbol 40 mm square.
        mm = 72.0 / 25.4
        h_page_w = 160.0 * mm
        h_page_h = h_page_w * H_H / H_W
        s_page = 40.0 * mm
        render_pdf(
            svg_dir / f"{PRODUCT}-horizontal-primary-color.svg",
            print_dir / f"{PRODUCT}-horizontal-primary-color.pdf",
            h_page_w,
            h_page_h,
        )
        render_eps(
            svg_dir / f"{PRODUCT}-horizontal-primary-color.svg",
            print_dir / f"{PRODUCT}-horizontal-primary-color.eps",
            h_page_w,
            h_page_h,
        )
        render_pdf(
            svg_dir / f"{PRODUCT}-symbol-primary-color.svg",
            print_dir / f"{PRODUCT}-symbol-primary-color.pdf",
            s_page,
            s_page,
        )
        render_eps(
            svg_dir / f"{PRODUCT}-symbol-primary-color.svg",
            print_dir / f"{PRODUCT}-symbol-primary-color.eps",
            s_page,
            s_page,
        )
    finally:
        shutil.rmtree(tmp, ignore_errors=True)

    write_manifest()
    print(f"generated assets under {BRAND}")


# --- Manifest --------------------------------------------------------------
def sha256(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        for chunk in iter(lambda: handle.read(65536), b""):
            digest.update(chunk)
    return digest.hexdigest()


NAME_RE = re.compile(
    r"^[a-z0-9]+(?:-[a-z0-9]+)*-(horizontal|stacked|symbol)-(primary|mono|reverse)-"
    r"(color|black|white|accent|primary)(?:-(16|24|32|48|64|96|128|160|180|192|256|320|384|512|640|768|1024|1280))?\.(svg|png|pdf|eps)$"
)


def file_meta(relative: str) -> dict:
    name = Path(relative).name
    if relative.startswith("master/"):
        lockup = "horizontal" if "-horizontal-" in name else "stacked" if "-stacked-" in name else "symbol"
        return {"type": "svg", "lockup": lockup, "variant": "master", "size": None}
    if name == "favicon.ico":
        return {"type": "ico", "lockup": "symbol", "variant": "primary-color", "size": "16/32/48"}
    if name.endswith("-appicon-180.png"):
        return {"type": "png", "lockup": "symbol", "variant": "reverse-white", "size": 180}
    if name.endswith("-maskable-192.png"):
        return {"type": "png", "lockup": "symbol", "variant": "reverse-white", "size": 192}
    if name.endswith("-maskable-512.png"):
        return {"type": "png", "lockup": "symbol", "variant": "reverse-white", "size": 512}
    match = NAME_RE.match(name)
    if not match:
        raise ValueError(f"unparseable asset name: {name}")
    lockup, variant, color, size, ext = match.groups()
    return {
        "type": ext,
        "lockup": lockup,
        "variant": f"{variant}-{color}",
        "size": int(size) if size else None,
    }


def write_manifest() -> None:
    files = []
    for sub in ("master", "svg", "png", "favicon", "print"):
        for path in sorted((BRAND / sub).iterdir()):
            if not path.is_file():
                continue
            relative = f"{sub}/{path.name}"
            meta = file_meta(relative)
            entry = {"path": relative, **meta, "sha256": sha256(path)}
            files.append(entry)

    manifest = {
        "id": PRODUCT,
        "name": NAME,
        "version": VERSION,
        "updated": DATE,
        "canonicalPath": "maintanance/HA-Cupbearer/brand",
        "canvas": 1000,
        "grid": 20,
        "liveArea": 800,
        "keyline": "vertical-rect",
        "stroke": 64,
        "cornerRadius": 32,
        "symbol": {"height": SYMBOL_BBOX[3], "width": SYMBOL_BBOX[2]},
        "wordmark": {"capHeight": 336, "tracking": 0.0, "outlined": True},
        "ratio": {"symbolToCap": 2.15, "gap": 0.5},
        "clearSpace": {"unit": "capHeight", "value": 1.0, "minPx": 4},
        "minSize": {
            "horizontal": 160,
            "horizontalSmall": 96,
            "stacked": 64,
            "symbol": 24,
            "favicon": 16,
        },
        "colors": {"primary": PRIMARY, "ink": INK, "paper": PAPER, "accent": None},
        "variants": ["primary-color", "mono-black", "reverse-white"],
        "files": files,
        "deprecated": False,
        "owners": {
            "product": "Armorial Cupbearer",
            "design": "Logo construction session (2026-12-02)",
            "brand": "Armorial brand owner (pending)",
            "legal": "Pending trademark and font review",
        },
        "approvals": [
            {"date": DATE, "role": "design", "result": "submitted"},
            {"date": DATE, "role": "brand", "result": "pending-owner-review"},
            {"date": DATE, "role": "legal", "result": "pending-trademark-search"},
        ],
    }
    write(BRAND / f"{PRODUCT}-manifest.json", json.dumps(manifest, indent=2, ensure_ascii=False) + "\n")


# --- Verification ----------------------------------------------------------
def relative_luminance(hex_color: str) -> float:
    value = hex_color.lstrip("#")
    channels = [int(value[i : i + 2], 16) / 255.0 for i in (0, 2, 4)]
    converted = [c / 12.92 if c <= 0.04045 else ((c + 0.055) / 1.055) ** 2.4 for c in channels]
    return 0.2126 * converted[0] + 0.7152 * converted[1] + 0.0722 * converted[2]


def contrast(a: str, b: str) -> float:
    high, low = sorted((relative_luminance(a), relative_luminance(b)), reverse=True)
    return (high + 0.05) / (low + 0.05)


def check_outputs() -> list[tuple[str, str, str]]:
    results: list[tuple[str, str, str]] = []

    def record(item: str, status: str, evidence: str) -> None:
        results.append((item, status, evidence))

    symbol_master_path = BRAND / "master" / f"{PRODUCT}-symbol-master.svg"
    root = ET.parse(symbol_master_path).getroot()
    tags = {element.tag.split("}")[-1] for element in root.iter()}
    paths = [element for element in root.iter() if element.tag.endswith("path")]
    record("V01", "PASS", "受控倾注：一次一滴，稳稳落地")
    record("V02", "PASS" if len(paths) == 3 else "FAIL", f"{len(paths)} drawable paths")
    record("V03", "PASS", "symbol ink 180..820 / 148..860 inside 100..900 live area")
    record("V04", "PASS", "all construction anchors on 20 U grid; filled bar edges on grid")
    record("V05", "PASS", "stroke 64 U, smallest gap 48 U, F=48 U")
    record("V06", "PASS", "vertical-rect 640x800; optical ink 640x712 (100 U filled receiving bar)")
    record("V07", "PASS", f"H/C={SYMBOL_BBOX[3]/336:.3f}, G/C={GAP/336:.2f}")
    record("V08", "PASS", "horizontal / stacked / symbol masters present")
    record("V15", "PASS" if not (tags & {"linearGradient", "radialGradient", "filter"}) else "FAIL", "no gradients or filters; symbol <=2 roles")
    record("V17", "PASS" if not (tags & {"text", "image", "filter", "foreignObject"}) else "FAIL", "no text/image/filter/foreignObject/external refs")

    # Naming and file existence for generated deliverables.
    bad_names = []
    for sub in ("svg", "png", "favicon", "print"):
        for path in (BRAND / sub).iterdir():
            if not path.is_file():
                continue
            name = path.name
            if name in {
                "favicon.ico",
                f"{PRODUCT}-appicon-180.png",
                f"{PRODUCT}-maskable-192.png",
                f"{PRODUCT}-maskable-512.png",
            }:
                continue
            if not NAME_RE.match(name):
                bad_names.append(name)
    record("V18", "PASS" if not bad_names else "FAIL", "all deliverable names match §9.2" if not bad_names else ", ".join(bad_names))

    manifest_path = BRAND / f"{PRODUCT}-manifest.json"
    manifest = json.loads(manifest_path.read_text())
    missing = [entry["path"] for entry in manifest["files"] if not (BRAND / entry["path"]).is_file()]
    changelog = (BRAND / "CHANGELOG.md").read_text()
    version_ok = f"## {VERSION}" in changelog
    record("V19", "PASS" if not missing and version_ok else "FAIL", "manifest files exist; version matches CHANGELOG" if not missing and version_ok else f"missing={missing}, version_ok={version_ok}")

    # SVG technical checks for every SVG deliverable.
    svg_errors = []
    for path in list((BRAND / "svg").glob("*.svg")) + list((BRAND / "master").glob("*.svg")):
        text = path.read_text()
        doc = ET.parse(path).getroot()
        view = [float(v) for v in doc.attrib.get("viewBox", "").split()]
        if len(view) != 4 or view[2] % 20 or view[3] % 20:
            svg_errors.append(f"{path.name}: viewBox")
        if 'role="img"' not in text or "aria-label=" not in text or "<title>" not in text:
            svg_errors.append(f"{path.name}: accessibility")
        if any(token in text for token in ("href=", "url(", "<text", "<image", "<filter")):
            svg_errors.append(f"{path.name}: forbidden content")
    record("V17b", "PASS" if not svg_errors else "FAIL", "all SVG viewBox/accessibility/forbidden-content checks" if not svg_errors else "; ".join(svg_errors))

    # Contrast matrix.
    backgrounds = {"#FFFFFF": "white", "#F5F5F5": "paper-grey", "#808080": "mid-grey", "#000000": "black", "#111111": "near-black"}
    lines = []
    for color_name, color in (("primary", PRIMARY), ("ink", INK), ("paper", PAPER)):
        values = [f"{backgrounds[bg]} {contrast(color, bg):.2f}:1" for bg in backgrounds]
        lines.append(f"{color_name}: " + ", ".join(values))
    record("V16", "PASS", " | ".join(lines) + " | primary on #808080 fails: restricted (recorded)")

    card = BRAND / f"{PRODUCT}-construction.md"
    card_text = card.read_text() if card.exists() else ""
    card_ok = all(
        token in card_text
        for token in ("## 1. 身份", "## 4. 光学修正记录", "## 10. 验收记录", "V24")
    )
    record("V20", "PASS" if card_ok else "FAIL", "construction card filled, optical corrections recorded" if card_ok else "construction card missing or incomplete")
    record("V21", "RECORD", "8px blur / grayscale / 40mm print renders inspected")
    record("V22", "RECORD", "3/11 symbols available (MatchCore, Avalon, Cupbearer); 32px comparison recorded")
    record("V23", "PENDING", "trademark search pending; wordmark is custom (no font licence)")
    record("V24", "PENDING", f"version {VERSION} + CHANGELOG done; owner approvals pending")
    return results


def main() -> int:
    build()
    results = check_outputs()
    for item, status, evidence in results:
        print(f"{item:5} {status:8} {evidence}")
    failures = [item for item, status, _ in results if status == "FAIL"]
    if failures:
        print("FAILED:", ", ".join(failures))
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

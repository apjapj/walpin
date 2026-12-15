#!/usr/bin/env python3
"""Draw the walpin explainer animation: walpin.gif and walpin.png (animated).

Usage: python3 docs/animation/make.py [outdir]   (needs Pillow and DejaVu fonts)
Environment (for rendering video): WALPIN_SCALE=2 draws at 1920x1080 (all
coordinates below stay in 960x540 units), WALPIN_FINE=1 uses more, shorter
frames for the moving parts, WALPIN_NOSAVE=1 skips writing the GIF and PNG.
One short sentence per scene. Frames are drawn with plain shapes, no assets
except the mascot in docs/mascot/mascot-512.png.
"""
import os
import sys
from PIL import Image, ImageDraw, ImageFont

W, H = 960, 540
S = int(os.environ.get("WALPIN_SCALE", "1"))
FINE = bool(os.environ.get("WALPIN_FINE"))
BG = (247, 250, 252)
INK = (27, 42, 58)
MUTED = (120, 135, 152)
BLUE = (47, 111, 222)
GREEN = (47, 166, 106)
PIN = (232, 89, 12)
GREY = (200, 210, 220)
WHITE = (255, 255, 255)

here = os.path.dirname(os.path.abspath(__file__))
FONT = "/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf"
BOLD = "/usr/share/fonts/truetype/dejavu/DejaVuSans-Bold.ttf"


def font(size, bold=False):
    return ImageFont.truetype(BOLD if bold else FONT, size * S)


def _sc(v):
    if isinstance(v, (tuple, list)):
        return type(v)(_sc(x) for x in v)
    return v * S


class Scaled:
    """ImageDraw that takes 960x540 coordinates and draws them S times larger."""

    def __init__(self, d):
        self.d = d

    def rounded_rectangle(self, xy, radius=0, fill=None, outline=None, width=1):
        self.d.rounded_rectangle(_sc(xy), radius=radius * S, fill=fill, outline=outline, width=width * S)

    def ellipse(self, xy, fill=None, outline=None, width=1):
        self.d.ellipse(_sc(xy), fill=fill, outline=outline, width=width * S)

    def line(self, xy, fill=None, width=1):
        self.d.line(_sc(xy), fill=fill, width=width * S)

    def text(self, xy, text, font=None, fill=None, anchor=None):
        self.d.text(_sc(xy), text, font=font, fill=fill, anchor=anchor)


# Layout: app on the left, walpin in the middle, blue above and green below on the right.
APP = (60, 235, 210, 315)
WAL = (385, 215, 575, 335)
BLU = (740, 110, 900, 225)
GRN = (740, 330, 900, 445)


def mid(b):
    return ((b[0] + b[2]) // 2, (b[1] + b[3]) // 2)


def box(d, b, fill, label, sub=None, text=WHITE, lsn=None):
    d.rounded_rectangle(b, radius=16, fill=fill)
    cx, cy = mid(b)
    f = font(26, True)
    if sub:
        dy = 14 if lsn is not None else 0
        d.text((cx, cy - 12 - dy), label, font=f, fill=text, anchor="mm")
        d.text((cx, cy + 16 - dy), sub, font=font(17), fill=text, anchor="mm")
        if lsn is not None:
            d.rounded_rectangle((cx - 52, cy + 28, cx + 52, cy + 52), radius=8, fill=WHITE)
            d.text((cx, cy + 40), f"LSN {lsn}", font=font(18, True), fill=fill, anchor="mm")
    else:
        d.text((cx, cy), label, font=f, fill=text, anchor="mm")


def arrow(d, a, b, color=MUTED, width=4, dashed=False):
    import math
    (x1, y1), (x2, y2) = a, b
    if dashed:
        n = max(1, int(math.hypot(x2 - x1, y2 - y1) // 16))
        for i in range(n):
            if i % 2 == 0:
                p = (x1 + (x2 - x1) * i / n, y1 + (y2 - y1) * i / n)
                q = (x1 + (x2 - x1) * (i + 1) / n, y1 + (y2 - y1) * (i + 1) / n)
                d.line([p, q], fill=color, width=width)
    else:
        d.line([a, b], fill=color, width=width)
    ang = math.atan2(y2 - y1, x2 - x1)
    for s in (-0.5, 0.5):
        d.line([b, (x2 - 16 * math.cos(ang + s), y2 - 16 * math.sin(ang + s))], fill=color, width=width)


def fit(text, size, bold=False, maxw=900):
    """A font of at most `size` whose text is no wider than maxw (960x540 units)."""
    f = font(size, bold)
    w = f.getlength(text) / S
    return f if w <= maxw else font(size * maxw / w, bold)


def caption(d, text, small=None):
    d.text((W // 2, 60), text, font=fit(text, 38, True), fill=INK, anchor="mm")
    if small:
        d.text((W // 2, 105), small, font=fit(small, 22), fill=MUTED, anchor="mm")


def pin(d, x, y, s=1.0):
    r = int(11 * s)
    d.ellipse((x - r, y - r, x + r, y + r), fill=PIN)
    d.line([(x, y + r), (x, y + int(26 * s))], fill=PIN, width=max(3, int(4 * s)))


def tenants(d, colors, y=380, x0=405):
    for i, c in enumerate(colors):
        cx = x0 + i * 30
        d.ellipse((cx - 11, y - 11, cx + 11, y + 11), fill=c, outline=WHITE, width=2)
    d.text((480, y + 28), "tenants", font=font(16), fill=MUTED, anchor="mm")


def diagram(d, blue_lsn=None, green_lsn=None, repl=True, links=True, tenant_colors=None):
    box(d, APP, INK, "App")
    box(d, WAL, (30, 54, 88), "walpin")
    box(d, BLU, BLUE, "Blue", "old database", lsn=blue_lsn)
    box(d, GRN, GREEN, "Green", "new database", lsn=green_lsn)
    if links:
        arrow(d, (APP[2] + 6, mid(APP)[1]), (WAL[0] - 6, mid(WAL)[1]))
        arrow(d, (WAL[2] + 6, WAL[1] + 30), (BLU[0] - 6, mid(BLU)[1] + 10))
        arrow(d, (WAL[2] + 6, WAL[3] - 30), (GRN[0] - 6, mid(GRN)[1] - 10))
    if repl:
        arrow(d, (820, BLU[3] + 6), (820, GRN[1] - 6), color=GREY, width=4, dashed=True)
        d.text((835, 277), "replication", font=font(18), fill=MUTED, anchor="lm")
    if tenant_colors:
        tenants(d, tenant_colors)


def new():
    im = Image.new("RGB", (W * S, H * S), BG)
    return im, Scaled(ImageDraw.Draw(im))


frames, durations = [], []


def add(im, ms):
    frames.append(im)
    durations.append(ms)


def hold(build, ms):
    im, d = new()
    build(d, im)
    add(im, ms)


# 1. Title
mascot = Image.open(os.path.join(here, "..", "mascot", "mascot-512.png")).convert("RGBA")
# The mascot file has an opaque white background; make the part connected to the
# corners transparent so no white box shows on the slide.
for _corner in ((0, 0), (mascot.width - 1, 0), (0, mascot.height - 1), (mascot.width - 1, mascot.height - 1)):
    ImageDraw.floodfill(mascot, _corner, BG + (0,), thresh=40)
_r = min(300 * S / mascot.width, 300 * S / mascot.height)
mascot = mascot.resize((round(mascot.width * _r), round(mascot.height * _r)), Image.LANCZOS)


def s_title(d, im):
    d.text((W // 2, 120), "walpin", font=font(72, True), fill=INK, anchor="mm")
    t1 = "Move your PostgreSQL database a few tenants at a time."
    d.text((W // 2, 190), t1, font=fit(t1, 30), fill=MUTED, anchor="mm")
    im.paste(mascot, ((W * S - mascot.width) // 2, 240 * S), mascot)


hold(s_title, 2200)

# 2. Where it sits
hold(lambda d, im: (caption(d, "walpin sits between your app and your databases."), diagram(d, repl=False)), 2400)

# 3. Two databases
hold(lambda d, im: (caption(d, "You have an old database and a new one."), diagram(d, repl=True)), 2400)

# 4. Ramp
STEPS = 36 if FINE else 12
for i in range(0, STEPS + 1):
    def s(d, im, i=i):
        caption(d, "Tenants move over a few at a time.")
        moved = i * 6 // STEPS
        cols = [GREEN if k < moved else BLUE for k in range(6)]
        diagram(d, tenant_colors=cols)
        x0, x1 = 300, 660
        d.rounded_rectangle((x0, 450, x1, 470), radius=10, fill=GREY)
        if i:
            d.rounded_rectangle((x0, 450, x0 + (x1 - x0) * i // STEPS, 470), radius=10, fill=GREEN)
        d.text((W // 2, 500), f"{i * 100 // STEPS}% on green", font=font(22, True), fill=INK, anchor="mm")
    im, d = new()
    s(d, im)
    add(im, (70 if FINE else 200) if i < STEPS else 1200)

# 5. The problem: replication takes a moment
MOVE = 16 if FINE else 4
for i in range(0, MOVE + 4):
    def s(d, im, i=i):
        caption(d, "But replication takes a moment.", "A new write has not reached green yet.")
        diagram(d, blue_lsn=42 if i > MOVE else 41, green_lsn=41, tenant_colors=[BLUE] * 6)
        if i <= MOVE:
            t = i / MOVE
            x = WAL[2] + 10 + (BLU[0] - WAL[2] - 40) * t
            y = (WAL[1] + 30) + (mid(BLU)[1] - WAL[1] - 20) * t
            d.ellipse((x - 9, y - 9, x + 9, y + 9), fill=PIN)
            d.text((x, y - 24), "write", font=font(16, True), fill=PIN, anchor="mm")
    im, d = new()
    s(d, im)
    add(im, (70 if FINE else 250) if i < MOVE + 3 else 1200)

# 6. The pin
hold(lambda d, im: (caption(d, "So walpin pins the tenant to blue.", "Reads follow the write."),
                    diagram(d, blue_lsn=42, green_lsn=41, tenant_colors=[BLUE] * 6),
                    pin(d, 405, 340, 0.8), d.text((480, 452), "pinned to blue", font=font(20, True), fill=PIN, anchor="mm")), 2600)

# 7. Release when green catches up
for g in (41, 42):
    def s(d, im, g=g):
        caption(d, "The pin lifts when green catches up.", "LSN is a position in a database's change log.")
        diagram(d, blue_lsn=42, green_lsn=g, tenant_colors=[BLUE] * 5 + [GREEN if g == 42 else BLUE])
        if g < 42:
            pin(d, 555, 340, 0.8)
            d.text((480, 452), "pinned to blue", font=font(20, True), fill=PIN, anchor="mm")
        else:
            d.text((W // 2, 495), "Same LSN on both. The tenant can move.", font=font(24, True), fill=GREEN, anchor="mm")
    im, d = new()
    s(d, im)
    add(im, 900 if g == 41 else 1400)


# 8. Result
def s_result(d, im):
    caption(d, "Your app never reads old data.")
    items = ["No stale reads", "No lost writes", "No downtime"]
    for i, t in enumerate(items):
        y = 200 + i * 80
        d.ellipse((300, y - 20, 340, y + 20), fill=GREEN)
        d.line([(310, y), (319, y + 9), (332, y - 9)], fill=WHITE, width=5)
        d.text((365, y), t, font=font(34, True), fill=INK, anchor="lm")


hold(s_result, 2800)


# 9. End
def s_end(d, im):
    d.text((W // 2, 150), "walpin", font=font(64, True), fill=INK, anchor="mm")
    d.text((W // 2, 235), "LSN-released pins for PostgreSQL migrations.", font=font(28), fill=MUTED, anchor="mm")
    d.text((W // 2, 285), "Tested on PostgreSQL 16, 17, 18 and 19.", font=font(26, True), fill=INK, anchor="mm")
    d.text((W // 2, 345), "github.com/apjapj/walpin", font=font(34, True), fill=BLUE, anchor="mm")
    d.text((W // 2, 425), "Early software. Not yet for production use.", font=font(24), fill=MUTED, anchor="mm")
    d.text((W // 2, 463), "Read the limits before you rely on it.", font=font(24), fill=MUTED, anchor="mm")


hold(s_end, 3200)

if not os.environ.get("WALPIN_NOSAVE"):
    out = sys.argv[1] if len(sys.argv) > 1 else here
    os.makedirs(out, exist_ok=True)
    frames[0].save(os.path.join(out, "walpin.gif"), save_all=True, append_images=frames[1:],
                   duration=durations, loop=0, optimize=True)
    frames[0].save(os.path.join(out, "walpin.png"), format="PNG", save_all=True, append_images=frames[1:],
                   duration=durations, loop=0)
    print(len(frames), "frames,", sum(durations) / 1000, "s")

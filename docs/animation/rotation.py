#!/usr/bin/env python3
"""Draw the animation of the 0.44.0 pin store: rotation.gif (and frames for a video).

Usage: python3 docs/animation/rotation.py [outdir]   (needs Pillow and DejaVu fonts)
WALPIN_SCALE=2 draws at 1920x1080; WALPIN_FRAMES=dir also writes numbered PNG frames
(10 a second) for ffmpeg. Scene 1: up to 0.43.0 every transaction left an old version of
its tenant's row, and a long transaction on the server kept vacuum from removing them.
Scene 2: from 0.44.0 the records go into three tables that take turns and are emptied whole.
"""
import os
import sys
from PIL import Image, ImageDraw, ImageFont

W, H = 960, 540
S = int(os.environ.get("WALPIN_SCALE", "1"))
BG, INK, MUTED = (247, 250, 252), (27, 42, 58), (120, 135, 152)
BLUE, GREEN, PIN, GREY, WHITE, RED = (47, 111, 222), (47, 166, 106), (232, 89, 12), (200, 210, 220), (255, 255, 255), (214, 64, 64)
FONT = "/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf"
BOLD = "/usr/share/fonts/truetype/dejavu/DejaVuSans-Bold.ttf"


def font(size, bold=False):
    return ImageFont.truetype(BOLD if bold else FONT, int(size * S))


def sc(v):
    return tuple(sc(x) for x in v) if isinstance(v, (tuple, list)) else v * S


class Frame:
    def __init__(self):
        self.im = Image.new("RGB", (W * S, H * S), BG)
        self.d = ImageDraw.Draw(self.im)

    def rect(self, xy, fill=None, outline=None, width=1, r=12):
        self.d.rounded_rectangle(sc(xy), radius=r * S, fill=fill, outline=outline, width=width * S)

    def dot(self, x, y, r, fill):
        self.d.ellipse(sc((x - r, y - r, x + r, y + r)), fill=fill)

    def text(self, x, y, t, size=20, bold=False, fill=INK, anchor="mm"):
        self.d.text(sc((x, y)), t, font=font(size, bold), fill=fill, anchor=anchor)


def head(f, title, sub):
    f.text(W // 2, 46, title, 32, True)
    f.text(W // 2, 86, sub, 19, fill=MUTED)


def session(f, on, label="a transaction left open on the store server"):
    if on:
        f.rect((60, 118, 900, 150), fill=(255, 236, 224), outline=PIN, width=2, r=10)
        f.text(480, 134, label, 17, True, fill=PIN)


def latency(f, ms):
    t = f"{ms:.0f} ms" if ms < 1000 else f"{ms / 1000:.0f} s"
    f.text(820, 470, "slowest writes wait", 16, fill=MUTED)
    f.text(820, 500, t, 30, True, fill=RED if ms > 100 else GREEN)


def before(i, n):
    """Scene 1. i of n: the first third with vacuum at work, then a long transaction."""
    f = Frame()
    held = i >= n // 3
    head(f, "Up to 0.43: every write rewrote one row", "each rewrite leaves the old version behind for vacuum to clear")
    session(f, held)
    f.rect((90, 190, 300, 270), fill=BLUE)
    f.text(195, 218, "tenant's row", 22, True, fill=WHITE)
    f.text(195, 248, "in the pin store", 16, fill=WHITE)
    f.text(600, 180, "old versions", 17, fill=MUTED)
    if held:
        dead = min(230, 12 + (i - n // 3) * 6)
    else:
        dead = 4 + (i % 6) * 2
    for k in range(dead):
        f.rect((360 + (k % 23) * 21, 200 + (k // 23) * 21, 376 + (k % 23) * 21, 216 + (k // 23) * 21), fill=GREY, r=3)
    if held:
        f.text(380, 470, "vacuum may remove nothing", 19, True, fill=PIN)
        f.text(380, 498, "while that transaction is open", 19, True, fill=PIN)
        latency(f, min(150000, 8 * 1.22 ** (i - n // 3)))
    else:
        f.text(380, 484, "vacuum keeps up", 19, True, fill=GREEN)
        latency(f, 8)
    return f.im


def after(i, n):
    """Scene 2. Three tables take turns; the long transaction is there throughout."""
    f = Frame()
    head(f, "0.44: three tables take turns", "one is written for 30 seconds, the next is emptied whole before its turn")
    session(f, True)
    slot, step = (i * 3 // n) % 3, ((i * 3) % n) / n
    for t in range(3):
        x = 110 + t * 260
        writing, emptied = t == slot, t == (slot + 1) % 3
        f.rect((x, 190, x + 220, 400), fill=WHITE, outline=PIN if writing else GREY, width=4 if writing else 2)
        f.text(x + 110, 212, f"table {t}", 20, True)
        if writing:
            label, col, rows = "being written", PIN, int(4 + step * 44)
        elif emptied:
            label, col, rows = ("emptied whole", GREEN, 0) if step > 0.25 else ("full", MUTED, 48)
        else:
            label, col, rows = "full, waiting its turn", MUTED, 48
        if i < n // 3 and t != 0:
            label, col, rows = ("empty", MUTED, 0)
        for k in range(rows):
            f.dot(x + 26 + (k % 8) * 24, 244 + (k // 8) * 24, 7, BLUE)
        f.text(x + 110, 420, label, 17, True, fill=col)
    f.text(330, 480, "emptying a table needs no vacuum", 19, True, fill=GREEN)
    latency(f, 7)
    return f.im


def main():
    out = sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(os.path.abspath(__file__))
    frames = [before(i, 45) for i in range(45)] + [before(44, 45)] * 12
    frames += [after(i, 108) for i in range(108)] + [after(107, 108)] * 15
    fd = os.environ.get("WALPIN_FRAMES")
    if fd:
        os.makedirs(fd, exist_ok=True)
        for k, im in enumerate(frames):
            im.save(os.path.join(fd, f"f{k:04d}.png"))
        return
    small = [im.quantize(colors=64, method=Image.Quantize.MEDIANCUT) for im in frames]
    small[0].save(os.path.join(out, "rotation.gif"), save_all=True, append_images=small[1:], duration=100, loop=0, optimize=True)


if __name__ == "__main__":
    main()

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


def session(f, on, label="the test holds a transaction open on the store server"):
    if on:
        f.rect((60, 118, 900, 150), fill=(255, 236, 224), outline=PIN, width=2, r=10)
        f.text(480, 134, label, 17, True, fill=PIN)


def latency(f, ms):
    t = f"{ms:.0f} ms" if ms < 1000 else "2 minutes"
    f.text(815, 462, "the slowest writes wait", 15, fill=MUTED)
    f.text(815, 494, t, 30, True, fill=RED if ms > 100 else GREEN)


def note(f, step, lines):
    """The explanation for what is on screen: a numbered step and one or two plain sentences."""
    f.rect((60, 438, 700, 520), fill=WHITE, outline=GREY, width=2, r=12)
    f.dot(92, 479, 17, INK)
    f.text(92, 479, str(step), 19, True, fill=WHITE)
    ys = [479] if len(lines) == 1 else [466, 492]
    for y, t in zip(ys, lines):
        f.text(122, y, t, 17, anchor="lm")


def intro(title, lines):
    f = Frame()
    f.text(W // 2, 150, title, 34, True)
    for k, t in enumerate(lines):
        f.text(W // 2, 230 + k * 40, t, 22, fill=INK if k == 0 else MUTED)
    return f.im


BEFORE = [  # (frames, held, step, explanation)
    (35, False, 1, ["Every write that ends rewrites its tenant's row.", "PostgreSQL keeps the old version of the row for a while."]),
    (35, False, 2, ["Vacuum clears the old versions away.", "A few are always there, and that is fine."]),
    (40, True, 3, ["In the test I now hold a transaction open on that server,", "as a backup or a long report would."]),
    (45, True, 4, ["Vacuum may not remove anything that transaction could", "still see. Every write now wades through the pile."]),
]
AFTER = [
    (40, 1, ["A write no longer touches a shared row. It adds a small", "record to the table whose turn it is."]),
    (40, 2, ["After 30 seconds the next table takes over."]),
    (45, 3, ["The table after that is emptied in one go, after what", "it held has been folded into the pins."]),
    (50, 4, ["Emptying a table needs no vacuum, so the open", "transaction is no longer in anyone's way."]),
]


def before(i):
    """Scene 1: one row, its old versions, and a transaction left open."""
    at = 0
    for frames, held, step, lines in BEFORE:
        if i < at + frames:
            break
        at += frames
    f = Frame()
    head(f, "Up to 0.43: every write rewrote one row", "the pin store keeps one row for each tenant that must stay on its database")
    session(f, held)
    f.rect((90, 190, 300, 270), fill=BLUE)
    f.text(195, 218, "tenant's row", 22, True, fill=WHITE)
    f.text(195, 248, "in the pin store", 16, fill=WHITE)
    f.text(600, 180, "old versions of that row", 17, fill=MUTED)
    since = i - sum(x[0] for x in BEFORE[:2])
    dead = min(230, 12 + since * 3) if held else 4 + (i % 6) * 2
    for k in range(dead):
        f.rect((360 + (k % 23) * 21, 200 + (k // 23) * 21, 376 + (k % 23) * 21, 216 + (k // 23) * 21), fill=GREY, r=3)
    note(f, step, lines)
    latency(f, 116000 if step == 4 else 8)  # the measured p99 of 0.43: about 8 ms, and 116 s and more when held
    return f.im


def after(i):
    """Scene 2: three tables take turns; the transaction is left open throughout."""
    n = sum(x[0] for x in AFTER)
    at = 0
    for frames, step, lines in AFTER:
        if i < at + frames:
            break
        at += frames
    f = Frame()
    head(f, "0.44: three tables take turns", "a write adds a record to a table; nothing shared is rewritten")
    session(f, True)
    turn = n // 4
    slot, part = (i // turn) % 3, (i % turn) / turn
    for t in range(3):
        x = 110 + t * 260
        writing, emptied = t == slot, t == (slot + 1) % 3
        f.rect((x, 180, x + 220, 380), fill=WHITE, outline=PIN if writing else GREY, width=4 if writing else 2)
        f.text(x + 110, 200, f"table {t}", 19, True)
        if writing:
            label, col, rows = "being written", PIN, int(4 + part * 44)
        elif emptied:
            label, col, rows = ("emptied in one go", GREEN, 0) if part > 0.3 or i < turn else ("full", MUTED, 48)
        else:
            label, col, rows = ("full, waits its turn", MUTED, 48) if i >= turn else ("empty", MUTED, 0)
        for k in range(rows):
            f.dot(x + 26 + (k % 8) * 24, 226 + (k // 8) * 24, 7, BLUE)
        f.text(x + 110, 402, label, 17, True, fill=col)
    note(f, step, lines)
    latency(f, 7)
    return f.im


def closing():
    return intro("Measured, with the test's transaction held open", [
        "The slowest 1 % of writes waited about 7 ms with 0.44.",
        "With 0.43 they waited two minutes.",
        "800 writes a second, one tenant, one test host, PostgreSQL 16, 18 and 19.",
    ])


def frames_all():
    fr = [intro("Why 0.44 changed the pin store", [
        "walpin notes each write in a small database, the pin store.",
        "Up to 0.43 that note rewrote one shared row.",
        "Here is what went wrong with that, and what replaced it.",
    ])] * 40
    nb = sum(x[0] for x in BEFORE)
    fr += [before(i) for i in range(nb)] + [before(nb - 1)] * 15
    na = sum(x[0] for x in AFTER)
    fr += [after(i) for i in range(na)] + [after(na - 1)] * 10
    return fr + [closing()] * 50


def main():
    out = sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(os.path.abspath(__file__))
    frames = frames_all()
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

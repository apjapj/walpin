#!/usr/bin/env python3
"""Draw snapshot.gif: 0.43.0 and 0.44.0 given the same 43,999 writes (800 a second for 55 s)
while a transaction is held open on the pin store's server.

Usage: python3 docs/animation/snapshot.py [outdir]   (needs Pillow and DejaVu fonts; imports rotation.py)
WALPIN_SCALE=2 and WALPIN_FRAMES=dir as in rotation.py. The numbers are the writes completed in
each second of one recorded run of each version (loadlab, walpin-stall findings of 22 December
2026, runs oldhold-r1 and newhold-r1): nothing here is simulated.
"""
import os
import sys
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from rotation import Frame, head, session, INK, MUTED, GREEN, RED, GREY, WHITE  # noqa: E402
from PIL import Image  # noqa: E402

OLD = [0, 0, 0, 323,771,562,544,469,406,389,332,358,321,269,295,268,224,215,255,234,235,192,234,268,179,179,184,188,197,163,214,180,190,141,157,169,168,162,173,135,165,171,152,140,139,126,141,142,115,120,152,118,110,140,124,152,108,99,106,134,160,146,508,592,488,401,382,353,329,285,311,343,298,288,218,264,201,209,188,210,233,222,188,193,209,184,218,151,191,204,209,184,138,139,178,184,172,167,135,173,162,167,133,146,117,96,114,130,152,129,113,119,106,136,160,128,97,104,102,83,119,133,821,1450,1191,902,710,706,629,584,552,473,465,493,436,386,358,380,355,347,334,352,281,311,293,260,267,252,266,247,224,249,249,253,250,240,241,237,204,228,189,157,154,228,221,172,181,192,188,182,166,173,131]
NEW = [796,799,799,802,800,799,800,800,801,800,799,800,800,801,799,801,799,800,801,800,800,801,798,801,801,799,800,800,800,800,800,800,799,802,799,799,801,800,800,800,800,799,800,801,800,800,800,799,801,799,801,800,800,799,801,3]
TOTAL = 43999  # 800 a second for 55 s


def done(per_second, t):
    return min(TOTAL, sum(per_second[:t]))


def lane(f, y, name, why, per_second, t, col):
    n = done(per_second, t)
    f.text(70, y - 36, name, 24, True, anchor="lm")
    f.text(250, y - 34, why, 16, fill=MUTED, anchor="lm")
    f.rect((70, y - 14, 890, y + 26), fill=WHITE, outline=GREY, width=2, r=10)
    w = 816 * n / TOTAL
    if w > 6:
        f.rect((72, y - 12, 72 + w, y + 24), fill=col, r=8)
    sent = min(TOTAL, 800 * t)  # what the test has sent by now: the bar should reach this line
    if t > 0:
        x = 72 + 816 * sent / TOTAL
        f.rect((x - 2, y - 22, x + 2, y + 34), fill=INK, r=1)
    if n >= TOTAL:
        f.text(480, y + 46, f"all 44,000 written after {min(t, len(per_second))} seconds", 18, True, fill=col)
    elif sent - n > 800:
        f.text(480, y + 46, f"{n:,} written of {sent:,} sent: {sent - n:,} still waiting", 18, fill=INK)
    else:
        f.text(480, y + 46, f"{n:,} written of {sent:,} sent: keeping up", 18, fill=INK)


def frame(t, say):
    f = Frame()
    head(f, "The same 44,000 writes for both versions", "800 are sent every second. Bar: writes done. Dark line: writes sent. A fuller bar is better.")
    session(f, True, "the test holds a transaction open on the store server, as a backup would")
    lane(f, 232, "walpin 0.44", "adds a record, rewrites nothing shared", NEW, t, GREEN)
    lane(f, 352, "walpin 0.43", "rewrites its tenant's row, wading through old versions", OLD, t, RED)
    f.rect((60, 452, 900, 520), fill=WHITE, outline=GREY, width=2, r=12)
    f.text(84, 486, f"{t} s", 30, True, anchor="lm")
    f.text(200, 486, say, 18, anchor="lm")
    return f.im


def saying(t):
    if t == 0:
        return "Both start with nothing written. The clock is the test's own."
    if t < 20:
        return "0.44 writes all 800 a second. 0.43 manages a few hundred."
    if t < len(NEW):
        return "0.43 slows further: the pile of old row versions keeps growing."
    if t < 100:
        return "0.44 is done. 0.43 still has most of its writes queued."
    if t < len(OLD):
        return "Nothing fails: every write of 0.43 arrives, only late."
    return "0.43 needed three times as long. Counts as measured, one run each."


def main():
    out = sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(os.path.abspath(__file__))
    ts = [0] * 25 + list(range(1, 61)) + [60] * 10 + list(range(62, len(OLD) + 1, 2)) + [len(OLD)] * 40
    frames = [frame(t, saying(t)) for t in ts]
    fd = os.environ.get("WALPIN_FRAMES")
    if fd:
        os.makedirs(fd, exist_ok=True)
        for k, im in enumerate(frames):
            im.save(os.path.join(fd, f"f{k:04d}.png"))
        return
    small = [im.quantize(colors=64, method=Image.Quantize.MEDIANCUT) for im in frames]
    small[0].save(os.path.join(out, "snapshot.gif"), save_all=True, append_images=small[1:], duration=100, loop=0, optimize=True)


if __name__ == "__main__":
    main()

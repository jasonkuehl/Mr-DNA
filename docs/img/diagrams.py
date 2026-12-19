#!/usr/bin/env python3
"""Draws the documentation diagrams as hand-placed SVGs (no auto-layout, so
nothing overlaps). Stdlib only. Run from anywhere:

    python3 docs/img/diagrams.py

Every box checks that its text fits (with a conservative character width),
so a too-long label fails loudly instead of spilling over a border.
"""
import os

OUT = os.path.dirname(os.path.abspath(__file__))

BG, PANEL, LINE = "#0f1a12", "#16251a", "#2c4a33"
TEXT, MUTED = "#e8efe4", "#a9b9a5"
AMBER, GREEN, RED, BLUE, GREY = "#f2a81d", "#3fa34d", "#e5534b", "#4f8ff7", "#6f8a74"
FONT = "Segoe UI, Helvetica Neue, Helvetica, Arial, sans-serif"
CHAR = {12: 7.0, 13: 7.6, 14: 8.2, 15: 8.8, 16: 9.4, 18: 10.6, 20: 11.8}  # wide on purpose


def esc(s):
    return s.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")


class Svg:
    def __init__(self, w, h, title):
        self.w, self.h, self.title, self.p, self.markers = w, h, title, [], set()
        self.rect(0, 0, w, h, BG, BG, rx=16)

    def rect(self, x, y, w, h, fill, stroke, rx=12, sw=1.5, dash=None, opacity=None):
        d = f' stroke-dasharray="{dash}"' if dash else ""
        o = f' fill-opacity="{opacity}"' if opacity is not None else ""
        self.p.append(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="{rx}" fill="{fill}"{o} stroke="{stroke}" stroke-width="{sw}"{d}/>')

    def text(self, x, y, s, size=14, fill=TEXT, weight=400, anchor="middle", maxw=None, spacing=None):
        if maxw is not None:
            need = len(s) * CHAR[size] * (1.08 if weight >= 600 else 1)
            assert need <= maxw, f"text too wide ({need:.0f} > {maxw}): {s!r}"
        ls = f' letter-spacing="{spacing}"' if spacing else ""
        self.p.append(f'<text x="{x}" y="{y}" font-family="{FONT}" font-size="{size}" font-weight="{weight}" '
                      f'fill="{fill}" text-anchor="{anchor}"{ls}>{esc(s)}</text>')

    def box(self, x, y, w, h, title, lines=(), color=LINE, title_color=TEXT, title_size=15, fill=PANEL,
            align="middle", dash=None, sw=1.8):
        self.rect(x, y, w, h, fill, color, sw=sw, dash=dash)
        n = 1 + len(lines)
        block = title_size + 4 + len(lines) * 19
        top = y + (h - block) / 2 + title_size - 2
        tx = x + w / 2 if align == "middle" else x + 16
        self.text(tx, top, title, title_size, title_color, 700, align, maxw=w - 24)
        for i, ln in enumerate(lines):
            self.text(tx, top + 6 + (i + 1) * 19, ln, 13, MUTED, 400, align, maxw=w - 24)
        assert block <= h - 12, f"box too short for its text: {title!r}"
        return n

    def marker(self, color):
        mid = "m" + color.strip("#")
        if mid not in self.markers:
            self.markers.add(mid)
            self.p.insert(0, f'<defs><marker id="{mid}" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="8" '
                             f'markerHeight="8" orient="auto-start-reverse"><path d="M0,0 L10,5 L0,10 z" fill="{color}"/></marker></defs>')
        return mid

    def arrow(self, x1, y1, x2, y2, color=MUTED, label=None, sw=2, dash=None, label_dy=-9, label_color=None):
        mid = self.marker(color)
        d = f' stroke-dasharray="{dash}"' if dash else ""
        self.p.append(f'<line x1="{x1}" y1="{y1}" x2="{x2}" y2="{y2}" stroke="{color}" stroke-width="{sw}"{d} marker-end="url(#{mid})"/>')
        if label:
            lx, ly = (x1 + x2) / 2, (y1 + y2) / 2 + label_dy
            if x1 == x2:  # vertical arrow: label to the right
                self.text(x1 + 12, ly + 13, label, 12, label_color or MUTED, 600, "start")
            else:
                self.text(lx, ly, label, 12, label_color or MUTED, 600, maxw=abs(x2 - x1) - 6)

    def header(self, x, y, s, anchor="middle"):
        self.text(x, y, s, 12, GREY, 700, anchor, spacing="1.5")

    def save(self, name):
        body = "\n  ".join(self.p)
        svg = (f'<svg xmlns="http://www.w3.org/2000/svg" width="{self.w}" height="{self.h}" '
               f'viewBox="0 0 {self.w} {self.h}" role="img" aria-label="{esc(self.title)}">\n'
               f'  <title>{esc(self.title)}</title>\n  {body}\n</svg>\n')
        with open(os.path.join(OUT, name), "w") as f:
            f.write(svg)
        print("wrote", name)


def overview():
    s = Svg(970, 420, "How Mr-DNA fits together")
    s.header(150, 44, "YOU USE")
    s.header(485, 44, "ON EACH DOCKER HOST")
    s.header(825, 44, "IT TALKS TO")
    # left: how you interact
    s.box(20, 88, 260, 92, "Discord channel", ["Approve · Skip · Notes"], color=BLUE)
    s.box(20, 238, 260, 92, "Web UI  :8120", ["dashboard · settings · history", "LAN or VPN only"], color=BLUE)
    # middle: Mr-DNA
    s.rect(350, 70, 270, 280, PANEL, AMBER, sw=2.2)
    s.text(485, 108, "Mr-DNA", 20, AMBER, 700)
    for i, ln in enumerate(["checks every night", "posts new versions", "waits out the cooldown",
                            "deploys what you approve", "rolls back if unhealthy"]):
        s.text(374, 150 + i * 38, f"{i + 1}", 14, AMBER, 700, "start")
        s.text(398, 150 + i * 38, ln, 14, TEXT, 400, "start", maxw=210)
    # right: what it talks to
    s.box(710, 70, 240, 80, "Docker", ["runs your compose stacks"], color=GREEN)
    s.box(710, 170, 240, 80, "Image registries", ["Docker Hub, GHCR, ..."])
    s.box(710, 270, 240, 80, "Release notes", ["GitHub / Gitea releases"])
    s.arrow(282, 134, 348, 134, BLUE, "buttons")
    s.arrow(282, 284, 348, 284, BLUE, "browser")
    s.arrow(622, 110, 708, 110, GREEN, "deploys")
    s.arrow(622, 210, 708, 210, MUTED, "checks")
    s.arrow(622, 310, 708, 310, MUTED, "reads")
    s.text(485, 396, "The Discord bot connects outbound only: nothing on your network is exposed to the internet.",
           13, MUTED, maxw=920)
    s.save("overview.svg")


def lifecycle():
    s = Svg(940, 760, "The life of an update")
    s.text(40, 40, "The life of an update", 18, TEXT, 700, "start")
    x, w, h, gap = 40, 400, 72, 46
    bx, bw = 570, 340
    steps = [
        ("1  New version found", ["digest pinned · notes fetched · posted"], LINE, TEXT),
        ("2  Cooldown: 7 days", ["approve any time · Update now skips it"], AMBER, AMBER),
        ("3  Tag checked again", ["still the digest you reviewed?"], LINE, TEXT),
        ("4  Deployed", ["pinned digest · docker compose up -d"], LINE, TEXT),
        ("5  Health check", ["healthy within 3 minutes?"], LINE, TEXT),
        ("Applied", ["reported in Discord and the web UI"], GREEN, GREEN),
    ]
    ys = [70 + i * (h + gap) for i in range(len(steps))]
    for (t, lines, c, tc), y in zip(steps, ys):
        s.box(x, y, w, h, t, lines, color=c, title_color=tc, align="start")
    cx = x + w / 2
    labels = {1: "cooldown over, and approved (or auto)", 2: "same digest", 4: "healthy"}
    for i in range(len(steps) - 1):
        s.arrow(cx, ys[i] + h + 2, cx, ys[i + 1] - 3, MUTED, labels.get(i))
    branches = {
        1: ("Skipped", ["never offered again"], GREY, "Skip"),
        2: ("Retired, with a warning", ["the new content gets a fresh cooldown"], AMBER, "tag re-pushed"),
        4: ("Rolled back", ["old version restored · alert with logs"], RED, "unhealthy"),
    }
    for i, (t, lines, c, lab) in branches.items():
        y = ys[i]
        s.box(bx, y, bw, h, t, lines, color=c, title_color=c, align="start")
        s.arrow(x + w + 2, y + h / 2, bx - 3, y + h / 2, c, lab)
    s.save("lifecycle.svg")


def cooldown():
    s = Svg(960, 310, "Cooldown and digest pinning timeline")
    s.text(40, 40, "Cooldown and digest pinning", 18, TEXT, 700, "start")
    y = 160
    d0, d2, d7 = 120, 335, 560
    s.rect(d0, y - 30, d7 - d0, 30, AMBER, AMBER, rx=4, sw=0, opacity=0.16)
    s.text((d0 + d7) / 2, y - 10, "7-day cooldown, from when Mr-DNA first saw it", 13, AMBER, 600, maxw=d7 - d0 - 10)
    s.p.append(f'<line x1="60" y1="{y}" x2="{d7 + 20}" y2="{y}" stroke="{LINE}" stroke-width="3"/>')
    for x, day in ((d0, "Day 0"), (d2, "Day 2"), (d7, "Day 7")):
        s.p.append(f'<circle cx="{x}" cy="{y}" r="7" fill="{AMBER}"/>')
        s.text(x, y - 42, day, 15, AMBER, 700)
    notes = {
        d0: ["1.27.0 appears", "its digest is pinned", "the clock starts"],
        d2: ["you press Approve", "status: approved", "nothing changes yet"],
        d7: ["cooldown over:", "is the tag still the", "pinned digest?"],
    }
    for x, lines in notes.items():
        for i, ln in enumerate(lines):
            s.text(x, y + 32 + i * 19, ln, 13, TEXT if i == 0 else MUTED, 600 if i == 0 else 400, maxw=190)
    s.text(d2, y + 32 + 3 * 19 + 4, "(Update now: deploys today)", 12, GREY, 400, maxw=190)
    s.box(700, 62, 236, 76, "Yes", ["deploy exactly that digest"], color=GREEN, title_color=GREEN)
    s.box(700, 186, 236, 76, "No: tag re-pushed", ["retire, warn, new cooldown"], color=RED, title_color=RED)
    s.arrow(d7 + 22, y - 4, 698, 102, GREEN)
    s.arrow(d7 + 22, y + 4, 698, 222, RED)
    s.save("cooldown.svg")


def security():
    s = Svg(1090, 450, "Who can steer Mr-DNA, and what stands in the way")
    cols = {"who": (30, 210), "gate": (300, 260), "md": (620, 200), "ctl": (880, 196)}
    s.header(cols["who"][0] + cols["who"][1] / 2, 46, "WHO")
    s.header(cols["gate"][0] + cols["gate"][1] / 2, 46, "GATES")
    s.header(cols["md"][0] + cols["md"][1] / 2, 46, "HARDENED CONTAINER")
    s.header(cols["ctl"][0] + cols["ctl"][1] / 2, 46, "WHAT IT REACHES")
    rows = [80, 180, 280]
    h = 80
    who = [("Web UI users", ["LAN / VPN / HTTPS"], BLUE, TEXT),
           ("Discord users", ["only allowed IDs"], BLUE, TEXT),
           ("Image publishers", ["untrusted"], GREY, MUTED)]
    gates = [("Login", ["bcrypt · lockout · CSRF header"]),
             ("Allowlist", ["user ID + channel checked"]),
             ("Cooldown + pinning", ["7 days · the exact digest"])]
    ctl = [("Docker", ["= root on the host"], RED, RED),
           ("Registries", ["read-only lookups"], LINE, TEXT),
           ("Release notes", ["allowlisted sites only"], LINE, TEXT)]
    x, w = cols["who"]
    for (t, l, c, tc), y in zip(who, rows):
        s.box(x, y, w, h, t, l, color=c, title_color=tc, dash="6 4" if c == GREY else None)
    x, w = cols["gate"]
    for (t, l), y in zip(gates, rows):
        s.box(x, y, w, h, t, l, color=AMBER, title_color=AMBER)
    mx, mw = cols["md"]
    s.rect(mx, rows[0], mw, rows[-1] + h - rows[0], PANEL, GREEN, sw=2.2)
    s.text(mx + mw / 2, rows[0] + 44, "Mr-DNA", 20, GREEN, 700)
    for i, ln in enumerate(["read-only filesystem", "capabilities dropped", "no-new-privileges",
                            "every action logged", "with who did it"]):
        s.text(mx + mw / 2, rows[0] + 92 + i * 30, ln, 14, TEXT, 400, maxw=mw - 24)
    x, w = cols["ctl"]
    for (t, l, c, tc), y in zip(ctl, rows):
        s.box(x, y, w, h, t, l, color=c, title_color=tc)
    for i, y in enumerate(rows):
        cy = y + h / 2
        c = GREY if i == 2 else BLUE
        s.arrow(cols["who"][0] + cols["who"][1] + 2, cy, cols["gate"][0] - 3, cy, c, dash="6 4" if i == 2 else None)
        s.arrow(cols["gate"][0] + cols["gate"][1] + 2, cy, mx - 3, cy, AMBER)
        s.arrow(mx + mw + 2, cy, cols["ctl"][0] - 3, cy, RED if i == 0 else MUTED, sw=3 if i == 0 else 2)
    s.text(545, 404, "Web UI and Discord users can only accept or refuse versions Mr-DNA offered for images you already run.",
           13, MUTED, maxw=1000)
    s.text(545, 426, "They can't switch images, run commands or start new containers.", 13, MUTED, maxw=1000)
    s.save("security.svg")


def policy_matrix():
    s = Svg(900, 490, "What each policy does with each kind of update")
    s.text(40, 40, "Policy at a glance", 18, TEXT, 700, "start")
    s.text(40, 64, "What Mr-DNA does when the newest release is a...", 13, MUTED, 400, "start", maxw=600)
    cols = ["rebuild (digest)", "patch  1.2.3 → 1.2.4", "minor  1.2 → 1.3", "major  1 → 2"]
    rows = [("approve  (default)", "AAAA"), ("auto, level digest", "GAAA"), ("auto, level patch", "GGAA"),
            ("auto, level minor", "GGGA"), ("auto, level major", "GGGG"), ("notify", "TTTT"), ("ignore", "OOOO")]
    kinds = {"G": ("applies itself", GREEN), "A": ("asks you", AMBER), "T": ("tells you", BLUE), "O": ("not checked", GREY)}
    x0, y0, lw, cw, rh = 40, 90, 200, 160, 40
    for j, c in enumerate(cols):
        s.text(x0 + lw + j * cw + cw / 2, y0 + 16, c, 12, MUTED, 700, maxw=cw - 8)
    for i, (name, cells) in enumerate(rows):
        y = y0 + 32 + i * (rh + 6)
        s.text(x0, y + rh / 2 + 5, name, 14, TEXT, 600, "start", maxw=lw - 10)
        for j, k in enumerate(cells):
            label, color = kinds[k]
            cx = x0 + lw + j * cw
            s.rect(cx + 4, y, cw - 8, rh, color, color, rx=8, sw=1.5, opacity=0.18)
            s.text(cx + cw / 2, y + rh / 2 + 5, label, 13, color, 700, maxw=cw - 16)
    ly = y0 + 32 + len(rows) * (rh + 6) + 22
    s.text(40, ly, "Auto updates still wait out the cooldown (7 days by default). \"Asks you\" = Discord buttons + web UI.",
           13, MUTED, 400, "start", maxw=820)
    s.save("policies.svg")


def fleet():
    s = Svg(1000, 600, "Mr-DNA Control: hosts report in, Control shows them and passes on your clicks")
    s.header(130, 44, "YOU")
    s.header(470, 44, "MR-DNA CONTROL")
    s.header(845, 44, "EACH DOCKER HOST")

    s.box(20, 110, 220, 110, "In a browser", ["see every host", "click Update now,", "Approve, Skip, Check"], color=BLUE)

    s.rect(320, 70, 300, 300, PANEL, AMBER, sw=2.2)
    s.text(470, 106, "Mr-DNA Control", 20, AMBER, 700)
    for i, ln in enumerate(["every host's containers, labels,", "policies, open updates,",
                            "cooldowns and history"]):
        s.text(470, 142 + i * 22, ln, 14, TEXT, 400, maxw=270)
    for i, ln in enumerate(["keeps your clicks as", "pending actions per host"]):
        s.text(470, 226 + i * 22, ln, 14, TEXT, 400, maxw=270)
    for i, ln in enumerate(["no Docker socket; your actions", "go back as replies to check-ins"]):
        s.text(470, 300 + i * 22, ln, 14, MUTED, 400, maxw=270)

    hosts = [("Host A · agent", ["reads its labels, checks,", "updates, rolls back"]),
             ("Host B · agent", ["same as today's Mr-DNA,", "plus reporting in"]),
             ("Host C · agent", ["Control down? keeps its", "schedule and auto updates"])]
    for i, (name, lines) in enumerate(hosts):
        y = 70 + i * 105
        s.box(720, y, 260, 90, name, lines, color=GREEN)
        cy = y + 45
        if i == 0:
            s.arrow(718, cy - 12, 622, cy - 12, GREEN, "report", label_color=GREEN)
            s.arrow(622, cy + 12, 718, cy + 12, AMBER, "reply", dash="6 4", label_dy=22, label_color=AMBER)
        else:
            s.arrow(718, cy - 12, 622, cy - 12, GREEN)
            s.arrow(622, cy + 12, 718, cy + 12, AMBER, dash="6 4")

    s.arrow(242, 150, 318, 150, BLUE, "clicks", label_color=BLUE)
    s.arrow(318, 186, 242, 186, MUTED, "view", label_dy=22)

    # one update, step by step
    s.header(20, 416, "ONE CLICK, STEP BY STEP", anchor="start")
    steps = [("1 · Host checks in", ["sends status; waits up", "to 60s for an answer"]),
             ("2 · You click", ["Control answers the", "waiting check-in at once"]),
             ("3 · Host runs it", ["pinned image, health", "check, rollback if bad"]),
             ("4 · Next check-in", ["the result shows", "up in Control"])]
    for i, (title, lines) in enumerate(steps):
        x = 20 + i * 245
        s.box(x, 430, 225, 96, title, lines, color=LINE, title_size=14)
        if i < 3:
            s.arrow(x + 227, 478, x + 243, 478, MUTED, sw=2)

    s.text(500, 568, "Labels decide everything on each host; Control only shows them. Hosts dial out, so they open no ports.",
           13, MUTED, maxw=960)
    s.save("fleet.svg")


if __name__ == "__main__":
    overview()
    lifecycle()
    cooldown()
    security()
    policy_matrix()
    fleet()

#!/usr/bin/env python3
"""Generates the README's before-and-after architecture diagrams in docs/img:
architecture-rds-{light,dark}.svg (RDS for PostgreSQL and PostgreSQL on EC2) and
architecture-aurora-{light,dark}.svg (Aurora PostgreSQL). Edit and rerun:
python3 docs/img/architecture.py"""
import os

THEMES = {
    "light": dict(panel="#f5f5f7", panel_stroke="none", card="#ffffff", card_stroke="#d2d2d7",
                  store="#eef0f3", store_stroke="#aeaeb2",
                  text="#1d1d1f", sub="#6e6e73", line="#8e8e93", accent="#0071e3", accent_fill=0.07),
    "dark": dict(panel="#161b22", panel_stroke="#21262d", card="#1f242c", card_stroke="#3d444d",
                 store="#262c35", store_stroke="#57606a",
                 text="#f0f3f6", sub="#9198a1", line="#7d8590", accent="#2997ff", accent_fill=0.14),
}
FONT = "-apple-system, BlinkMacSystemFont, 'SF Pro Text', 'Segoe UI', Roboto, Helvetica, Arial, sans-serif"


class Canvas:
    def __init__(self, t, height, title, desc):
        self.t, self.out = t, []
        self.add(f'<svg xmlns="http://www.w3.org/2000/svg" width="830" height="{height}" viewBox="0 0 830 {height}" font-family="{FONT}" role="img" aria-labelledby="t d">')
        self.add(f'<title id="t">{title}</title>')
        self.add(f'<desc id="d">{desc}</desc>')

    def add(self, s):
        self.out.append(s)

    def text(self, x, y, s, size=12, weight=400, color=None, anchor="start"):
        self.add(f'<text x="{x}" y="{y}" font-size="{size}" font-weight="{weight}" fill="{color or self.t["sub"]}" text-anchor="{anchor}">{s}</text>')

    def card(self, x, y, w, h, title, sub=None, accent=False, store=False):
        t = self.t
        if accent:
            self.add(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="12" fill="{t["card"]}"/>')
            self.add(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="12" fill="{t["accent"]}" fill-opacity="{t["accent_fill"]}" stroke="{t["accent"]}" stroke-width="1.5"/>')
        elif store:
            self.add(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="12" fill="{t["store"]}" stroke="{t["store_stroke"]}" stroke-width="1"/>')
        else:
            self.add(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="12" fill="{t["card"]}" stroke="{t["card_stroke"]}" stroke-width="1"/>')
        cx = x + w / 2
        if sub:
            self.text(cx, y + h / 2 - 4, title, 15 if accent else 14, 600, t["accent"] if accent else t["text"], "middle")
            self.text(cx, y + h / 2 + 14, sub, 12, 400, t["sub"], "middle")
        else:
            self.text(cx, y + h / 2 + 5, title, 14, 600, t["text"], "middle")

    def line(self, x1, y1, x2, y2, color, dashed=False):
        dash = ' stroke-dasharray="4 4"' if dashed else ""
        self.add(f'<line x1="{x1}" y1="{y1}" x2="{x2}" y2="{y2}" stroke="{color}" stroke-width="1.5" stroke-linecap="round"{dash}/>')

    def arrow(self, x1, y1, x2, y2, color, dashed=False):
        self.line(x1, y1, x2, y2, color, dashed)
        if x1 == x2:
            d = 1 if y2 > y1 else -1
            pts = f"{x2 - 4.31},{y2 - d * 5.52} {x2},{y2} {x2 + 4.31},{y2 - d * 5.52}"
        else:
            d = 1 if x2 > x1 else -1
            pts = f"{x2 - d * 5.52},{y2 - 4.31} {x2},{y2} {x2 - d * 5.52},{y2 + 4.31}"
        self.add(f'<polyline points="{pts}" fill="none" stroke="{color}" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>')

    def panel(self, dx, height, title, subtitle):
        t = self.t
        self.add(f'<g transform="translate({dx},0)">')
        self.add(f'<rect x="0.5" y="0.5" width="406" height="{height}" rx="18" fill="{t["panel"]}" stroke="{t["panel_stroke"]}"/>')
        self.text(24, 40, title, 17, 600, t["text"])
        self.text(383, 40, subtitle, 13, 400, t["sub"], "end")
        self.card(24.5, 60.5, 358, 43, "Application")

    def end_panel(self):
        self.add("</g>")

    def valkey_pg_side(self, db_label):
        """Right panel content shared by both diagrams, down to the database card at y=300."""
        t = self.t
        self.arrow(94, 106, 94, 167, t["accent"])
        self.text(103, 141, "reads")
        self.card(24, 170, 140, 64, "valkey-pg", "Postgres proxy", accent=True)
        self.arrow(167, 202, 207, 202, t["accent"])
        self.card(210.5, 170.5, 120, 63, "Valkey", "cached results")
        self.arrow(54, 236, 54, 297, t["accent"])
        self.text(63, 266, "misses run")
        self.text(63, 282, f"on the {db_label}")
        self.arrow(158, 302, 158, 237, t["accent"], dashed=True)
        self.text(167, 266, "change stream")
        self.text(167, 282, "invalidates changed tables")
        self.arrow(371, 106, 371, 297, t["line"])
        self.text(363, 141, "writes", anchor="end")

    def finish(self):
        self.add("</svg>")
        return "\n".join(self.out) + "\n"


def rds(t):
    c = Canvas(t, 420, "RDS for PostgreSQL or PostgreSQL on EC2: read replicas versus valkey-pg",
               "Left: the application sends writes to the PostgreSQL primary and reads to three read replicas. Each replica is a full copy of the database that replays every write streamed from the primary. Right: reads go to the valkey-pg proxy, repeated reads are answered from Valkey, misses run on the primary, the primary's change stream invalidates the cached results of changed tables, and writes still go straight to the primary.")
    c.panel(0, 375, "Today", "read replicas")
    for x in (24.5, 132.5, 240.5):
        cx = x + 48
        c.arrow(cx, 106, cx, 167, t["line"])
        c.arrow(cx, 302, cx, 237, t["line"], dashed=True)
        c.card(x, 170.5, 96, 63, "Read replica", "full copy")
    c.text(81, 141, "reads")
    c.text(81, 266, "replays")
    c.text(81, 282, "every write")
    c.arrow(371, 106, 371, 301, t["line"])
    c.text(363, 141, "writes", anchor="end")
    c.card(24.5, 304.5, 358, 51, "PostgreSQL primary", "RDS for PostgreSQL or on EC2")
    c.end_panel()
    c.panel(423, 375, "With valkey-pg", "read-through cache")
    c.valkey_pg_side("primary")
    c.card(24.5, 300.5, 358, 55, "PostgreSQL primary", "logical replication on")
    c.end_panel()
    c.text(203.5, 405, "Every read runs on a full copy that replays every write.", 13, 400, t["sub"], "middle")
    c.text(626.5, 405, "Repeated reads come from Valkey. Writes go to the primary.", 13, 400, t["sub"], "middle")
    return c.finish()


def aurora(t):
    c = Canvas(t, 510, "Aurora PostgreSQL: Aurora replicas versus valkey-pg",
               "Left: the application sends writes to the Aurora writer and reads to three Aurora replicas. All instances share one Aurora storage volume across three Availability Zones. The writer sends its redo stream to the replicas so they can update their cached pages, and replicas read pages from the shared volume. Right: reads go to the valkey-pg proxy, repeated reads are answered from Valkey, misses run on the writer, the writer's change stream invalidates the cached results of changed tables, writes still go straight to the writer, and the writer keeps using the shared storage volume.")
    H = 465
    c.panel(0, H, "Today", "Aurora replicas")
    xs = (24.5, 117, 209.5, 302)
    w = 80.5
    names = ("Writer", "Replica", "Replica", "Replica")
    for i, (x, n) in enumerate(zip(xs, names)):
        cx = x + w / 2
        c.arrow(cx, 106, cx, 167, t["line"])
        c.card(x, 170.5, w, 63, n, "compute")
        if i == 0:
            c.arrow(cx, 236, cx, 387, t["line"])  # the writer writes redo to storage
        else:
            c.arrow(cx, 387, cx, 236, t["line"])  # replicas read pages from storage
    wx = xs[0] + w / 2
    c.text(wx + 9, 141, "writes")
    c.text(xs[1] + w / 2 + 9, 141, "reads")
    # Redo stream from the writer to the replicas' page caches.
    c.line(wx, 262, xs[3] + w / 2, 262, t["line"], dashed=True)
    for x in xs[1:]:
        c.add(f'<circle cx="{x + w / 2}" cy="262" r="3" fill="{t["line"]}"/>')
    c.add(f'<circle cx="{wx}" cy="262" r="3" fill="{t["line"]}"/>')
    label = "redo stream updates the replicas' cached pages"
    lw = len(label) * 6.1 + 18
    c.add(f'<rect x="{round(203.5 - lw / 2, 1)}" y="271" width="{round(lw, 1)}" height="20" rx="10" fill="{t["panel"]}" stroke="{t["card_stroke"]}" stroke-width="1"/>')
    c.text(203.5, 285, label, anchor="middle")
    c.text(wx + 9, 330, "redo")
    c.text(xs[1] + w / 2 + 9, 330, "page reads")
    c.card(24.5, 390.5, 358, 56, "Shared Aurora storage volume", "one copy for every instance, across 3 Availability Zones", store=True)
    c.end_panel()
    c.panel(423, H, "With valkey-pg", "read-through cache")
    c.valkey_pg_side("writer")
    c.card(24.5, 300.5, 358, 55, "Aurora writer", "logical replication on")
    c.arrow(203.5, 358, 203.5, 387, t["line"])
    c.text(212.5, 377, "redo")
    c.card(24.5, 390.5, 358, 56, "Shared Aurora storage volume", "one copy, across 3 Availability Zones", store=True)
    c.end_panel()
    c.text(203.5, 495, "Every read runs on a replica that also applies the redo stream.", 13, 400, t["sub"], "middle")
    c.text(626.5, 495, "Repeated reads come from Valkey. Keep a reader for failover.", 13, 400, t["sub"], "middle")
    return c.finish()


if __name__ == "__main__":
    here = os.path.dirname(os.path.abspath(__file__))
    for name, theme in THEMES.items():
        for kind, fn in (("rds", rds), ("aurora", aurora)):
            with open(os.path.join(here, f"architecture-{kind}-{name}.svg"), "w") as f:
                f.write(fn(theme))

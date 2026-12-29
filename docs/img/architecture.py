#!/usr/bin/env python3
"""Generates docs/img/architecture-{light,dark}.svg, the README's before-and-after
diagram. Edit the layout or wording here and rerun: python3 docs/img/architecture.py"""
import os

THEMES = {
    "light": dict(panel="#f5f5f7", panel_stroke="none", card="#ffffff", card_stroke="#d2d2d7",
                  text="#1d1d1f", sub="#6e6e73", line="#8e8e93", accent="#0071e3", accent_fill=0.07),
    "dark": dict(panel="#161b22", panel_stroke="#21262d", card="#1f242c", card_stroke="#3d444d",
                 text="#f0f3f6", sub="#9198a1", line="#7d8590", accent="#2997ff", accent_fill=0.14),
}
FONT = "-apple-system, BlinkMacSystemFont, 'SF Pro Text', 'Segoe UI', Roboto, Helvetica, Arial, sans-serif"


def svg(t):
    out = []
    add = out.append

    def text(x, y, s, size=12, weight=400, color=None, anchor="start"):
        add(f'<text x="{x}" y="{y}" font-size="{size}" font-weight="{weight}" fill="{color or t["sub"]}" text-anchor="{anchor}">{s}</text>')

    def card(x, y, w, h, title, sub=None, accent=False):
        if accent:
            add(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="12" fill="{t["card"]}"/>')
            add(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="12" fill="{t["accent"]}" fill-opacity="{t["accent_fill"]}" stroke="{t["accent"]}" stroke-width="1.5"/>')
        else:
            add(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="12" fill="{t["card"]}" stroke="{t["card_stroke"]}" stroke-width="1"/>')
        cx = x + w / 2
        if sub:
            text(cx, y + h / 2 - 4, title, 15 if accent else 14, 600, t["accent"] if accent else t["text"], "middle")
            text(cx, y + h / 2 + 14, sub, 12, 400, t["sub"], "middle")
        else:
            text(cx, y + h / 2 + 5, title, 14, 600, t["text"], "middle")

    def arrow(x1, y1, x2, y2, color, dashed=False):
        dash = ' stroke-dasharray="4 4"' if dashed else ""
        add(f'<line x1="{x1}" y1="{y1}" x2="{x2}" y2="{y2}" stroke="{color}" stroke-width="1.5" stroke-linecap="round"{dash}/>')
        if x1 == x2:  # vertical
            d = 1 if y2 > y1 else -1
            pts = f"{x2 - 4.31},{y2 - d * 5.52} {x2},{y2} {x2 + 4.31},{y2 - d * 5.52}"
        else:  # horizontal
            d = 1 if x2 > x1 else -1
            pts = f"{x2 - d * 5.52},{y2 - 4.31} {x2},{y2} {x2 - d * 5.52},{y2 + 4.31}"
        add(f'<polyline points="{pts}" fill="none" stroke="{color}" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>')

    def panel(dx, title, subtitle):
        add(f'<g transform="translate({dx},0)">')
        add(f'<rect x="0.5" y="0.5" width="406" height="375" rx="18" fill="{t["panel"]}" stroke="{t["panel_stroke"]}"/>')
        text(24, 40, title, 17, 600, t["text"])
        text(383, 40, subtitle, 13, 400, t["sub"], "end")
        card(24.5, 60.5, 358, 43, "Application")

    def writes():
        # Writes go straight from the application to the primary, in both setups.
        arrow(371, 106, 371, 301, t["line"])
        text(363, 141, "writes", anchor="end")

    add(f'<svg xmlns="http://www.w3.org/2000/svg" width="830" height="420" viewBox="0 0 830 420" font-family="{FONT}" role="img" aria-labelledby="t d">')
    add('<title id="t">Read replicas versus valkey-pg</title>')
    add('<desc id="d">Left: the application sends reads to three read replicas, each of which runs its share of the reads and applies every write streamed from the PostgreSQL primary. Writes go to the primary. Right: the application sends reads to the valkey-pg proxy, repeated reads are answered from Valkey, misses run on the primary, and the primary\'s change stream invalidates the cached results of changed tables. Writes still go straight to the primary.</desc>')

    # Left: read replicas.
    panel(0, "Today", "read replicas")
    for x in (24.5, 132.5, 240.5):
        cx = x + 48
        arrow(cx, 106, cx, 167, t["line"])
        arrow(cx, 302, cx, 237, t["line"], dashed=True)
        card(x, 170.5, 96, 63, "Read replica")
    text(81, 141, "reads")
    text(81, 266, "applies")
    text(81, 282, "every write")
    writes()
    card(24.5, 304.5, 358, 51, "PostgreSQL primary")
    add("</g>")

    # Right: valkey-pg.
    panel(423, "With valkey-pg", "read-through cache")
    arrow(94, 106, 94, 167, t["accent"])
    text(103, 141, "reads")
    card(24, 170, 140, 64, "valkey-pg", "Postgres proxy", accent=True)
    arrow(167, 202, 207, 202, t["accent"])
    card(210.5, 170.5, 120, 63, "Valkey", "cached results")
    arrow(54, 236, 54, 301, t["accent"])
    text(63, 266, "misses run")
    text(63, 282, "on the primary")
    arrow(150, 302, 150, 237, t["accent"], dashed=True)
    text(159, 266, "change stream")
    text(159, 282, "invalidates changed tables")
    writes()
    card(24.5, 304.5, 358, 51, "PostgreSQL primary", "logical replication on")
    add("</g>")

    text(203.5, 405, "Every read runs on a replica that also applies every write.", 13, 400, t["sub"], "middle")
    text(626.5, 405, "Repeated reads come from Valkey. Writes go to the primary.", 13, 400, t["sub"], "middle")
    add("</svg>")
    return "\n".join(out) + "\n"


if __name__ == "__main__":
    here = os.path.dirname(os.path.abspath(__file__))
    for name, theme in THEMES.items():
        with open(os.path.join(here, f"architecture-{name}.svg"), "w") as f:
            f.write(svg(theme))

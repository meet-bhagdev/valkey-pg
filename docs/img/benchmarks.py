#!/usr/bin/env python3
"""Generates docs/img/benchmarks-{light,dark}.svg, the README's benchmark cards.
Every number comes from docs/results.md (RDS read replica, then valkey-pg, same
primary with 50 writes/s, December 23, 2026). Edit and rerun:
python3 docs/img/benchmarks.py"""
import os

CARDS = [
    # (label, replica, valkey-pg, gain shown in the accent color)
    ("Point lookup by id, p50, with the in-proxy tier", "0.36 ms", "0.36 ms", False),
    ("Revenue report over 5M orders, p50 under load", "9.3 s", "1.0 ms", True),
    ("pgbench branch aggregate, p50, 1 s window", "80 ms", "1.03 ms", True),
    ("Dashboard reads per second, 64 clients", "103", "4,444", True),
]
THEMES = {
    "light": dict(card="#ffffff", stroke="#d2d2d7", label="#6e6e73", before="#6e6e73", same="#424245", gain="#0071e3"),
    "dark": dict(card="#161b22", stroke="#30363d", label="#9198a1", before="#9198a1", same="#d1d7e0", gain="#2997ff"),
}
FONT = "-apple-system, BlinkMacSystemFont, 'SF Pro Text', 'Segoe UI', Roboto, Helvetica, Arial, sans-serif"
W, GAP, CW, CH = 830, 12, 408.5, 100
H = 2 * CH + GAP + 1


def svg(t):
    out = [f'<svg xmlns="http://www.w3.org/2000/svg" width="{W}" height="{H}" viewBox="0 0 {W} {H}" font-family="{FONT}" role="img" aria-labelledby="t">',
           '<title id="t">RDS read replica versus valkey-pg: point lookup by id p50 0.36 ms to 0.36 ms with the in-proxy tier; revenue report over 5M orders p50 under load 9.3 s to 1.0 ms; pgbench branch aggregate p50 with a 1 s window 80 ms to 1.03 ms; dashboard reads per second with 64 clients 103 to 4,444.</title>']
    for i, (label, before, after, gain) in enumerate(CARDS):
        x = 0.5 + (i % 2) * (CW + GAP)
        y = 0.5 + (i // 2) * (CH + GAP)
        out.append(f'<rect x="{round(x, 1)}" y="{round(y, 1)}" width="{CW}" height="{CH}" rx="14" fill="{t["card"]}" stroke="{t["stroke"]}" stroke-width="1"/>')
        tx = round(x + 20, 1)
        out.append(f'<text x="{tx}" y="{round(y + 34, 1)}" font-size="13" fill="{t["label"]}">{label}</text>')
        color = t["gain"] if gain else t["same"]
        # One text run, so the browser spaces the numbers and the arrow itself.
        out.append(f'<text x="{tx}" y="{round(y + 74, 1)}"><tspan font-size="17" fill="{t["before"]}">{before}</tspan>'
                   f'<tspan dx="10" font-size="17" fill="{t["before"]}">\u2192</tspan>'
                   f'<tspan dx="10" font-size="26" font-weight="600" fill="{color}">{after}</tspan></text>')
    out.append("</svg>")
    return "\n".join(out) + "\n"


if __name__ == "__main__":
    here = os.path.dirname(os.path.abspath(__file__))
    for name, theme in THEMES.items():
        with open(os.path.join(here, f"benchmarks-{name}.svg"), "w") as f:
            f.write(svg(theme))

"use client";

// A quiet SVG sparkline: one 2px stroke, an end dot, no fill and no axes.
// Both sides of a metric get the same y-maximum and the same 5 minute
// window from the parent, so the two lines in a row compare directly.
//
// Hover (or arrow keys when focused) draws a hairline on BOTH sparklines of
// the row and one small tooltip with both values.

import { useEffect, useRef, useState, type KeyboardEvent, type PointerEvent } from "react";
import type { LiveFeed, SideKey } from "@/lib/feed";
import { HISTORY_MS, fmtAgo, seriesFor, type MetricKey } from "@/lib/metrics";

export interface Hover {
  metric: MetricKey;
  /** Index into feed.series.t */
  i: number;
  /** Which side's sparkline owns the tooltip. */
  side: SideKey;
}

interface Props {
  feed: LiveFeed;
  side: SideKey;
  metric: MetricKey;
  max: number;
  hover: Hover | null;
  setHover: (h: Hover | null) => void;
  label: string;
  formatValue: (v: number, i: number, side: SideKey) => string;
  sideNames: Record<SideKey, string>;
  nowMs: number;
}

const PAD = 5; // room for the end dot

export function Sparkline(props: Props) {
  const { feed, side, metric, max, hover, setHover } = props;
  const boxRef = useRef<HTMLDivElement>(null);
  const [size, setSize] = useState({ w: 0, h: 0 });

  useEffect(() => {
    const el = boxRef.current;
    if (!el) return;
    const ro = new ResizeObserver((entries) => {
      const r = entries[0]?.contentRect;
      if (r) setSize({ w: Math.round(r.width), h: Math.round(r.height) });
    });
    ro.observe(el);
    return () => ro.disconnect();
  }, []);
  const width = size.w;
  const H = Math.max(size.h, 20);
  const TOP = PAD;
  const BOTTOM = H - PAD;

  const t = feed.series.t;
  const n = t.length;
  const ys = seriesFor(feed, side, metric);
  const newest = n ? t[n - 1] : 0;
  const t0 = newest - HISTORY_MS;
  const plotW = Math.max(0, width - 2 * PAD);
  const x = (ti: number) => PAD + ((ti - t0) / HISTORY_MS) * plotW;
  const y = (v: number) => BOTTOM - (Math.min(Math.max(v, 0), max) / max) * (BOTTOM - TOP);
  const gapMs = Math.max(3 * feed.interval_ms, 3000);

  // The line bridges a missing (NaN) point or two and breaks at longer gaps.
  let line = "";
  let prev = -1;
  for (let i = 0; i < n; i++) {
    if (t[i] < t0 || !Number.isFinite(ys[i])) continue;
    const cmd = prev < 0 || t[i] - t[prev] > gapMs ? "M" : "L";
    line += `${cmd}${x(t[i]).toFixed(1)},${y(ys[i]).toFixed(1)}`;
    prev = i;
  }
  const last = prev;

  const showHover = hover !== null && hover.metric === metric && hover.i < n;
  const hx = showHover ? x(t[hover.i]) : 0;

  const indexAt = (clientX: number): number => {
    const el = boxRef.current;
    if (!el || n === 0 || plotW <= 0) return -1;
    const rect = el.getBoundingClientRect();
    const target = t0 + ((clientX - rect.left - PAD) / plotW) * HISTORY_MS;
    let lo = 0;
    let hi = n - 1;
    while (lo < hi) {
      const mid = (lo + hi) >> 1;
      if (t[mid] < target) lo = mid + 1;
      else hi = mid;
    }
    if (lo > 0 && Math.abs(t[lo - 1] - target) < Math.abs(t[lo] - target)) lo--;
    return t[lo] < t0 ? -1 : lo;
  };

  const onMove = (e: PointerEvent<HTMLDivElement>) => {
    const i = indexAt(e.clientX);
    if (i >= 0) setHover({ metric, i, side });
  };

  const onKey = (e: KeyboardEvent<HTMLDivElement>) => {
    if (n === 0) return;
    const cur = hover && hover.metric === metric ? hover.i : n - 1;
    let next = cur;
    if (e.key === "ArrowLeft") next = Math.max(0, cur - 1);
    else if (e.key === "ArrowRight") next = Math.min(n - 1, cur + 1);
    else if (e.key === "End") next = n - 1;
    else if (e.key === "Escape") {
      setHover(null);
      return;
    } else return;
    e.preventDefault();
    if (t[next] < t0) next = Math.min(n - 1, next + 1);
    setHover({ metric, i: next, side });
  };

  const tipOnRight = hx < width / 2;

  return (
    <div
      ref={boxRef}
      className="spark"
      role="group"
      tabIndex={0}
      aria-label={`${props.label}, last 5 minutes. Arrow keys step through the values.`}
      onPointerMove={onMove}
      onPointerDown={onMove}
      onPointerLeave={() => setHover(null)}
      onFocus={() => n && setHover({ metric, i: n - 1, side })}
      onBlur={() => setHover(null)}
      onKeyDown={onKey}
    >
      {width > 0 && n > 0 && (
        <svg width={width} height={H} aria-hidden="true" focusable="false">
          {showHover && (
            <line className="cross" x1={Math.round(hx) + 0.5} x2={Math.round(hx) + 0.5} y1={0} y2={H} />
          )}
          <path className="line" d={line} />
          {last >= 0 && <circle className="end" cx={x(t[last])} cy={y(ys[last])} r={4} />}
          {showHover && Number.isFinite(ys[hover.i]) && <circle className="end" cx={hx} cy={y(ys[hover.i])} r={4} />}
        </svg>
      )}
      {showHover && hover.side === side && (
        <div className="tip" style={tipOnRight ? { left: Math.max(0, hx + 12) } : { right: Math.max(0, width - hx + 12) }}>
          <p className="when">{fmtAgo(props.nowMs - t[hover.i])}</p>
          {(["rds", "valkey"] as const).map((k) => (
            <p className="row" key={k}>
              <span className={`key ${k}`} aria-hidden="true" />
              <span className="val">{props.formatValue(seriesFor(feed, k, metric)[hover.i], hover.i, k)}</span>
              <span className="name">{props.sideNames[k]}</span>
            </p>
          ))}
        </div>
      )}
    </div>
  );
}

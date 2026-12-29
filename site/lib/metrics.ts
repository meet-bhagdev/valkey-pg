// Derived numbers for the tiles, the verdict and the sparklines.
// Pure functions over a LiveFeed so they are easy to reason about.

import type { LiveFeed, SideKey } from "./feed";

/** The feed counts as paused once its newest point is older than this. */
export const PAUSED_AFTER_MS = 30_000;
/** Current values are smoothed over this trailing window. */
export const SMOOTH_MS = 10_000;
/** Errors per minute sum this trailing window. */
export const ERROR_WINDOW_MS = 60_000;
/** stale_p99_ms at or above this means the freshness probes timed out. */
export const STALE_CAP_MS = 10_000;
/** Sparklines show this much history. */
export const HISTORY_MS = 300_000;

export type MetricKey = "reads" | "p99" | "errors" | "stale";

export const METRIC_KEYS: readonly MetricKey[] = ["reads", "p99", "errors", "stale"];

export interface SideNow {
  /** Mean reads/s over the trailing 10 s. */
  readsPs: number | null;
  /** Median p99 over the trailing 10 s, ms. */
  p99Ms: number | null;
  /** True when the newest point is a stall, so p99 is a lower bound. */
  stalled: boolean;
  /** Sum of failed reads over the trailing 60 s. */
  errorsPerMin: number | null;
  /**
   * Median freshness over the trailing 10 s, ms. From replica_lag_ms when the
   * feed has it (not capped), else stale_p99_ms capped at STALE_CAP_MS.
   */
  staleMs: number | null;
  staleSource: "lag" | "probe";
}

export interface FeedNow {
  rds: SideNow;
  valkey: SideNow;
  /** Mean of known hit_rate_pct values over the trailing 10 s. */
  hitRatePct: number | null;
  /** Mean of known primary_reads_ps values over the trailing 10 s. */
  primaryReadsPs: number | null;
}

function mean(xs: number[]): number | null {
  if (xs.length === 0) return null;
  let s = 0;
  for (const x of xs) s += x;
  return s / xs.length;
}

function median(xs: number[]): number | null {
  if (xs.length === 0) return null;
  const s = [...xs].sort((a, b) => a - b);
  const m = s.length >> 1;
  return s.length % 2 ? s[m] : (s[m - 1] + s[m]) / 2;
}

/** Indexes of points with t in (newest - windowMs, newest]. */
function windowIdx(t: number[], windowMs: number): number[] {
  const out: number[] = [];
  if (t.length === 0) return out;
  const newest = t[t.length - 1];
  for (let i = t.length - 1; i >= 0 && t[i] > newest - windowMs; i--) out.push(i);
  return out;
}

function pick<T>(arr: T[], idx: number[]): T[] {
  return idx.map((i) => arr[i]);
}

function known(xs: (number | null)[]): number[] {
  return xs.filter((x): x is number => x !== null);
}

export function computeNow(feed: LiveFeed): FeedNow {
  const { series } = feed;
  const w10 = windowIdx(series.t, SMOOTH_MS);
  const w60 = windowIdx(series.t, ERROR_WINDOW_MS);
  const last = series.t.length - 1;

  const side = (k: SideKey): SideNow => {
    const s = series[k];
    const errs = pick(s.errors, w60);
    const lag = s.replica_lag_ms ? known(pick(s.replica_lag_ms, w10)) : [];
    return {
      readsPs: mean(pick(s.reads_ps, w10)),
      // Median, not mean: one 20 s spike should not swing the big number.
      p99Ms: median(pick(s.p99_ms, w10)),
      stalled: last >= 0 && s.stalled[last] === 1,
      errorsPerMin: errs.length ? errs.reduce((a, b) => a + b, 0) : null,
      staleMs: lag.length
        ? median(lag)
        : median(pick(s.stale_p99_ms, w10).map((v) => Math.min(v, STALE_CAP_MS))),
      staleSource: lag.length ? "lag" : "probe",
    };
  };

  return {
    rds: side("rds"),
    valkey: side("valkey"),
    hitRatePct: mean(known(pick(series.hit_rate_pct, w10))),
    primaryReadsPs: mean(known(pick(series.primary_reads_ps, w10))),
  };
}

/** The per-point value a sparkline plots for a metric. */
export function seriesFor(feed: LiveFeed, side: SideKey, metric: MetricKey): number[] {
  const s = feed.series[side];
  switch (metric) {
    case "reads":
      return s.reads_ps;
    case "p99":
      return s.p99_ms;
    case "errors":
      return s.errors;
    case "stale":
      // Replay lag when the feed has it (null points become gaps), else the
      // capped commit probe.
      if (s.replica_lag_ms && s.replica_lag_ms.some((v) => v !== null)) {
        return s.replica_lag_ms.map((v) => (v === null ? NaN : v));
      }
      return s.stale_p99_ms.map((v) => Math.min(v, STALE_CAP_MS));
  }
}

/**
 * One y-scale maximum per metric, shared by both sides, so the two
 * sparklines of a metric are directly comparable.
 */
export function sharedMax(feed: LiveFeed, metric: MetricKey): number {
  const t = feed.series.t;
  const from = t.length ? t[t.length - 1] - HISTORY_MS : 0;
  let max = 0;
  for (const side of ["rds", "valkey"] as const) {
    const ys = seriesFor(feed, side, metric);
    for (let i = 0; i < ys.length; i++) if (t[i] >= from && ys[i] > max) max = ys[i];
  }
  if (metric === "reads") max = Math.max(max, feed.offered_reads_ps);
  if (metric === "stale") max = Math.max(max, feed.max_staleness_ms);
  // A floor of 5 errors/s keeps one stray error from drawing a full-height spike.
  return niceCeil(Math.max(max, metric === "errors" ? 5 : 0) || 1);
}

/** Round a positive number up to a clean step (1, 1.2, 1.5, 2, 2.5, 3, 4, 5, 6, 8 x 10^n). */
function niceCeil(x: number): number {
  const p = Math.pow(10, Math.floor(Math.log10(x)));
  for (const m of [1, 1.2, 1.5, 2, 2.5, 3, 4, 5, 6, 8, 10]) if (x <= m * p + 1e-9) return m * p;
  return 10 * p;
}

// ---------- formatting ----------

export interface Formatted {
  value: string;
  unit: string;
}

const intFmt = new Intl.NumberFormat("en-US", { maximumFractionDigits: 0 });

export function fmtInt(x: number): string {
  return intFmt.format(Math.round(x));
}

/** Milliseconds with a sensible unit: ms under 1 s, s above. */
export function fmtDuration(ms: number): Formatted {
  if (ms < 10) return { value: ms.toFixed(1), unit: "ms" };
  if (ms < 999.5) return { value: fmtInt(ms), unit: "ms" };
  const s = ms / 1000;
  if (s < 99.95) return { value: s.toFixed(1), unit: "s" };
  return { value: fmtInt(s), unit: "s" };
}

/** A clean axis tick for a duration: "12 s", "1.5 s", "800 ms". */
export function fmtDurationTick(ms: number): string {
  if (ms < 1000) return `${fmtInt(ms)} ms`;
  const s = ms / 1000;
  return Number.isInteger(s) ? `${s} s` : `${s.toFixed(1)} s`;
}

export function fmtDurationText(ms: number): string {
  const f = fmtDuration(ms);
  return `${f.value} ${f.unit}`;
}

export function fmtClock(ms: number): string {
  return new Date(ms).toLocaleTimeString("en-US", {
    hour: "numeric",
    minute: "2-digit",
    second: "2-digit",
  });
}

/** Clock time, with the date when it is more than 12 hours old. */
export function fmtStamp(ms: number, ageMs: number): string {
  if (ageMs < 12 * 3600_000) return fmtClock(ms);
  return new Date(ms).toLocaleString("en-US", {
    month: "short",
    day: "numeric",
    hour: "numeric",
    minute: "2-digit",
  });
}

export function fmtAgo(ms: number): string {
  const s = Math.max(0, Math.round(ms / 1000));
  if (s < 60) return `${s} s ago`;
  const m = Math.round(s / 60);
  if (m < 60) return `${m} min ago`;
  return `${Math.round(m / 60)} h ago`;
}

// ---------- highlights ----------

export interface Highlight {
  key: string;
  /** Changes when the kind of number changes, so it snaps instead of easing. */
  mode: string;
  value: number;
  format: (v: number) => Formatted;
  caption: string;
}

export interface CostNow {
  /** How much less the Valkey read tier costs, percent. */
  savingsPct: number;
  /** Live cost per million reads served, or null when not computable. */
  perMillion: Record<SideKey, number | null>;
  fmtUsd: (v: number) => string;
}

const plain = (value: string): Formatted => ({ value, unit: "" });
const fraction = (x: number) => plain(`1/${fmtInt(x)}`);
const pct = (x: number) => plain(`${fmtInt(x)}%`);
const count = (x: number) => plain(fmtInt(x));
/** "2 s" as a big "2" and a small "s". */
const tick = (ms: number): Formatted => {
  const [value, unit] = fmtDurationTick(ms).split(" ");
  return { value, unit: unit ?? "" };
};

/** Errors a minute on the RDS side below this are too rare to lead with. */
const ERRORS_WORTH_LEADING = 5;

/** "the RDS read replica" or "the 3 RDS read replicas" */
export function rdsPhrase(replicas: number): string {
  return replicas === 1 ? "the RDS read replica" : `the ${replicas} RDS read replicas`;
}

/**
 * The four callouts at the top, Valkey replica relative to the RDS side.
 * They lead with what differs and say so plainly when it does not: a ratio
 * is used only when it is large, otherwise both values are stated.
 */
export function highlights(
  now: FeedNow | null,
  live: boolean,
  offered: number,
  writesPs: number | null,
  maxStalenessMs: number,
  replicas: number,
  cost: CostNow,
): Highlight[] {
  const vsRds = replicas === 1 ? "on the RDS replica" : "on the RDS replicas";
  const cpm = cost.perMillion;
  const costHl: Highlight = {
    key: "cost",
    mode: "pct",
    value: cost.savingsPct,
    format: pct,
    caption:
      live && cpm.rds !== null && cpm.valkey !== null
        ? `lower read-tier cost, ${cost.fmtUsd(cpm.valkey)} vs ${cost.fmtUsd(cpm.rds)} per million reads`
        : "lower read-tier cost per month",
  };
  const r = now?.rds;
  const v = now?.valkey;
  if (!live || !r || !v || r.readsPs === null || v.readsPs === null || r.p99Ms === null || v.p99Ms === null) {
    return [
      costHl,
      { key: "offered", mode: "offered", value: offered, format: count, caption: "reads/s offered to each side" },
      { key: "writes", mode: "writes", value: writesPs ?? 50, format: count, caption: "writes/s on the shared primary" },
      {
        key: "window",
        mode: "window",
        value: maxStalenessMs,
        format: tick,
        caption: "freshness window on the Valkey side",
      },
    ];
  }

  // p99: a fraction only when the Valkey side is at least 2x lower.
  const latRatio = v.p99Ms > 0 ? r.p99Ms / v.p99Ms : Infinity;
  const p99: Highlight =
    latRatio >= 2 && Number.isFinite(latRatio)
      ? { key: "p99", mode: "fraction", value: latRatio, format: fraction, caption: "the p99 read latency" }
      : {
          key: "p99",
          mode: "value",
          value: v.p99Ms,
          format: fmtDuration,
          caption: `p99 read latency, vs ${fmtDurationText(r.p99Ms)} ${vsRds}`,
        };

  // Errors when the RDS side has them; otherwise the reads served, which
  // are about equal now that both sides serve the same traffic.
  const re = r.errorsPerMin ?? 0;
  const ve = v.errorsPerMin ?? 0;
  const third: Highlight =
    re >= ERRORS_WORTH_LEADING && ve < re
      ? {
          key: "errors",
          mode: "count",
          value: ve,
          format: count,
          caption: `failed reads a minute, vs ${fmtInt(re)} ${vsRds}`,
        }
      : Math.abs(v.readsPs - r.readsPs) <= 0.05 * offered
        ? { key: "reads", mode: "same", value: v.readsPs, format: count, caption: "reads/s served, the same as the RDS side" }
        : {
            key: "reads",
            mode: "value",
            value: v.readsPs,
            format: count,
            caption: `reads/s served, vs ${fmtInt(r.readsPs)} ${vsRds}`,
          };

  // Freshness, stated both ways. It is usually in the RDS side's favor.
  const fresh: Highlight | null =
    v.staleMs !== null && r.staleMs !== null
      ? {
          key: "stale",
          mode: "value",
          value: v.staleMs,
          format: fmtDuration,
          caption: `behind the primary, vs ${
            r.staleSource === "probe" && r.staleMs >= STALE_CAP_MS ? "over 10 s" : fmtDurationText(r.staleMs)
          } ${vsRds}`,
        }
      : null;

  return fresh ? [costHl, p99, third, fresh] : [costHl, p99, third];
}

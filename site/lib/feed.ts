// Types and a shape check for the live feed (contract: ../FEED.md).
// Shared by the route handler (to refuse a malformed S3 object) and the
// browser (to refuse a malformed response). Pure functions, no I/O.

export type SideKey = "rds" | "valkey";

export const SIDE_KEYS: readonly SideKey[] = ["rds", "valkey"];

export interface SideSeries {
  /** Reads completed in that second. */
  reads_ps: number[];
  /** Trailing 5 s p50 read latency, ms. */
  p50_ms: number[];
  /** Trailing 5 s p99 read latency, ms. */
  p99_ms: number[];
  /** 1 = no read finished in 5 s; p50/p99 are then a lower bound. */
  stalled: number[];
  /** Failed reads in that second. */
  errors: number[];
  /** Trailing 10 s p99 of commit-to-visible lag, ms; >= 10000 means probes timed out. */
  stale_p99_ms: number[];
  /** Probes in the trailing 10 s that never saw the commit within 10 s. */
  stale_timeouts: number[];
  /**
   * RDS side only, optional: worst replay lag across the RDS read replicas as
   * the primary reports it (pg_stat_replication.replay_lag), ms, sampled each
   * second; null when unknown. Not capped. Authoritative freshness when present.
   */
  replica_lag_ms?: (number | null)[];
}

export interface FeedSeries {
  /** Unix ms per point, oldest first. Gaps are possible after a restart. */
  t: number[];
  /** Commits/s on the shared primary. */
  writes_ps: number[];
  /** Valkey replica cache hit rate of workload reads (a lower bound); null when unknown. */
  hit_rate_pct: (number | null)[];
  rds: SideSeries;
  valkey: SideSeries;
  /** Queries/s the Valkey replica sent to the primary; null when unknown. */
  primary_reads_ps: (number | null)[];
}

export interface FeedSide {
  key: SideKey;
  label: string;
}

export interface LiveFeed {
  v: 1;
  /** Unix ms of the newest point. */
  generated_at: number;
  /** Spacing of the series points, ms. */
  interval_ms: number;
  /** Reads/s offered to EACH side. */
  offered_reads_ps: number;
  /** The Valkey replica's freshness window, ms. */
  max_staleness_ms: number;
  /** Optional: number of RDS read replicas on the left. Missing means 1. */
  rds_replicas?: number;
  workload: string;
  sides: FeedSide[];
  series: FeedSeries;
}

export const SIDE_FIELDS: readonly (keyof SideSeries)[] = [
  "reads_ps",
  "p50_ms",
  "p99_ms",
  "stalled",
  "errors",
  "stale_p99_ms",
  "stale_timeouts",
];

/** Upper bound on points we accept; the publisher sends up to 300. */
export const MAX_POINTS = 600;

const isNum = (x: unknown): x is number => typeof x === "number" && Number.isFinite(x);

function isNumArray(x: unknown, len: number): x is number[] {
  return Array.isArray(x) && x.length === len && x.every(isNum);
}

function isNullableNumArray(x: unknown, len: number): x is (number | null)[] {
  return Array.isArray(x) && x.length === len && x.every((v) => v === null || isNum(v));
}

function isSideSeries(x: unknown, len: number): x is SideSeries {
  if (typeof x !== "object" || x === null) return false;
  const s = x as Record<string, unknown>;
  if (s.replica_lag_ms !== undefined && !isNullableNumArray(s.replica_lag_ms, len)) return false;
  return SIDE_FIELDS.every((f) => isNumArray(s[f], len));
}

/** Number of RDS read replicas on the left; a missing value means 1. */
export function rdsReplicas(feed: LiveFeed | null): number {
  return feed?.rds_replicas ?? 1;
}

/**
 * Structural check of a parsed feed. It checks every field the site reads,
 * and that all series arrays share the length of `series.t`.
 */
export function isLiveFeed(x: unknown): x is LiveFeed {
  if (typeof x !== "object" || x === null) return false;
  const f = x as Record<string, unknown>;
  if (f.v !== 1) return false;
  if (!isNum(f.generated_at) || !isNum(f.interval_ms) || f.interval_ms <= 0) return false;
  if (!isNum(f.offered_reads_ps) || f.offered_reads_ps < 0) return false;
  if (!isNum(f.max_staleness_ms) || f.max_staleness_ms < 0) return false;
  if (typeof f.workload !== "string") return false;
  if (
    f.rds_replicas !== undefined &&
    !(isNum(f.rds_replicas) && Number.isInteger(f.rds_replicas) && f.rds_replicas >= 1 && f.rds_replicas <= 16)
  ) {
    return false;
  }
  if (!Array.isArray(f.sides)) return false;
  const series = f.series as Record<string, unknown> | null | undefined;
  if (typeof series !== "object" || series === null) return false;
  const t = series.t;
  if (!Array.isArray(t) || t.length > MAX_POINTS || !t.every(isNum)) return false;
  const len = t.length;
  return (
    isNumArray(series.writes_ps, len) &&
    isNullableNumArray(series.hit_rate_pct, len) &&
    isNullableNumArray(series.primary_reads_ps, len) &&
    isSideSeries(series.rds, len) &&
    isSideSeries(series.valkey, len)
  );
}

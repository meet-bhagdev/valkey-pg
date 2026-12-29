// Local development only: a synthetic feed shaped like FEED.md. The route
// handler loads this module only when DEMO_MOCK=1 and NODE_ENV is not
// "production".
//
// Default: the equal-throughput setup (3 RDS read replicas sharing the 300
// reads/s), with guessed values until real data arrives. DEMO_MOCK_LEGACY=1
// emits the older single-replica feed without rds_replicas or
// replica_lag_ms, to check the fallbacks.
//
// Every point is a pure function of its second, so history stays stable
// between polls while the newest points keep arriving.

import type { LiveFeed, SideSeries } from "./feed";

const POINTS = 300;
const OFFERED = 300;

/** Integer hash of (n, salt) to [0, 1). */
function rnd(n: number, salt: number): number {
  let x = (Math.imul(n, 374761393) + Math.imul(salt, 668265263)) | 0;
  x = Math.imul(x ^ (x >>> 13), 1274126177);
  x ^= x >>> 16;
  return (x >>> 0) / 4294967296;
}

/** Smooth value noise in [0, 1) with knots every `period` seconds. */
function smooth(s: number, period: number, salt: number): number {
  const k = Math.floor(s / period);
  const f = s / period - k;
  const e = f * f * (3 - 2 * f);
  return rnd(k, salt) * (1 - e) + rnd(k + 1, salt) * e;
}

const r1 = (x: number) => Math.round(x * 10) / 10;

function emptySide(): SideSeries {
  return { reads_ps: [], p50_ms: [], p99_ms: [], stalled: [], errors: [], stale_p99_ms: [], stale_timeouts: [] };
}

/** One second of the RDS side with 3 replicas: all reads served, sub-second to ~1.5 s p99, rare errors. */
function rdsEqual(s: number, rds: SideSeries, lag: (number | null)[]) {
  const heavy = smooth(s, 11, 15);
  rds.reads_ps.push(r1(OFFERED + 10 * (smooth(s, 5, 10) - 0.5) + 8 * (rnd(s, 11) - 0.5)));
  rds.p50_ms.push(r1(2.5 + 3 * smooth(s, 9, 13)));
  rds.p99_ms.push(r1(320 + 1100 * heavy * heavy + 120 * rnd(s, 16)));
  rds.stalled.push(0);
  rds.errors.push(rnd(s, 18) < 0.015 ? 1 : 0);
  const l = 5 + 150 * Math.pow(smooth(s, 7, 20), 3) + 30 * rnd(s, 21);
  lag.push(rnd(s, 22) < 0.02 ? null : r1(l));
  rds.stale_p99_ms.push(r1(l + 20 + 40 * rnd(s, 23)));
  rds.stale_timeouts.push(0);
}

/** One second of the older single-replica feed: ~115 of 300 reads/s, p99 ~10 s, ~500 errors a minute. */
function rdsLegacy(s: number, rds: SideSeries) {
  rds.reads_ps.push(r1(Math.max(38, 115 + 90 * (smooth(s, 9, 10) - 0.5) + 20 * (rnd(s, 11) - 0.5))));
  rds.p50_ms.push(r1(9 + 6 * smooth(s, 9, 13)));
  rds.p99_ms.push(r1(8300 + 2400 * smooth(s, 11, 15) + 500 * rnd(s, 16)));
  rds.stalled.push(0);
  rds.errors.push(Math.round(2 + 9 * smooth(s, 7, 17) + 4 * rnd(s, 18)));
  const stale = 9000 + 1800 * smooth(s, 13, 20);
  rds.stale_p99_ms.push(stale >= 10000 ? r1(10000 + 60 * rnd(s, 21)) : r1(stale));
  rds.stale_timeouts.push(stale >= 10000 ? 1 : 0);
}

export function mockFeed(nowMs: number, legacy = false): LiveFeed {
  const end = Math.floor(nowMs / 1000);
  const t: number[] = [];
  const writes: number[] = [];
  const hit: (number | null)[] = [];
  const primary: (number | null)[] = [];
  const rds = emptySide();
  const lag: (number | null)[] = [];
  const vk = emptySide();

  for (let s = end - POINTS + 1; s <= end; s++) {
    t.push(s * 1000);
    writes.push(r1(50 + 30 * (smooth(s, 6, 30) - 0.5) + 8 * (rnd(s, 31) - 0.5)));

    if (legacy) rdsLegacy(s, rds);
    else rdsEqual(s, rds, lag);

    // Valkey replica: ~300 reads/s, p99 1.0 to 1.4 s, no errors, freshness
    // just over the 2 s window.
    vk.reads_ps.push(r1(OFFERED + 12 * (smooth(s, 5, 40) - 0.5) + 8 * (rnd(s, 45) - 0.5) + (rnd(s, 46) < 0.03 ? 30 : 0)));
    vk.p50_ms.push(r1(1.4 + 1.2 * smooth(s, 8, 41)));
    vk.p99_ms.push(r1(1000 + 330 * smooth(s, 13, 42) + 70 * rnd(s, 43)));
    vk.stalled.push(0);
    vk.errors.push(0);
    vk.stale_p99_ms.push(r1(2000 + 100 * rnd(s, 44)));
    vk.stale_timeouts.push(0);

    // Hit rate ~50%; misses and refreshes go to the primary, ~130 queries/s.
    const h = rnd(s, 50) < 0.02 ? null : r1(46 + 10 * smooth(s, 17, 51));
    hit.push(h);
    primary.push(h === null ? null : r1(OFFERED * (1 - h / 100) - 20 + 8 * rnd(s, 52)));
  }

  const feed: LiveFeed = {
    v: 1,
    generated_at: end * 1000,
    interval_ms: 1000,
    offered_reads_ps: OFFERED,
    max_staleness_ms: 2000,
    workload: "dashboard",
    sides: [
      { key: "rds", label: "RDS read replica" },
      { key: "valkey", label: "Valkey replica" },
    ],
    series: { t, writes_ps: writes, hit_rate_pct: hit, rds, valkey: vk, primary_reads_ps: primary },
  };
  if (!legacy) {
    feed.rds_replicas = 3;
    feed.series.rds.replica_lag_ms = lag;
  }
  return feed;
}

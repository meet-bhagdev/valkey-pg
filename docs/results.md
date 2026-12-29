# A/B results: RDS read replica vs Valkey replica

All resources ran in us-east-1, in one AZ.

| Setup | Components |
|---|---|
| A | RDS for PostgreSQL 18.7 primary (db.r8g.2xlarge, gp3 400 GiB) and one RDS read replica (db.r8g.2xlarge) |
| B | the same primary, a valkey-pg proxy (c8g.2xlarge), and ElastiCache for Valkey 9.2 (cache.r8g.xlarge, TLS, AUTH) |
| Load | one c8g.4xlarge bench host, 64 connections per side, TLS on every hop |

The data is an e-commerce schema (1M customers, 20K products, 5M orders, 15M order items) and pgbench scale 100 (10M accounts).

[run-matrix.sh](../scripts/run-matrix.sh) runs side A, then side B, never both at once. Each side gets a 20 s warmup and 90 s of measurement, with the same write stream on the primary: 50 writes/s unless noted. Shop and dashboard writes insert orders and order items and update orders and customers. pgbench writes update `pgbench_accounts`. Rows marked "B only" are separate runs of side B, shown against A from the paired run.

These numbers come from the run of 2026-12-23, 23:46 to 00:27 UTC, on the final build. The raw scorecards are in [transcripts/matrix-final.txt](transcripts/matrix-final.txt) and [transcripts/matrix-final-2.txt](transcripts/matrix-final-2.txt). An earlier set of runs used a harness that counted the staleness probe's reads as cache hits, mixed warmup into CPU figures, and paced fixed-rate readers in bursts. We discarded those numbers.

## How each run is checked

- **Correctness.** After each side, writes stop, and 10 reads per query template must equal the primary's answer exactly. Half of them replay arguments the readers actually sent. On B, each check re-reads until the proxy's hit counter shows the answer came from cache. Every run below passed every check, and every B check was a confirmed cache hit.
- **Staleness.** A probe commits on the primary every 250 ms and times how long each side takes to return the new value. Each side has its own probe, so a slow side can't slow the other's.
- **Hit rate.** This is the share of the workload's own reads that Valkey answered, after removing the probe's polls. The scorecard can only bound it from below, so the tables say "at least".
- **CPU.** Only CloudWatch minutes that lie entirely inside the measured window count. Runs shorter than a whole aligned minute report no CPU.

## High fan-in dashboards: B served 43 times A's reads/s

In this mix, 10% of reads are reports with 9 distinct results: 5 featured category leaderboards, revenue by country for 3 periods, and tier counts. The other 90% are zipfian lookups and small joins on customers, products and orders. B ran with the `valkey-pg add` default 2 s window.

| Dashboard mix | A reads/s | A p50 / p99 | A errors | B reads/s | B p50 / p99 | B errors | B hit rate |
|---|---:|---|---:|---:|---|---:|---:|
| fixed 40 reads/s | 40 | 0.35 ms / 846 ms | 0 | 40 | 1.36 ms / 508 ms | 0 | at least 28% |
| fixed 1,000 reads/s | 100 | 61 s / 101 s * | 480 | 997 | 1.31 ms / 1,205 ms | 0 | at least 58% |
| closed loop, 64 clients | 103 | 10 ms / 9.3 s | 536 | 4,444 | 0.96 ms / 529 ms | 0 | at least 69% |

\* A fixed-rate read that falls behind schedule is timed from its scheduled start. At 1,000 reads/s the replica completed 100, so the latency is mostly time spent queued.

A's errors were `canceling statement due to conflict with recovery`. The replica cancels a query when replaying WAL would remove rows the query can still see. B runs its misses on the primary, which has no recovery conflicts.

Report latency, p50 / p99:

| Report | A at 40/s | B at 40/s | A, closed loop | B, closed loop |
|---|---:|---:|---:|---:|
| category leaderboard | 386 ms / 1,524 ms | 330 ms / 669 ms | 6.3 s / 12.7 s | 0.88 ms / 1,524 ms |
| revenue by country | 618 ms / 2,086 ms | 330 ms / 752 ms | 9.3 s / 21.9 s | 1.00 ms / 1,929 ms |
| tier counts | 64 ms / 318 ms | 16 ms / 232 ms | 1.1 s / 2.1 s | 0.85 ms / 330 ms |

At 40 reads/s, each report result is requested about once per 2 s window, so B often refreshes it, and its median report latency stays close to the replica's. Under load the same 9 results serve thousands of reads per window.

## Expensive repeated reads: B served 78 times A's reads/s with a 1 s window

| pgbench branch aggregate (100K rows per branch), 64 clients, closed loop | reads/s | p50 | p99 | errors | staleness p99 | B hit rate |
|---|---:|---:|---:|---:|---:|---:|
| A: RDS read replica | 693 | 80 ms | 282 ms | 1,578 | over 10 s (8 probes timed out) | n/a |
| B: invalidate on every commit | 806 | 74 ms | 271 ms | 0 | 28 ms | at least 8% |
| B: 1 s window (B only) | 53,751 | 1.03 ms | 1.47 ms | 0 | 1,030 ms (the window) | 99.8% |

Every write to `pgbench_accounts` invalidates every cached aggregate on that table. With invalidation on every commit, B therefore hits only 8% and performs like the replica. With a 1 s window, each of the 100 branch aggregates refreshes at most once per second.

## Cheap lookups: A served 1.8 to 3.9 times B's reads/s

| pgbench primary-key lookup, 64 clients, closed loop | reads/s | p50 | p99 | B hit rate |
|---|---:|---:|---:|---:|
| A: uniform keys, no writes | 174,499 | 0.36 ms | 0.70 ms | n/a |
| B: uniform keys, no writes | 45,294 | 1.53 ms | 2.02 ms | 24% |
| A: zipfian keys, 50 writes/s ** | 169,966 | 0.36 ms | 0.85 ms | n/a |
| B: zipfian keys, 50 writes/s, 1 s window, 512 MB in-proxy tier (B only) | 92,639 | 0.36 ms | 1.86 ms | at least 70% |

\*\* This row comes from the earlier harness. A closed-loop A run touches none of the code paths that harness got wrong (B's hit accounting, CPU windows, fixed-rate pacing).

An indexed lookup on the replica takes 0.36 ms. On a miss, B adds a hop to the proxy, a Valkey round trip and then the primary round trip. With the in-proxy tier, which served 5.9M of the hits, B's median matched the replica's, but throughput stayed at 54% of it. During that run the proxy host averaged 43% CPU, Valkey 27% and the primary 17%. Because invalidation is per table, a write to `pgbench_accounts` drops every cached lookup on it, so 29% of zipfian lookups still missed.

## Freshness under read load

| Shop mix (reports spread over 28 variants), fixed 300 reads/s, 50 writes/s | p50 | p99 | p99.9 | staleness p50 / p99 |
|---|---:|---:|---:|---:|
| A: RDS read replica | 0.28 ms | 1,030 ms | 3,088 ms | 1.6 ms / 5,562 ms |
| B: 1 s window | 1.31 ms | 402 ms | 1,030 ms | 1,030 ms / 1,030 ms |

The replica's CPU averaged 46%, and its lag reached 5.6 s at p99, with one probe unseen after 10 s. Physical replay competes with the reports that run on the same instance. B's staleness stays at its configured window plus about 30 ms of change-stream delay, measured at 28 ms p99 in the strict aggregate run above. B's workload hit rate here was at least 41%, because each report variant gets about 0.2 requests per 1 s window.

## What B costs the primary

B runs its misses and its window refreshes on the primary, where A's reads never go.

| Dashboard run | primary CPU during A | primary CPU during B | write p99 during A | write p99 during B |
|---|---:|---:|---:|---:|
| fixed 40 reads/s | 1% | 18% | 3.8 ms | 50 ms |
| fixed 1,000 reads/s | 1% | 35% | 3.5 ms | 72 ms |
| closed loop | 1% | 51% | 3.8 ms | 72 ms |

The proxy host and Valkey stayed at or below 3% CPU in every dashboard run. Coalescing keeps each refresh to one execution, so the primary's extra load scales with the number of distinct cached results per window, not with read traffic.

## What we learned

1. **Invalidating on every commit leaves write-heavy tables uncached.** At 50 writes/s on the tables a query reads, B's hit rate was 8%. With a 1 s window, the same workload ran at 53,751 reads/s against 806.
2. **The gain scales with fan-in.** The primary re-runs each distinct cached result at most once per window. With 9 report results, B served 4,444 dashboard reads/s. The shop mix spreads its reports over 28 variants at about 0.2 requests per variant per window, and there B's p50 was 1.31 ms against the replica's 0.28 ms.
3. **Cheap lookups are faster on the replica.** The proxy adds a hop, and per-table invalidation drops cached lookups on every write.
4. **Under read load, the RDS replica lags and cancels queries.** Staleness p99 reached 5.6 s, probes timed out after 10 s, and up to 1,578 reads per run failed with recovery conflicts. B returned 0 errors in every run.
5. **B moves read load onto the primary.** Primary CPU rose from 1% to as much as 51%, and write p99 rose from 3.8 ms to 72 ms. Size the primary for the refresh load before relying on B.

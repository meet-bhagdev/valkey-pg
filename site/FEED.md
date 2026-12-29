# Live feed format

`valkey-pg dash --publish-s3 s3://<bucket>/live/live.json` writes this object every 2 seconds. The site's `/api/live` route reads it from S3 and returns it unchanged. It holds numbers and fixed labels only, never hostnames, IDs or credentials.

```jsonc
{
  "v": 1,
  "generated_at": 1798570000000,   // unix ms of the newest point; the site shows "paused" when it is older than 30 s
  "interval_ms": 1000,             // spacing of the series points
  "offered_reads_ps": 300,         // reads/s offered to EACH side, the same for both
  "rds_replicas": 3,               // RDS read replicas on the left, sharing its reads round robin (missing = 1)
  "max_staleness_ms": 2000,        // the Valkey replica's freshness window
  "workload": "dashboard",         // 10% reports with 9 distinct results, 90% entity lookups
  "sides": [
    { "key": "rds",    "label": "RDS read replica" },
    { "key": "valkey", "label": "Valkey replica" }
  ],
  "series": {                      // up to 300 points (5 min), oldest first, columnar
    "t": [1798569701000, ...],     // unix ms per point; gaps are possible after a restart
    "writes_ps": [50.0, ...],      // commits/s on the shared primary
    "hit_rate_pct": [69.1, null, ...],  // Valkey replica cache hit rate of workload reads, a lower bound; null when unknown
    "rds": {
      "replica_lag_ms": [12.3, null, ...], // worst replay lag across the RDS replicas as the primary reports it (pg_stat_replication), no ceiling; null when a replica isn't streaming or the primary can't be read
      "reads_ps":       [98.0, ...],   // reads completed in that second
      "p50_ms":         [10.1, ...],   // trailing 5 s
      "p99_ms":         [9100, ...],   // trailing 5 s
      "stalled":        [0, ...],      // 1 = no read finished in 5 s; p50/p99 are then the oldest open read's age, a lower bound
      "errors":         [1, ...],      // failed reads in that second (recovery-conflict cancellations on the RDS replica)
      "stale_p99_ms":   [6200, ...],   // trailing 10 s p99 of how long a fresh commit took to show up on this side; >= 10000 means probes timed out
      "stale_timeouts": [0, ...]       // probes in the trailing 10 s that never saw the commit within 10 s
    },
    "valkey": { /* same fields as rds, without replica_lag_ms */ },
    "primary_reads_ps": [92.0, ...]    // queries/s the Valkey replica sent to the primary (its misses and refreshes); null when unknown
  }
}
```

Numbers are rounded to at most 1 decimal place (3 significant digits for values under 1). All arrays in `series` have the same length as `series.t`.

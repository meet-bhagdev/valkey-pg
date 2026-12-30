# How valkey-pg works

The README states the consistency model in eight rules. This page has the full cacheability rules, every change valkey-pg makes on the primary, and where each part lives in the code. The invariants that contributors must keep are in [AGENTS.md](../AGENTS.md#invariants-dont-break-these).

## Before and after

### Amazon RDS for PostgreSQL and PostgreSQL on EC2

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="img/architecture-rds-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="img/architecture-rds-light.svg">
    <img src="img/architecture-rds-light.svg" width="830" alt="RDS for PostgreSQL or PostgreSQL on EC2. Today: writes go to the primary and reads to three read replicas, each a full copy that replays every write. With valkey-pg: reads go to the proxy, repeated reads come from Valkey, misses run on the primary, the change stream invalidates changed tables, and writes still go to the primary.">
  </picture>
</p>

### Aurora PostgreSQL

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="img/architecture-aurora-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="img/architecture-aurora-light.svg">
    <img src="img/architecture-aurora-light.svg" width="830" alt="Aurora PostgreSQL. Today: writes go to the writer and reads to three Aurora replicas, which share one storage volume across three Availability Zones and apply the writer's redo stream to their cached pages. With valkey-pg: reads go to the proxy, repeated reads come from Valkey, misses run on the writer, the change stream invalidates changed tables, writes still go to the writer, and the writer keeps using the shared storage volume.">
  </picture>
</p>

On Aurora, valkey-pg follows the writer through the cluster endpoint, and after a failover it reconnects and starts with an empty cache.

## Data path

```
app ──reads──▶ valkey-pg proxy (Postgres wire protocol, TLS)
                 │ hit:  answer from Valkey (the exact bytes Postgres sent)
                 │ miss: run on the primary, return, fill Valkey
                 │ keys embed per-table generations held in proxy memory
                 ▼
               Valkey (results only)
               change-stream worker in the proxy ◀── primary (pgoutput, temporary slot) bumps the generations
app ──writes─▶ primary (or through valkey-pg, which forwards them)
```

- The cache key is a SHA-256 hash of the change-stream epoch, role, database, session settings, SQL, parameters, result formats, and the generation of every table read.
- A commit to table T invalidates by bumping T's generation, so older entries become unreachable. valkey-pg reads generations before a miss runs, so a fill that races a commit lands under the old generation.
- `--max-staleness` (2 s in `valkey-pg add`, 0 in `valkey-pg serve`) sets freshness. It bumps each table at most once per window, so tables with constant writes stay cacheable. With 0 and 50 writes/s on the table it reads, the pgbench aggregate hit the cache only 8% of the time.
- A connection that writes through valkey-pg reads its own writes. It reads from the primary until the change stream covers the write, up to the window. valkey-pg doesn't see writes sent straight to the primary, so reads through valkey-pg can miss them for up to the window.
- Concurrent misses for one key are coalesced into one execution on the primary.
- If the change stream drops or Valkey returns an error, reads go to the primary. A reconnect starts a new epoch, so nothing cached before it is served.

## What is cached

valkey-pg caches single-statement SELECTs outside explicit transactions, on the database it follows, when every table has a usable replica identity (a non-deferrable primary key, an identity index, or FULL) and every function is on its allowlist of deterministic built-ins. Joins, aggregates, window functions, CTEs and subqueries qualify. Results over 1 MiB are not cached.

valkey-pg forwards everything else, for example
- writes, DDL, multi-statement queries, and transaction blocks
- `now()`, `random()`, `current_date`, `'now'::timestamptz`, and user-defined functions
- `FOR UPDATE`, `TABLESAMPLE`, views, foreign tables, partitioned tables and their partitions, and inheritance parents
- tables with row-level security, temporary and unlogged tables, and system catalogs

A session that calls a function outside the allowlist, `set_config` on a setting that can change results, `EXECUTE`, `DO`, `CALL`, or creates a temporary table stops using the cache until it disconnects, because valkey-pg can't see what that changed. The status counter `session_uncacheable_by:<reason>` shows which statement did it. Every other bypass reason is listed in [troubleshooting.md](../skills/valkey-pg/reference/troubleshooting.md#bypass-reasons-in-valkey-pg-status).

## What valkey-pg changes on your primary

| Change | Why | Safeguard |
|---|---|---|
| `rds.logical_replication = 1` (reboot) | change stream | `valkey-pg add` asks before applying it. `valkey-pg remove` leaves it on. |
| publication `valkey_pg_<replica name>` (hyphens become underscores) | change stream | A table without a replica identity is never published, and a table that loses one is unpublished, because otherwise its UPDATE and DELETE would fail |
| temporary replication slot | change stream | Postgres drops it when valkey-pg disconnects, so a dead proxy can't make the primary retain WAL |
| schema `valkey_pg` and event trigger `valkey_pg_ddl` (`ENABLE ALWAYS`, so it also fires under `session_replication_role = replica`) | flush the cache on DDL, and unpublish a table in the same transaction that removes its replica identity | runs as `SECURITY DEFINER` and swallows its own errors, so it can't fail your DDL. `valkey-pg remove` drops the schema only if it is empty. |
| one ingress rule on the primary's security group | proxy access | `valkey-pg remove` deletes it |

## Repository layout

| Path | Contents |
|---|---|
| `cmd/valkey-pg` | CLI commands add, status, remove, serve, fit, load, bench, dash |
| `internal/proxy` | wire-protocol proxy, sessions, cache hit/miss/fill, coalescing |
| `internal/cdc` | change-stream worker, generations, catalog and publication |
| `internal/analyze` | what is cacheable and what each statement changes (libpg_query) |
| `internal/cache` | Valkey client, value encoding, optional in-process tier |
| `internal/bench` | workloads, staleness probe, correctness checks |
| `internal/wire`, `internal/metrics` | protocol framing, counters and histograms |
| `infra/base.yaml`, `infra/site.yaml` | demo environment, and the live feed bucket for the demo site (CloudFormation) |
| `scripts/` | demo helpers over SSM, the run matrix, the live dashboard, the always-on demo service |
| `site/` | public demo site (Next.js on AWS Amplify Gen 3) that shows the live A/B feed |
| `test/e2e`, `test/drivers` | integration and differential tests, driver compatibility matrix |
| `evals/` | Agent Skill evals for `claude plugin eval` |
| `skills/valkey-pg/`, `.claude-plugin/` | Agent Skill, Claude Code plugin and marketplace manifests |
| `AGENTS.md` | instructions for coding agents working on this repo |

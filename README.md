# valkey-pg

A Postgres wire-protocol proxy that answers repeated SELECTs from Valkey and invalidates them from the primary's logical replication stream.

[![ci](https://github.com/meet-bhagdev/valkey-pg/actions/workflows/ci.yml/badge.svg)](https://github.com/meet-bhagdev/valkey-pg/actions/workflows/ci.yml)

valkey-pg sits between your application and an Amazon RDS for PostgreSQL primary. Reads are read-through. On a miss, valkey-pg runs the query on the primary, returns the result, and stores it in Valkey on Amazon ElastiCache, so the same query is answered from Valkey next time. Writes are never cached. They go to the primary, directly or forwarded unchanged by valkey-pg, and the primary's logical replication stream then invalidates the cached results of every table a commit touched. A cached result can be up to 2 s older than the primary by default, plus the change-stream delay.

> [!IMPORTANT]
> valkey-pg is a proof of concept. It is not a supported product, an AWS service, or part of the Valkey project. It has no high availability (one proxy host, one cache node), it is tested only on RDS for PostgreSQL 18.7, and it rejects Aurora. The image is published to GHCR only when a version tag is pushed. Try it on a non-production copy first.

## Architecture

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/img/architecture-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/img/architecture-light.svg">
    <img src="docs/img/architecture-light.svg" width="830" alt="Two panels. Today: the application sends reads to three read replicas, each of which applies every write streamed from the PostgreSQL primary, and sends writes to the primary. With valkey-pg: reads go to the valkey-pg proxy, repeated reads are answered from Valkey, misses run on the primary, the primary's change stream invalidates the cached results of changed tables, and writes still go straight to the primary.">
  </picture>
</p>

Writes go to the primary as before, directly or forwarded unchanged by valkey-pg, and are never cached. valkey-pg and Valkey run in private subnets that can reach the primary, and if the change stream or Valkey is unavailable, reads go to the primary. The picture is the same for any PostgreSQL with logical replication on.

## Getting started

valkey-pg goes in front of an RDS for PostgreSQL database you already run. Your app changes only its read connection string.

**Prerequisites**

- RDS for PostgreSQL 14 or later with a custom DB parameter group (only 18.7 is tested, and Aurora is not supported)
- a Secrets Manager secret, or the RDS-managed master secret, for a role with `rds_replication` and `rds_superuser` (the master user has both)
- egress from the DB subnets to S3, Secrets Manager, SSM, `truststore.pki.rds.amazonaws.com`, `ghcr.io` and `pkg-containers.githubusercontent.com`, which the proxy host needs at boot
- AWS credentials with the [operator policy](skills/valkey-pg/reference/operator-iam-policy.json)
- Docker on the machine you run the CLI from

The full list is in [docs/getting-started.md](docs/getting-started.md#prerequisites).

### With your coding agent

Fill in your values and give this prompt to any coding agent that can run shell commands:

```text
Add ElastiCache for Valkey as a read cache in front of my Amazon RDS for PostgreSQL database, using valkey-pg.
My RDS instance identifier is <instance-id>, the database is <database>, and the region is <region>.
Follow https://github.com/meet-bhagdev/valkey-pg/blob/main/AGENT-SETUP.md step by step.
Ask me before you create anything, and separately before any reboot.
```

[AGENT-SETUP.md](AGENT-SETUP.md) has the agent confirm the account and whether the database is production, check the fit, show every resource and the monthly cost, and stop for your approval before it creates anything and again before any reboot.

In Claude Code you can skip the prompt and install the [Agent Skill](skills/valkey-pg/SKILL.md) that AGENT-SETUP.md follows, then ask it to add a Valkey replica to your instance.

```
/plugin marketplace add meet-bhagdev/valkey-pg
/plugin install valkey-pg@valkey-pg
```

For other agents, copy `skills/valkey-pg/` into the agent's skills directory.

### By hand with the CLI

The CLI runs from the image, so there is nothing to build or install besides Docker.

```bash
alias valkey-pg='docker run --rm -it -v ~/.aws:/home/nonroot/.aws:ro -e AWS_PROFILE -e AWS_REGION ghcr.io/meet-bhagdev/valkey-pg:<version>'
valkey-pg add --source <rds-instance-id> --db <database>
valkey-pg status --name <rds-instance-id>-valkey
```

Replace `<version>` with a release tag such as `v0.1.0`. Images exist only for version tags that have been pushed, and the [package page](https://github.com/meet-bhagdev/valkey-pg/pkgs/container/valkey-pg) lists them. `-it` keeps the approval prompts interactive, and the `~/.aws` mount is read-only. A profile whose `credential_process` helper lives outside the container can't sign in from inside it. Export short-lived keys first with `eval "$(aws configure export-credentials --format env)"`, then pass `-e AWS_ACCESS_KEY_ID -e AWS_SECRET_ACCESS_KEY -e AWS_SESSION_TOKEN -e AWS_REGION` in place of the mount and `-e AWS_PROFILE`. Do the same on Linux when your credential files are mode 600, because the image runs as uid 65532.

> [!WARNING]
> If `rds.logical_replication` is off, `add` reboots the primary to turn it on (1 min 21 s in our run), and only after asking. `--yes` alone never reboots. It also needs `--allow-reboot`.

`add` lists every resource and asks before creating anything. The proxy host runs the same image, pinned to the digest that `<version>` points to, and that digest is in the list you approve. The first run took 12 min 19 s including that reboot, and a run on a primary that already had logical replication on took 10 min 24 s, mostly ElastiCache creation. Point the read connection string at the printed endpoint with `sslmode=require` and the usual password. `valkey-pg remove --name <name>` deletes what `add` created and leaves `rds.logical_replication` on.

### The proxy alone, next to any PostgreSQL

`serve` runs the proxy without AWS. It needs `wal_level=logical` and a role with `REPLICATION` and `CREATE` on the database. Keep it on a private Docker network, and publish its port only to 127.0.0.1.

```bash
read -rs VALKEY_PG_DB_PASSWORD && export VALKEY_PG_DB_PASSWORD   # the role's password, kept out of history
docker network create valkey-pg
docker run -d --name valkey --network valkey-pg valkey/valkey:9
docker run -d --name valkey-pg --network valkey-pg -p 127.0.0.1:6432:5432 \
  --read-only --cap-drop ALL --security-opt no-new-privileges -e VALKEY_PG_DB_PASSWORD \
  ghcr.io/meet-bhagdev/valkey-pg:<version> serve --listen 0.0.0.0:5432 \
  --upstream <host>:5432 --upstream-ca system --db <database> --db-user <user> --valkey valkey:6379
psql "host=127.0.0.1 port=6432 dbname=<database> user=<user> sslmode=require"
```

`--upstream-ca system` trusts public CAs. For a private CA, mount its bundle read-only and pass its path. [test/image/smoke.sh](test/image/smoke.sh) runs this against a `postgres:18` container on a private network.

## At a glance

<p align="center">
  <a href="https://valkey-pg-demo.amplify.app">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset="docs/img/compare-dark.png">
      <source media="(prefers-color-scheme: light)" srcset="docs/img/compare-light.png">
      <img src="docs/img/compare-light.png" width="760" alt="The live demo. Left, 3 RDS read replicas serve about 225 of 300 reads/s, 18 ms behind the primary, at $2,231.64 a month. Right, valkey-pg serves 300 of 300 reads/s, 2.0 s behind the primary, at $490.80 a month.">
    </picture>
  </a>
</p>
<p align="center"><em>A snapshot of the always-on demo at <a href="https://valkey-pg-demo.amplify.app">valkey-pg-demo.amplify.app</a>. Both setups share one RDS for PostgreSQL primary taking 50 writes/s, and each is offered the same 300 reads/s of a dashboard mix (10% heavy reports, 90% lookups).</em></p>

| Same primary, same 300 reads/s | 3 RDS read replicas | valkey-pg |
|---|---:|---:|
| Reads served | about 225 | 300 |
| Read tier, per month | $2,231.64 | **$490.80** |
| Including the shared primary, per month | $2,975.52 | **$1,234.68** |
| Behind the primary | **18 ms** | 2.0 s |
| Read queries it sends to the primary | **none** | about 135/s |

At the same traffic, the valkey-pg read tier costs 78% less than three RDS read replicas, and 59% less counting the shared primary. It serves all 300 reads/s with no errors. The three replicas serve about 225, so serving all of it with replicas would take at least a fourth ($743.88 a month).

What you trade for it:
- Results can be up to 2 s old, plus the change-stream delay, against 18 ms on the replicas. Each connection still reads its own writes.
- Every miss and refresh runs on the primary. In a snapshot of the demo the primary sat at about 77% CPU, almost all of it valkey-pg's report refreshes, and in the benchmark primary write p99 rose from 3.8 ms to 72 ms. A production primary may need to be one size larger, which narrows the saving.
- An RDS read replica is faster on primary-key lookups, 174,499 against 45,294 reads/s.

The agent skill and the CLI ask before every resource they create and before any reboot, never put passwords in commands, and never open network access to `0.0.0.0/0`. Prices are on-demand list prices for us-east-1 from the AWS Price List API on December 29, 2026, at 730 h a month, without data transfer, backups or discounts ([site/lib/cost.ts](site/lib/cost.ts)). A second proxy host and a cache replica for availability would bring the valkey-pg read tier to $981.60 a month.

## Consistency model

1. The cache key is a SHA-256 hash of the change-stream epoch, role, database, startup parameters, session settings, SQL text, parameters, result formats, and the generation of every table the statement reads.
2. Each table has a generation counter in proxy memory. A commit that touches table T bumps T's generation, so every key built with the old generation becomes unreachable. Old entries are never read again and expire with the TTL (10 min by default).
3. The proxy reads the generations before it forwards a miss, so a fill that races a commit lands under the old generation and is never read.
4. `--max-staleness W` (2 s in `valkey-pg add`, 0 in `valkey-pg serve`) bumps each table at most once per W. A commit after a quiet W bumps at once, and later commits in the window share one bump at its end. A read can lag a commit by up to W plus the change-stream delay (28 ms p99 measured). With W = 0 every commit bumps, and the pgbench aggregate at 50 writes/s hit the cache 8% of the time.
5. Read-your-writes is per connection. After a write through valkey-pg, the proxy records `pg_current_wal_insert_lsn()`. That connection reads from the primary until every table's cached results cover that WAL position, including any pending bump. Because the check spans every table, writes made by triggers, cascades and updatable views are covered. Writes sent straight to the primary are not tracked, and reads through valkey-pg can miss them for up to W.
6. Concurrent misses for one key share one execution on the primary. Only identical keys share a result.
7. The replication slot is temporary. Postgres drops it when the proxy disconnects, so a dead proxy can't make the primary retain WAL. Every reconnect, and every DDL reported by the event trigger, starts a new random epoch, so nothing cached before it is served after it.
8. Reads go to the primary when the change stream is down or silent for longer than W plus 3 s, when Valkey returns an error, and for any statement the analyzer can't classify. An unclassified statement's writes count as writes to every table.

### What is never cached

valkey-pg caches single-statement SELECTs outside explicit transactions, on the one database it follows, when every table has a usable replica identity and every function is on an allowlist of deterministic built-ins. Joins, aggregates, window functions, CTEs and subqueries qualify. It always forwards:

- writes, DDL, multi-statement queries, and anything in a transaction block (every read from a driver with autocommit off, such as psycopg2 by default)
- `now()`, `random()`, `current_date`, `'now'::timestamptz`, and user-defined functions
- `FOR UPDATE`, `TABLESAMPLE`, views, foreign tables, partitioned tables and their partitions, inheritance parents
- tables with row-level security, temporary and unlogged tables, system catalogs, results over 1 MiB

A session that runs `EXECUTE`, `DO`, `CALL`, a function outside the allowlist, `set_config` on a setting that can change results, or creates a temporary table stops using the cache until it disconnects.

### Known gaps

- Invalidation is per table. One write drops every cached primary-key lookup on that table.
- Generations are keyed by table name without the schema, so same-named tables in different schemas share one generation. This lowers the hit rate and never serves wrong rows.
- Reads fall back to the primary when the change stream is down or silent, not when it is connected but behind (for example while it decodes a very large transaction). The bound in rule 4 assumes the stream keeps up.
- A `REVOKE` can take up to the TTL (10 min) to reach cached results.
- Without `rds_superuser` the DDL event trigger isn't installed, and results cached before a schema change can be served until their TTL.
- When a window expires, readers wait for the coalesced refresh instead of getting the previous result.

### What it changes on your primary

| Change | After `valkey-pg remove` |
|---|---|
| `rds.logical_replication = 1`, one reboot, asked first | stays on |
| publication `valkey_pg_<replica name>` | dropped |
| temporary replication slot | dropped by Postgres on disconnect |
| schema `valkey_pg`, event trigger `valkey_pg_ddl` | dropped when no other replica uses them |
| one ingress rule on the primary's security group | deleted |

The event trigger runs as `SECURITY DEFINER` and swallows its own errors, so it can't fail your DDL. A table without a replica identity is never published, because its UPDATE and DELETE would then fail.

### How the model is tested

- A differential test runs 16 readers on 360 generated queries while 4 writers commit, and compares every query with Postgres each time writes pause. Last full run 24,480 checks, 0 mismatches, strict and with a 1 s window.
- 30 of 30 integration tests, including read-your-writes across triggers and cascades, a killed change stream, and 50 concurrent misses that ran once.
- 30 of 30 driver cases across 11 drivers, each byte-identical to Postgres and served from cache on the second run.
- Unit tests under the race detector, and fuzzing of the protocol decoders. Three code reviews and a security review found more than 40 bugs, all fixed.

Details are in [docs/testing.md](docs/testing.md).

## Where it wins and where it loses

One RDS read replica (db.r8g.2xlarge) against one valkey-pg proxy (c8g.2xlarge) with Valkey 9.2 (cache.r8g.xlarge), on the same primary at 50 writes/s, run one after the other on December 23, 2026. After each run, writes stopped and every query template had to match the primary exactly. Every run passed. Staleness while writes run is measured separately, by a probe on each side that commits every 250 ms and times how long the new value takes to show up.

| Workload | RDS replica | valkey-pg | Better |
|---|---|---|---|
| Dashboard mix, 64 clients | 103 reads/s, p99 9.3 s, 536 errors | 4,444 reads/s, p99 529 ms, 0 errors | valkey-pg, 43x |
| Dashboard mix, 1,000 reads/s offered | 100 reads/s, 480 errors | 997 reads/s, p99 1.2 s | valkey-pg |
| pgbench branch aggregate, 1 s window | 693 reads/s, p99 282 ms | 53,751 reads/s, p99 1.47 ms | valkey-pg, 78x |
| Same, invalidate on every commit | 693 reads/s | 806 reads/s, 8% hits | about even |
| Shop mix at 300 reads/s, staleness p99 | 5.6 s | 1.0 s (the window) | valkey-pg |
| Shop mix at 300 reads/s, p50 / p99 | 0.28 ms / 1,030 ms | 1.31 ms / 402 ms | split |
| Uniform primary-key lookups, no writes | 174,499 reads/s | 45,294 reads/s | replica, 3.9x |
| Zipfian primary-key lookups * | 169,966 reads/s | 92,639 reads/s | replica, 1.8x |
| Primary CPU, dashboard runs | 1% | 18% to 51% | replica |
| Primary write p99, dashboard runs | 3.5 to 3.8 ms | 50 to 72 ms | replica |

\* valkey-pg with a 1 s window and a 512 MB in-proxy tier. The replica row comes from an earlier harness, as noted in [docs/results.md](docs/results.md), which also has the method, per-query latency and raw scorecards.

The benchmark replica ran on default parameters, with `hot_standby_feedback` off, and its errors are queries cancelled by recovery conflicts. The live demo turns `hot_standby_feedback` on, and its replicas show 0 errors. valkey-pg runs its misses on the primary, which has no recovery conflicts, and that is also why it loses the last two rows. A 0.36 ms indexed lookup gains a proxy hop and a Valkey round trip, so the replica wins cheap lookups.

It is a poor fit for mostly cheap primary-key lookups, for reads that must reflect every commit on tables with constant writes, for reads in explicit transactions or using `now()`, `random()` or user-defined functions, and for tables without primary keys, with row-level security, or partitions queried directly. See [docs/limitations.md](docs/limitations.md).

## Live demo

[valkey-pg-demo.amplify.app](https://valkey-pg-demo.amplify.app) runs both setups all the time and updates every 2 s. The numbers in [At a glance](#at-a-glance) are one snapshot of it. The RDS side is 3 × db.r8g.2xlarge with `hot_standby_feedback` on, and the valkey-pg side is one c8g.2xlarge proxy with ElastiCache for Valkey 9.2 on cache.r8g.xlarge.

## Documentation

| Doc | Contents |
|---|---|
| [docs/getting-started.md](docs/getting-started.md) | prerequisites, what `add` and `remove` do, `fit`, agent setup |
| [AGENT-SETUP.md](AGENT-SETUP.md) | step-by-step instructions for a coding agent that adds valkey-pg to your database |
| [docs/how-it-works.md](docs/how-it-works.md) | cacheability rules, changes on the primary, code layout |
| [docs/results.md](docs/results.md) | benchmark method, every run, cost to the primary |
| [docs/reproduce.md](docs/reproduce.md) | build the A/B environment and rerun the matrix |
| [docs/security.md](docs/security.md) | network, TLS, authentication, credentials, permissions |
| [docs/limitations.md](docs/limitations.md) | where it fits, known limitations, what is not covered |
| [docs/testing.md](docs/testing.md) | unit, differential, driver, AWS and agent skill tests |
| [operations](skills/valkey-pg/reference/operations.md), [troubleshooting](skills/valkey-pg/reference/troubleshooting.md) | day-two commands, bypass reasons, errors |
| [AGENTS.md](AGENTS.md), [CONTRIBUTING.md](CONTRIBUTING.md) | local build and test setup, invariants, contributing |

## Security and license

Report security issues through the AWS [vulnerability reporting page](https://aws.amazon.com/security/vulnerability-reporting/) as described in [CONTRIBUTING.md](CONTRIBUTING.md#security-issues), not in public issues. Licensed under Apache-2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).

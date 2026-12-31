# valkey-pg

**A drop-in read replica for PostgreSQL, backed by Valkey.**

valkey-pg is a Postgres proxy that caches the results of your repeated reads in Valkey and keeps them fresh with logical replication. Point your read connection string at it. Your drivers and your code stay the same.

[![ci](https://github.com/meet-bhagdev/valkey-pg/actions/workflows/ci.yml/badge.svg)](https://github.com/meet-bhagdev/valkey-pg/actions/workflows/ci.yml)

- Repeated reads come back from Valkey in about a millisecond. Writes and everything else go to your primary.
- A connection that writes through valkey-pg sees its own writes. Other connections see a change within about 2 s, by default.
- It works with Amazon RDS for PostgreSQL, Aurora PostgreSQL, and PostgreSQL you run yourself.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/img/benchmarks-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/img/benchmarks-light.svg">
    <img src="docs/img/benchmarks-light.svg" width="830" alt="RDS read replica versus valkey-pg. Point lookup by id, p50, with the in-proxy tier: 0.36 ms to 0.36 ms. Revenue report over 5M orders, p50 under load: 9.3 s to 1.0 ms. pgbench branch aggregate, p50, 1 s window: 80 ms to 1.03 ms. Dashboard reads per second, 64 clients: 103 to 4,444.">
  </picture>
</p>
<p align="center"><em>An RDS read replica, then valkey-pg, on the same RDS for PostgreSQL primary with 50 writes/s. Every result, including where the replica wins, is in <a href="#where-it-wins-and-where-it-loses">Where it wins and where it loses</a>.</em></p>

> [!IMPORTANT]
> valkey-pg is a proof of concept, not a supported product, an AWS service, or part of the Valkey project. It runs on one proxy host and one cache node, with no high availability. We tested it on Amazon RDS for PostgreSQL 18.7, Aurora PostgreSQL 18.7, and self-managed PostgreSQL 14 and 18 on EC2. Try it on a copy of your database first.

## Architecture

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/img/architecture-simple-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/img/architecture-simple-light.svg">
    <img src="docs/img/architecture-simple-light.svg" width="830" alt="Your app connects to valkey-pg, which answers repeated reads from Valkey and sends writes, misses and everything else to PostgreSQL.">
  </picture>
</p>

valkey-pg and Valkey run in private subnets that can reach the primary. If the change stream or Valkey is down, reads go straight to the primary. Before-and-after diagrams for RDS and Aurora are in [docs/how-it-works.md](docs/how-it-works.md#before-and-after).

## Getting started

Your app changes only its read connection string.

| PostgreSQL | What we tested | `valkey-pg add` |
|---|---|---|
| Amazon RDS for PostgreSQL 18.7 | benchmarks, the live demo, `add` and `remove` | `--source <db-instance-id>` |
| Aurora PostgreSQL 18.7 | test suite (34 of 34), writer failover under load, `add` and `remove` ([notes](docs/compat/aurora.md)) | `--source <db-cluster-id>` |
| Self-managed PostgreSQL 14.25 and 18.7 on EC2 | test suite with and without superuser, restart under load, `add` and `remove` ([notes](docs/compat/self-managed.md)) | `--upstream <host:port>` |
| Other PostgreSQL 14 or later | not tested | `--upstream <host:port>` |

You need:
- PostgreSQL 14 or later with logical replication on. On RDS and Aurora that is `rds.logical_replication = 1` in a custom parameter group. Elsewhere it is `wal_level = logical`.
- a database user with replication rights that can create a publication. Store its password in AWS Secrets Manager. On RDS and Aurora you can use the master user, and valkey-pg finds its RDS-managed secret, so you don't need to pass one.
- AWS credentials with the [operator policy](skills/valkey-pg/reference/operator-iam-policy.json).
- Docker and the AWS CLI on the machine where you run valkey-pg. You don't build or install anything else.

The full list is in [docs/getting-started.md](docs/getting-started.md#prerequisites).

### With your coding agent

Fill in your values and give this prompt to any coding agent that can run shell commands:

```text
Add ElastiCache for Valkey as a read cache in front of my PostgreSQL database, using valkey-pg.
My database is <RDS instance id, Aurora cluster id, or host:port>, the database name is <database>, and the region is <region>.
Follow https://github.com/meet-bhagdev/valkey-pg/blob/main/AGENT-SETUP.md step by step.
Ask me before you create anything, and separately before any reboot.
```

[AGENT-SETUP.md](AGENT-SETUP.md) has the agent check the account, ask whether the database is production, and show you every resource and its cost before creating anything. In Claude Code you can install the [Agent Skill](skills/valkey-pg/SKILL.md) instead:

```
/plugin marketplace add meet-bhagdev/valkey-pg
/plugin install valkey-pg@valkey-pg
```

### By hand

valkey-pg runs as a Docker container. These commands pass it short-lived keys from your current AWS credentials:

```bash
eval "$(aws configure export-credentials --format env)"
alias valkey-pg='docker run --rm -it -e AWS_ACCESS_KEY_ID -e AWS_SECRET_ACCESS_KEY -e AWS_SESSION_TOKEN -e AWS_REGION ghcr.io/meet-bhagdev/valkey-pg:v0.1.0'
valkey-pg add --source <rds-instance-id or aurora-cluster-id> --db <database>
valkey-pg status --name <name>
```

For other PostgreSQL, such as a server on EC2, pass its address, a subnet that can reach it, and the ARN of a secret for its user. `add` doesn't change that database's settings or restart it.

```bash
valkey-pg add --upstream <host:5432> --name <name> --subnet-id <subnet-id> --db <database> \
  --db-secret-arn <secret-arn> --client-sg <app-sg> --source-sg <database-sg> --upstream-ca <ca.pem>
```

> [!WARNING]
> On RDS and Aurora, if logical replication is off, `add` must reboot the primary (the writer, on Aurora) to turn it on. It asks first. The reboot took 1 min 21 s in our run. `--yes` alone never reboots. A reboot also needs `--allow-reboot`.

`add` lists every resource it will create and asks before it starts. It takes 6 to 10 minutes, mostly creating the ElastiCache node, or 12 min 19 s with the reboot. Then point your read connection string at the endpoint it prints, with `sslmode=require` and your usual password. `valkey-pg remove --name <name>` deletes everything `add` created. The proxy host runs the same image at the exact digest that `add` shows in the list you approve.

To run the proxy next to any PostgreSQL without AWS, see [docs/getting-started.md](docs/getting-started.md). To build from source, see [AGENTS.md](AGENTS.md#build-and-test).

## At a glance

<p align="center">
  <a href="https://valkey-pg-demo.amplify.app">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset="docs/img/compare-dark.png">
      <source media="(prefers-color-scheme: light)" srcset="docs/img/compare-light.png">
      <img src="docs/img/compare-light.png" width="760" alt="The live demo comparing three RDS read replicas with valkey-pg, with the numbers in the table below.">
    </picture>
  </a>
</p>
<p align="center"><em>A snapshot of the <a href="https://valkey-pg-demo.amplify.app">live demo</a>, which runs both setups all the time. They share one RDS for PostgreSQL primary taking 50 writes/s, and each gets the same 300 reads/s of a dashboard mix (10% heavy reports, 90% lookups).</em></p>

| Same primary, same 300 reads/s | 3 RDS read replicas | valkey-pg |
|---|---:|---:|
| Reads served | about 225 | 300 |
| Read tier, per month | $2,231.64 | **$490.80** |
| Including the shared primary, per month | $2,975.52 | **$1,234.68** |
| Behind the primary | **18 ms** | 2.0 s |
| Read queries sent to the primary | **none** | about 135/s |

The valkey-pg read tier costs 78% less than three read replicas, or 59% less counting the primary. It serves all 300 reads/s with no errors. The replicas serve about 225, so matching it would take a fourth replica ($743.88 a month).

Trade-offs:
- Results can be up to 2 s old, against 18 ms on the replicas. A connection that writes through valkey-pg always sees its own writes.
- Misses and refreshes run on the primary. In one snapshot of the demo the primary ran at about 77% CPU, almost all of it from valkey-pg. In the benchmark, primary write p99 rose from 3.8 ms to 72 ms. You may need a larger primary, which shrinks the saving.
- Read replicas are faster for simple primary-key lookups, 174,499 against 45,294 reads/s.

Prices are us-east-1 on-demand list prices from December 29, 2026, without data transfer, backups or discounts ([source](site/lib/cost.ts)). A second proxy host and cache replica for availability would bring valkey-pg to $981.60 a month.

## Consistency

1. valkey-pg stores each cached result under a key built from the SQL, its parameters, the user's role and session settings, and a version number for every table the query reads.
2. When a commit changes a table, valkey-pg raises that table's version, so older cached results for it are no longer used. They expire after 10 minutes.
3. The proxy reads the versions before it runs a miss. If a commit lands while the miss is running, valkey-pg stores the result under the old version and doesn't use it.
4. A table's version changes at most once per window (2 s by default), so busy tables stay cacheable. A result can lag a commit by the window plus the change-stream delay (28 ms p99 measured). `--max-staleness 0` turns the window off.
5. A connection that writes through valkey-pg reads from the primary until the change stream has passed that write, so it sees its own writes, even those made by triggers. valkey-pg doesn't track writes sent straight to the primary.
6. When many sessions miss the same query at once, it runs once on the primary.
7. The replication slot is temporary, so a stopped proxy can't make the primary keep WAL. After a reconnect or a schema change, valkey-pg serves nothing it cached earlier.
8. Reads go to the primary when the change stream is down or silent, when Valkey fails, or when the proxy can't classify a query.

valkey-pg caches single SELECT statements outside transactions, including joins, aggregates and CTEs. It always sends these to the primary:
- writes, DDL, and anything inside a transaction, which includes every read from a driver with autocommit off, such as psycopg2 by default
- `now()`, `random()` and user-defined functions
- views, partitioned tables, tables with row-level security, temporary tables, and results over 1 MiB

Known limitations:
- valkey-pg tracks changes per table, so one write drops every cached lookup on that table.
- If the change stream falls behind without going silent, for example on a very large transaction, results can be older than the window.
- A `REVOKE` can take up to 10 minutes to reach cached results.
- Without superuser, valkey-pg can't install its DDL trigger, so it checks for schema changes every second instead. A superuser can install the trigger once with `valkey-pg install-ddl-trigger`.
- When a window ends, readers wait for the refresh instead of getting the previous result.

| What `add` changes on your primary | After `remove` |
|---|---|
| `rds.logical_replication = 1`, with one reboot, asked first (RDS and Aurora) | stays on |
| publication `valkey_pg_<name>` | dropped |
| a temporary replication slot | dropped by Postgres on disconnect |
| schema `valkey_pg` and event trigger `valkey_pg_ddl` | dropped once no other replica uses them |
| one rule on the primary's security group | deleted |

The DDL trigger catches its own errors, so a problem in it can't make your DDL fail. valkey-pg never publishes a table without a primary key or other replica identity, because UPDATE and DELETE on it would then fail.

Testing ([details](docs/testing.md)):
- A randomized test compares cached answers with Postgres while writers run. Every run, locally and on Aurora, found 0 mismatches.
- 35 integration tests, including read-your-writes through triggers, a killed change stream, and a role without superuser.
- 30 driver cases across 11 drivers that return byte-identical results.
- Unit tests, fuzzing, and code and security reviews. The reviews found more than 40 bugs, and we fixed all of them.

## Where it wins and where it loses

On December 23, 2026 we ran one RDS read replica (db.r8g.2xlarge) against valkey-pg (a c8g.2xlarge proxy with Valkey 9.2 on cache.r8g.xlarge), one after the other, on the same primary with 50 writes/s. After each run, every query had to match the primary exactly, and every run passed.

| Workload | RDS replica | valkey-pg | Better |
|---|---|---|---|
| Dashboard mix, 64 clients | 103 reads/s, p99 9.3 s, 536 errors | 4,444 reads/s, p99 529 ms, 0 errors | valkey-pg, 43x |
| Dashboard mix, 1,000 reads/s offered | 100 reads/s, 480 errors | 997 reads/s, p99 1.2 s | valkey-pg |
| pgbench branch aggregate, 1 s window | 693 reads/s, p99 282 ms | 53,751 reads/s, p99 1.47 ms | valkey-pg, 78x |
| Same, invalidate on every commit | 693 reads/s | 806 reads/s, 8% hits | about even |
| Shop mix at 300 reads/s, staleness p99 | 5.6 s | 1.0 s (the window) | valkey-pg |
| Shop mix at 300 reads/s, p50 / p99 | 0.28 ms / 1,030 ms | 1.31 ms / 402 ms | split |
| Primary-key lookups, uniform, no writes | 174,499 reads/s | 45,294 reads/s | replica, 3.9x |
| Primary-key lookups, zipfian * | 169,966 reads/s | 92,639 reads/s | replica, 1.8x |
| Primary CPU, dashboard runs | 1% | 18% to 51% | replica |
| Primary write p99, dashboard runs | 3.5 to 3.8 ms | 50 to 72 ms | replica |

\* valkey-pg with a 1 s window and a 512 MB in-proxy cache. The replica's number comes from an earlier run, as [docs/results.md](docs/results.md) explains, along with the method and every raw result.

The benchmark replica ran with default settings (`hot_standby_feedback` off), so its errors are queries it cancelled while applying writes. The live demo turns that setting on and shows 0 errors. Replicas win simple lookups (0.36 ms) because valkey-pg adds a hop to Valkey.

It is a poor fit for mostly simple key lookups and for reads that must see every commit. See [docs/limitations.md](docs/limitations.md).

## Documentation

| Doc | Contents |
|---|---|
| [docs/getting-started.md](docs/getting-started.md) | prerequisites, Docker, what `add` and `remove` do, the proxy without AWS |
| [AGENT-SETUP.md](AGENT-SETUP.md) | step-by-step instructions for a coding agent |
| [docs/how-it-works.md](docs/how-it-works.md) | caching rules, changes on the primary, code layout |
| [docs/results.md](docs/results.md) | benchmark method and every result |
| [docs/compat/aurora.md](docs/compat/aurora.md), [docs/compat/self-managed.md](docs/compat/self-managed.md) | running on Aurora PostgreSQL and on self-managed PostgreSQL |
| [docs/security.md](docs/security.md) | network, TLS, authentication, credentials |
| [docs/limitations.md](docs/limitations.md) | where it fits and what it doesn't cover |
| [docs/testing.md](docs/testing.md) | how we test it |
| [docs/reproduce.md](docs/reproduce.md) | rebuild the benchmark environment |
| [AGENTS.md](AGENTS.md), [CONTRIBUTING.md](CONTRIBUTING.md) | building, testing and contributing |

## Security and license

Report security issues through the AWS [vulnerability reporting page](https://aws.amazon.com/security/vulnerability-reporting/), as [CONTRIBUTING.md](CONTRIBUTING.md#security-issues) describes, not in public issues. Licensed under Apache-2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).

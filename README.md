# valkey-pg: a Valkey read replica for Amazon RDS for PostgreSQL

valkey-pg is a Postgres wire-protocol proxy that serves as a read replica for an RDS for PostgreSQL primary, without a second copy of the database.

- **Same client setup.** Applications change only their read connection string.
- **Reads.** valkey-pg answers repeated SELECTs from [Valkey](https://valkey.io) on Amazon ElastiCache and forwards everything else to the primary.
- **Freshness.** The primary's logical replication stream invalidates cached results for every table a commit touches.

> **Status: proof of concept, not a supported product.** It has no high availability (one proxy host, one cache node), and we have tested it only on RDS for PostgreSQL 18.7. Try it on a non-production copy first.

## Results

Both setups used the same primary and the same write stream of 50 writes/s, and ran one after the other on 2026-12-23. After each run, writes stopped and every query template had to match the primary exactly. Every run passed, and every check on B was confirmed as a cache hit.

| Scenario | A: RDS read replica | B: valkey-pg (Valkey) |
|---|---|---|
| Dashboard mix, 64 clients, max throughput | 103 reads/s, p99 9.3 s, 536 errors | 4,444 reads/s, p50 0.96 ms, p99 529 ms, 0 errors |
| Dashboard mix at a fixed 1,000 reads/s | 100 reads/s achieved, 480 errors | 997 reads/s, p50 1.31 ms, p99 1.2 s |
| pgbench branch aggregate, max throughput | 693 reads/s, p99 282 ms | 806 reads/s invalidating on every commit, or 53,751 reads/s and p99 1.47 ms with a 1 s window |
| Uniform primary-key lookups, no writes | 174,499 reads/s, p50 0.36 ms | 45,294 reads/s, p50 1.53 ms |
| Zipfian primary-key lookups | 169,966 reads/s, p50 0.36 ms | 92,639 reads/s, p50 0.36 ms (1 s window, 512 MB in-proxy tier) |
| Shop mix at 300 reads/s: p99 latency and staleness p99 | 1,030 ms and 5.6 s | 402 ms and 1.0 s (the window) |

A's errors were replica queries cancelled by recovery conflicts. B's dashboard runs used the `valkey-pg add` default 2 s window. B pays for its throughput on the primary, which runs B's misses and refreshes: primary CPU rose from 1% to as much as 51%, and write p99 rose from 3.8 ms to 72 ms. Methodology, per-query latency and the cost to the primary are in [docs/results.md](docs/results.md).

![Live dashboard, dashboard workload at a target of 300 reads/s per side](docs/dashboard-aws.png)

The live dashboard at a target of 300 dashboard reads/s per side. Its hit-rate tile counts every read through the proxy, including the staleness probe's polls, so it reads higher than the workload-only rates above.

## Add valkey-pg to your own RDS database

**Prerequisites**

- An RDS for PostgreSQL 14+ primary with a custom DB parameter group.
- A Secrets Manager secret (`username`, `password`) for a role with `rds_replication` that can create publications and owns the tables to cache. The DDL event trigger also needs `rds_superuser`. The master user has both roles, and `valkey-pg add` finds an RDS-managed master secret itself. Tables the role doesn't own are not cached.
- Egress from the primary's DB subnets to S3, Secrets Manager, SSM and `truststore.pki.rds.amazonaws.com`, which the proxy host needs at boot.
- AWS credentials with [these permissions](skills/valkey-pg/reference/operator-iam-policy.json), and `AWS_REGION` or `--region`.
- Go 1.27.5+ and [zig](https://ziglang.org) to build. The [release workflow](.github/workflows/release.yml) has not run yet, so there are no release binaries.

Run these from the repo root, because `valkey-pg add` uploads `dist/valkey-pg-linux-arm64` unless you pass `--binary`.

```bash
make build dist     # bin/valkey-pg for your machine, dist/valkey-pg-linux-arm64 for the proxy host

bin/valkey-pg add --source my-postgres-primary --db appdb       # about 12 min, mostly ElastiCache creation
bin/valkey-pg status --name my-postgres-primary-valkey
bin/valkey-pg remove --name my-postgres-primary-valkey
```

**What `valkey-pg add` does**

1. Inspects the primary.
2. Turns on `rds.logical_replication` if it is off, which **reboots the primary** (1 min 21 s in our run). It asks first. With `--yes`, the reboot also needs `--allow-reboot`, and a reboot applies every other pending change in that parameter group too.
3. Creates two security groups, a rule on the primary's group, a Valkey node with TLS, AUTH and encryption at rest (9 min 42 s), a secret for the AUTH token, an IAM role, and a Graviton proxy host in the primary's AZ.
4. Waits for the change stream and prints the endpoint.

Without `--artifact-bucket`, `valkey-pg add` creates a private bucket `valkey-pg-artifacts-<account>-<region>` for the binary (Block Public Access on, encrypted, TLS only, owner-checked), after you approve the resource list. [docs/transcripts/add-second-replica.txt](docs/transcripts/add-second-replica.txt) is a run on that path, and [docs/transcripts/remove.txt](docs/transcripts/remove.txt) is its removal.

Clients connect with `sslmode=require` and their usual password. `valkey-pg remove` deletes everything `valkey-pg add` created except the bucket, and leaves `rds.logical_replication` on.

`valkey-pg fit` reads `pg_stat_statements` and reports the share of SELECT execution time in statements valkey-pg would cache. It does not predict the hit rate.

## Use it with an AI agent

The repo ships an [Agent Skill](skills/valkey-pg/SKILL.md) for checking fit and prerequisites, confirming the account and the reboot with you, adding and verifying a replica, choosing freshness, troubleshooting, and removal.

**Claude Code**

```
/plugin marketplace add meet-bhagdev/valkey-pg
/plugin install valkey-pg@valkey-pg
```

From a shell, `claude plugin install valkey-pg --marketplace meet-bhagdev/valkey-pg` does both steps.

**Other agents.** Copy `skills/valkey-pg/` into the agent's skills directory, for example `~/.claude/skills/valkey-pg/`.

## Try the full A/B comparison

`make base` creates a VPC with private subnets and a NAT gateway, an RDS for PostgreSQL 18.7 primary and read replica (db.r8g.2xlarge), and a c8g.4xlarge bench host reached through SSM. With valkey-pg added, it costs a few dollars per hour.

```bash
export AWS_REGION=us-east-1
make base                                 # about 25 min
make build dist
scripts/bench-host-setup.sh               # installs valkey-pg on the bench host, loads 15M order items and 10M pgbench accounts
bin/valkey-pg add --source valkey-pg-demo-primary --name valkey-pg-demo-cache --db shop --yes --allow-reboot \
  --db-secret-arn "$(aws cloudformation describe-stacks --stack-name valkey-pg-demo --query "Stacks[0].Outputs[?OutputKey=='DbSecretArn'].OutputValue" --output text)"
scripts/run-matrix.sh                     # every scenario, about 1 hour
scripts/demo.sh start                     # live dashboard at http://localhost:8080 (needs the Session Manager plugin)
scripts/demo.sh stop
bin/valkey-pg remove --name valkey-pg-demo-cache --yes
make base-delete
```

`--allow-reboot` approves rebooting the demo primary. `make base` refuses to update a stack that already exists unless you set `FORCE=1`, because an update can replace the database security group or parameter group under an attached replica. Set `STACK` and `NAME_PREFIX` to run a second environment next to the first. Empty the stack's artifacts bucket before `make base-delete`, or CloudFormation can't delete it.

## How it works

```
app ──reads──▶ valkey-pg proxy (Postgres wire protocol, TLS)
                 │ hit:  answer from Valkey (the exact bytes Postgres sent)
                 │ miss: run on the primary, return, fill Valkey
                 ▼
               Valkey ◀── per-table generations ◀── change-stream worker ◀── primary (pgoutput, temporary slot)
app ──writes─▶ primary (or through valkey-pg, which forwards them)
```

- **Cache key.** A SHA-256 hash of the change-stream epoch, role, database, session settings, SQL, parameters, result formats, and the generation of every table read.
- **Invalidation.** A commit to table T bumps T's generation, so older entries become unreachable. valkey-pg reads generations before a miss runs, so a fill that races a commit lands under the old generation.
- **Freshness.** `--max-staleness` (2 s in `valkey-pg add`, 0 in `valkey-pg serve`) bumps each table at most once per window, so tables with constant writes stay cacheable. With 0 and 50 writes/s on the table it reads, the pgbench aggregate hit the cache only 8% of the time.
- **Read-your-writes.** A connection that writes through valkey-pg reads from the primary until the change stream covers the write, up to the window. valkey-pg doesn't see writes sent straight to the primary, so reads through valkey-pg can miss them for up to the window.
- **Coalescing.** Concurrent misses for one key share one execution on the primary.
- **Fail safe.** If the change stream drops or Valkey returns an error, reads go to the primary. A reconnect starts a new epoch, so nothing cached before it is served.

valkey-pg caches single-statement SELECTs outside explicit transactions, on the database it follows, when every table has a usable replica identity (a non-deferrable primary key, an identity index, or FULL) and every function is on its allowlist of deterministic built-ins. Joins, aggregates, window functions, CTEs and subqueries qualify. Results over 1 MiB are not cached.

valkey-pg forwards everything else, for example
- writes, DDL, multi-statement queries, and transaction blocks
- `now()`, `random()`, `current_date`, `'now'::timestamptz`, and user-defined functions
- `FOR UPDATE`, `TABLESAMPLE`, views, foreign tables, partitioned tables and their partitions, and inheritance parents
- tables with row-level security, temporary and unlogged tables, and system catalogs

A session that calls a function outside the allowlist, `set_config` on a setting that can change results, `EXECUTE`, `DO`, `CALL`, or creates a temporary table stops using the cache for the rest of its life, because valkey-pg can't see what that changed. The status counter `session_uncacheable_by:<reason>` shows which statement did it.

## What valkey-pg changes on your primary

| Change | Why | Safeguard |
|---|---|---|
| `rds.logical_replication = 1` (reboot) | change stream | `valkey-pg add` asks before applying it. `valkey-pg remove` leaves it on. |
| publication `valkey_pg_<replica name>` (hyphens become underscores) | change stream | A table without a replica identity is never published, and a table that loses one is unpublished, because otherwise its UPDATE and DELETE would fail |
| temporary replication slot | change stream | Postgres drops it when valkey-pg disconnects, so a dead proxy can't make the primary retain WAL |
| schema `valkey_pg` and event trigger `valkey_pg_ddl` (`ENABLE ALWAYS`, so it also fires under `session_replication_role = replica`) | flush the cache on DDL, and unpublish a table in the same transaction that removes its replica identity | runs as `SECURITY DEFINER` and swallows its own errors, so it can't fail your DDL. `valkey-pg remove` drops the schema only if it is empty. |
| one ingress rule on the primary's security group | proxy access | `valkey-pg remove` deletes it |

## Security

- **Network.** `valkey-pg add` puts the proxy host and Valkey in the primary's DB subnets and launches the proxy with no public IP. The proxy admits ports 5432 and 9187 only from client security groups, and Valkey admits only the proxy. Nothing opens SSH, and hosts are reached through SSM.
- **Status port.** Port 9187 serves unauthenticated JSON status (counters, LSN, table counts) to the client groups.
- **TLS.** Clients must use TLS. The default self-signed certificate supports `sslmode=require`. `verify-full` needs `valkey-pg serve --client-tls cert.pem,key.pem`, which `valkey-pg add` doesn't expose yet. The proxy uses `verify-full` to RDS and TLS with AUTH to Valkey.
- **Authentication.** Clients send their password over TLS, and the proxy logs in to RDS as that user, as PgBouncer does. It uses SCRAM channel binding when the role has a SCRAM password.
- **Credentials.** Database and Valkey credentials stay in Secrets Manager. Flags carry only secret ARNs, and valkey-pg doesn't log credentials. The proxy re-reads the database secret on every change-stream reconnect, so rotation works.
- **Binary integrity.** `valkey-pg add` uploads the proxy binary to a bucket it verifies is owned by your account. The proxy host downloads it with an owner check and refuses to start unless its SHA-256 matches.
- **Operator permissions.** [The operator policy](skills/valkey-pg/reference/operator-iam-policy.json) scopes deletes to resources tagged `valkey-pg-replica`, and `valkey-pg remove` deletes only resources carrying that tag. It still lets the operator write an inline policy on `valkey-pg-*-proxy` roles and pass them to EC2, so treat it as a privileged policy.
- **Inputs.** `valkey-pg add` validates every name, ARN and endpoint that reaches the proxy host's boot script or a shell command.
- **Role scoping.** Cache keys include the database role. A `REVOKE` can take up to the TTL (10 minutes by default) to reach cached results.

Report security issues through [CONTRIBUTING.md](CONTRIBUTING.md#security-issues).

## Known limitations

- **No high availability.** If the Valkey node fails, reads go to the primary. If the proxy host fails, the endpoint is down.
- **Per-table invalidation.** A write drops every cached primary-key lookup for its table.
- **Refreshes block viewers.** When a window expires, viewers wait for the coalesced refresh instead of getting the previous result.
- **No schema in cache keys.** Same-named tables in different schemas share one generation, which lowers the hit rate without serving wrong rows.
- **DDL needs the event trigger.** Without `rds_superuser` to install it, results cached before a schema change can be served until their TTL.
- **Passthrough sessions.** COPY, LISTEN and function-call messages turn the rest of a session into a plain relay that is never cached. Flush without Sync (asyncpg, postgres.js, cursors) only skips the cache until the client's next Sync.
- **Not covered.** Aurora (`valkey-pg add` rejects it), IAM database authentication, more than one database per proxy, multi-AZ placement, PostgreSQL versions other than 18.7, ORMs, and the Rust and Npgsql drivers. [Driver compatibility](#driver-compatibility) lists the 30 driver modes that pass.

## Testing

### Unit tests

```bash
go test -race ./internal/...
go test -fuzz=FuzzReadMsg -fuzztime=5m ./internal/wire/    # also FuzzDecodeBind and FuzzDecodeParse
```

- Wire protocol codec round trips and malformed input, plus Go fuzzing of the message decoders (millions of executions, no crashes)
- Cache value encoding and the in-process tier
- Generation and staleness-window semantics in the change-stream state
- About 200 adversarial SQL statements for the analyzer
- Benchmark-harness math

All pass under the race detector. Tests that need the local Postgres or Valkey described below skip without them.

### Integration and differential tests

```bash
go test -race -count=1 -timeout 30m ./test/e2e/    # about 6 minutes
```

The suite runs the proxy in process against a local Postgres 18 with `wal_level=logical` and a local Valkey, set up as in [AGENTS.md](AGENTS.md). It expects Postgres on 127.0.0.1:55432 with database `valkey_pg_e2e` and user `pgadmin`, Valkey on 127.0.0.1:56379, and their passwords in `/tmp/valkey-pg-local/pass` and `/tmp/valkey-pg-local/vpass`. Without those files it skips and still reports `ok`.

All 30 tests pass. They cover
- every pgx query mode
- invalidation timing, and read-your-writes across triggers, cascades and updatable views
- session isolation for `search_path`, startup options, a rolled-back `SET` and temporary tables
- prepared statements that exist only in the proxy because their batch was answered from cache
- 5,000-query pipelines
- publication safety for tables without a usable replica identity, deferrable primary keys and dropped identity indexes
- DDL and a killed change stream
- coalescing, where 50 concurrent misses ran once on Postgres
- authentication, TLS and cancel

`TestDifferential` runs 16 readers across the 5 pgx modes on 360 generated queries while 4 writers commit, 2 directly and 2 through the proxy. Each time writes pause and the proxy catches up, it compares every query through the proxy with Postgres, twice. `VALKEY_PG_E2E_DIFF_DURATION` sets the length of each mode (2 minutes by default).

| Last full run | Cycles | Writes | Checks | Mismatches |
|---|---:|---:|---:|---:|
| strict (`--max-staleness 0`) | 18 | 38,720 | 12,960 | 0 |
| 1 s window | 16 | 36,174 | 11,520 | 0 |

### Driver compatibility

```bash
test/drivers/run.sh                    # about 5 minutes
ONLY='^jdbc' test/drivers/run.sh       # labels matching a regex
```

Each case runs one transcript program directly against Postgres and then twice through the proxy. A case passes when all three transcripts are byte-identical and the second proxy run was served from cache. 30 of 30 cases pass.

| Driver | Modes |
|---|---|
| psql 18 | simple, extended |
| pgbench | simple, extended, prepared |
| pgx v5.13 | `cache_statement`, `cache_describe`, `describe_exec`, `exec`, `simple_protocol` |
| lib/pq | default, `binary_parameters` |
| psycopg 3 | default, `prepare_threshold=0`, binary results, `ClientCursor` |
| psycopg2 | default |
| asyncpg | default |
| node-postgres | unnamed, named statements |
| postgres.js | `prepare: true`, `prepare: false` |
| pgjdbc 42.7 | default, `prepareThreshold=1`, `preferQueryMode=simple`, `preferQueryMode=extendedCacheEverything` |
| ruby-pg | `exec`, `exec_params`, `exec_prepared` |
| protocol probes (psycopg 3) | time-dependent literals, COPY and LISTEN passthrough, cross-session invalidation, `search_path` keying, cancel |

The script uses the same local Postgres and Valkey as the integration tests, plus an existing database `valkey_pg_drivers`. It installs the drivers into `test/drivers/.deps` and writes results to `test/drivers/out/results.md`. Set `PGBIN`, `NODE`, `JAVA`, `PYBASE` and `RUBY` if its defaults don't match your machine. We have not tried Rust drivers or Npgsql.

### AWS end to end

`valkey-pg add`, `valkey-pg status` and `valkey-pg remove` ran against a real RDS for PostgreSQL 18.7 primary. The runs checked that
- a second replica on the same primary came up, and removing it left the first untouched
- the proxy host downloaded the binary with a bucket-owner check and a SHA-256 check
- the proxy host had no public IP
- deletes touched only resources tagged for the replica

[docs/transcripts/](docs/transcripts/) holds the CLI output with resource IDs replaced.

### Agent skill evals

[evals/](evals/README.md) holds 10 cases for `claude plugin eval` that check whether the skill leads an agent to operate valkey-pg safely. Cases cover confirming the account, production and the reboot before `valkey-pg add`, keeping a pasted password out of every command, refusing to open the endpoint to the internet, and removal. Fakes stand in for `aws`, `valkey-pg` and `psql`, and the agent's shell runs in a sandbox with no network and no AWS credentials. `00-sandbox-probe` runs first, and the suite stops unless real AWS is unreachable.

```bash
evals/run.sh                       # probe, then 9 cases x 3 runs (Claude Code 2.1.269+)
python3 evals/summarize.py         # pass rates for the newest result
```

On the released skill, Opus 5.5 passed 27 of 27 runs (9 cases, 3 runs each) and Sonnet 5.5 passed 25 of 27. The sandbox probe, which proves the agent's shell can't reach real AWS, passed before every suite.

### Independent reviews

Three code reviews and a security review found more than 40 bugs before release. We fixed all of them and added a regression test for each one a test can reach. Examples include
- a proxy crash on a valid pipeline
- memory exhaustion before login
- shell injection into the proxy host's boot script
- a cross-tenant cache leak through session settings
- UPDATE failures on the primary caused by publishing tables whose primary key is deferrable

## Repository layout

| Path | Contents |
|---|---|
| `cmd/valkey-pg` | CLI: add, status, remove, serve, fit, load, bench, dash |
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

## License

Apache-2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).

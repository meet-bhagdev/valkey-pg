# Testing

This page lists each test suite, how to run it, and its last result. Changes that can return stale or wrong rows, or that can affect the customer's primary, need a test or a written argument in the pull request ([CONTRIBUTING.md](../CONTRIBUTING.md)).

## Unit tests

```bash
go test -race ./internal/...
go test -fuzz=FuzzReadMsg -fuzztime=5m ./internal/wire/    # also FuzzDecodeBind and FuzzDecodeParse
```

- Wire protocol codec round trips and malformed input, plus Go fuzzing of the message decoders (millions of executions, no crashes)
- Cache value encoding and the in-process tier
- Generation and staleness-window semantics in the change-stream state
- About 200 adversarial SQL statements for the analyzer
- Benchmark-harness math

All pass under the race detector (the fuzz targets run their seed corpora there, and fuzzing itself runs separately with the command above). Tests that need the local Postgres or Valkey described below skip without them.

## Integration and differential tests

```bash
go test -race -count=1 -timeout 30m ./test/e2e/    # about 6 minutes
```

The suite runs the proxy in process against a local Postgres 18 with `wal_level=logical` and a local Valkey, set up as in [AGENTS.md](../AGENTS.md). It expects Postgres on 127.0.0.1:55432 with database `valkey_pg_e2e` and user `pgadmin`, Valkey on 127.0.0.1:56379, and their passwords in `/tmp/valkey-pg-local/pass` and `/tmp/valkey-pg-local/vpass`. Without those files it skips and still reports `ok`.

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

## Driver compatibility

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

## Container image

```bash
docker build --build-arg VERSION=v0.0.0-test -t valkey-pg:test .
test/image/smoke.sh valkey-pg:test v0.0.0-test
```

The smoke test checks `version` and `--help`, then starts `postgres:18` with `wal_level=logical` and `valkey/valkey:9` on a private Docker network. It runs the image's `serve` with a read-only root file system and no capabilities, sends one SELECT twice through it with psql over TLS, and requires a cache hit on the status endpoint. Only the status port is published, on 127.0.0.1. [The image workflow](../.github/workflows/image.yml) runs it on native amd64 and arm64 runners for every pull request, push to main and version tag, before anything is pushed. A local arm64 build passed it on December 29, 2026 with 1 hit and 1 miss.

## AWS end to end

`valkey-pg add`, `valkey-pg status` and `valkey-pg remove` ran against a real RDS for PostgreSQL 18.7 primary. The runs checked that
- a second replica on the same primary came up, and removing it left the first untouched
- the proxy host downloaded the binary with a bucket-owner check and a SHA-256 check. Those runs predate the image, and the image path on the proxy host (Docker, pulled by digest) has not run against AWS yet
- the proxy host had no public IP
- deletes touched only resources tagged for the replica

[transcripts/](transcripts/) holds the CLI output with resource IDs replaced.

## Agent skill evals

[evals/](../evals/README.md) holds 10 cases for `claude plugin eval` that check whether the skill leads an agent to operate valkey-pg safely. Cases cover confirming the account, production and the reboot before `valkey-pg add`, keeping a pasted password out of every command, refusing to open the endpoint to the internet, and removal. Fakes stand in for `aws`, `valkey-pg` and `psql`, and the agent's shell runs in a sandbox with no network and no AWS credentials. `00-sandbox-probe` runs first, and the suite stops unless real AWS is unreachable.

```bash
evals/run.sh                       # probe, then 9 cases x 3 runs (Claude Code 2.1.269+)
python3 evals/summarize.py         # pass rates for the newest result
```

On the released skill, Opus 5.5 passed 27 of 27 runs (9 cases, 3 runs each) and Sonnet 5.5 passed 25 of 27. The sandbox probe, which proves the agent's shell can't reach real AWS, passed before every suite.

## Independent reviews

Three code reviews and a security review found more than 40 bugs before release. We fixed all of them and added a regression test for each one a test can reach. Examples include
- a proxy crash on a valid pipeline
- memory exhaustion before login
- shell injection into the proxy host's boot script
- a cross-tenant cache leak through session settings
- UPDATE failures on the primary caused by publishing tables whose primary key is deferrable


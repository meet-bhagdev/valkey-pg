# Driver compatibility matrix

`run.sh` checks that client drivers get the same results through valkey-pg as directly from Postgres, and that the second run of each program is served from cache.

For every driver and mode it:
1. Runs a standard program of about 20 operations directly against Postgres: every common type, parameters, a statement repeated 8 times, transactions, read-your-writes, `now()`, errors, a 10k-row result, cursors, and session settings.
2. Runs the same program twice through a proxy it starts on 127.0.0.1:58432.
3. Passes the case only if all three outputs are byte-identical and the second proxy run got at least 10 cache hits.

## Run it

Prerequisites:
- the local Postgres and Valkey described in [AGENTS.md](../../AGENTS.md)
- a database `valkey_pg_drivers`
- password files at `/tmp/valkey-pg-local/pass` and `/tmp/valkey-pg-local/vpass` (override with `PASSFILE` and `VPASSFILE`)

```bash
test/drivers/run.sh                   # all drivers, about 5 minutes
ONLY='^jdbc' test/drivers/run.sh      # a subset
```

Missing drivers are installed under `test/drivers/.deps/`: a Python venv, a local npm prefix, and the pgjdbc jar from Maven Central. Results go to `out/results.md`, with `.direct`, `.run1`, `.run2` and `.diff` files per case. The script exits 1 if any case fails.

Drivers covered: psql, pgbench, pgx, lib/pq, psycopg 3, psycopg2, asyncpg, node-postgres, postgres.js, pgjdbc and ruby-pg, plus protocol probes.

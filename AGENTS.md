# Agent instructions for this repository

This file is for coding agents working on the valkey-pg source. To *operate* valkey-pg (add a Valkey replica to someone's RDS database, check it, remove it), follow [skills/valkey-pg/SKILL.md](skills/valkey-pg/SKILL.md) instead. Its ground rules apply whenever you touch AWS resources.

## What valkey-pg is

valkey-pg is a Postgres wire-protocol proxy that answers repeated SELECTs from Valkey and forwards everything else to an RDS for PostgreSQL primary. Every table has a generation counter, and every cache key embeds the generations of the tables it reads. The change-stream worker follows the primary's logical replication stream and bumps a table's generation when a commit touches it, at most once per `--max-staleness` window.

## Layout

| Path | Contents |
|---|---|
| `cmd/valkey-pg` | CLI: `add`, `status`, `remove` (AWS provisioning), `serve` (proxy), `fit`, `load`, `bench`, `dash`, `dbclean`, `version`; `dash.html` is embedded |
| `internal/proxy` | sessions, startup/auth, simple and extended protocol, hit/miss/fill, coalescing, read-your-writes |
| `internal/cdc` | pgoutput consumer, generations and staleness windows, table catalog, publication management |
| `internal/analyze` | libpg_query-based classification: cacheable or not, tables read, write/SET side effects |
| `internal/cache` | Valkey client, value encoding, optional in-process tier |
| `internal/bench` | workloads, loaders, staleness probe, correctness checks |
| `internal/wire` | minimal v3 protocol framing |
| `internal/metrics` | counters and latency histograms |
| `infra/base.yaml`, `infra/site.yaml` | demo environment, live feed bucket (CloudFormation) |
| `scripts/` | demo-environment helpers over SSM; all source `scripts/lib.sh`. `live-demo.sh` runs the always-on demo service |
| `Dockerfile`, `test/image/` | the published image (CLI and proxy) and its smoke test |
| `site/` | public demo site on Amplify Gen 3. Its only input is the feed in `site/FEED.md`, which must never carry hostnames, IDs or error text |

## Build and test

Users run the image `ghcr.io/meet-bhagdev/valkey-pg` and build nothing. Building from source needs Go 1.27.5 or later, as set in `go.mod`, a C compiler for cgo, and zig for `make dist`.

```bash
make build      # bin/valkey-pg for this machine (cgo: libpg_query compiles on first build, ~1 min)
make dist       # dist/valkey-pg-linux-arm64 for `add --binary` and the bench host (needs zig)
make test       # go vet + go test
make image      # the image for this machine's platform, tagged valkey-pg:dev
```

A source build reports version `dev`, so `bin/valkey-pg add` uploads `dist/valkey-pg-linux-arm64` instead of pinning an image. Pass `--image ghcr.io/meet-bhagdev/valkey-pg:<version>` to test the image path from a source build. `test/image/smoke.sh <image> [<version>]` runs the CI smoke test against any local image.

Images are published only from a `v*` tag. [image.yml](.github/workflows/image.yml) builds linux/amd64 and linux/arm64 natively, smoke-tests both, pushes them by digest, joins them in one index tagged with the version (and `latest` when the tag has no hyphen), and signs the index with cosign keyless. Pull requests and pushes to main build and test without pushing. GHCR makes a new package private, so after the first tag set `valkey-pg` to public once in the package settings. Until then the anonymous digest lookup in `add` and the pull on the proxy host get HTTP 403.

End-to-end tests run against a local Postgres and Valkey bound to 127.0.0.1. These commands set them up on macOS with Homebrew.

```bash
brew install postgresql@18 valkey
export VALKEY_PG_DB_PASSWORD=... VALKEY_PG_VALKEY_PASSWORD=...
initdb -D /tmp/valkey-pg/pg -U pgadmin --pwfile=<file holding $VALKEY_PG_DB_PASSWORD> --auth-host=scram-sha-256
# postgresql.conf: listen_addresses='127.0.0.1', port=55432, wal_level=logical, shared_preload_libraries='pg_stat_statements'
pg_ctl -D /tmp/valkey-pg/pg -l /tmp/valkey-pg/pg.log start
PGPASSWORD="$VALKEY_PG_DB_PASSWORD" createdb -h 127.0.0.1 -p 55432 -U pgadmin shop
valkey-server --bind 127.0.0.1 --port 56379 --requirepass "$VALKEY_PG_VALKEY_PASSWORD" --daemonize yes
bin/valkey-pg serve --listen 127.0.0.1:56432 --upstream 127.0.0.1:55432 --upstream-tls disable \
  --db shop --db-user pgadmin --valkey 127.0.0.1:56379 &
bin/valkey-pg load  --upstream 127.0.0.1:55432 --upstream-tls disable --db shop --db-user pgadmin --schema shop --shop-scale 0.02
bin/valkey-pg bench --upstream 127.0.0.1:55432 --upstream-tls disable --db shop --db-user pgadmin \
  --replica 127.0.0.1:55432 --valkey-replica 127.0.0.1:56432 --workload dashboard --shop-scale 0.02 --duration 10s
```

The test suites read the local passwords from `/tmp/valkey-pg-local/pass` (Postgres) and `/tmp/valkey-pg-local/vpass` (Valkey). They also expect databases `valkey_pg_e2e`, `valkey_pg_drivers` and `valkey_pg_unit` (`createdb` each), and need `max_replication_slots` of at least 40 because several suites run proxies in parallel. Without the password files, `go test ./test/e2e/` skips itself and still prints `ok`. Run it with `-v` to see the skip.

```bash
go test -race ./internal/...            # unit tests and fuzz seeds
go test -race -timeout 30m ./test/e2e/  # integration + differential, about 6 minutes
test/drivers/run.sh                     # driver compatibility matrix, about 5 minutes
```

`valkey-pg serve` defaults to `--max-staleness 0`. Add `--max-staleness 2s` to test the `valkey-pg add` default. The bench output includes "correct when settled" (exact comparison with the primary after writes stop), which must read N/N. Also run pgbench through the proxy in `-M simple`, `-M extended` and `-M prepared`.

## Invariants: don't break these

1. **Read generations before the query runs on the primary** (`session.key` before forwarding). A fill that races a commit must land under the old generation.
2. **Never publish a table without a replica identity**, and unpublish one that loses it. Publishing one makes UPDATE/DELETE fail on the customer's primary.
3. **The replication slot stays temporary**, and a reconnect gets a new epoch. A dead proxy must never make the primary retain WAL, and nothing cached before a reconnect may be served after it.
4. **When unsure, forward.** If the analyzer doesn't understand a statement, it isn't cached, and its writes count as writes to every table (`WritesAll`).
5. **Read-your-writes covers indirect writes.** Any write hides the whole cache from that session until every table's cached results cover the write's WAL position (`SettledAll`). With a window, that includes the pending generation bump.
6. **Only results produced under an identical cache key may be shared** between sessions (coalescing). The key includes role, database, session settings and generations.
7. **Secure defaults.**
   - Listeners default to 127.0.0.1.
   - Client TLS is required.
   - The proxy verifies the upstream with verify-full.
   - `valkey-pg add` gives Valkey TLS and AUTH. `valkey-pg serve` defaults to plaintext Valkey at `127.0.0.1:6379` for local tests.
   - No credentials go in files or flags. Use secret ARNs, or the environment variables named by `--db-password-env` and `--valkey-password-env`.
   - Security groups name source groups, never `0.0.0.0/0`.
8. **The DDL event trigger must never fail customer DDL** (`SECURITY DEFINER`, swallow errors).

## Style

- Run `gofmt`. Keep comments short and focused on why.
- Keep the user-facing CLI output plain, with one line per step, `✓` and a short detail.
- Docs use plain sentences, no em or en dashes, no colons or semicolons in prose, and numbers over adjectives.

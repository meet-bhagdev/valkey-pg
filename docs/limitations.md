# Where valkey-pg fits, and its limitations

## Where it fits

| Good fit | Poor fit |
|---|---|
| Many users repeating the same expensive reads, such as dashboards, reports, leaderboards and catalog pages | Mostly cheap primary-key lookups. An RDS read replica served 1.8 to 3.9 times more of these in [our tests](results.md#cheap-lookups-a-served-18-to-39-times-bs-readss). |
| Readers can accept results up to a few seconds old (default 2 s). A connection that writes through valkey-pg reads its own writes. | Every read must reflect every commit on tables that take constant writes |
| The RDS read replica lags, or cancels queries with "conflict with recovery" | Reads mostly inside explicit transactions, or using `now()`, `random()` or user-defined functions |
| Tables have primary keys | Tables without primary keys, with row-level security, or partitions queried directly |

Drivers with autocommit off wrap every statement in a transaction, so their reads are never cached. That includes psycopg2 and psycopg by default, SQLAlchemy sessions, and JDBC after `setAutoCommit(false)` ([troubleshooting.md](../skills/valkey-pg/reference/troubleshooting.md#bypass-reasons-in-valkey-pg-status)).

valkey-pg also moves read load onto the primary. In the benchmark, primary CPU rose from 1% to as much as 51% and write p99 rose from 3.8 ms to 72 ms ([results.md](results.md#what-b-costs-the-primary)). Size the primary for the refresh load before relying on it.

To measure the fit, run `valkey-pg fit` against the primary and each read replica ([getting-started.md](getting-started.md#measure-fit)).

## Known limitations

- There is no high availability. If the Valkey node fails, reads go to the primary. If the proxy host fails, the endpoint is down.
- Invalidation is per table, so a write drops every cached primary-key lookup for its table.
- Refreshes block viewers. When a window expires, viewers wait for the coalesced refresh instead of getting the previous result.
- Cache keys carry no schema, so same-named tables in different schemas share one generation, which lowers the hit rate without serving wrong rows.
- The event trigger flushes the cache on DDL. Without superuser (`rds_superuser` on RDS and Aurora) to install it, valkey-pg checks the catalog every second instead, so a schema change can take up to 1 s to clear the cache, and `valkey-pg install-ddl-trigger` run once as a superuser restores the trigger.
- COPY, LISTEN and function-call messages turn the rest of a session into a plain relay that is never cached. Flush without Sync (asyncpg, postgres.js, cursors) only skips the cache until the client's next Sync.
- valkey-pg does not cover IAM database authentication, Aurora Serverless v2 or global databases, more than one database per proxy, multi-AZ placement of the proxy, PostgreSQL versions other than 18 (14 to 17 are expected to work but not yet tested), ORMs, or the Rust and Npgsql drivers. [Driver compatibility](testing.md#driver-compatibility) lists the 30 driver modes that pass.

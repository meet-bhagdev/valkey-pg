# valkey-pg on self-managed PostgreSQL (Amazon EC2)

valkey-pg works with a PostgreSQL server you run yourself. We tested PostgreSQL 14.25 and 18.7 on Amazon EC2 on 2026-12-29, with a superuser and with a least-privileged role, through `valkey-pg serve` and through `valkey-pg add --upstream`. valkey-pg accepts 14 and later, and nothing in it needed a version newer than 14.

## Tested setup

| Part | Setup |
|---|---|
| Database host | c8g.xlarge, Amazon Linux 2023 arm64, private subnet, no public IP, IMDSv2, encrypted gp3 |
| PostgreSQL | official `postgres:18` (18.7) and `postgres:14` (14.25) images from `public.ecr.aws/docker/library`, host networking, ports 5432 and 5433 |
| Proxy and test host | c8g.xlarge in the same subnet, Valkey 9.0 on 127.0.0.1 with AUTH, `valkey-pg serve` on 127.0.0.1 |
| `valkey-pg add` | ElastiCache for Valkey cache.r8g.xlarge and a c8g.2xlarge proxy host in the same subnet |
| Network | the database security group admits 5432 and 5433 only from the proxy and test host security groups |

Packages work the same way. Only the settings below matter.

## Prerequisites

Set these in `postgresql.conf` (or with `-c` flags) and restart PostgreSQL once. `wal_level` needs a restart, and valkey-pg never changes settings or restarts your server.

```ini
wal_level = logical
max_replication_slots = 10        # 1 per valkey-pg proxy plus your own; the test suite needs 40
max_wal_senders = 10              # same
listen_addresses = '10.0.1.25'    # the private address, never '*' on a public interface
ssl = on
ssl_cert_file = 'server.crt'      # a certificate whose SAN is the name the proxy connects to
ssl_key_file = 'server.key'
shared_preload_libraries = 'pg_stat_statements'   # optional, for valkey-pg fit
```

Allow the proxy in `pg_hba.conf` with TLS and SCRAM only. Logical replication connections match the database name, so no `replication` line is needed.

```
# TYPE   DATABASE  USER  ADDRESS          METHOD
hostssl  all       all   10.0.1.0/24      scram-sha-256
```

Reload with `SELECT pg_reload_conf()`. Keep your security group limited to the proxy's group.

Check the server from the proxy host.

```sql
SHOW wal_level;                 -- logical
SHOW max_replication_slots;     -- at least the number of proxies plus 2
SELECT rolreplication FROM pg_roles WHERE rolname = current_user;   -- true
```

## Role and grants

Pick one of two setups.

**Superuser.** The proxy runs as `postgres` (or any superuser). Everything works, including the DDL event trigger.

**Least privilege (recommended).** The proxy runs as a role with REPLICATION, CREATE on the database, and ownership of the tables to cache. A superuser installs the DDL event trigger once.

```sql
CREATE ROLE valkey_pg LOGIN REPLICATION PASSWORD '...';   -- or set it with \password
GRANT CREATE ON DATABASE appdb TO valkey_pg;              -- CREATE PUBLICATION and the valkey_pg schema
GRANT app_owner TO valkey_pg;                             -- owning (or inheriting the owner of) a table lets it join the publication
```

```bash
# once per database, as a superuser
valkey-pg install-ddl-trigger --upstream db.internal:5432 --upstream-ca ca.pem --db appdb --db-secret-arn <superuser secret>
```

Tables the role doesn't own, directly or through membership, are not cached, and the log says `cannot add table to publication`. Membership in the owner role also gives the proxy role the owner's write and DDL rights, so a dedicated owner role per schema keeps that small.

What each capability needs, measured on 14.25 and 18.7.

| Capability | Who can | Used for |
|---|---|---|
| `CREATE PUBLICATION`, `ALTER PUBLICATION ... ADD TABLE` | CREATE on the database, and ownership of each table | change stream |
| temporary logical slot with `pgoutput` | REPLICATION | change stream |
| `pg_current_wal_insert_lsn()`, `pg_current_wal_flush_lsn()` | any role | read-your-writes |
| `pg_logical_emit_message()` | any role | DDL message from the trigger |
| `CREATE EVENT TRIGGER` | superuser only | DDL event trigger |
| `CREATE EXTENSION pg_stat_statements` | superuser only | `valkey-pg fit` |

## TLS

The proxy verifies the server with verify-full. With your own CA, pass its PEM file.

```bash
valkey-pg serve --upstream db.internal:5432 --upstream-ca /etc/valkey-pg/ca.pem ...
```

Connect by the name in the certificate's SAN. A connection by IP fails verification unless the certificate also lists the IP. Without `--upstream-ca` the proxy uses the host's system roots, which only verify a certificate from a public CA. We tested a private P-256 CA with a server certificate for the instance's private DNS name. verify-full passed, and it failed as expected by IP and against the system roots.

## Run the proxy

```bash
export VALKEY_PG_VALKEY_PASSWORD=...   # from a file with mode 600, or use --valkey-secret-arn
valkey-pg serve \
  --listen 127.0.0.1:6432 --status-listen 127.0.0.1:9187 \
  --upstream db.internal:5432 --upstream-tls verify-full --upstream-ca /etc/valkey-pg/ca.pem \
  --db appdb --db-secret-arn arn:aws:secretsmanager:...:secret:valkey-pg-db \
  --valkey 127.0.0.1:6379 --max-staleness 2s --publication valkey_pg_app
```

`--db-secret-arn` reads `{username, password}` from Secrets Manager and re-reads it on every reconnect. `--db-user` with `--db-password-env` works too. The status endpoint shows `"ddl_trigger": true` when the trigger is active.

Or let `valkey-pg add` build the proxy host and Valkey node.

```bash
valkey-pg add --upstream db.internal:5432 --name app-valkey --subnet-id subnet-... --db appdb \
  --db-secret-arn <secret> --source-sg <database sg> --client-sg <app sg> --upstream-ca ca.pem --region us-east-1
```

## What works and what is degraded

| Area | Superuser | Least-privileged role, trigger installed by a superuser | Least-privileged role, no trigger |
|---|---|---|---|
| Caching, invalidation, read-your-writes | yes | yes | yes |
| DDL flushes the cache | in the DDL's transaction | in the DDL's transaction | within 1 s, by polling the catalog |
| A table that loses its primary key leaves the publication | in the DDL's transaction | in the DDL's transaction | within 1 s, and its UPDATE and DELETE fail until then |
| `valkey-pg remove` drops the trigger | yes | no, it belongs to the superuser (`valkey-pg install-ddl-trigger --remove`) | nothing to drop |
| `valkey-pg fit` | yes | needs `pg_stat_statements` created by a superuser | same |

Without the trigger valkey-pg logs `DDL event trigger missing: degraded mode`, reports `"ddl_trigger": false` and a `degraded` entry in `/status`, and re-reads the catalog every second with a hash of each table's columns, types and privileges. Any change flushes the cache, as the trigger would. Before this fix a role without superuser served the old shape until the TTL (10 minutes) and kept a table that lost its primary key published for up to 10 s.

## Measured results

All runs used TLS verify-full with the private CA, `--max-staleness 2s` for the proxy, and the official images above. "LP" is the least-privileged role `vpg_proxy` (REPLICATION, CREATE on the database, owner of its tables). "SU" is `postgres`.

**Integration suite** (`go test ./test/e2e`, 35 tests, the differential test at 2 minutes per mode)

| Run | Passed | Skipped | Failed | Differential checks, mismatches |
|---|---:|---:|---:|---|
| 18.7 SU | 33 | 2 | 0 | 13,680 strict and 11,520 with a 1 s window, 0 mismatches |
| 14.25 SU | 33 | 2 | 0 | 13,680 and 11,520, 0 mismatches |
| 18.7 LP | 29 | 6 | 0 | 13,680 and 11,520, 0 mismatches |
| 14.25 LP | 29 | 6 | 0 | 13,680 and 11,520, 0 mismatches |
| 18.7 LP before the fix (31 tests) | 24 | 0 | 7 | 0 mismatches |

Every run skips the 2 standby tests, which need `VALKEY_PG_E2E_STANDBY_HOST`. The LP runs also skip `TestRegression_DDLUnderReplicaRoleNotSeen` (a non-superuser may not SET `session_replication_role`), `TestRegression_TeardownKeepsSharedTrigger` and `TestRegression_ConcurrentTriggerInstall` (no trigger), and `TestSessionIsolationResetAllKeepsRole` (the role is not a member of `pg_read_all_data` and `pg_monitor`), plus the subtest that checks the trigger unpublishes a table in the DDL's own transaction. `TestNoDDLTriggerDegradesSafely` ran in all 4. Without the trigger, ADD COLUMN and RENAME TABLE reached clients through the proxy after 971 to 1,012 ms, and UPDATE worked again 1.0 s after the primary key was dropped. Before the fix the LP run failed `TestDDLChangesShape` and `TestDDLChangesShapeCachedStatements` (old shape served), `TestPublicationSafety` (UPDATE failed for 10 s), and 4 tests that needed privileges the role doesn't have.

**Proxy as deployed** (`valkey-pg load --shop-scale 0.2`, `valkey-pg bench --sides b`, 64 clients, 50 writes/s, 2 minutes)

| Setup | Workload | Reads/s | p50 ms | p99 ms | Staleness p99 | Correct when settled | Hit rate |
|---|---|---:|---:|---:|---:|---|---:|
| 18.7 LP, trigger from a superuser, `serve` with local Valkey | dashboard | 59,059 | 0.65 | 2.02 | 2,086 ms | 210/210 | 82.6% |
| same | shop | 4,495 | 0.11 | 29.0 | 2,086 ms | 210/210 | 71.5% |
| 14.25 SU, `serve` with local Valkey | dashboard | 55,731 | 0.65 | 2.02 | 2,086 ms | 210/210 | 82.4% |
| same | shop | 2,524 | 0.10 | 139 | 2,086 ms | 210/210 | 69.0% |
| 18.7 SU, `valkey-pg add --upstream` (ElastiCache) | dashboard | 51,999 | 0.79 | 1.42 | 2,086 ms | 210/210 | 82.2% |
| same | shop | 3,404 | 0.62 | 63.6 | 2,086 ms | 210/210 | 69.9% |

Every settled check was also confirmed as a cache hit, and no run had a read error.

**pgbench through the proxy** (scale 10, 16 clients, 30 s each, 0 failed transactions in every run)

| Server | Mode | TPC-B tps | Select-only tps |
|---|---|---:|---:|
| 18.7 LP | simple | 3,077 | 31,886 |
| 18.7 LP | extended | 3,053 | 53,500 |
| 18.7 LP | prepared | 3,256 | 57,936 |
| 14.25 SU | simple | 3,106 | 31,969 |
| 14.25 SU | extended | 3,175 | 54,466 |
| 14.25 SU | prepared | 3,315 | 59,162 |

**PostgreSQL restart under load.** We ran `docker restart pg18` (a fast shutdown) during a dashboard bench through the `serve` proxy and the `add` proxy at once. PostgreSQL was down for 1.8 s. Both change streams saw the disconnect at once, served 365 and 382 reads from the primary instead of the cache while down, and reconnected 1.4 s and 1.6 s later with a new temporary slot and a new epoch, so nothing cached before the restart was served again. Clients saw 64 failed reads and 2 failed writes on each side, all `the database system is shutting down`. Both runs ended with 210/210 settled checks, all of them cache hits. Afterwards `pg_replication_slots` held only the 2 new temporary slots.

**`valkey-pg add --upstream`.** `add` took 6 min 23 s (5 min 32 s of it ElastiCache) and never touched the server's settings. `remove` took 4 min 53 s and deleted the publication, trigger, schema and security-group rule. With a role without REPLICATION, `add` stopped at step 8 with `give the role the REPLICATION attribute (ALTER ROLE <role> REPLICATION ...)`, and `remove` cleaned it up in 4 min 48 s.

## Troubleshooting

| Symptom | Fix |
|---|---|
| `permission denied to start WAL sender` | `ALTER ROLE <role> REPLICATION` |
| `create publication ... permission denied` | `GRANT CREATE ON DATABASE <db> TO <role>` |
| `cannot add table to publication; it will not be cached` | make the role own the table, or `GRANT <owner> TO <role>` |
| `DDL event trigger missing: degraded mode` | run `valkey-pg install-ddl-trigger` once as a superuser |
| `certificate is valid for ..., not ...` | connect by the name in the certificate's SAN, or reissue it |
| `x509: certificate signed by unknown authority` | pass `--upstream-ca` with your CA's PEM |
| `no pg_hba.conf entry ... no encryption` | the proxy always uses TLS, so the rule must be `hostssl` and cover the proxy's address |

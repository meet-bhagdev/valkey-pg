# valkey-pg on Amazon Aurora PostgreSQL

valkey-pg runs against Aurora PostgreSQL with no Aurora-specific code path. It follows the cluster (writer) endpoint, survives writer failovers, and refuses to cache anything it reads from a reader. We tested it on 2026-12-29 in us-east-1 with Aurora PostgreSQL 18.7, one db.r8g.large writer and one db.r8g.large reader.

| Area | Result on Aurora PostgreSQL 18.7 |
|---|---|
| Change stream (pgoutput, temporary slot) | works on the writer |
| Read-your-writes (`pg_current_wal_insert_lsn()`) | works, same LSN space as the stream |
| DDL event trigger | installs as the master user (`rds_superuser`) |
| TLS verify-full | works against the cluster endpoint with the RDS global CA bundle |
| `valkey-pg add --source <cluster>` | works, 5 min 43 s, no reboot when logical replication is already on |
| Writer failover | reads bypass the cache for 3.9 to 5.4 s, then a new slot and a new epoch, settled checks 210/210 |
| Integration suite | 34 of 34 pass, including 2 tests that run against the reader |

## Prerequisites

### Logical replication

Aurora sets logical replication in the DB cluster parameter group, not in the instance parameter group. `rds.logical_replication` is a static parameter, and setting it to 1 sets `wal_level = logical`.

- **New cluster.** Create a DB cluster parameter group with `rds.logical_replication = 1` before you create the instances. They boot with it, and no reboot is needed.
- **Existing cluster.** Set the parameter, then reboot the writer. Until then `DBClusterMembers[].DBClusterParameterGroupStatus` reads `pending-reboot`.

```bash
aws rds create-db-cluster-parameter-group --db-cluster-parameter-group-name my-cpg \
  --db-parameter-group-family aurora-postgresql18 --description "logical replication for valkey-pg"
aws rds modify-db-cluster-parameter-group --db-cluster-parameter-group-name my-cpg --parameters \
  "ParameterName=rds.logical_replication,ParameterValue=1,ApplyMethod=pending-reboot"
aws rds modify-db-cluster --db-cluster-identifier my-cluster --db-cluster-parameter-group-name my-cpg
aws rds reboot-db-instance --db-instance-identifier <writer instance>     # existing clusters only
```

`valkey-pg add --source <cluster>` does the same for you. It sets the parameter in the cluster's custom group and reboots the writer after you approve, or with `--yes --allow-reboot`. It never modifies a `default.*` group.

Each valkey-pg proxy holds 1 replication slot and 1 WAL sender while connected. The `aurora-postgresql18` defaults are 20 slots (`max_replication_slots`) and 10 senders (`max_wal_senders`). Our test group used 60 and 70 because the integration suite runs many proxies at once.

### Role and grants

The cluster's master user works as is. It is not a superuser and has no REPLICATION attribute, but it is a member of `rds_superuser`, which includes `rds_replication`.

| Capability | Master user | Dedicated role with `rds_replication` and CREATE |
|---|---|---|
| CREATE PUBLICATION | yes | yes |
| Temporary pgoutput slot | yes | yes |
| Tables it can publish | every table | only tables it owns |
| DDL event trigger | installs (Aurora shows `rdsadmin` as its owner) | not installed, so schema changes rely on the TTL |
| `SET session_replication_role` | yes | not needed |

A dedicated role needs these grants. Tables it doesn't own are not cached, and status shows `ddl_trigger_missing`.

```sql
CREATE ROLE valkey_pg LOGIN PASSWORD '...';   -- store the password in Secrets Manager, not in a script
GRANT rds_replication TO valkey_pg;
GRANT CREATE ON DATABASE shop TO valkey_pg;
ALTER TABLE orders OWNER TO valkey_pg;         -- for each table to cache
```

A publication can only be dropped by its owner, and `rds_superuser` gets "must be owner of publication". `valkey-pg remove` cleans up from the proxy host with the proxy's own secret, so the owner drops it.

### Credentials

The RDS-managed master secret (`rds!cluster-<id>`) works with `--db-secret-arn` in `serve`, `load` and `bench`, and `valkey-pg add` finds it on its own. The proxy re-reads it on every change-stream reconnect, so its 7-day rotation is picked up.

### TLS

The writer's certificate names the instance endpoint, the cluster endpoint and the cluster reader endpoint. It chains to `Amazon RDS us-east-1 Subordinate CA RSA2048 G1.A.6` and `Amazon RDS us-east-1 Root CA RSA2048 G1`, which are in the [RDS global bundle](https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem) and not in the system roots. Pass the bundle with `--upstream-ca`. The connection negotiated TLS 1.3.

### Network

The proxy host needs TCP 5432 to the cluster's security group. Name the proxy's security group in that rule, never a CIDR. `valkey-pg add` adds the rule and `valkey-pg remove` deletes it.

## Run it

### With valkey-pg add

```bash
bin/valkey-pg add --source my-cluster --db shop --client-sg <app security group>
bin/valkey-pg status --name my-cluster-valkey
bin/valkey-pg remove --name my-cluster-valkey
```

`--source` takes the cluster identifier (or one of its instances). The proxy follows the cluster endpoint and is placed in the writer's AZ. Aurora Serverless v1 and the secondary cluster of a global database are rejected, because they have no writer that can feed logical replication.

| Step | Measured |
|---|---|
| `add` total | 5 min 43 s (ElastiCache 5 min 10 s, logical replication already on) |
| `status` | 1.9 s, ready, 8 of 9 tables cacheable |
| `remove` total | 6 min 5 s (Valkey deletion 4 min 34 s) |

After `remove`, nothing tagged `valkey-pg-replica=<name>` was left except the terminated instance record, the S3 prefix was empty, the cluster security group had its original rule only, and the publication was gone. The event trigger and schema `valkey_pg` stayed because another valkey-pg publication still used them, which is the shared-trigger rule.

### With valkey-pg serve

```bash
curl -fsSLo /opt/valkey-pg/rds-ca.pem https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem
export VALKEY_PG_VALKEY_PASSWORD="$(cat /root/vp/vpass)"      # a mode 600 file, never a flag
valkey-pg serve --listen 127.0.0.1:6432 --status-listen 127.0.0.1:9187 \
  --upstream my-cluster.cluster-XXXX.us-east-1.rds.amazonaws.com:5432 \
  --upstream-tls verify-full --upstream-ca /opt/valkey-pg/rds-ca.pem \
  --db shop --db-secret-arn 'arn:aws:secretsmanager:us-east-1:<account>:secret:rds!cluster-<id>' --region us-east-1 \
  --valkey 127.0.0.1:6379 --max-staleness 2s --publication valkey_pg_my_cluster
```

Quote the ARN, because `!` is special in interactive shells.

### Use the cluster endpoint

Point `--upstream` at the cluster (writer) endpoint, `<cluster>.cluster-<id>.<region>.rds.amazonaws.com`. An instance endpoint stops being the writer after a failover. The reader endpoint can't serve the change stream, because Aurora readers refuse replication connections and slots.

During a failover the cluster endpoint can resolve to the old writer, now a reader, for a few seconds. valkey-pg guards both paths.

- **Change stream.** It checks `pg_is_in_recovery()` first and retries on a reader (counter `cdc_upstream_read_only`).
- **Client sessions.** Aurora readers report `in_hot_standby = on` at login. A session that lands on one forwards every read and never fills the cache (counter `session_uncacheable_by:upstream_standby`), because a reader's data can trail the change stream.

## Results

### Prerequisite probe

| Check | Writer | Reader |
|---|---|---|
| Server version | PostgreSQL 18.7, `aurora_version()` 18.7.0 | same |
| `wal_level` | logical (`rds.logical_replication = 1`) | logical |
| Replication connection | yes | rejected by pg_hba |
| Temporary pgoutput slot | yes (replication protocol and SQL) | "replication slots cannot be used on RO (Read Only) node" |
| `pg_current_wal_insert_lsn()` | yes, equals the commit end LSN in the stream | "recovery is in progress" |
| `pg_logical_emit_message()` | yes, decoded in the stream at the right LSN | "cannot assign TransactionIds during recovery" |
| CREATE PUBLICATION | yes | read-only transaction |
| CREATE EVENT TRIGGER | yes, as `rds_superuser` | read-only transaction |
| Replica identity | `d` with a primary key. UPDATE on a published table without one fails as on PostgreSQL | |
| `in_hot_standby` reported | off | on |

`pg_logical_emit_message()` returns a number that is not in the stream's LSN space (0/615C974 while `pg_current_wal_insert_lsn()` read 0/4022A08). The message itself arrives at the expected LSN. valkey-pg never uses the return value. `pg_last_wal_replay_lsn()` is not supported on Aurora, and valkey-pg doesn't use it either.

### Integration suite

The suite ran on a c8g.2xlarge harness host against the writer, with TLS verify-full and the RDS global bundle, and `VALKEY_PG_E2E_STANDBY_HOST` set to the reader endpoint. It needs a database it can own (`CREATE DATABASE valkey_pg_e2e`) and `max_replication_slots` of at least 40, because several tests run proxies at once.

```bash
CGO_ENABLED=1 GOOS=linux GOARCH=arm64 CC="zig cc -target aarch64-linux-gnu.2.34" go test -c -o dist/e2e.test ./test/e2e
unset PGSSLMODE PGSSLROOTCERT   # libpq variables would make the suite verify the in-process proxy's self-signed certificate
VALKEY_PG_E2E_HOST=my-cluster.cluster-XXXX.us-east-1.rds.amazonaws.com VALKEY_PG_E2E_PORT=5432 \
VALKEY_PG_E2E_DB=valkey_pg_e2e VALKEY_PG_E2E_USER=<master user> \
VALKEY_PG_E2E_PASS_FILE=/root/vp/pass VALKEY_PG_E2E_VPASS_FILE=/root/vp/vpass VALKEY_PG_E2E_VALKEY=127.0.0.1:6379 \
VALKEY_PG_E2E_TLS=verify-full VALKEY_PG_E2E_CA=/opt/valkey-pg/rds-ca.pem \
VALKEY_PG_E2E_STANDBY_HOST=my-cluster.cluster-ro-XXXX.us-east-1.rds.amazonaws.com \
  ./e2e.test -test.v -test.timeout 45m
```

The first run failed TestCoalescing once, and 4 reruns of that test on the same build passed, because the race it hit depends on timing.

| Run | Pass | Skip | Fail |
|---|---:|---:|---:|
| Before the fixes below (commit 04284ce) | 30 | 0 | 1 (TestCoalescing/cache_statement ran 50 identical misses 14 times) |
| Final | 34 | 0 | 0 |

| Differential mode | Cycles | Writes | Checks | Mismatches |
|---|---:|---:|---:|---:|
| strict (`--max-staleness 0`) | 19 | 43,264 | 13,680 | 0 |
| window 1 s | 16 | 42,251 | 11,520 | 0 |

### Benchmarks through the proxy

The shop schema at scale 0.2 (200K customers, 1M orders, 3M order items) loaded in 38 s. Each run used 64 clients, 50 writes/s on the writer, a 2 s window, and settled checks after writes stopped.

| Run | Reads/s | p50 / p99 ms | Errors | Staleness p99 | Settled | Hit rate |
|---|---:|---|---:|---:|---|---|
| `serve`, dashboard, 2 min | 12,611 | 0.20 / 39.7 | 0 | 2,086 ms | 210/210 | at least 77.8% |
| `serve`, shop, 2 min | 655 | 0.07 / 724 | 0 | 2,086 ms | 210/210 | at least 59.1% |
| `serve`, shop, 5 min, writer failover | 610 | 0.09 / 783 | 64 | 2,086 ms (max 3,212) | 210/210 | at least 51.9% |
| `add`, shop, 2 min | 657 | 0.67 / 696 | 0 | 2,086 ms | 210/210 | at least 54.4% |
| `add`, dashboard, 5 min, writer failover | 4,684 | 0.67 / 452 | 64 | 2,086 ms | 210/210 | at least 71.9% |

The `serve` runs used Valkey on the harness host, and the `add` runs used ElastiCache with TLS on a separate proxy host, which explains the higher p50. The shop mix's two report queries took 8 to 12 s on the db.r8g.large writer at p50, so its p99 reflects the writer, not the cache.

pgbench at scale 10, 16 clients, 60 s, 90% `select-only` and 10% `tpcb-like`, through the `serve` proxy.

| Mode | TPS | Failed transactions |
|---|---:|---:|
| simple | 7,286 | 0 |
| extended | 7,095 | 0 |
| prepared | 8,475 | 0 |

### Writer failover

We ran `aws rds failover-db-cluster` twice while a bench ran through the proxy. Each time every client connection to the old writer was closed, so each of the 64 bench sessions saw 1 error and reconnected.

| | Failover 1 (to instance 2) | Failover 2 (to instance 1) |
|---|---|---|
| Request to stream drop | 10.8 s | 17.3 s |
| Reads bypassing the cache (`serve` proxy) | 5.4 s | 3.9 s |
| Reads bypassing the cache (`add` proxy) | not running yet | 4.0 s |
| New slot and new epoch | yes | yes, on both proxies |
| Retries on a reader | 0 | 0 |
| Slots on the new writer afterwards | only the current ones, active and temporary, 1 per proxy | the same |
| Settled checks after the run | 210/210 | 210/210 |

During failover 2 both proxies reinstalled the shared DDL trigger within milliseconds, and one of them failed with "tuple concurrently updated". valkey-pg now installs the trigger under an advisory lock (see below).

## What is degraded

- **Failover drops connections.** Aurora closes every session on the old writer, so clients see 1 error each and must reconnect, as they would without valkey-pg. Reads then bypass the cache for about 4 to 5 s.
- **No reader offload.** valkey-pg reads misses from the writer. It never sends them to the reader endpoint, because a reader's data can trail the change stream.
- **Dedicated roles.** Without `rds_superuser` there is no DDL trigger, and only tables the role owns are cached.

## Fixes made for this platform

| Commit | Change | Why |
|---|---|---|
| 5bf46c0 | The change stream checks `pg_is_in_recovery()` first and retries on a standby. A client session whose upstream reports `in_hot_standby = on` never fills or reads the cache. | During a failover the cluster endpoint can resolve to a reader. Before the fix, a session on the Aurora reader filled the cache 4 times and was served 11 hits from it, and the change stream failed on CREATE PUBLICATION with a misleading error. |
| cce1050 | Extended-protocol coalescing waits on a flight it finds at join time. | 50 identical concurrent misses ran 14 times on the writer in 1 of 5 runs. |
| b37b3eb | The shared DDL trigger installs in one transaction under `pg_advisory_xact_lock`. | Two proxies reconnecting after a failover failed with "tuple concurrently updated", and one reported the trigger missing although it was installed. |

## Not tested

Aurora Serverless v2, global databases, IAM database authentication, `aurora.enhanced_logical_replication = 1`, Aurora PostgreSQL versions other than 18.7, and Babelfish.

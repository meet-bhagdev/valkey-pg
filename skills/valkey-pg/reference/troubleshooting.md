# valkey-pg troubleshooting

## Errors from `valkey-pg add`

| Message | Cause | Fix |
|---|---|---|
| `uses default parameter group default.postgresNN, which can't be modified` | The primary uses a default DB parameter group | See [The primary uses a default parameter group](#the-primary-uses-a-default-parameter-group) |
| `uses default DB cluster parameter group default.aurora-postgresqlNN, which can't be modified` | The Aurora cluster uses a default DB cluster parameter group | See [The primary uses a default parameter group](#the-primary-uses-a-default-parameter-group), Aurora variant |
| `no RDS DB instance or Aurora DB cluster named <id> in this region` | `--source` names nothing in this region | Check the identifier and `--region`. For a database outside RDS and Aurora, use `--upstream` |
| `belongs to Multi-AZ DB cluster` | The source is an RDS Multi-AZ DB cluster, which `--source` doesn't manage | Turn on `rds.logical_replication` in its DB cluster parameter group yourself (with approval for the reboot), then use `--upstream` with the writer endpoint and `--upstream-ca` with the [RDS CA bundle](https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem) |
| `--db is required: cluster <id> has no DatabaseName` | The Aurora cluster was created without a database name | Pass `--db`. Every cluster has `postgres` |
| `is too old: valkey-pg needs 14 or later` | PostgreSQL 13 or older | Upgrade the engine first |
| `has no writer instance` | A secondary cluster of an Aurora global database | Use the primary cluster |
| `security group <sg> is in <vpc>, but --subnet-id <subnet> is in <vpc>` | With `--upstream`, every security group must be in the VPC of `--subnet-id` | Pick a subnet in the database's VPC, or omit `--source-sg` and add the rule yourself |
| `--client-sg is required with --upstream unless --source-sg is given` | valkey-pg can't tell who your clients are | Name the app security groups, or pass `--source-sg` so valkey-pg reads them from its rules |
| `--upstream-ca <file>: contains a PRIVATE KEY block` | The file holds a key, not only CA certificates | Pass the CA certificate bundle only. Never upload a key |
| `the primary needs a reboot: re-run with --allow-reboot to approve it, or without --yes to be asked` | `--yes` alone never approves a reboot | Show the user the reboot impact. After they approve, re-run with `--yes --allow-reboot` |
| `InvalidDBInstanceState ... has state: modifying` | A parameter change briefly put the instance in `modifying` | Current versions wait for `available` before rebooting. Re-run; every step is safe to repeat up to the security groups |
| `... is itself a read replica` | `--source` points at a replica | Use the primary's identifier |
| `--db-secret-arn is required` | The instance has no RDS-managed master secret | Pass a Secrets Manager secret with `username` and `password` |
| `--image ...: ... not found; images are published only for version tags` | No image exists for that tag | `docker run --rm ghcr.io/meet-bhagdev/valkey-pg:latest version` prints the newest published version |
| `--image ...: pull token ... (is the package public?)` | ghcr.io refused an anonymous pull token. The package is private or doesn't exist, or the CLI can't reach ghcr.io | Check the image name. The package must be public, and the machine running the CLI must reach `ghcr.io` |
| `pin it by digest (name@sha256:...)` | `--image` names a registry other than ghcr.io with a tag | Pass the digest, for example from `docker buildx imagetools inspect <image>` |
| `use --image or --binary, not both` | Both flags were given | `--image` for a published image, `--binary` only for a source build |
| `binary dist/valkey-pg-linux-arm64: ... (build with: make dist, or pass --image ...)` | A source build (version `dev`) has no default image | Pass `--image ghcr.io/meet-bhagdev/valkey-pg:<version>`, or run the CLI from the image |
| `failed to get shared config profile` or `credential_process` errors from the CLI container | `AWS_PROFILE` names a profile the container can't read or run | Mount `~/.aws` at `/home/nonroot/.aws`, or export short-lived keys as in [SKILL.md](../SKILL.md#prerequisites) |
| `a replica named <name> already exists or was partly created` | A previous `add` with the same `--name` left resources | `valkey-pg remove --name <name>`, then add again, or pick a new name |
| `proxy did not become ready; last logs:` | The proxy host could not start the change stream | Read the logs it prints and match them in the next table. If the cloud-init lines show `docker pull` retrying, the host can't reach `ghcr.io` or `pkg-containers.githubusercontent.com`. Give the proxy subnet a route to them, such as a NAT gateway |
| `proxy did not become ready: <fix>` | The change stream found a problem on the database that retrying can't fix | Do what the message says, as listed in [Change stream blockers](#change-stream-blockers). The proxy keeps retrying, so `valkey-pg status` shows `ready` once it is fixed. Or `valkey-pg remove` to undo everything |

### The primary uses a default parameter group

RDS doesn't let anyone change a `default.*` group, so valkey-pg can't turn on logical replication there. Never try to modify it. Offer this fix, and get approval before the last two commands, because the new group takes effect at a reboot.

```bash
aws rds copy-db-parameter-group --source-db-parameter-group-identifier default.postgres16 \
  --target-db-parameter-group-identifier <id>-pg16 --target-db-parameter-group-description "<id> with logical replication"
aws rds modify-db-parameter-group --db-parameter-group-name <id>-pg16 \
  --parameters "ParameterName=rds.logical_replication,ParameterValue=1,ApplyMethod=pending-reboot"
# after approval
aws rds modify-db-instance --db-instance-identifier <id> --db-parameter-group-name <id>-pg16 --apply-immediately
aws rds reboot-db-instance --db-instance-identifier <id>
```

Use the family that matches the engine, such as `default.postgres17`. Set the parameter before you attach the group. One reboot then applies both, and `valkey-pg add` finds logical replication on and doesn't reboot again. `--apply-immediately` also applies any other pending modifications on the instance, so check `PendingModifiedValues` in `describe-db-instances` first.

For Aurora, the parameter lives in the DB cluster parameter group and the reboot is of the writer instance. Get approval before the last two commands here too.

```bash
aws rds copy-db-cluster-parameter-group --source-db-cluster-parameter-group-identifier default.aurora-postgresql16 \
  --target-db-cluster-parameter-group-identifier <cluster>-apg16 --target-db-cluster-parameter-group-description "<cluster> with logical replication"
aws rds modify-db-cluster-parameter-group --db-cluster-parameter-group-name <cluster>-apg16 \
  --parameters "ParameterName=rds.logical_replication,ParameterValue=1,ApplyMethod=pending-reboot"
# after approval
aws rds modify-db-cluster --db-cluster-identifier <cluster> --db-cluster-parameter-group-name <cluster>-apg16 --apply-immediately
aws rds reboot-db-instance --db-instance-identifier <writer-instance>
```

Then wait until the writer's `DBClusterParameterGroupStatus` in `describe-db-clusters` reads `in-sync`.

## Proxy log errors (`journalctl -u valkey-pg` on the proxy host)

| Log | Cause | Fix |
|---|---|---|
| `cdc stream can't start ... "blocker":"<name>"` | A problem on the database that retrying can't fix | See [Change stream blockers](#change-stream-blockers). The log line ends with the fix |
| `create publication (needs CREATE on the database)` | The role lacks CREATE on the database | Use the master role, or `GRANT CREATE ON DATABASE <db> TO <role>` |
| `cannot add table to publication; it will not be cached` | The role does not own the table | Ignore if the table needn't be cached, or have the owner `ALTER PUBLICATION valkey_pg_<replica name> ADD TABLE ...` |
| `DDL event trigger not installed` | The role can't create event triggers, which takes superuser (rds_superuser on RDS and Aurora) | Caching still works. valkey-pg checks the catalog every second instead, so a schema change takes up to 1 s to clear the cache, and `/status` shows `ddl_trigger` as degraded. To restore the trigger, have a superuser run `valkey-pg install-ddl-trigger` once. `valkey-pg add` says so in its `Schema` line |
| `cdc stream stopped; cache bypassed until it reconnects` | The replication connection dropped | Transient errors reconnect on their own. A repeat every few seconds means the primary is overloaded or the network drops idle connections |
| `table lost its primary key but could not be removed from the publication` | A published table lost its replica identity and valkey-pg couldn't unpublish it | Urgent: UPDATE/DELETE on that table fail until it is removed. Run `ALTER PUBLICATION valkey_pg_<replica name> DROP TABLE <table>` as the owner |

## Change stream blockers

`valkey-pg status` shows a `blocked` line, the status JSON a `cdc_blocker` field, and `valkey-pg add` stops at step 8 with the fix, when the change stream can't start for one of these reasons. Reads all go to the primary until it is fixed.

| Blocker | Cause | Fix |
|---|---|---|
| `wal_level` | Logical replication is off | Set `wal_level=logical` and restart PostgreSQL. On RDS and Aurora set `rds.logical_replication=1` and reboot (the writer, on Aurora). Each needs the user's approval, since the database restarts |
| `pg_version` | PostgreSQL 13 or older | Upgrade to 14 or later |
| `replication_privilege` | The role can't open a replication connection | `ALTER ROLE <role> REPLICATION` as a superuser. On RDS and Aurora, `GRANT rds_replication TO <role>` |
| `create_privilege` | The role can't create the publication | `GRANT CREATE ON DATABASE <db> TO <role>` |
| `auth` | The database rejected the role or password, or `pg_hba.conf` doesn't admit the proxy host | Check the secret's `username` and `password`, and the database's access rules for the proxy's address |
| `tls` | The certificate didn't verify with verify-full | Pass the CA that signed it with `--upstream-ca`, or `system` for a public CA, and use a host name the certificate names. Never turn verification off |
| `database` | `--db` doesn't exist on the database | Re-add with the right `--db` |
| `replication_slots` | No free replication slot or WAL sender | Raise `max_replication_slots` and `max_wal_senders`. Each valkey-pg proxy holds one of each while connected |
| `unreachable` | The proxy host can't reach the database | Allow TCP to the database's port from the proxy security group, or from the subnet's NAT address for a database on a public endpoint. Check DNS and routes. `valkey-pg add` waits 10 minutes for this one before it stops |

## Bypass reasons in `valkey-pg status`

A bypass means the read went to the primary on purpose. Nothing is wrong unless a reason dominates unexpectedly.

| Reason | Meaning | What to do |
|---|---|---|
| `in_transaction` | Read inside BEGIN ... COMMIT | Expected when the read needs a transaction. Drivers with autocommit off wrap every statement in one, such as psycopg2 and psycopg by default, SQLAlchemy sessions, and JDBC after `setAutoCommit(false)`. So do frameworks that wrap each request, such as Django `ATOMIC_REQUESTS` and Spring `@Transactional`. Turn on autocommit for the read connection, or move hot reads out of the transaction |
| `read_your_writes` | This session wrote recently; waiting for the change stream to catch up | Expected for a few milliseconds after each write |
| `volatile_function`, `function:<name>`, `user_function`, `sql_value_function`, `special_date_literal`, `special_date_param` | The query uses `now()`, `current_date`, `'today'`, a user function, or similar | Pass the time as a parameter from the application |
| `no_primary_key` | A table in the query has no primary key or replica identity, so valkey-pg never publishes or caches it | Have the table owner add a primary key, such as `ALTER TABLE t ADD PRIMARY KEY (id)`. On a large table, build the index first with `CREATE UNIQUE INDEX CONCURRENTLY t_pk ON t (id)` and then run `ALTER TABLE t ADD PRIMARY KEY USING INDEX t_pk`. A unique index on non-null columns also works, with `ALTER TABLE t REPLICA IDENTITY USING INDEX t_pk`. valkey-pg publishes the table within about 10 s if its role owns it. `valkey-pg fit` names each such table as `no_primary_key:<table>`, and the query below lists them |
| `row_level_security`, `view`, `partition`, `unlogged_or_temp`, `foreign_table`, `system_catalog` | Not supported for caching in this PoC | Expected |
| `unknown_table`, `publication_pending` | A new table valkey-pg hasn't published yet | Clears within about 10 s |
| `cdc_not_ready` | The change stream is (re)connecting | Should clear in seconds. If it persists, read the proxy logs |
| `session_uncacheable` | The session ran something valkey-pg can't fingerprint, such as `set_config()`, `DO`, `CALL`, a temp table, or a SET inside a transaction | Expected. Reconnect, or move session setup out of transactions |
| `other_database` | The client connected to a database valkey-pg doesn't follow | One valkey-pg replica serves one database |
| `locking_clause`, `tablesample`, `multi_statement`, `write`, `utility_or_ddl` | Not a cacheable read | Expected |

This query lists the tables that `no_primary_key` refers to. Run it on the primary as a user who can read the catalog.

```sql
SELECT n.nspname, c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind = 'r' AND n.nspname NOT IN ('pg_catalog', 'information_schema')
  AND (c.relreplident = 'n' OR (c.relreplident = 'd'
       AND NOT EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid = c.oid AND i.indisprimary)));
```

## Client errors

| Error | Cause | Fix |
|---|---|---|
| `valkey-pg requires SSL; connect with sslmode=require` | The client connected without TLS | Use `sslmode=require` or stricter |
| `SCRAM channel binding negotiation error` | The proxy runs with `--client-auth passthrough` | Use the default `--client-auth password`, or set `channel_binding=disable` on the client |
| `password authentication failed` | Wrong credentials, which the primary rejected | Same credentials as for the primary |
| Certificate verification fails with `verify-full` | The proxy presents a self-signed certificate by default | Use `sslmode=require`, or give the proxy a real certificate with `--client-tls cert.pem,key.pem` |

## Demo environment (`make base`)

| Error | Fix |
|---|---|
| `The maximum number of VPCs has been reached` | Use another region (`AWS_REGION=...`) or raise the VPC quota |
| `Creating read replicas ... where ManageMasterUserPassword is enabled is not supported` | The template already uses a generated Secrets Manager secret instead. Use the template from this repo |
| A command started over SSM dies when the command ends | Start long-running processes with `systemd-run`, as `scripts/demo.sh` does |

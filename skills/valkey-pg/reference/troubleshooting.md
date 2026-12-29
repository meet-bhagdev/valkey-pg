# valkey-pg troubleshooting

## Errors from `valkey-pg add`

| Message | Cause | Fix |
|---|---|---|
| `uses default parameter group default.postgresNN, which can't be modified` | The primary uses a default DB parameter group | See [The primary uses a default parameter group](#the-primary-uses-a-default-parameter-group) |
| `the primary needs a reboot: re-run with --allow-reboot to approve it, or without --yes to be asked` | `--yes` alone never approves a reboot | Show the user the reboot impact. After they approve, re-run with `--yes --allow-reboot` |
| `InvalidDBInstanceState ... has state: modifying` | A parameter change briefly put the instance in `modifying` | Current versions wait for `available` before rebooting. Re-run; every step is safe to repeat up to the security groups |
| `... is itself a read replica` | `--source` points at a replica | Use the primary's identifier |
| `--db-secret-arn is required` | The instance has no RDS-managed master secret | Pass a Secrets Manager secret with `username` and `password` |
| `a replica named <name> already exists or was partly created` | A previous `add` with the same `--name` left resources | `valkey-pg remove --name <name>`, then add again, or pick a new name |
| `proxy did not become ready; last logs:` | The proxy host could not start the change stream | Read the logs it prints and match them in the next table |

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

## Proxy log errors (`journalctl -u valkey-pg` on the proxy host)

| Log | Cause | Fix |
|---|---|---|
| `create publication (needs rds.logical_replication=1 ...)` | Logical replication is off, or the role lacks CREATE on the database | Confirm the parameter is `1` and in sync (rebooted); use the master role or grant CREATE |
| `cannot add table to publication; it will not be cached` | The role does not own the table | Ignore if the table needn't be cached, or have the owner `ALTER PUBLICATION valkey_pg_<replica name> ADD TABLE ...` |
| `DDL event trigger not installed` | The role can't create event triggers | Caching still works, but after a schema change made directly on the primary, old cached results can be served until their TTL (default 10 min). Grant the role event-trigger rights (rds_superuser) or restart valkey-pg after DDL |
| `cdc stream stopped; cache bypassed until it reconnects` | The replication connection dropped | Transient errors reconnect on their own. A repeat every few seconds means the primary is overloaded or the network drops idle connections |
| `table lost its primary key but could not be removed from the publication` | A published table lost its replica identity and valkey-pg couldn't unpublish it | Urgent: UPDATE/DELETE on that table fail until it is removed. Run `ALTER PUBLICATION valkey_pg_<replica name> DROP TABLE <table>` as the owner |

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

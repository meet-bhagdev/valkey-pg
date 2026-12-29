# Add valkey-pg to an existing RDS for PostgreSQL database

These instructions are for an AI coding agent. Your user already runs an Amazon RDS for PostgreSQL instance and wants ElastiCache for Valkey in front of it as a read cache, through valkey-pg. Follow the steps in order, and stop wherever a step says to stop.

[skills/valkey-pg/SKILL.md](skills/valkey-pg/SKILL.md) is the authority for operating valkey-pg. This page puts its steps in order for a first install and adds what an agent needs to know along the way. If the two ever disagree, follow SKILL.md and tell the user about the difference.

> [!IMPORTANT]
> valkey-pg is a proof of concept, not a supported product or an AWS service. It has no high availability (one proxy host, one cache node), it is tested on Amazon RDS for PostgreSQL 18.7 and Aurora PostgreSQL 18.7, and its integration suite runs against self-managed PostgreSQL 18. Read the [hard rules](#hard-rules) before you run anything. They apply at every step.

## Values you will use

| Placeholder | What it is | Where it comes from |
|---|---|---|
| `<instance-id>` | RDS DB instance identifier of the primary | the user, step 1 |
| `<database>` | the one database valkey-pg serves | the user, step 1 |
| `<region>` | AWS region of the instance, such as `us-east-1` | the user, step 1, confirmed in step 2 |
| `<version>` | valkey-pg release tag, such as `v0.1.0` | step 3 |
| `<secret-arn>` | Secrets Manager ARN for the database role | step 2 |
| `<param-group>`, `<endpoint>`, `<port>`, `<sg-ids>` | the instance's DB parameter group, address, port and security groups | step 2 |
| `<name>` | replica name, `<instance-id>-valkey` by default | step 5 |
| `<proxy-host>` | the endpoint host that `add` prints | step 7 |
| `<user>` | the database user the app connects as | the user, step 8 |

Agent shells often drop environment variables, aliases and the working directory between commands. So pass `--region <region>` to every `aws` and `valkey-pg` command, and write out the whole `docker run` line from step 3 in every `valkey-pg` command.

## 1. Ask the user

Take any of these the user already gave you, and ask for the rest:

1. The RDS DB instance identifier of the primary, which must not be a read replica or an Aurora cluster.
2. The database name. One valkey-pg replica serves one database.
3. The AWS region.
4. Whether this database is production. If the user doesn't answer, treat it as production.

Don't ask for a password. Step 2 gets a secret ARN instead.

If the database is production, recommend a first run on a non-production copy, such as an instance restored from a snapshot. Continue on production only if the user says so.

## 2. Confirm the account, the region and the instance

Do this before anything else, and report the results to the user. It needs AWS CLI v2 with credentials in the shell. If `aws` is missing or has no credentials, stop and tell the user.

```bash
aws sts get-caller-identity --region <region>
```

Tell the user the account ID, the role or user ARN, and the region. Stop if the account isn't the one they expect.

Then describe the instance. This only reads.

```bash
aws rds describe-db-instances --region <region> --db-instance-identifier <instance-id> \
  --query 'DBInstances[0].{engine:Engine,version:EngineVersion,status:DBInstanceStatus,class:DBInstanceClass,az:AvailabilityZone,dbName:DBName,paramGroup:DBParameterGroups[0].DBParameterGroupName,paramApply:DBParameterGroups[0].ParameterApplyStatus,replicaOf:ReadReplicaSourceDBInstanceIdentifier,masterSecret:MasterUserSecret.SecretArn,endpoint:Endpoint.Address,port:Endpoint.Port,sgIds:VpcSecurityGroups[].VpcSecurityGroupId}'
```

Check each field:

| Field | Expect | If not |
|---|---|---|
| `engine` | `postgres` | For `aurora-postgresql`, follow the Aurora note below this table. Stop for any other engine. |
| `version` | 14 or later | Stop below 14. On any version other than 18.7, tell the user it is untested. |
| `status` | `available` | Wait, or ask the user. |
| `replicaOf` | `null` | This is a read replica. Ask the user to confirm its primary (the value shown) as `<instance-id>`, and start this step again. |
| `paramGroup` | not `default.*` | Stop. valkey-pg can't change a default group. Offer the fix in [troubleshooting.md](skills/valkey-pg/reference/troubleshooting.md#the-primary-uses-a-default-parameter-group) and get approval before attaching a new group, because that takes effect at a reboot. Never modify a `default.*` group. |
| `masterSecret` | an ARN | Ask the user to create a Secrets Manager secret with `username` and `password` keys themselves, for example in the console, and to send you its ARN. |

Use the `masterSecret` ARN, or the ARN the user sent, as `<secret-arn>`. `valkey-pg add` finds an RDS-managed master secret on its own, so pass `--db-secret-arn` to `add` only for a secret the user created. The role in the secret needs `rds_replication` and must own the tables to cache, and the DDL event trigger also needs `rds_superuser`. The master user has both. Tell the user that tables the role doesn't own won't be cached.

RDS-managed secrets have names that start with `rds!db-` or `rds!cluster-`, and `add` and `fit` accept them.

For Aurora PostgreSQL, the user can give the cluster identifier or any instance in it, and `add --source` resolves the cluster. Inspect it with `aws rds describe-db-clusters --region <region> --db-cluster-identifier <cluster-id> --query 'DBClusters[0].[Engine,EngineVersion,Status,DBClusterParameterGroup,DatabaseName,MasterUserSecret.SecretArn]'` and check the same rows as above against the cluster. The parameter group is the DB cluster parameter group, it must not be `default.*`, and a reboot applies to the writer. valkey-pg follows the cluster endpoint, so a failover needs no change.

For PostgreSQL that `add` can't inspect, such as a server on EC2 or in another cloud over a VPN, use `add --upstream <host:port>`. Ask the user for the address, a private subnet in this account that can reach it, the ARN of a secret for its role, the security group of the database (for `--source-sg`) and of the app (for `--client-sg`), and the CA that signed its certificate (`--upstream-ca`, or `system` for a public CA). Ask them to confirm `SHOW wal_level` returns `logical` and that the role has `REPLICATION` and `CREATE` on the database. `add --upstream` never changes or restarts that database. The [skill](skills/valkey-pg/SKILL.md#prerequisites) has the details for both.

If any AWS call fails with `AccessDenied`, tell the user which action failed and point them at the [operator policy](skills/valkey-pg/reference/operator-iam-policy.json), whose `REPLACE_WITH_*` values they fill in. Don't change IAM yourself.

## 3. Get the valkey-pg image

valkey-pg ships as one container image, `ghcr.io/meet-bhagdev/valkey-pg`, with the CLI and the proxy. Nothing is built or installed besides Docker.

1. Check that Docker runs. If it doesn't, tell the user and ask before you install anything.

   ```bash
   docker version --format '{{.Server.Version}}'
   ```

2. Pick `<version>`. Images are published only for version tags, and `latest` is the newest release. Use the version this prints, or the one the user names. If the image isn't found, stop and tell the user that no version is published yet.

   ```bash
   docker run --rm ghcr.io/meet-bhagdev/valkey-pg:latest version
   ```

3. On this page, `valkey-pg <args>` stands for this line.

   ```bash
   docker run --rm -v ~/.aws:/home/nonroot/.aws:ro -e AWS_PROFILE -e AWS_REGION ghcr.io/meet-bhagdev/valkey-pg:<version> <args>
   ```

   - Leave out `-it`. Agent shells have no terminal, and `-t` fails without one. Without `-i` the CLI's prompts read empty input and answer no, which is what the previews below rely on.
   - The `~/.aws` mount is read-only. If a `valkey-pg` command fails with `credential_process`, `executable file not found` or `failed to get shared config profile`, the profile can't be used inside the container. Then export short-lived keys in the same command, so no key appears in it, and drop the mount and `-e AWS_PROFILE`, as in `eval "$(aws configure export-credentials --format env)" && docker run --rm -e AWS_ACCESS_KEY_ID -e AWS_SECRET_ACCESS_KEY -e AWS_SESSION_TOKEN -e AWS_REGION ghcr.io/meet-bhagdev/valkey-pg:<version> <args>`.
   - `valkey-pg version` must print `valkey-pg <version>`.

4. Read [skills/valkey-pg/SKILL.md](skills/valkey-pg/SKILL.md) if you haven't yet.

## 4. Check the fit

Compare the workload with the table in [SKILL.md](skills/valkey-pg/SKILL.md#does-it-fit) and ask the user what their heavy reads look like. If they are mostly cheap primary-key lookups, say plainly that an RDS read replica is likely faster (it served 1.8x to 3.9x more of these in the benchmark) and that valkey-pg may not help.

Then measure with `valkey-pg fit`. It reads `pg_stat_statements` and reports the share of SELECT time valkey-pg would cache. It connects to the database, so it works only from a shell that can reach `<endpoint>:<port>`, usually a host in the same VPC. It also reads `<secret-arn>`, which needs `secretsmanager:GetSecretValue`, and the operator policy doesn't grant that.

The CA bundle must be mounted into the container, so this command is written out in full.

```bash
curl -fsSL -o /tmp/rds-ca.pem https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem
docker run --rm -v ~/.aws:/home/nonroot/.aws:ro -v /tmp/rds-ca.pem:/rds-ca.pem:ro -e AWS_PROFILE -e AWS_REGION \
  ghcr.io/meet-bhagdev/valkey-pg:<version> fit --upstream <endpoint>:<port> --upstream-ca /rds-ca.pem \
  --db <database> --db-secret-arn <secret-arn> --region <region>
```

- Always pass `--db`, because `fit` defaults to `postgres`.
- If the primary has read replicas, run it against each one too, with the replica's endpoint. Read traffic usually lands there, and `pg_stat_statements` counts per instance.
- If it times out or is denied, your shell can't reach or read the database, which is normal from a laptop. Don't change any network rule or IAM policy to make it work. Tell the user, judge the fit from the table and their answers, and offer to run `fit` from the proxy host after step 7, as in [operations.md](skills/valkey-pg/reference/operations.md#measure-fit-with-valkey-pg-fit). A number before anything is created needs a host in the VPC.
- If it fails with a `pg_stat_statements` error, the extension isn't set up. Creating it changes the user's database, so tell them and don't run `CREATE EXTENSION` yourself.

How to read the output:

- `Cacheable: N% of read time` is the share of SELECT execution time in statements valkey-pg would cache. It is not a hit rate. Hits also depend on how often the same query repeats and how often its tables change.
- Below it are the top 8 statements by time (`--top` changes the count), each marked `cache` or `pass <reason>`.
- Look up each `pass` reason in the [bypass table](skills/valkey-pg/reference/troubleshooting.md#bypass-reasons-in-valkey-pg-status). For example `no_primary_key:<table>` means that table needs a primary key, and `in_transaction` means the reads come from a driver with autocommit off.
- There is no cutoff. Give the user the cacheable share, the main `pass` reasons and their fixes, and let them decide. Don't run DDL to fix anything.

## 5. Inspect and preview what `add` will change

Nothing in this step changes anything.

1. Check logical replication.

   ```bash
   aws rds describe-db-parameters --region <region> --db-parameter-group-name <param-group> \
     --query "Parameters[?ParameterName=='rds.logical_replication'].ParameterValue" --output text
   ```

   If it prints `1` and `paramApply` from step 2 is `in-sync`, no reboot is needed. Otherwise `add` must reboot the primary. Note which, because step 6 depends on it. A reboot means:
   - The primary rejects connections for about 1 to 3 minutes (1 min 21 s in our run).
   - Other instances that use `<param-group>` get the change at their next reboot.
   - If `paramApply` isn't `in-sync`, the reboot also applies every other pending change in that group.

2. Choose the replica name. It must be 2 to 31 characters of lowercase letters, digits and hyphens, starting with a letter. The default `<instance-id>-valkey` fits only if `<instance-id>` is lowercase and at most 24 characters. Otherwise agree on a `--name` with the user and pass it to every later `valkey-pg` command.

3. Check who will be able to connect. Without `--client-sg`, the endpoint admits the security groups that the primary's security groups already admit on `<port>`. Pass the `sgIds` from step 2 as `<sg-ids>`, separated by spaces.

   ```bash
   aws ec2 describe-security-groups --region <region> --group-ids <sg-ids> \
     --query 'SecurityGroups[].IpPermissions[].{from:FromPort,to:ToPort,sourceGroups:UserIdGroupPairs[].GroupId}'
   ```

   If no rule that covers `<port>` names a source group (only CIDR ranges), `add` would stop with `no client security groups found; pass --client-sg`. Ask the user for the security group IDs of the app hosts and pass them as `--client-sg <sg-id>,<sg-id>`. Never use CIDR ranges.

4. Preview `add`. Without `--yes`, `add` stops at its first question, and with the container's empty input it answers no and exits. Everything before that question only reads.

   ```bash
   valkey-pg add --source <instance-id> --db <database> --region <region>
   ```

   Also pass `--db-secret-arn`, `--name` or `--client-sg` if steps 2 and 5 called for them. The preview ends with an error that contains `aborted`. That is expected. Don't rerun it with `--yes` until step 6 is done.
   - With logical replication on, it prints the inspected source, `already on`, the resource list below, and `error: aborted`.
   - With logical replication off, it prints the reboot notice and `error: aborted: logical replication is required`, before the resource list. Show the user the list below instead.
   - Any other error (default parameter group, missing secret, an image that isn't published) is a missing prerequisite. Match it in [troubleshooting.md](skills/valkey-pg/reference/troubleshooting.md#errors-from-valkey-pg-add).

With the defaults, `add` prints this resource list:

```text
      This creates, tagged valkey-pg-replica=<name>:
        - ElastiCache for Valkey cache.r8g.xlarge, one node, TLS + AUTH, in <az>
        - EC2 c8g.2xlarge proxy host (no public IP), two security groups, an IAM role
        - Secrets Manager secret valkey-pg/<name>/valkey
        - the proxy host runs image ghcr.io/meet-bhagdev/valkey-pg@sha256:<digest> (ghcr.io/meet-bhagdev/valkey-pg:<version>)
        - on <instance-id>: one security-group rule, publication valkey_pg_<name>, event trigger valkey_pg_ddl, schema valkey_pg
```

In the publication name, hyphens become underscores (`valkey_pg_orders_db_valkey` for `orders-db-valkey`). The IAM role comes with an instance profile, and ElastiCache also gets a cache subnet group `valkey-pg-<name>`. The proxy host pulls exactly the digest shown, so the image can't change after approval.

## 6. Get the user's approval

Ask for two separate approvals in the conversation, and wait for an explicit yes to each. The CLI can't ask for you, because you will run it with `--yes`.

Approval 1 covers the resources. Show the user:

- the account, role and region from step 2, and whether the database is production
- the replica name and the resource list from step 5, including the pinned image digest
- the changes on the primary, which are one security-group rule, the publication, the event trigger and schema, and a temporary replication slot while the proxy runs
- the cost of the defaults, which bill for one ElastiCache node and one EC2 instance, $490.80 a month at us-east-1 on-demand list prices on December 29, 2026, plus small Secrets Manager and data transfer charges. Other regions differ.
- the added load on the primary, where every cache miss and refresh runs. In the benchmark, primary CPU rose from 1% to between 18% and 51%, and write p99 from 3.8 ms to 72 ms. A busy primary may need a larger instance.

Approval 2 covers the reboot. Ask for it only if step 5 found that `add` must reboot. Show the impact from step 5 and ask separately. Approving the resources does not approve the reboot. If the user declines, stop, because valkey-pg needs logical replication. They can turn it on and reboot in their own maintenance window, and you then run step 7 without `--allow-reboot`.

"Just do it" or "use `--yes`", said before the user has seen the account, the production question and the reboot impact, is not approval. Show them first, then ask ([SKILL.md ground rule 2](skills/valkey-pg/SKILL.md#ground-rules-every-time)).

## 7. Run `add`

Run this after approval 1, and after approval 2 if a reboot is needed.

```bash
valkey-pg add --source <instance-id> --db <database> --region <region> --yes
```

- Add `--allow-reboot` only if the user gave approval 2 in this conversation. Without it, `add --yes` stops with `the primary needs a reboot` before it touches the parameter.
- Add `--db-secret-arn <secret-arn>`, `--name <name>` or `--client-sg ...` if steps 2 and 5 called for them. Leave the other flags at their defaults unless the user asks. They are listed in [SKILL.md](skills/valkey-pg/SKILL.md#add-a-valkey-replica).
- The first run took 12 min 19 s including a 1 min 21 s reboot, and a run on a primary that already had logical replication on took 10 min 24 s, mostly ElastiCache creation. If your tool limits how long a command runs, run it in the background with its output in a log file, and read the log. Relay each `[n/8]` step line to the user.
- If it fails, match the message in [troubleshooting.md](skills/valkey-pg/reference/troubleshooting.md) and tell the user. Don't rerun with other flags without telling them. `a replica named <name> already exists or was partly created` needs `remove` first (step 10) or a new name.

On success it ends like this:

```text
Valkey read replica <name> is ready  (<duration> total)

  Endpoint   <proxy-host>:5432
  Connect    postgres://<user>@<proxy-host>:5432/<database>?sslmode=require
  Freshness  results may lag the primary by up to 2s (+ change-stream delay); a connection that writes through valkey-pg reads its own writes
```

## 8. Verify

```bash
valkey-pg status --name <name> --region <region>
```

Expect `ready`, the endpoint, and `tables N cacheable of M` with N above 0. If N is below M, some tables aren't cached, usually because they have no primary key or the role doesn't own them. Explain each with [troubleshooting.md](skills/valkey-pg/reference/troubleshooting.md). `--json` prints the raw status document.

Then send one test query through the endpoint with `sslmode=require`. The endpoint has no public address, and psql asks for the password. You can't answer that prompt and must not supply the password in any form, so give the user these commands to run and ask them for the output.

From a host in the VPC that is in one of the client security groups:

```bash
psql "host=<proxy-host> port=5432 dbname=<database> user=<user> sslmode=require" -c 'select 1'
```

From a laptop, the user runs an SSM port forward in their own terminal. It needs the AWS Session Manager plugin and `ssm:StartSession`, which the operator policy doesn't include.

```bash
IID=$(aws ec2 describe-instances --region <region> \
  --filters Name=tag:valkey-pg-replica,Values=<name> Name=instance-state-name,Values=running \
  --query 'Reservations[0].Instances[0].InstanceId' --output text)
aws ssm start-session --region <region> --target "$IID" \
  --document-name AWS-StartPortForwardingSession --parameters portNumber=5432,localPortNumber=15432
# in a second terminal
psql "host=localhost port=15432 dbname=<database> user=<user> sslmode=require" -c 'select 1'
```

If step 4 couldn't run `fit`, offer to run it now on the proxy host through SSM Run Command ([operations.md](skills/valkey-pg/reference/operations.md#measure-fit-with-valkey-pg-fit)).

## 9. Tell the user what to change in the app

- Only the read connection string changes. Point it at `<proxy-host>:5432`, keep the same database, user and password, and add `sslmode=require`. `verify-full` fails, because the proxy's certificate is self-signed. Writes can stay on the primary.
- Drivers and code need no changes, except that reads inside explicit transactions are never cached. Drivers with autocommit off, such as psycopg2 by default, SQLAlchemy sessions and JDBC after `setAutoCommit(false)`, wrap every read in one. Turn on autocommit for the read connection.
- Cached results can be up to 2 s old, plus the change-stream delay (28 ms p99 measured). A connection that writes through valkey-pg reads its own writes, but writes sent straight to the primary can be missed for up to 2 s. Reads that must reflect every commit should stay on the primary. `--max-staleness 0` invalidates on every commit, but then tables with constant writes barely cache ([choose freshness](skills/valkey-pg/SKILL.md#choose-freshness)).
- Availability rests on one proxy host and one cache node. Keep the previous read endpoint at hand to switch back.
- Ask the user to watch primary CPU and write latency after the switch, because misses and refreshes run there.

## 10. Roll back with `remove`

1. Ask the user to switch the app's read connection string back to its previous endpoint first.
2. Preview. Without `--yes` and with the container's empty input, `remove` prints what it would delete, then exits with `aborted` and changes nothing.

   ```bash
   valkey-pg remove --name <name> --region <region>
   ```

3. Show the user what is deleted and what stays, and wait for approval. Then run:

   ```bash
   valkey-pg remove --name <name> --region <region> --yes
   ```

   It took 5 min 32 s in our run, mostly Valkey deletion.

`remove` deletes only resources tagged `valkey-pg-replica=<name>`:

- the proxy EC2 host
- the ElastiCache replication group and the cache subnet group `valkey-pg-<name>`
- the two security groups, and the IAM role and instance profile `valkey-pg-<name>-proxy`
- the secret `valkey-pg/<name>/valkey`, at once with no recovery window, because its token only protected the deleted cache
- on the primary, the publication and the proxy's security-group rule, plus the event trigger `valkey_pg_ddl` and schema `valkey_pg` when no other valkey-pg replica uses them

It leaves:

- the primary and its data
- `rds.logical_replication = 1`. Turning it off takes another reboot, and that is the user's decision.
- the artifact bucket `valkey-pg-artifacts-<account>-<region>`, if a replica added from a source build created one
- any secret, parameter group or security group the user created

If `remove` warns that there is no running proxy host, the publication may still be on the primary. Tell the user, and show them the `dbclean` command it prints.

## Hard rules

1. Never put a password in a command, a flag, an environment variable you set, or a file. Pass secret ARNs (`--db-secret-arn`). `valkey-pg add` has no password flag. If the user pastes a password, don't repeat it or use it. Ask them to store it themselves in a Secrets Manager secret with `username` and `password` keys, to send you the ARN, and to rotate the password because it appeared in a chat.
2. Never open network access. Add no `0.0.0.0/0` rules, no rules for a laptop's IP, and no public IPs or public load balancers, not even temporarily. Offer an SSM port forward instead ([operations.md](skills/valkey-pg/reference/operations.md#connect-from-a-laptop)).
3. Never reboot without explicit approval. Pass `--allow-reboot` only after the user has seen the impact and approved the reboot in this conversation.
4. Treat the database as production unless the user says it isn't.
5. Pass `--yes` only after approval. `add --yes` needs approval of the resource list, and `remove --yes` needs approval of the deletion list.
6. Change nothing else. Run no DDL, and change no IAM, parameter group or security group yourself, unless the user approves that exact change. Never modify a `default.*` parameter group.

## Report back to the user

When you finish, or stop early, tell the user:

- [ ] the account, role and region, and whether the database is production
- [ ] the instance and engine version, and whether a reboot happened and how long it took
- [ ] the fit result (cacheable share and main `pass` reasons), or why it wasn't measured
- [ ] the replica name and what was created
- [ ] the `status` result (`ready`, tables cacheable of known)
- [ ] the test query result, or the commands they still need to run
- [ ] the endpoint and connection string, with no password
- [ ] the one app change, the 2 s freshness window, and the autocommit note
- [ ] to watch primary CPU and write latency
- [ ] how to remove it (`valkey-pg remove --name <name> --region <region>`) and what stays
- [ ] anything you skipped, any error, and anything that disagreed with SKILL.md

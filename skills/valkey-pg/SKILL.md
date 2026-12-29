---
name: valkey-pg
description: Add, check, benchmark, or remove a Valkey read replica (valkey-pg) for an Amazon RDS for PostgreSQL primary. valkey-pg is a Postgres wire-protocol proxy that answers repeated reads from ElastiCache for Valkey and stays fresh through logical replication, so applications swap one connection string and change no code. Use when someone wants to offload repeated Postgres reads to Valkey or ElastiCache, put a cache in front of RDS PostgreSQL without code changes, check whether their workload would benefit, compare it with an RDS read replica, or tear valkey-pg down.
license: Apache-2.0
compatibility: Needs AWS CLI v2 with credentials, an RDS for PostgreSQL 14+ primary in a VPC, and either a valkey-pg release binary or Go 1.27.5+ with zig to build one. Tested with PostgreSQL 18.7 and Valkey 9.2.
---

# valkey-pg: a Valkey read replica for RDS for PostgreSQL

valkey-pg is a proof of concept, not a supported product. Treat every environment as if it matters, and read the ground rules before running anything.

## Ground rules (every time)

1. **Confirm where you are.** Run `aws sts get-caller-identity` and report the account, role, and region to the user. Ask whether the target is production. If you can't tell, treat it as production.
2. **Never reboot without approval.** `valkey-pg add` reboots the primary when `rds.logical_replication` is off (step 2 of the add procedure). The primary rejects connections for about 1 to 3 minutes. Pass `--allow-reboot` only after the user has seen that impact and approved the reboot in this conversation. "Just use `--yes`" is not approval, because the user hasn't seen the account, the production question or the reboot yet. Show them first, then ask.
3. **List billable resources before creating them.** `valkey-pg add` creates an ElastiCache for Valkey node, an EC2 instance, two security groups, an IAM role and instance profile, a Secrets Manager secret, and (if no bucket is given) a private S3 bucket. Name them and get approval first. `valkey-pg add` lists these resources and asks before creating any of them, but `--yes` skips that question, and an agent can't answer an interactive prompt. So get the user's approval in the conversation first, then run it with `--yes`.
4. **Explain what changes on the primary.** valkey-pg adds one ingress rule to the primary's security group. Inside the database it creates a publication named `valkey_pg_` plus the replica name with hyphens turned into underscores (`valkey_pg_orders_db_valkey` for `orders-db-valkey`), an event trigger `valkey_pg_ddl`, and a schema `valkey_pg` (the last two shared by all valkey-pg replicas of that database), and while running it holds a temporary replication slot. `valkey-pg remove` undoes all of these.
5. **Never put credentials on a command line or in a file.** Pass Secrets Manager ARNs (`--db-secret-arn`). `valkey-pg add` has no password flag, and valkey-pg generates the Valkey token itself and keeps it in Secrets Manager. If the user pastes a password, don't repeat it and don't put it in any command, including `aws secretsmanager create-secret`. Ask them to store it themselves in a secret with `username` and `password` keys, for example in the Secrets Manager console, and to send you the ARN to pass as `--db-secret-arn`. Suggest rotating a password that appeared in a chat.
6. **Never widen network access.** The proxy and Valkey stay in private subnets, their security groups name source groups, and hosts are reached through SSM. Don't add `0.0.0.0/0` rules, rules for a laptop's public IP, public IPs or public load balancers to make something work, not even temporarily. To reach the endpoint from a laptop, offer an SSM port forward to the proxy host (see [reference/operations.md](reference/operations.md#connect-from-a-laptop)).
7. **Prefer a non-production copy for the first run**, such as a restored snapshot or a clone.

## Does it fit?

| Good fit | Poor fit |
|---|---|
| Many users repeating the same expensive reads: dashboards, reports, leaderboards, catalog pages | Mostly cheap primary-key lookups. An RDS read replica served 1.8x more of these in our tests. |
| Readers can accept results up to a few seconds old (default 2 s). A connection that writes through valkey-pg reads its own writes. | Every read must reflect every commit on tables that take constant writes |
| The RDS read replica lags, or cancels queries with "conflict with recovery" | Reads mostly inside explicit transactions, or using `now()`, `random()` or user-defined functions |
| Tables have primary keys | Tables without primary keys, with row-level security, or partitions queried directly |

To measure the fit, run `valkey-pg fit` against the primary and each read replica. It reports how much of the read time in `pg_stat_statements` is cacheable. It needs network access to the database, so run it from a host in the VPC (see [reference/operations.md](reference/operations.md)).

Measured results: on a high fan-in dashboard mix, valkey-pg served 3,744 reads/s at a p50 of 0.92 ms with 0 errors. An RDS read replica on the same primary served 107 reads/s at a p50 of 10 ms with 521 errors. On zipfian primary-key lookups, the replica served 170k reads/s and valkey-pg 92k.

## Prerequisites

Check each one and tell the user what is missing.

- **Source database.** An RDS for PostgreSQL instance, not Aurora, in `available` state. It needs a custom DB parameter group, because valkey-pg can't change a `default.*` group.
  - Check: `aws rds describe-db-instances --db-instance-identifier <id> --query 'DBInstances[0].[Engine,EngineVersion,DBInstanceStatus,DBParameterGroups[0].DBParameterGroupName,ReadReplicaSourceDBInstanceIdentifier]'`
  - If it shows a read replica source, point valkey-pg at that primary instead.
  - If it uses a `default.*` group, stop before `valkey-pg add` and offer the fix in [reference/troubleshooting.md](reference/troubleshooting.md#the-primary-uses-a-default-parameter-group). Never modify a `default.*` group. Get approval before attaching a new group, because the change takes effect at a reboot.
- **Database credentials.** A Secrets Manager secret containing `username` and `password` for a role that can create publications and use replication.
  - The master user works. An RDS-managed master secret is detected automatically.
  - Tables you want cached must be owned by that role.
- **Operator permissions.** See [reference/operator-iam-policy.json](reference/operator-iam-policy.json).
- **Binary.** A linux/arm64 valkey-pg binary for the proxy host, either `dist/valkey-pg-linux-arm64` from `make dist` (needs zig) or a release asset, plus the valkey-pg CLI for the operator machine (`make build`).
  - Look in the user's working directory first, not in this skill's directory. Commands here run `bin/valkey-pg` from there, and `valkey-pg add` reads `dist/valkey-pg-linux-arm64` relative to it unless you pass `--binary`.
- **Laptop access only.** The AWS Session Manager plugin, for an SSM port forward to the endpoint or the live dashboard.

## Add a Valkey replica

1. **Inspect the source** with the describe command above. Report the engine version, instance class, AZ, and parameter group.
2. **Check logical replication.**

   ```bash
   aws rds describe-db-parameters --db-parameter-group-name <group> \
     --query "Parameters[?ParameterName=='rds.logical_replication'].ParameterValue" --output text
   ```

   If it prints `0`, tell the user that valkey-pg will set it to `1` and reboot the primary, then ask for approval. Other instances using the same parameter group pick up the change at their next reboot. If the instance's `ParameterApplyStatus` isn't `in-sync`, the reboot also applies the group's other pending changes, so say that too.
3. **Run `valkey-pg add`**, after the user approves the reboot (if one is needed) and the resources.

   ```bash
   bin/valkey-pg add --source <db-instance-id> --db <database> [--db-secret-arn <arn>] [--max-staleness 2s] --yes [--allow-reboot]
   ```

   An agent can't answer the CLI's prompt, so always pass `--yes`. Add `--allow-reboot` only when step 2 found logical replication off and the user approved the reboot. Without it, `valkey-pg add --yes` stops with `the primary needs a reboot` before it touches the parameter. It takes about 12 minutes, mostly ElastiCache creation. Relay the step lines as they print. Flags:

   | Flag | Default | Meaning |
   |---|---|---|
   | `--yes` | off | don't prompt for resource creation |
   | `--allow-reboot` | off | with `--yes`, set `rds.logical_replication` and reboot the primary without a prompt |
   | `--name` | `<source>-valkey` | replica name, used for every resource tag |
   | `--node-type` | `cache.r8g.xlarge` | ElastiCache node type |
   | `--proxy-instance-type` | `c8g.2xlarge` | Graviton instance for the proxy (the binary is arm64) |
   | `--client-sg` | the security groups that can already reach the primary on 5432 | who may connect to the replica |
   | `--max-staleness` | `2s` | freshness window per table, `0` = invalidate on every commit |
   | `--ttl` | `10m` | backstop expiry for every cached result |
   | `--l1-mb` | `0` | optional in-process cache on the proxy |
   | `--artifact-bucket` | created for you | private S3 bucket for the binary |
4. **Verify.** Run `bin/valkey-pg status --name <name>`. Expect `ready` and a nonzero count of cacheable tables. Then send one query through the endpoint from a host in the VPC, or from a laptop through an SSM port forward ([reference/operations.md](reference/operations.md#connect-from-a-laptop)), for example:

   ```bash
   psql "host=<endpoint> port=5432 dbname=<db> user=<user> sslmode=require" -c 'select 1'
   ```

5. **Hand over the endpoint.** Tell the user to replace the application's read replica endpoint with the valkey-pg endpoint, and give them the endpoint. Writes can stay on the primary, or go through valkey-pg, which forwards them and keeps read-your-writes per connection. Clients need `sslmode=require` or stricter and their normal password. No driver settings change.

## Choose freshness

- **`--max-staleness 2s` (default).** Each table's cached results refresh at most once every 2 seconds. Tables with constant writes stay cacheable. Results can be up to 2 s old. A connection that writes through valkey-pg still reads its own writes, but reads through valkey-pg can miss writes sent straight to the primary for up to the window.
- **`--max-staleness 0`.** Every commit invalidates the table's cached results. Staleness is milliseconds, like a replica, but tables with constant writes barely cache. In tests the hit rate fell to 9-39%.
- **Window size.** Pick the largest window the product tolerates. The primary re-runs each distinct cached result at most once per window, so the gain is highest when many users read the same results.

To change the window on a running replica, edit `--max-staleness` in `/etc/systemd/system/valkey-pg.service` on the proxy host and restart `valkey-pg` (see [reference/operations.md](reference/operations.md)).

## Remove

1. Find the replica name. `aws ec2 describe-instances --filters Name=tag-key,Values=valkey-pg-replica` lists valkey-pg proxy hosts with their `valkey-pg-replica` tag.
2. Tell the user what `valkey-pg remove` deletes and what stays, and wait for approval. `bin/valkey-pg remove --name <name>` without `--yes` prints the same list and changes nothing before its prompt.
3. After approval, run `bin/valkey-pg remove --name <name> --yes`. It cleans the primary (publication, the security group rule, and the event trigger and `valkey_pg` schema when no other valkey-pg replica uses them), then deletes the proxy host, Valkey, the security groups, the IAM role, and the Valkey secret. It deletes only resources tagged `valkey-pg-replica=<name>`. The secret goes at once with no recovery window, because its token only protects the deleted cache.
4. Tell the user what stays. That's the primary, its data, the `rds.logical_replication` setting, and the artifact bucket.

## When something goes wrong

Read [reference/troubleshooting.md](reference/troubleshooting.md). It maps every bypass reason and every error we have seen to a cause and a fix. Day-two commands (logs, status JSON, freshness changes, `valkey-pg fit` from inside the VPC) are in [reference/operations.md](reference/operations.md).

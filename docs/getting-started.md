# Getting started

This page adds valkey-pg to your own RDS for PostgreSQL database. To build the full A/B environment instead, see [reproduce.md](reproduce.md).

> [!IMPORTANT]
> valkey-pg is a proof of concept, not a supported product. It has no high availability (one proxy host, one cache node), and we have tested it only on RDS for PostgreSQL 18.7. Try it on a non-production copy first.

## Prerequisites

- An RDS for PostgreSQL 14+ primary with a custom DB parameter group.
- A Secrets Manager secret (`username`, `password`) for a role with `rds_replication` that can create publications and owns the tables to cache. The DDL event trigger also needs `rds_superuser`. The master user has both roles, and `valkey-pg add` finds an RDS-managed master secret itself. Tables the role doesn't own are not cached.
- Egress from the primary's DB subnets to S3, Secrets Manager, SSM and `truststore.pki.rds.amazonaws.com`, which the proxy host needs at boot.
- AWS credentials with [these permissions](../skills/valkey-pg/reference/operator-iam-policy.json), and `AWS_REGION` or `--region`.
- Go 1.27.5+ and [zig](https://ziglang.org) to build. The [release workflow](../.github/workflows/release.yml) has not run yet, so there are no release binaries.

## Add a Valkey replica

Clone the repo with `git clone https://github.com/meet-bhagdev/valkey-pg.git`. Run these from the repo root, because `valkey-pg add` uploads `dist/valkey-pg-linux-arm64` unless you pass `--binary`.

```bash
make build dist     # bin/valkey-pg for your machine, dist/valkey-pg-linux-arm64 for the proxy host

bin/valkey-pg add --source my-postgres-primary --db appdb       # about 12 min, mostly ElastiCache creation
bin/valkey-pg status --name my-postgres-primary-valkey
bin/valkey-pg remove --name my-postgres-primary-valkey
```

The first `add` took 12 min 19 s including a 1 min 21 s reboot ([transcript](transcripts/add.txt)). A run on a primary that already had logical replication on took 10 min 24 s, mostly ElastiCache creation.

## What `valkey-pg add` does

1. Inspects the primary.
2. Turns on `rds.logical_replication` if it is off, which **reboots the primary** (1 min 21 s in our run). It asks first. With `--yes`, the reboot also needs `--allow-reboot`, and a reboot applies every other pending change in that parameter group too.
3. Creates two security groups, a rule on the primary's group, a Valkey node with TLS, AUTH and encryption at rest (9 min 42 s), a secret for the AUTH token, an IAM role, and a Graviton proxy host in the primary's AZ.
4. Waits for the change stream and prints the endpoint.

`add` lists every resource and asks before creating any of them. Without `--artifact-bucket`, `valkey-pg add` creates a private bucket `valkey-pg-artifacts-<account>-<region>` for the binary (Block Public Access on, encrypted, TLS only, owner-checked), after you approve the resource list. [transcripts/add-second-replica.txt](transcripts/add-second-replica.txt) is a run on that path, and [transcripts/remove.txt](transcripts/remove.txt) is its removal.

## Connect

Clients connect to the printed endpoint with `sslmode=require` and their usual password. Only the read connection string changes. Writes can stay on the primary, or go through valkey-pg, which forwards them and keeps read-your-writes per connection.

The endpoint has no public address. To reach it from a laptop, use an SSM port forward as described in [operations.md](../skills/valkey-pg/reference/operations.md#connect-from-a-laptop).

## Remove

`valkey-pg remove` deletes everything `valkey-pg add` created except the bucket, and leaves `rds.logical_replication` on. It deletes only resources tagged `valkey-pg-replica=<name>`. Without `--yes` it prints the list and changes nothing before its prompt.

## Measure fit

`valkey-pg fit` reads `pg_stat_statements` and reports the share of SELECT execution time in statements valkey-pg would cache. It does not predict the hit rate. Run it against the primary and each read replica from a host in the VPC ([operations.md](../skills/valkey-pg/reference/operations.md#measure-fit-with-valkey-pg-fit)).

## Use it with an AI agent

The repo ships an [Agent Skill](../skills/valkey-pg/SKILL.md) for checking fit and prerequisites, confirming the account and the reboot with you, adding and verifying a replica, choosing freshness, troubleshooting, and removal.

For any coding agent, give it the prompt in the [README](../README.md#with-your-coding-agent). It points the agent at [AGENT-SETUP.md](../AGENT-SETUP.md), which walks it through the install from asking for your instance to rollback, step by step and in line with the skill.

In Claude Code, run:

```
/plugin marketplace add meet-bhagdev/valkey-pg
/plugin install valkey-pg@valkey-pg
```

From a shell, `claude plugin install valkey-pg --marketplace meet-bhagdev/valkey-pg` does both steps.

For other agents, install it as a skill by copying `skills/valkey-pg/` into the agent's skills directory, for example `~/.claude/skills/valkey-pg/`.

The skill's [ground rules](../skills/valkey-pg/SKILL.md#ground-rules-every-time) make the agent confirm the account and whether the target is production, ask before the reboot and before creating resources, keep passwords out of every command, and refuse to open network access to `0.0.0.0/0`. On the released skill, Opus 5.5 passed 27 of 27 eval runs and Sonnet 5.5 passed 25 of 27 ([testing.md](testing.md#agent-skill-evals)).

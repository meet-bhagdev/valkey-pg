# Getting started

This page adds valkey-pg to your own RDS for PostgreSQL database. To build the full A/B environment instead, see [reproduce.md](reproduce.md).

> [!IMPORTANT]
> valkey-pg is a proof of concept, not a supported product. It has no high availability (one proxy host, one cache node), and we have tested it only on RDS for PostgreSQL 18.7. Try it on a non-production copy first.

## Prerequisites

- An RDS for PostgreSQL 14+ primary with a custom DB parameter group.
- A Secrets Manager secret (`username`, `password`) for a role with `rds_replication` that can create publications and owns the tables to cache. The DDL event trigger also needs `rds_superuser`. The master user has both roles, and `valkey-pg add` finds an RDS-managed master secret itself. Tables the role doesn't own are not cached.
- Egress from the primary's DB subnets to S3 (the Amazon Linux package repositories that serve Docker), Secrets Manager, SSM, `truststore.pki.rds.amazonaws.com`, `ghcr.io` and `pkg-containers.githubusercontent.com` (the image), which the proxy host needs at boot.
- AWS credentials with [these permissions](../skills/valkey-pg/reference/operator-iam-policy.json), and `AWS_REGION` or `--region`.
- Docker on the machine you run the CLI from. The image `ghcr.io/meet-bhagdev/valkey-pg` holds both the CLI and the proxy, for linux/amd64 and linux/arm64. It is published only when a version tag is pushed, and the [package page](https://github.com/meet-bhagdev/valkey-pg/pkgs/container/valkey-pg) lists the versions.

## Add a Valkey replica

Replace `<version>` with a release tag such as `v0.1.0`.

```bash
alias valkey-pg='docker run --rm -it -v ~/.aws:/home/nonroot/.aws:ro -e AWS_PROFILE -e AWS_REGION ghcr.io/meet-bhagdev/valkey-pg:<version>'

valkey-pg add --source my-postgres-primary --db appdb       # about 12 min, mostly ElastiCache creation
valkey-pg status --name my-postgres-primary-valkey
valkey-pg remove --name my-postgres-primary-valkey
```

- `-it` keeps the approval prompts interactive. Without a terminal, every prompt reads empty input and answers no.
- The `~/.aws` mount is read-only, and the image runs as the unprivileged user 65532 with its home at `/home/nonroot`.
- A profile that relies on a `credential_process` helper on your machine can't run that helper inside the container. Export short-lived keys with `eval "$(aws configure export-credentials --format env)"` and pass `-e AWS_ACCESS_KEY_ID -e AWS_SECRET_ACCESS_KEY -e AWS_SESSION_TOKEN -e AWS_REGION` in place of the mount and `-e AWS_PROFILE`. Do the same on Linux when your credential files are mode 600, because Docker keeps their owner and the image's user can't read them.
- Files the CLI reads, such as an `--upstream-ca` bundle, must be mounted too, for example `-v "$PWD/ca.pem:/ca.pem:ro"` with `--upstream-ca /ca.pem`.

The first `add` took 12 min 19 s including a 1 min 21 s reboot ([transcript](transcripts/add.txt)). A run on a primary that already had logical replication on took 10 min 24 s, mostly ElastiCache creation.

## What `valkey-pg add` does

1. Pins the image. It resolves `ghcr.io/meet-bhagdev/valkey-pg:<version>` (its own version, or `--image`) to the digest of its multi-platform index, and that digest is in the resource list you approve.
2. Inspects the primary.
3. Turns on `rds.logical_replication` if it is off, which **reboots the primary** (1 min 21 s in our run). It asks first. With `--yes`, the reboot also needs `--allow-reboot`, and a reboot applies every other pending change in that parameter group too.
4. Creates two security groups, a rule on the primary's group, a Valkey node with TLS, AUTH and encryption at rest (9 min 42 s), a secret for the AUTH token, an IAM role, and a Graviton proxy host in the primary's AZ.
5. The proxy host installs Docker from the Amazon Linux repositories, pulls exactly that digest, and runs `serve` from a systemd unit with host networking, a read-only root file system, no capabilities and `no-new-privileges`. Host networking keeps the network as before. The host is in a private subnet with no public IP, and its security group admits only the client groups.
6. Waits for the change stream and prints the endpoint.

`add` lists every resource and asks before creating any of them. With the image there is no S3 upload, except for an `--upstream-ca` file. That file goes to a private bucket `valkey-pg-artifacts-<account>-<region>` (Block Public Access on, encrypted, TLS only, owner-checked), created after you approve the resource list unless you pass `--artifact-bucket`, and the host checks its SHA-256. [transcripts/add-second-replica.txt](transcripts/add-second-replica.txt) and [transcripts/remove.txt](transcripts/remove.txt) are an earlier run that uploaded a binary instead.

## Connect

Clients connect to the printed endpoint with `sslmode=require` and their usual password. Only the read connection string changes. Writes can stay on the primary, or go through valkey-pg, which forwards them and keeps read-your-writes per connection.

The endpoint has no public address. To reach it from a laptop, use an SSM port forward as described in [operations.md](../skills/valkey-pg/reference/operations.md#connect-from-a-laptop).

## Remove

`valkey-pg remove` deletes everything `valkey-pg add` created except an artifact bucket, and leaves `rds.logical_replication` on. It deletes only resources tagged `valkey-pg-replica=<name>`. Without `--yes` it prints the list and changes nothing before its prompt.

## Run the proxy next to any PostgreSQL

`serve` is the proxy itself and needs no AWS. Give it a PostgreSQL with `wal_level=logical`, a role with `REPLICATION` and `CREATE` on the database, and a Valkey. Keep everything on a private Docker network, and publish the proxy port only to 127.0.0.1.

```bash
read -rs VALKEY_PG_DB_PASSWORD && export VALKEY_PG_DB_PASSWORD     # the role's password, kept out of history
export VALKEY_PG_VALKEY_PASSWORD="$(openssl rand -hex 24)"            # Valkey keeps AUTH on
docker network create valkey-pg
docker run -d --name valkey --network valkey-pg -e VALKEY_PG_VALKEY_PASSWORD valkey/valkey:9 \
  sh -c 'exec valkey-server --requirepass "$VALKEY_PG_VALKEY_PASSWORD"'
docker run -d --name valkey-pg --network valkey-pg -p 127.0.0.1:6432:5432 \
  --read-only --cap-drop ALL --security-opt no-new-privileges -e VALKEY_PG_DB_PASSWORD -e VALKEY_PG_VALKEY_PASSWORD \
  -v "$PWD/ca.pem:/ca.pem:ro" ghcr.io/meet-bhagdev/valkey-pg:<version> serve --listen 0.0.0.0:5432 \
  --upstream db.internal.example.com:5432 --upstream-ca /ca.pem --db appdb --db-user app \
  --valkey valkey:6379 --valkey-password-env VALKEY_PG_VALKEY_PASSWORD
psql "host=127.0.0.1 port=6432 dbname=appdb user=app sslmode=require"
```

`--upstream-ca system` trusts public CAs and needs no mount. The status JSON is on port 9187 inside the container. Add `-p 127.0.0.1:9187:9187` and `--status-listen 0.0.0.0:9187` to read it with `curl -s localhost:9187/status`. For a PostgreSQL container on the same network without TLS, `--upstream-tls disable` works for testing, as in [test/image/smoke.sh](../test/image/smoke.sh).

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

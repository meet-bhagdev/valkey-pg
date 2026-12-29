# valkey-pg day-two operations

The proxy host has no inbound SSH. Run commands on it through SSM Run Command (no Session Manager plugin needed):

```bash
IID=$(aws ec2 describe-instances --filters Name=tag:valkey-pg-replica,Values=<name> Name=instance-state-name,Values=running \
  --query 'Reservations[0].Instances[0].InstanceId' --output text)
CID=$(aws ssm send-command --instance-ids "$IID" --document-name AWS-RunShellScript \
  --parameters 'commands=["journalctl -u valkey-pg --no-pager -n 50"]' --query Command.CommandId --output text)
sleep 3; aws ssm get-command-invocation --command-id "$CID" --instance-id "$IID" --query StandardOutputContent --output text
```

Useful commands on the proxy host:

| Goal | Command |
|---|---|
| Logs | `journalctl -u valkey-pg --no-pager -n 100` |
| Full status JSON (counters, bypass reasons, change-stream lag, hit latency) | `curl -s localhost:9187/status` |
| Current flags and the pinned image | `systemctl cat valkey-pg` |
| Image pull and boot log | `tail -50 /var/log/cloud-init-output.log` |
| Change freshness | `sed -i -E 's/--max-staleness [^ ]+/--max-staleness 5s/' /etc/systemd/system/valkey-pg.service && systemctl daemon-reload && systemctl restart valkey-pg` |
| Restart (cache starts cold, reads go to the primary until it warms) | `systemctl restart valkey-pg` |

## Connect from a laptop

The endpoint has no public address, and it must not get one. Forward a local port to the proxy host through SSM instead. It needs the AWS Session Manager plugin on the laptop and no security group change.

```bash
IID=$(aws ec2 describe-instances --filters Name=tag:valkey-pg-replica,Values=<name> Name=instance-state-name,Values=running \
  --query 'Reservations[0].Instances[0].InstanceId' --output text)
aws ssm start-session --target "$IID" --document-name AWS-StartPortForwardingSession \
  --parameters portNumber=5432,localPortNumber=15432
# in a second terminal
psql "host=localhost port=15432 dbname=<db> user=<user> sslmode=require"
```

The session runs until someone stops it, so the user runs it in their own terminal. Forward port 9187 the same way to read `curl -s localhost:9187/status`. For lasting access from outside the VPC, use a VPN such as AWS Client VPN and name the VPN's security group as a client with `--client-sg` when you add the replica.

## Measure fit with `valkey-pg fit`

`valkey-pg fit` reads `pg_stat_statements` and reports the share of SELECT time that valkey-pg could cache. It works with any PostgreSQL. The extension must be in `shared_preload_libraries` and created with `CREATE EXTENSION pg_stat_statements`. A role without `pg_read_all_stats` sees only its own statements, and `fit` prints how many it couldn't see. Run it from any host that can reach the database, for example the proxy host after `valkey-pg add`. There `/opt/valkey-pg/valkey-pg` runs the same pinned image as the service, with the CA bundle mounted.

```bash
/opt/valkey-pg/valkey-pg fit --upstream <endpoint>:5432 --upstream-ca /opt/valkey-pg/rds-ca.pem --db <db> --db-secret-arn <arn> --region <region>
```

With `--upstream` replicas, pass the same CA the proxy uses. That is `--upstream-ca /opt/valkey-pg/upstream-ca.pem` when a file was given, or `--upstream-ca system`.

Run it against each read replica as well. Read traffic usually lands there, and `pg_stat_statements` is per instance.

## What the status fields mean

| Field | Meaning |
|---|---|
| `hit / miss / bypass` | Answered from Valkey; ran on the primary and filled the cache; deliberately sent to the primary (reasons in troubleshooting.md) |
| `coalesced` | Misses that waited for another session's identical query instead of running it again |
| `change stream lag` | Time from commit on the primary until valkey-pg applied it |
| `hit latency` | Time inside the proxy to answer a hit (excludes client network) |
| `tables cacheable of known` | Tables valkey-pg publishes and can cache |
| `cdc_blocker` (JSON) and `blocked` | Why the change stream can't start, when it is down for a reason retrying won't fix (see troubleshooting.md) |

## Costs to mention to users

A running valkey-pg replica bills for one ElastiCache node and one EC2 instance, plus small amounts for Secrets Manager and data transfer, and S3 when an `--upstream-ca` file is uploaded. The demo environment (`make base`) adds two RDS instances, a NAT gateway and a bench host. Remove what you don't use.

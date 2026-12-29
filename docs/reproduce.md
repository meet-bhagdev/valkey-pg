# Reproduce the A/B comparison

`make base` creates a VPC with private subnets and a NAT gateway, an RDS for PostgreSQL 18.7 primary and read replica (db.r8g.2xlarge), and a c8g.4xlarge bench host reached through SSM. With valkey-pg added, it costs a few dollars per hour.

The scripts copy a linux/arm64 binary to the bench host, so this page builds from source with the tools in [CONTRIBUTING.md](../CONTRIBUTING.md#build-from-source).

```bash
export AWS_REGION=us-east-1
make base                                 # about 25 min
make build dist
scripts/bench-host-setup.sh               # installs valkey-pg on the bench host, loads 15M order items and 10M pgbench accounts
bin/valkey-pg add --source valkey-pg-demo-primary --name valkey-pg-demo-cache --db shop --yes --allow-reboot \
  --db-secret-arn "$(aws cloudformation describe-stacks --stack-name valkey-pg-demo --query "Stacks[0].Outputs[?OutputKey=='DbSecretArn'].OutputValue" --output text)"
scripts/run-matrix.sh                     # every scenario, about 1 hour
scripts/demo.sh start                     # live dashboard at http://localhost:8080 (needs the Session Manager plugin)
scripts/demo.sh stop
bin/valkey-pg remove --name valkey-pg-demo-cache --yes
make base-delete
```

`--allow-reboot` approves rebooting the demo primary. `make base` refuses to update a stack that already exists unless you set `FORCE=1`, because an update can replace the database security group or parameter group under an attached replica. Set `STACK` and `NAME_PREFIX` to run a second environment next to the first. Empty the stack's artifacts bucket before `make base-delete`, or CloudFormation can't delete it.

[run-matrix.sh](../scripts/run-matrix.sh) runs side A, then side B, never both at once. The method, every scenario and the raw scorecards are in [results.md](results.md).

![Live dashboard, dashboard workload at a target of 300 reads/s per side](dashboard-aws.png)

The screenshot shows the live dashboard at a target of 300 dashboard reads/s per side. Its hit-rate tile counts every read through the proxy, including the staleness probe's polls, so it reads higher than the workload-only rates in [results.md](results.md).

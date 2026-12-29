#!/bin/bash
# Install the valkey-pg binary on the demo bench host and load the benchmark data.
# usage: scripts/bench-host-setup.sh [shop-scale, default 1] [pgbench-scale, default 100]
set -euo pipefail
source "$(dirname "$0")/lib.sh"
B=$(out ArtifactsBucket) P=$(out PrimaryEndpoint) S=$(out DbSecretArn)
aws s3 cp dist/valkey-pg-linux-arm64 "s3://$B/bench/valkey-pg" --quiet
T=3600 scripts/remote.sh "aws s3 cp s3://$B/bench/valkey-pg /usr/local/bin/valkey-pg --region $AWS_REGION --quiet && chmod 755 /usr/local/bin/valkey-pg && valkey-pg load --upstream $P:5432 --upstream-ca /opt/valkey-pg/rds-ca.pem --db shop --db-secret-arn $S --region $AWS_REGION --schema all --shop-scale ${1:-1} --pgbench-scale ${2:-100} 2>&1 | tail -5"

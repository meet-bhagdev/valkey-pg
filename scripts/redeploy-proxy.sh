#!/bin/bash
# Push dist/valkey-pg-linux-arm64 to the Valkey replica host and the bench host, then restart the replica.
set -euo pipefail
source "$(dirname "$0")/lib.sh"
B=$(out ArtifactsBucket)
aws s3 cp dist/valkey-pg-linux-arm64 "s3://$B/valkey-pg/$NAME/valkey-pg" --quiet
aws s3 cp dist/valkey-pg-linux-arm64 "s3://$B/bench/valkey-pg" --quiet
read -r PI _ < <(replica_instance)
INSTANCE=$PI T=120 scripts/remote.sh "aws s3 cp s3://$B/valkey-pg/$NAME/valkey-pg /opt/valkey-pg/valkey-pg.new --region $AWS_REGION --quiet && mv /opt/valkey-pg/valkey-pg.new /opt/valkey-pg/valkey-pg && chmod 755 /opt/valkey-pg/valkey-pg && systemctl restart valkey-pg && for i in \$(seq 1 30); do sleep 1; curl -s localhost:9187/status | grep -q '\"ready\":true' && break; done; curl -s localhost:9187/status | head -c 120; echo"
T=120 scripts/remote.sh "aws s3 cp s3://$B/bench/valkey-pg /usr/local/bin/valkey-pg --region $AWS_REGION --quiet && chmod 755 /usr/local/bin/valkey-pg && echo bench updated"
